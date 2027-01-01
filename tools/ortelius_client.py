"""A minimal, bounded client for the Ortelius v12 API (deployment and SBOM inventory).

Ortelius (https://ortelius.io, CDF) records which component versions, with
which SBOM, run on which endpoint in which environment, and matches them with
OSV vulnerability data. AI-SDLC uses four of its calls:

  POST /api/v1/auth/login           {"username", "password"} -> cookie auth_token (JWT)
  GET  /api/v1/releases/exists      ?contentsha=<sha>: 200 exists, 404 absent
  POST /api/v1/releases             a release with an inline CycloneDX SBOM
  POST /api/v1/sync                 the releases deployed on an endpoint (with its environment)
  POST /api/v1/graphql              syncedEndpoints, affectedReleases, release, release { sbom }

Login is best effort, NOT a security boundary: Ortelius v12 signs its JWT with
a hard-coded key and serves GraphQL reads and release/sync writes to anonymous
callers. Network isolation (NetworkPolicy, no Route) is the only control. The
password is still read from a file, sent only in the login body to the
configured origin and never logged; the cookie stays in memory. Redirects are
refused, responses are size- and time-bounded, and errors name the host, path
and HTTP status only. Plain http:// is accepted only for in-cluster Service
names (*.svc, *.svc.cluster.local) and loopback (a kubectl port-forward).

Standard library only. Field names follow ortelius/ortelius v12 (graphql/
modules/*/type.go, model/api.go); see docs/operations/inventory-driven-remediation.md.
"""
import hashlib
import http.client
import json
from pathlib import Path
import re
import urllib.error
import urllib.parse
import urllib.request

MAX_RESPONSE_BYTES = 8 * 1024 * 1024
# A release SBOM read returns the stored document as a JSON string. A publishable SBOM may be 32 MiB
# (inventory_publish.MAX_SBOM_BYTES) and string escaping can grow it, so that one read gets 4x.
MAX_SBOM_RESPONSE_BYTES = 128 * 1024 * 1024
MAX_PASSWORD_BYTES = 1024
SECONDS = 30
USERNAME = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.@+-]{0,127}')
COOKIE = re.compile(r'(?:^|[\s,;])auth_token=([A-Za-z0-9._~+/=-]{16,8192})')
HOST = re.compile(r'[A-Za-z0-9.-]{1,253}')
CLUSTER_HOST = re.compile(r'[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.svc(\.cluster\.local)?')
LOOPBACK = ('127.0.0.1', 'localhost', '::1')
CONTENT_SHA = re.compile(r'[0-9a-f]{40}|sha256:[0-9a-f]{64}')
# affectedReleases returns nothing unless a severity is passed (verified on v12.0.556), so the
# trigger asks once per level.
SEVERITIES = ('CRITICAL', 'HIGH', 'MEDIUM', 'LOW')

SYNCED_ENDPOINTS = '''query SyncedEndpoints($limit: Int, $org: String) {
  syncedEndpoints(limit: $limit, org: $org) {
    endpoint_name endpoint_type environment status last_sync
    releases { release_name release_version }
  }
}'''
AFFECTED_RELEASES = '''query AffectedReleases($severity: Severity!, $limit: Int, $org: String) {
  affectedReleases(severity: $severity, limit: $limit, org: $org) {
    cve_id aliases package full_purl release_name release_version
  }
}'''
RELEASE = '''query Release($name: String!, $version: String!) {
  release(name: $name, version: $version) {
    name version git_url git_repo git_commit docker_sha
    vulnerabilities { cve_id aliases package affected_version full_purl fixed_in severity_rating }
    synced_endpoints { endpoint_name environment }
  }
}'''

# The stored SBOM of one release: contentsha is the SHA-256 (hex) Ortelius computed over the raw
# sbom.content bytes it received; content is the stored document re-serialized as a JSON string.
RELEASE_SBOM = '''query ReleaseSbom($name: String!, $version: String!) {
  release(name: $name, version: $version) {
    name version git_commit docker_sha
    sbom { contentsha content }
  }
}'''
SBOM_SHA = re.compile(r'[0-9a-f]{64}')
DECIMAL = re.compile(r'[0-9]+')  # ASCII only: str.isdigit() also accepts other Unicode digits


