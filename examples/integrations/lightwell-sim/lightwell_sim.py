#!/usr/bin/env python3
"""SIMULATED Lightwell advisory service for the AI-SDLC inventory-driven remediation demo.

THIS IS NOT LIGHTWELL. AI-SDLC has no access to the Lightwell (Red Hat/IBM)
API or its export format. This server stands in for a vendor advisory feed
with standard artifacts only, so the demo chain (advisory feed -> Ortelius
inventory -> AI-SDLC intake) runs on documented formats:

  GET /.well-known/csaf/provider-metadata.json   CSAF 2.0 provider metadata (no token)
  GET /csaf/v2/vex/feed.json                     ROLIE feed of the CSAF documents
  GET /csaf/v2/advisories/<id>.json              CSAF 2.0 VEX document
  GET /csaf/v2/advisories/<id>.json.sha256       its SHA-256 (CSAF 7.1.18 hash file)
  GET /osv/v1/vulns/<id>                         the same advisory as OSV 1.6 JSON
  GET /healthz                                   liveness (no token)

Every document is built once at start from a small advisory catalog
(ai-sdlc.lightwell-sim-catalog/v1, mounted from a ConfigMap) and says
"SIMULATED" in its title, publisher and notes. Advisories carry the real
upstream advisory they restate (GHSA/CVE) as a reference.

Everything except the provider metadata and the health check needs
"Authorization: Bearer <token>"; the token is read from a mounted file
(re-read when the file changes, so a rotated Secret applies without a restart)
and is never logged. TLS is terminated by an OpenShift Route (edge); the
server speaks plain HTTP on its pod port only. Standard library only; it
writes nothing to disk, so it runs on a read-only root filesystem as any UID.
"""
import argparse
import hashlib
import hmac
import http.server
import json
import os
import re
import signal
import sys
import threading
import urllib.parse

CATALOG_SCHEMA = 'ai-sdlc.lightwell-sim-catalog/v1'
CSAF_SCHEMA_URL = 'https://docs.oasis-open.org/csaf/csaf/v2.0/csaf_json_schema.json'
OSV_SCHEMA_VERSION = '1.6.0'
SIMULATED = 'SIMULATED'
PUBLISHER = {
    'category': 'other',
    'name': 'Lightwell advisory service (SIMULATED by the AI-SDLC demo)',
    'namespace': 'https://github.com/os-santiago/ai-sdlc',
    'contact_details': 'Simulated service; not operated or published by Red Hat, IBM or Lightwell.',
    'issuing_authority': ('None. This service simulates a vendor advisory feed in standard formats '
                          '(CSAF 2.0, ROLIE, OSV 1.6) for the AI-SDLC demo only.'),
}
DISCLAIMER = ('SIMULATED Lightwell advisory for the AI-SDLC demo. AI-SDLC has no access to the Lightwell API or '
              'its export format; this document restates a public upstream advisory in the standard CSAF 2.0 '
              'VEX format. The product statuses are illustrative, not the result of a scan.')

ADVISORY_ID = re.compile(r'LW-[0-9]{4}-[0-9]{4,7}')
CVE = re.compile(r'CVE-[0-9]{4}-[0-9]{4,7}')
GHSA = re.compile(r'GHSA(?:-[23456789cfghjmpqrvwx]{4}){3}')
CWE = re.compile(r'CWE-[1-9][0-9]{0,5}')
MAVEN_BASE_PURL = re.compile(r'pkg:maven/([A-Za-z0-9_.-]{1,200})/([A-Za-z0-9_.-]{1,200})')
MAVEN_PURL = re.compile(r'pkg:maven/[A-Za-z0-9_.-]{1,200}/[A-Za-z0-9_.-]{1,200}@[0-9A-Za-z][0-9A-Za-z.+_~-]{0,63}')
VERSION = re.compile(r'[0-9A-Za-z][0-9A-Za-z.+_~-]{0,63}')
PRODUCT_ID = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.:-]{0,95}')
TIMESTAMP = re.compile(r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,6})?Z')
HTTPS_URL = re.compile(r'https://[A-Za-z0-9.-]{1,253}(?::[0-9]{1,5})?(?:/[A-Za-z0-9._~/%+=&?:#,@-]{0,1000})?')
CVSS31 = re.compile(r'CVSS:3\.1/AV:[NALP]/AC:[LH]/PR:[NLH]/UI:[NR]/S:[UC]/C:[NLH]/I:[NLH]/A:[NLH]')
SEVERITIES = {'NONE', 'LOW', 'MEDIUM', 'HIGH', 'CRITICAL'}
TOKEN = re.compile(r'[A-Za-z0-9._~+/=-]{16,4096}')
MAX_CATALOG_BYTES = 1024 * 1024
MAX_ADVISORIES = 200
MAX_TEXT = 4000