ABSENT = object()  # _post's 404 sentinel (absent_ok): no JSON body decodes to it


def _unique_object(pairs):
    document = {}
    for key, value in pairs:
        if key in document:
            raise ValueError('duplicate JSON object key')
        document[key] = value
    return document


def _no_constant(name):
    raise ValueError(f'non-standard JSON constant {name}')


def _finite_float(text):
    value = float(text)
    if value in (float('inf'), float('-inf')):
        raise ValueError('JSON number out of range')
    return value


def strict_json(raw):
    """One complete JSON value, decoded strictly: UTF-8, no duplicate object key (the last one would win
    silently), no NaN/Infinity, no number that overflows to infinity, no trailing data. Raises ValueError."""
    text = raw.decode('utf-8') if isinstance(raw, (bytes, bytearray)) else raw
    return json.loads(text, object_pairs_hook=_unique_object, parse_constant=_no_constant,
                      parse_float=_finite_float)


class OrteliusError(RuntimeError):
    """An Ortelius call failed or exceeded a bound. Messages never carry bodies, cookies or passwords."""


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def validate_base_url(url):
    """The Ortelius origin: https://HOST[:PORT], or http:// for an in-cluster Service name or loopback."""
    parts = urllib.parse.urlsplit(url if isinstance(url, str) else '')
    try:
        port = parts.port
    except ValueError:
        port = -1
    if (parts.scheme not in ('https', 'http') or not parts.hostname or not HOST.fullmatch(parts.hostname)
            or parts.username or parts.password or parts.query or parts.fragment
            or parts.path not in ('', '/') or port == -1):
        raise OrteliusError('The Ortelius URL must be an origin (scheme://host[:port]) without credentials or path')
    if parts.scheme == 'http' and not (CLUSTER_HOST.fullmatch(parts.hostname) or parts.hostname in LOOPBACK):
        raise OrteliusError('Plain http:// is accepted only for an in-cluster Service (*.svc or *.svc.cluster.local) '
                            'or loopback (kubectl port-forward)')
    return f'{parts.scheme}://{parts.netloc}'


def read_password(path):
    """The Ortelius password from a file. Its value is validated for shape only and never echoed."""
    try:
        raw = Path(path).read_bytes()
    except OSError:
        raise OrteliusError('The Ortelius password file is not readable') from None
    if len(raw) > MAX_PASSWORD_BYTES:
        raise OrteliusError('The Ortelius password file exceeds the size bound')
    try:
        password = raw.decode('utf-8').rstrip('\r\n')
    except ValueError:
        raise OrteliusError('The Ortelius password file is not UTF-8') from None
    if not password or any(ord(c) < 32 for c in password):
        raise OrteliusError('The Ortelius password file does not hold a single-line password')
    return password


def error_count(value):
    """An Ortelius errors counter as a non-negative int, or None when it is not one (bool, float, string)."""
    return value if type(value) is int and value >= 0 else None


def encode_body(body):
    """The JSON request body as sent. A nested value is serialized exactly as encode_body(value) would be."""
    return json.dumps(body).encode('utf-8')


def sbom_content_sha256(document):
    """The SHA-256 (hex) Ortelius v12 records as an SBOM's contentsha when this client posts it: it hashes
    the raw sbom.content bytes it receives (json.RawMessage, sbom.GetSBOMContentHash)."""
    return hashlib.sha256(encode_body(document)).hexdigest()


class Ortelius:
    def __init__(self, base_url, opener=None, seconds=SECONDS, user_agent='ai-sdlc-inventory'):
        self.base = validate_base_url(base_url)
        self.host = urllib.parse.urlsplit(self.base).hostname
        self._opener = opener or urllib.request.build_opener(_NoRedirect())
        self._seconds = seconds
        self._agent = user_agent
        self._cookie = None

    @property
    def authenticated(self):
        return self._cookie is not None

    def _post(self, path, body, what, method='POST', absent_ok=False, limit=MAX_RESPONSE_BYTES, statuses=(200, 201),
              require_length=False):
        """(decoded JSON body, Set-Cookie headers) of a call answered with one of statuses. With absent_ok, a 404
        returns (ABSENT, its decoded body), never a value a 2xx body can produce.

        Every body that is decoded (an accepted status, or the 404 of absent_ok) passes the same checks first:
        the size bound (declared and actual), no truncation against Content-Length, and strict JSON (see
        strict_json). Any other status raises without using its body."""
        headers = {'Accept': 'application/json', 'User-Agent': self._agent}
        data = None
        if body is not None:
            headers['Content-Type'] = 'application/json'
            data = encode_body(body)
        if self._cookie:
            headers['Cookie'] = 'auth_token=' + self._cookie
        request = urllib.request.Request(self.base + path, data=data, headers=headers, method=method)
        try:
            response = self._opener.open(request, timeout=self._seconds)
        except urllib.error.HTTPError as error:
            response = error  # an HTTP error answer: same status, headers and body interface
        except (OSError, ValueError, http.client.HTTPException):
            raise OrteliusError(f'Ortelius {what} on {self.host} could not be read') from None
        try:
            status = response.status
            if absent_ok and status == 404:
                pass
            elif status not in statuses:
                verb = 'failed with' if isinstance(response, urllib.error.HTTPError) else 'returned'
                raise OrteliusError(f'Ortelius {what} on {self.host} {verb} HTTP {status}')
            raw, cookies = self._read(response, what, limit, require_length)
        finally:
            response.close()
        if not raw.strip():
            if status == 404:
                raise OrteliusError(f'Ortelius {what} on {self.host} answered 404 without a JSON body')
            return {}, cookies
        try:
            data = strict_json(raw)
        except (ValueError, RecursionError):
            raise OrteliusError(f'Ortelius {what} on {self.host} did not return strict JSON') from None
        return (ABSENT, data) if status == 404 else (data, cookies)

    def _read(self, response, what, limit, require_length=False):
        """(body bytes, Set-Cookie headers) of a response, within the size bound and not truncated. A
        Content-Length header that is present must be ASCII decimal digits (HTTP whitespace trimmed), and only
        one value; with require_length, a missing header is refused too."""
        response_headers = response.headers
        lengths = (response_headers.get_all('Content-Length') if response_headers else None) or []
        cookies = (response_headers.get_all('Set-Cookie') if response_headers else None) or []
        length = None
        if lengths:
            # Exactly one header occurrence: repeated ones, even identical, are not a single declared length.
            value = lengths[0].strip(' \t') if len(lengths) == 1 else ''
            if not DECIMAL.fullmatch(value):
                raise OrteliusError(f'Ortelius {what} on {self.host} declared an invalid Content-Length')
            significant = value.lstrip('0') or '0'
            if len(significant) > 15:  # far above any bound; checked before int() of an unbounded string
                raise OrteliusError(f'Ortelius {what} on {self.host} exceeds the size bound')
            length = int(significant)
        elif require_length:
            raise OrteliusError(f'Ortelius {what} on {self.host} declared no Content-Length')
        if length is not None and length > limit:
            raise OrteliusError(f'Ortelius {what} on {self.host} exceeds the size bound')
        try:
            raw = response.read(limit + 1)
        except (OSError, ValueError, http.client.HTTPException):
            raise OrteliusError(f'Ortelius {what} on {self.host} could not be read') from None
        if raw is None:
            raw = b''
        if len(raw) > limit:
            raise OrteliusError(f'Ortelius {what} on {self.host} exceeds the size bound')
        if length is not None and len(raw) != length:
            raise OrteliusError(f'Ortelius {what} on {self.host} was truncated')
        return raw, cookies

    def login(self, username, password):
        """Log in with a local user; keeps the auth_token cookie for later calls."""
        if not isinstance(username, str) or not USERNAME.fullmatch(username):
            raise OrteliusError('The Ortelius username is invalid')
        _, cookies = self._post('/api/v1/auth/login', {'username': username, 'password': password}, 'login')
        for header in cookies:
            match = COOKIE.search(header)
            if match:
                self._cookie = match[1]
                return
        raise OrteliusError(f'Ortelius login on {self.host} returned no auth_token cookie')

    def graphql(self, query, variables, what, limit=MAX_RESPONSE_BYTES):
        data, _ = self._post('/api/v1/graphql', {'query': query, 'variables': variables}, what, limit=limit)
        if not isinstance(data, dict):
            raise OrteliusError(f'Ortelius {what} on {self.host} returned an unexpected shape')
        errors = data.get('errors')
        if errors:
            first = errors[0].get('message') if isinstance(errors, list) and isinstance(errors[0], dict) else None
            detail = re.sub(r'[^A-Za-z0-9 _.,:;()"\'/-]', ' ', first)[:200] if isinstance(first, str) else 'unknown'
            raise OrteliusError(f'Ortelius {what} on {self.host} returned a GraphQL error: {detail}')
        if not isinstance(data.get('data'), dict):
            raise OrteliusError(f'Ortelius {what} on {self.host} returned no data')
        return data['data']

    def _field(self, data, field, what):
        """data[field] of a GraphQL answer. A missing field is an error (an incomplete answer), unlike an
        empty list or an explicit null (a Go nil slice), which both mean "none"."""
        if field not in data:
            raise OrteliusError(f'Ortelius {what} on {self.host} returned no {field} field')
        return data[field]

    def _rows(self, data, field, what):
        rows = self._field(data, field, what)
        if rows is None:
            return []
        if not isinstance(rows, list) or not all(isinstance(r, dict) for r in rows):
            raise OrteliusError(f'Ortelius {what} on {self.host} returned {field} in an unexpected shape')
        return rows

    def synced_endpoints(self, org='', limit=1000):
        data = self.graphql(SYNCED_ENDPOINTS, {'limit': limit, 'org': org or ''}, 'syncedEndpoints')
        return self._rows(data, 'syncedEndpoints', 'syncedEndpoints')

    def affected_releases(self, severity, org='', limit=1000):
        what = f'affectedReleases({severity})'
        data = self.graphql(AFFECTED_RELEASES, {'severity': severity, 'limit': limit, 'org': org or ''}, what)
        return self._rows(data, 'affectedReleases', what)

    def release_exists(self, content_sha):
        """Whether a release with this content SHA (git commit, or image digest for projecttype docker)
        exists. Only the two answers Ortelius v12 gives count: HTTP 200 {"exists": true} and HTTP 404
        {"exists": false}. Anything else (another 2xx, a null or other body) raises: a wrong "absent" would let
        the publisher re-post an existing release, which can wipe its SBOM and CVE links."""
        if not isinstance(content_sha, str) or not CONTENT_SHA.fullmatch(content_sha):
            raise OrteliusError('The content SHA must be a 40-hex commit or a sha256: digest')
        data, body = self._post('/api/v1/releases/exists?contentsha=' + urllib.parse.quote(content_sha, safe=':'),
                                None, 'release lookup', method='GET', absent_ok=True, statuses=(200,),
                                # Ortelius v12 answers both with c.JSON (fasthttp, never chunked), which always
                                # sends Content-Length: a missing one is not its answer.
                                require_length=True)
        # The whole body must be {"exists": <bool>}: an extra field (an error object, for example) or a
        # duplicate key means the answer is not the one Ortelius documents, and absence authorizes a POST.
        if data is ABSENT:
            if isinstance(body, dict) and list(body) == ['exists'] and body['exists'] is False:
                return False
            raise OrteliusError(f'Ortelius release lookup on {self.host} answered 404 with a body other than '
                                '{"exists": false}')
        if isinstance(data, dict) and list(data) == ['exists'] and data['exists'] is True:
            return True
        raise OrteliusError(f'Ortelius release lookup on {self.host} answered 200 with a body other than '
                            '{"exists": true}')

    def release(self, name, version):
        """The release record, or None when Ortelius answers release: null (not found)."""
        row = self._field(self.graphql(RELEASE, {'name': name, 'version': version}, 'release'), 'release', 'release')
        if row is not None and not isinstance(row, dict):
            raise OrteliusError(f'Ortelius release on {self.host} returned release in an unexpected shape')
        return row

    def release_sbom(self, name, version):
        """(release record, stored SBOM) of one release: (None, None) when Ortelius answers release: null.
        The SBOM is None when the release has none, else {'contentsha': 64 hex, 'content': decoded JSON
        CycloneDX object}. The answer must name exactly this release. Any other shape raises: a caller about to
        replace the SBOM must fail closed."""
        what = 'release SBOM read'
        data = self.graphql(RELEASE_SBOM, {'name': name, 'version': version}, what, limit=MAX_SBOM_RESPONSE_BYTES)
        row = self._field(data, 'release', what)
        if row is None:
            return None, None
        # An identity field may be null (no stored value: a different release); any other non-string, or a
        # missing field, is a malformed answer rather than another identity.
        if not isinstance(row, dict) or 'sbom' not in row or any(
                key not in row or not (row[key] is None or isinstance(row[key], str))
                for key in ('git_commit', 'docker_sha')):
            raise OrteliusError(f'Ortelius {what} on {self.host} returned release in an unexpected shape')
        if row.get('name') != name or row.get('version') != version:
            raise OrteliusError(f'Ortelius {what} on {self.host} returned another release than the one asked for')
        stored = row['sbom']
        if stored is None:
            return row, None
        if not isinstance(stored, dict) or not isinstance(stored.get('contentsha'), str) \
                or not SBOM_SHA.fullmatch(stored['contentsha']) or not isinstance(stored.get('content'), str):
            raise OrteliusError(f'Ortelius {what} on {self.host} returned the SBOM in an unexpected shape')
        try:
            content = strict_json(stored['content'])
        except (ValueError, RecursionError):
            raise OrteliusError(f'Ortelius {what} on {self.host} returned SBOM content that is not JSON') from None
        # The inventory comparison needs a real document: {} or a non-CycloneDX object compares as "different"
        # to anything and would let any SBOM through.
        if not isinstance(content, dict) or content.get('bomFormat') != 'CycloneDX' \
                or not isinstance(content.get('components'), list):
            raise OrteliusError(f'Ortelius {what} on {self.host} returned SBOM content that is not a CycloneDX '
                                'document with a component list')
        return row, {'contentsha': stored['contentsha'], 'content': content}

    def post_release(self, payload):
        """Ingest a release with its SBOM. Only an answer that states success (success: true and no
        counted errors) is accepted: anything else raises, so no sync can follow a failed ingest."""
        data, _ = self._post('/api/v1/releases', payload, 'release ingest')
        if not isinstance(data, dict) or data.get('success') is not True:
            raise OrteliusError(f'Ortelius release ingest on {self.host} did not report success')
        if 'errors' in data and error_count(data['errors']) != 0:
            raise OrteliusError(f'Ortelius release ingest on {self.host} reported errors')
        return data

    def post_sync(self, payload):
        """Sync an endpoint's releases. An errors counter that is not an int (a bool, float or string) is an
        unreadable answer and raises; a positive int is a per-release failure the caller reports."""
        data, _ = self._post('/api/v1/sync', payload, 'sync', statuses=(200, 201, 207))  # 207: per-release errors
        if isinstance(data, dict) and 'errors' in data and error_count(data['errors']) is None:
            raise OrteliusError(f'Ortelius sync on {self.host} returned an errors counter that is not a count')
        return data