class CatalogError(ValueError):
    """The advisory catalog is invalid. The server refuses to start rather than serve a wrong feed."""


def _text(entry, key, limit=MAX_TEXT, required=True):
    value = entry.get(key)
    if value is None and not required:
        return None
    if not isinstance(value, str) or not value.strip() or len(value) > limit:
        raise CatalogError(f'{key} must be a non-empty string of at most {limit} characters')
    return value.strip()


def _match(pattern, value, what):
    if not isinstance(value, str) or not pattern.fullmatch(value):
        raise CatalogError(f'{what} is invalid')
    return value


def _url(value, what):
    return _match(HTTPS_URL, value, what)


def _versions(entry, key):
    values = entry.get(key)
    if not isinstance(values, list) or not values or len(values) > 50:
        raise CatalogError(f'{key} must be a non-empty list')
    for value in values:
        _match(VERSION, value, f'{key} version')
    if len(set(values)) != len(values):
        raise CatalogError(f'{key} lists a version twice')
    return list(values)


def validate_advisory(entry):
    """One catalog advisory, checked field by field. Returns a normalized copy."""
    if not isinstance(entry, dict):
        raise CatalogError('Each advisory must be an object')
    advisory = {
        'id': _match(ADVISORY_ID, entry.get('id'), 'id (LW-YYYY-NNNN)'),
        'title': _text(entry, 'title', 200),
        'summary': _text(entry, 'summary', 500),
        'details': _text(entry, 'details'),
        'initialReleaseDate': _match(TIMESTAMP, entry.get('initialReleaseDate'), 'initialReleaseDate'),
        'currentReleaseDate': _match(TIMESTAMP, entry.get('currentReleaseDate'), 'currentReleaseDate'),
        'revision': _match(re.compile(r'[1-9][0-9]{0,3}'), entry.get('revision'), 'revision'),
    }
    if advisory['currentReleaseDate'] < advisory['initialReleaseDate']:
        raise CatalogError('currentReleaseDate is before initialReleaseDate')
    upstream = entry.get('upstream')
    if not isinstance(upstream, dict):
        raise CatalogError('upstream must name the real upstream advisory')
    advisory['upstream'] = {
        'ghsa': _match(GHSA, upstream.get('ghsa'), 'upstream.ghsa'),
        'cve': _match(CVE, upstream.get('cve'), 'upstream.cve'),
        'url': _url(upstream.get('url'), 'upstream.url'),
        'published': _match(TIMESTAMP, upstream.get('published'), 'upstream.published'),
        'references': [_url(u, 'upstream.references') for u in upstream.get('references') or []],
    }
    cwe = entry.get('cwe')
    if not isinstance(cwe, dict):
        raise CatalogError('cwe must be an object')
    advisory['cwe'] = {'id': _match(CWE, cwe.get('id'), 'cwe.id'), 'name': _text(cwe, 'name', 200)}
    cvss = entry.get('cvss')
    if not isinstance(cvss, dict) or cvss.get('version') != '3.1':
        raise CatalogError('cvss must be a CVSS 3.1 object')
    score = cvss.get('baseScore')
    if type(score) not in (int, float) or not 0 <= score <= 10:
        raise CatalogError('cvss.baseScore must be a number from 0 to 10')
    if cvss.get('baseSeverity') not in SEVERITIES or cvss['baseSeverity'] != _severity(score):
        raise CatalogError('cvss.baseSeverity must match cvss.baseScore')
    advisory['cvss'] = {'version': '3.1', 'vectorString': _match(CVSS31, cvss.get('vectorString'), 'cvss.vectorString'),
                        'baseScore': score, 'baseSeverity': cvss['baseSeverity']}
    package = entry.get('package')
    if not isinstance(package, dict):
        raise CatalogError('package must be an object')
    base = _match(MAVEN_BASE_PURL, package.get('purl'), 'package.purl (pkg:maven/<group>/<artifact>)')
    group, artifact = MAVEN_BASE_PURL.fullmatch(base).groups()
    advisory['package'] = {'purl': base, 'group': group, 'artifact': artifact,
                           'vendor': _text(package, 'vendor', 100), 'name': _text(package, 'name', 200)}
    advisory['knownAffected'] = _versions(entry, 'knownAffected')
    advisory['fixed'] = _versions(entry, 'fixed')
    if set(advisory['knownAffected']) & set(advisory['fixed']):
        raise CatalogError('A version cannot be both known_affected and fixed')
    affected_range = entry.get('affectedRange')
    if not isinstance(affected_range, dict):
        raise CatalogError('affectedRange must be an object')
    advisory['affectedRange'] = {'introduced': _match(VERSION, affected_range.get('introduced'), 'affectedRange.introduced'),
                                 'fixed': _match(VERSION, affected_range.get('fixed'), 'affectedRange.fixed')}
    if advisory['affectedRange']['fixed'] not in advisory['fixed']:
        raise CatalogError('affectedRange.fixed must be one of the fixed versions')
    remediation = entry.get('remediation')
    if not isinstance(remediation, dict) or remediation.get('category') != 'vendor_fix':
        raise CatalogError('remediation must be a vendor_fix')
    advisory['remediation'] = {'category': 'vendor_fix', 'details': _text(remediation, 'details', 500),
                               'url': _url(remediation.get('url'), 'remediation.url')}
    products = entry.get('products') or []
    if not isinstance(products, list) or len(products) > 20:
        raise CatalogError('products must be a bounded list')
    advisory['products'] = []
    for product in products:
        if not isinstance(product, dict):
            raise CatalogError('Each product must be an object')
        advisory['products'].append({'id': _match(PRODUCT_ID, product.get('id'), 'products.id'),
                                     'name': _text(product, 'name', 200), 'vendor': _text(product, 'vendor', 100),
                                     'purl': _match(MAVEN_PURL, product.get('purl'), 'products.purl')})
    if len({p['id'] for p in advisory['products']}) != len(advisory['products']):
        raise CatalogError('Two products share an id')
    return advisory


def _severity(score):
    """CVSS 3.1 qualitative rating of a base score."""
    if score == 0:
        return 'NONE'
    return 'LOW' if score < 4 else 'MEDIUM' if score < 7 else 'HIGH' if score < 9 else 'CRITICAL'


def load_catalog(path):
    try:
        with open(path, 'rb') as handle:
            raw = handle.read(MAX_CATALOG_BYTES + 1)
    except OSError:
        raise CatalogError('The catalog file is not readable') from None
    if len(raw) > MAX_CATALOG_BYTES:
        raise CatalogError('The catalog exceeds the size bound')
    try:
        catalog = json.loads(raw.decode('utf-8'))
    except (ValueError, RecursionError):
        raise CatalogError('The catalog is not JSON') from None
    return validate_catalog(catalog)


def validate_catalog(catalog):
    if not isinstance(catalog, dict) or catalog.get('schema') != CATALOG_SCHEMA:
        raise CatalogError(f'The catalog must declare schema {CATALOG_SCHEMA}')
    if catalog.get('simulated') is not True:
        raise CatalogError('The catalog must declare "simulated": true')
    entries = catalog.get('advisories')
    if not isinstance(entries, list) or not entries or len(entries) > MAX_ADVISORIES:
        raise CatalogError('advisories must be a non-empty bounded list')
    advisories = [validate_advisory(entry) for entry in entries]
    if len({a['id'] for a in advisories}) != len(advisories):
        raise CatalogError('Two advisories share an id')
    return advisories


def csaf_filename(tracking_id):
    """CSAF 2.0 section 5.1: lower case, every run of other characters replaced by '_'."""
    return re.sub(r'[^+\-a-z0-9]+', '_', tracking_id.lower()) + '.json'


class Site:
    """Every response body, built once from the catalog: the server only looks them up."""

    def __init__(self, advisories, public_url):
        _url(public_url, 'public URL')
        parts = urllib.parse.urlsplit(public_url)
        if parts.path not in ('', '/') or parts.query or parts.fragment:
            raise CatalogError('The public URL must be an https:// origin without a path')
        self.base = f'https://{parts.netloc}'
        self.advisories = sorted(advisories, key=lambda a: a['id'])
        self.documents = {}  # path -> (content type, body bytes)
        updated = max(a['currentReleaseDate'] for a in self.advisories)
        entries = []
        for advisory in self.advisories:
            name = csaf_filename(advisory['id'])
            url = f'{self.base}/csaf/v2/advisories/{name}'
            body = dumps(self.csaf(advisory, url))
            digest = hashlib.sha256(body).hexdigest()
            self.documents[f'/csaf/v2/advisories/{name}'] = ('application/json', body)
            self.documents[f'/csaf/v2/advisories/{name}.sha256'] = ('text/plain; charset=utf-8',
                                                                     f'{digest}  {name}\n'.encode())
            self.documents[f'/osv/v1/vulns/{advisory["id"]}'] = ('application/json', dumps(self.osv(advisory, url)))
            entries.append({
                'id': advisory['id'],
                'title': f'{SIMULATED}: {advisory["title"]}',
                'link': [{'rel': 'self', 'href': url}, {'rel': 'hash', 'href': url + '.sha256'}],
                'published': advisory['initialReleaseDate'],
                'updated': advisory['currentReleaseDate'],
                'summary': {'content': f'{SIMULATED} Lightwell advisory. {advisory["summary"]}'},
                'content': {'type': 'application/json', 'src': url},
                'format': {'schema': CSAF_SCHEMA_URL, 'version': '2.0'},
            })
        feed_url = f'{self.base}/csaf/v2/vex/feed.json'
        self.documents['/csaf/v2/vex/feed.json'] = ('application/json', dumps({'feed': {
            'id': 'lightwell-sim-csaf-vex',
            'title': f'Lightwell CSAF VEX feed ({SIMULATED}, AI-SDLC demo)',
            'link': [{'rel': 'self', 'href': feed_url}],
            'category': [{'scheme': 'urn:ietf:params:rolie:category:information-type', 'term': 'csaf'}],
            'updated': updated,
            'entry': entries,
        }}))
        self.public = {'/.well-known/csaf/provider-metadata.json': ('application/json', dumps({
            'canonical_url': f'{self.base}/.well-known/csaf/provider-metadata.json',
            'distributions': [{'rolie': {'feeds': [{
                'summary': f'{SIMULATED} Lightwell VEX advisories for the AI-SDLC demo (bearer token required).',
                'tlp_label': 'AMBER', 'url': feed_url}]}}],
            'last_updated': updated,
            'list_on_CSAF_aggregators': False,
            'metadata_version': '2.0',
            'mirror_on_CSAF_aggregators': False,
            'publisher': PUBLISHER,
            'role': 'csaf_publisher',
        })), '/healthz': ('text/plain; charset=utf-8', b'ok\n')}

    def csaf(self, advisory, url):
        """One CSAF 2.0 VEX document (category csaf_vex)."""
        package = advisory['package']
        component = lambda version: f'{package["artifact"]}-{version}'
        versions = advisory['knownAffected'] + advisory['fixed']
        branches = [{'category': 'vendor', 'name': package['vendor'], 'branches': [{
            'category': 'product_name', 'name': package['artifact'],
            'branches': [{'category': 'product_version', 'name': version, 'product': {
                'name': f'{package["name"]} {version}', 'product_id': component(version),
                'product_identification_helper': {'purl': f'{package["purl"]}@{version}'}}} for version in versions]}]}]
        relationships = []
        if advisory['products']:
            vendors = {}
            for product in advisory['products']:
                vendors.setdefault(product['vendor'], []).append(product)
            for vendor, products in sorted(vendors.items()):
                branches.append({'category': 'vendor', 'name': vendor, 'branches': [{
                    'category': 'product_name', 'name': product['name'], 'branches': [{
                        'category': 'product_version', 'name': product['purl'].rsplit('@', 1)[1],
                        'product': {'name': product['name'], 'product_id': product['id'],
                                    'product_identification_helper': {'purl': product['purl']}}}]}
                    for product in products]})
            for product in advisory['products']:
                for version in versions:
                    relationships.append({
                        'category': 'default_component_of', 'product_reference': component(version),
                        'relates_to_product_reference': product['id'],
                        'full_product_name': {'name': f'{package["name"]} {version} as a component of {product["name"]}',
                                              'product_id': f'{product["id"]}:{component(version)}'}})
            status_id = lambda version: [f'{p["id"]}:{component(version)}' for p in advisory['products']]
        else:
            status_id = lambda version: [component(version)]
        affected = [pid for version in advisory['knownAffected'] for pid in status_id(version)]
        fixed = [pid for version in advisory['fixed'] for pid in status_id(version)]
        upstream = advisory['upstream']
        tree = {'branches': branches}
        if relationships:
            tree['relationships'] = relationships
        return {
            'document': {
                'category': 'csaf_vex',
                'csaf_version': '2.0',
                'title': f'{SIMULATED} Lightwell advisory {advisory["id"]}: {advisory["title"]}',
                'lang': 'en',
                'distribution': {'text': 'Demo data for the AI-SDLC inventory-driven remediation demo. '
                                         f'{SIMULATED}; not a Lightwell, Red Hat or IBM advisory.',
                                 'tlp': {'label': 'AMBER'}},
                'publisher': PUBLISHER,
                'notes': [
                    {'category': 'legal_disclaimer', 'title': 'Simulated data', 'text': DISCLAIMER},
                    {'category': 'summary', 'title': 'Summary', 'text': advisory['summary']},
                    {'category': 'general', 'title': 'Upstream advisory',
                     'text': f'This simulated advisory restates the public upstream advisory {upstream["ghsa"]} '
                             f'({upstream["cve"]}), published {upstream["published"]}: {upstream["url"]}'},
                ],
                'references': [
                    {'category': 'self', 'summary': f'{SIMULATED} Lightwell advisory {advisory["id"]}', 'url': url},
                    {'category': 'external', 'summary': f'Upstream advisory {upstream["ghsa"]}', 'url': upstream['url']},
                ] + [{'category': 'external', 'summary': 'Upstream reference', 'url': ref}
                     for ref in upstream['references']],
                'tracking': {
                    'id': advisory['id'],
                    'status': 'final',
                    'version': advisory['revision'],
                    'initial_release_date': advisory['initialReleaseDate'],
                    'current_release_date': advisory['currentReleaseDate'],
                    'revision_history': [{'date': advisory['currentReleaseDate'], 'number': advisory['revision'],
                                          'summary': f'{SIMULATED} advisory for the AI-SDLC demo.'}],
                    'generator': {'date': advisory['currentReleaseDate'],
                                  'engine': {'name': f'AI-SDLC lightwell-sim ({SIMULATED} Lightwell)', 'version': '1'}},
                },
            },
            'product_tree': tree,
            'vulnerabilities': [{
                'cve': upstream['cve'],
                'ids': [{'system_name': 'GitHub Security Advisory', 'text': upstream['ghsa']}],
                'cwe': advisory['cwe'],
                'title': advisory['title'],
                'release_date': upstream['published'],
                'notes': [{'category': 'description', 'title': 'Vulnerability description', 'text': advisory['details']},
                          {'category': 'summary', 'title': 'Summary', 'text': advisory['summary']}],
                'product_status': {'known_affected': affected, 'fixed': fixed},
                'remediations': [{'category': 'vendor_fix', 'details': advisory['remediation']['details'],
                                  'product_ids': affected, 'url': advisory['remediation']['url']}],
                'scores': [{'cvss_v3': advisory['cvss'], 'products': affected}],
                'references': [{'category': 'external', 'summary': f'Upstream advisory {upstream["ghsa"]}',
                                'url': upstream['url']}],
            }],
        }

    def osv(self, advisory, url):
        """The same advisory as an OSV 1.6 record."""
        package, upstream = advisory['package'], advisory['upstream']
        return {
            'schema_version': OSV_SCHEMA_VERSION,
            'id': advisory['id'],
            'modified': advisory['currentReleaseDate'],
            'published': advisory['initialReleaseDate'],
            'aliases': sorted([upstream['cve'], upstream['ghsa']]),
            'summary': f'{SIMULATED} Lightwell advisory: {advisory["title"]}',
            'details': f'{advisory["details"]}\n\n{DISCLAIMER}',
            'severity': [{'type': 'CVSS_V3', 'score': advisory['cvss']['vectorString']}],
            'affected': [{
                'package': {'ecosystem': 'Maven', 'name': f'{package["group"]}:{package["artifact"]}',
                            'purl': package['purl']},
                'ranges': [{'type': 'ECOSYSTEM', 'events': [{'introduced': advisory['affectedRange']['introduced']},
                                                            {'fixed': advisory['affectedRange']['fixed']}]}],
                'database_specific': {'csaf_product_status': {'known_affected': advisory['knownAffected'],
                                                              'fixed': advisory['fixed']}},
            }],
            'references': [{'type': 'ADVISORY', 'url': upstream['url']}, {'type': 'ADVISORY', 'url': url}]
                          + [{'type': 'WEB', 'url': ref} for ref in upstream['references']],
            'database_specific': {'simulated': True, 'source': PUBLISHER['name'], 'cwe_ids': [advisory['cwe']['id']],
                                  'cvss_v3_base_score': advisory['cvss']['baseScore'],
                                  'severity': advisory['cvss']['baseSeverity']},
        }

    def lookup(self, path):
        """(content type, body, public) for a request path, or None. Advisory ids match case-insensitively."""
        if path in self.public:
            return self.public[path] + (True,)
        if path in self.documents:
            return self.documents[path] + (False,)
        match = re.fullmatch(r'/csaf/v2/advisories/([A-Za-z0-9-]{1,40})\.json(\.sha256)?', path)
        if match:
            canonical = f'/csaf/v2/advisories/{csaf_filename(match[1])}{match[2] or ""}'
            if canonical in self.documents:
                return self.documents[canonical] + (False,)
        match = re.fullmatch(r'/osv/v1/vulns/([A-Za-z0-9-]{1,40})', path)
        if match and f'/osv/v1/vulns/{match[1].upper()}' in self.documents:
            return self.documents[f'/osv/v1/vulns/{match[1].upper()}'] + (False,)
        return None


def dumps(value):
    return (json.dumps(value, indent=2, sort_keys=False, ensure_ascii=False) + '\n').encode('utf-8')


class TokenFile:
    """The bearer token, re-read when the mounted file changes. Its value is never logged."""

    def __init__(self, path):
        self.path = path
        self._lock = threading.Lock()
        self._stamp = None
        self._token = None
        if self.current() is None:
            raise CatalogError('The token file is missing or does not hold a bearer token')

    def current(self):
        try:
            stat = os.stat(self.path)
        except OSError:
            return None
        stamp = (stat.st_mtime_ns, stat.st_size, stat.st_ino)
        with self._lock:
            if stamp != self._stamp:
                try:
                    with open(self.path, encoding='utf-8') as handle:
                        token = handle.read(8192).strip()
                except (OSError, ValueError):
                    token = ''
                self._token = token if TOKEN.fullmatch(token) else None
                self._stamp = stamp
            return self._token

    def accepts(self, header):
        token = self.current()
        if token is None or not isinstance(header, str) or not header.startswith('Bearer '):
            return False
        return hmac.compare_digest(header[len('Bearer '):].strip().encode(), token.encode())


def handler_for(site, tokens):
    class Handler(http.server.BaseHTTPRequestHandler):
        server_version = 'lightwell-sim/1 (SIMULATED)'
        sys_version = ''

        def _send(self, status, content_type, body, head=False):
            self.send_response(status)
            self.send_header('Content-Type', content_type)
            self.send_header('Content-Length', str(len(body)))
            self.send_header('Cache-Control', 'no-store')
            self.send_header('X-Content-Type-Options', 'nosniff')
            self.send_header('X-Simulated-Service', 'Lightwell advisory feed simulated by AI-SDLC')
            if status == 401:
                self.send_header('WWW-Authenticate', 'Bearer realm="lightwell-sim"')
            self.end_headers()
            if not head:
                self.wfile.write(body)

        def _error(self, status, message, head=False):
            self._send(status, 'application/json', dumps({'error': message}), head)

        def _get(self, head):
            raw = self.path
            if len(raw) > 512:
                return self._error(414, 'request target too long', head)
            path = urllib.parse.urlsplit(raw).path
            found = site.lookup(path)
            if found is None:
                return self._error(404, 'not found', head)
            content_type, body, public = found
            if not public and not tokens.accepts(self.headers.get('Authorization')):
                return self._error(401, 'bearer token required', head)
            return self._send(200, content_type, body, head)

        def do_GET(self):  # noqa: N802 (http.server naming)
            self._get(head=False)

        def do_HEAD(self):  # noqa: N802
            self._get(head=True)

        def _refuse(self):
            self._error(405, 'method not allowed')

        do_POST = do_PUT = do_DELETE = do_PATCH = do_OPTIONS = _refuse  # noqa: N815

        def log_message(self, format, *args):  # noqa: A002 (http.server signature)
            # The request line and status only: headers (and so the token) are never logged.
            sys.stderr.write(json.dumps({'client': self.client_address[0], 'request': self.requestline[:200],
                                         'status': args[1] if len(args) > 1 else None}) + '\n')

    return Handler


def make_server(catalog_path, token_path, public_url, listen):
    host, _, port = listen.rpartition(':')
    if not port.isdigit() or not 0 <= int(port) <= 65535:
        raise CatalogError('--listen must be HOST:PORT')
    site = Site(load_catalog(catalog_path), public_url)
    server = http.server.ThreadingHTTPServer((host or '0.0.0.0', int(port)), handler_for(site, TokenFile(token_path)))
    server.daemon_threads = True
    return server


def main(argv=None):
    parser = argparse.ArgumentParser(description='SIMULATED Lightwell advisory service (CSAF 2.0, ROLIE, OSV 1.6).')
    parser.add_argument('--catalog', default=os.environ.get('LIGHTWELL_SIM_CATALOG', '/etc/lightwell-sim/catalog.json'))
    parser.add_argument('--token-file', default=os.environ.get('LIGHTWELL_SIM_TOKEN_FILE', '/var/run/lightwell-sim/token'))
    parser.add_argument('--public-url', default=os.environ.get('LIGHTWELL_SIM_PUBLIC_URL'),
                        help='https:// origin clients use (the Route host); links in the feed point there')
    parser.add_argument('--listen', default=os.environ.get('LIGHTWELL_SIM_LISTEN', '0.0.0.0:8080'))
    args = parser.parse_args(argv)
    if not args.public_url:
        parser.error('--public-url (or LIGHTWELL_SIM_PUBLIC_URL) is required')
    try:
        server = make_server(args.catalog, args.token_file, args.public_url, args.listen)
    except CatalogError as error:
        print(f'lightwell-sim: {error}', file=sys.stderr)
        return 2
    # As PID 1 in a container, SIGTERM has no default action: stop serving so the pod terminates promptly.
    signal.signal(signal.SIGTERM, lambda *_: threading.Thread(target=server.shutdown, daemon=True).start())
    print(f'lightwell-sim ({SIMULATED} Lightwell advisory service) listening on {args.listen}', file=sys.stderr)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
    return 0


if __name__ == '__main__':
    sys.exit(main())
