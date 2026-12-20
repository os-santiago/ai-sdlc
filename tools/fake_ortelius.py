"""Test doubles for the inventory tools: an in-process fake Ortelius v12 API and a host-rewriting opener.

FakeOrtelius serves the calls AI-SDLC uses (auth/login, releases/exists,
releases, sync, graphql: syncedEndpoints, affectedReleases, release) on
127.0.0.1 and records every request. It models behaviours verified on Ortelius
v12.0.556: affectedReleases needs a severity and reports each release name's
latest version only; a sync whose release omits the content SHA creates a
second, SBOM-less copy of the release; re-posting an existing release with
the identical SBOM (same SHA-256 over the raw sbom.content bytes) wipes its
SBOM and CVE links, while one with a different SBOM replaces the SBOM
(restapi/modules/releases/handlers.go, steps 3-6). LocalOpener lets code
under test keep its real https:// URLs (and their validation) while the requests go to local plain-HTTP servers; it
refuses redirects like the production openers. Standard library only.
"""
import hashlib
import http.server
import json
import re
import secrets
import threading
import urllib.error
import urllib.parse
import urllib.request


def _version_key(version):
    return [int(p) if p.isdigit() else 0 for p in re.split(r'[.-]', version)]


def _member_spans(text, start):
    """{key: (start, end)} of the members of the JSON object at text[start], as raw character spans."""
    decoder = json.JSONDecoder()
    spans, i = {}, start + 1
    while True:
        while text[i] in ' \t\r\n,':
            i += 1
        if text[i] == '}':
            return spans
        key, i = decoder.raw_decode(text, i)
        while text[i] in ' \t\r\n:':
            i += 1
        _, end = decoder.raw_decode(text, i)
        spans[key] = (i, end)
        i = end


def raw_sbom_content(raw):
    """The raw bytes of sbom.content in a release ingest body, as Ortelius (json.RawMessage) hashes them."""
    text = raw.decode('utf-8')
    start = len(text) - len(text.lstrip())
    sbom_start, _ = _member_spans(text, start)['sbom']
    content_start, content_end = _member_spans(text, sbom_start)['content']
    return text[content_start:content_end].encode('utf-8')


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class LocalOpener:
    """Sends https://HOST/... (or http://HOST/...) to http://127.0.0.1:PORT/... for HOST in routes.
    Records (method, original URL, headers, body) of every request; unknown hosts fail closed."""

    def __init__(self, routes):
        self.routes = dict(routes)
        self.requests = []
        self._opener = urllib.request.build_opener(_NoRedirect())

    def open(self, request, timeout=None):
        parts = urllib.parse.urlsplit(request.full_url)
        headers = dict(request.header_items())
        self.requests.append({'method': request.get_method(), 'url': request.full_url, 'headers': headers,
                              'body': request.data})
        port = self.routes.get(parts.netloc) or self.routes.get(parts.hostname)
        if port is None:
            raise urllib.error.URLError(f'no route to {parts.hostname} in the test')
        local = urllib.parse.urlunsplit(('http', f'127.0.0.1:{port}', parts.path, parts.query, ''))
        forwarded = urllib.request.Request(local, data=request.data, headers=headers, method=request.get_method())
        return self._opener.open(forwarded, timeout=timeout)


class FakeOrtelius:
    """A minimal Ortelius v12 API with endpoints, releases (with vulnerabilities) and one local user."""

    def __init__(self, username='remediation-trigger', password='ortelius-PASSWORD-for-tests', require_auth=True):
        self.username = username
        self.password = password
        self.require_auth = require_auth
        self.cookie = 'cookie-' + secrets.token_hex(16)
        self.endpoints = {}   # name -> {'environment', 'releases': [(name, version)]}
        self.releases = {}    # (name, version) -> {'record': {...}, 'vulnerabilities': [...]}
        self.requests = []
        self.posted_releases = []
        self.posted_syncs = []
        self.fail_paths = {}  # path (without query) -> HTTP status to return
        self.reply_paths = {}  # path (without query) -> (HTTP status, raw body[, declared Content-Length]) to serve
        self.content_shas = set()   # content SHAs of releases posted through /releases
        self.duplicates = []        # (name, version) copies created by a sync without the content SHA
        self.wiped = []             # (name, version) whose SBOM an identical re-post wiped
        self.replaced = []          # (name, version) whose SBOM a re-post with a different SBOM replaced
        self._server = None

    # ------------------------------------------------------------ data

    def add_release(self, name, version, vulnerabilities=(), **record):
        self.releases[(name, version)] = {'record': dict(record, name=name, version=version),
                                          'vulnerabilities': list(vulnerabilities)}

    def add_endpoint(self, name, environment, releases):
        self.endpoints[name] = {'environment': environment, 'releases': list(releases)}

    # ------------------------------------------------------------ server

    def start(self):
        fake = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def _reply(self, status, body, cookie=None):
                raw = json.dumps(body).encode()
                self.send_response(status)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(raw)))
                if cookie:
                    self.send_header('Set-Cookie', f'auth_token={cookie}; Path=/; HttpOnly; SameSite=Lax')
                self.end_headers()
                self.wfile.write(raw)

            def _raw(self, status, raw, declared_length=None):
                # declared_length: a Content-Length value other than the body's length (HTTP/1.0 closes)
                self.send_response(status)
                self.send_header('Content-Type', 'application/json')
                # False: no Content-Length header; a list: one header per item (repeated headers)
                declared = [len(raw)] if declared_length is None else [] if declared_length is False else (
                    declared_length if isinstance(declared_length, list) else [declared_length])
                for value in declared:
                    self.send_header('Content-Length', str(value))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self):  # noqa: N802
                fake.requests.append({'path': self.path, 'headers': dict(self.headers), 'body': None})
                parts = urllib.parse.urlsplit(self.path)
                if parts.path in fake.fail_paths:
                    return self._reply(fake.fail_paths[parts.path], {'error': 'injected failure'})
                if parts.path in fake.reply_paths:
                    return self._raw(*fake.reply_paths[parts.path])
                if parts.path == '/api/v1/releases/exists':
                    sha = urllib.parse.parse_qs(parts.query).get('contentsha', [''])[0]
                    if sha in fake.content_shas:
                        return self._reply(200, {'exists': True})
                    return self._reply(404, {'exists': False})
                return self._reply(404, {'error': 'not found'})

            def do_POST(self):  # noqa: N802
                length = int(self.headers.get('Content-Length') or 0)
                raw = self.rfile.read(length)
                try:
                    body = json.loads(raw or b'{}')
                except ValueError:
                    return self._reply(400, {'error': 'bad json'})
                fake.requests.append({'path': self.path, 'headers': dict(self.headers), 'body': body})
                if self.path in fake.fail_paths:
                    return self._reply(fake.fail_paths[self.path], {'error': 'injected failure'})
                if self.path in fake.reply_paths:
                    return self._raw(*fake.reply_paths[self.path])
                authed = self.headers.get('Cookie') == f'auth_token={fake.cookie}'
                if self.path == '/api/v1/auth/login':
                    if body.get('username') == fake.username and body.get('password') == fake.password:
                        return self._reply(200, {'message': 'Login successful'}, cookie=fake.cookie)
                    return self._reply(401, {'error': 'Invalid credentials'})
                if self.path == '/api/v1/releases':
                    fake.posted_releases.append(body)
                    fake.ingest(body, raw)
                    return self._reply(201, {'success': True, 'message': 'Release and SBOM processed successfully'})
                if self.path == '/api/v1/sync':
                    fake.posted_syncs.append(body)
                    for r in body.get('releases', []):
                        release = r.get('release', {})
                        sha = release.get('dockersha') if release.get('projecttype') == 'docker' else release.get('gitcommit')
                        if sha not in fake.content_shas:
                            fake.duplicates.append((release.get('name'), release.get('version')))
                    results = [{'name': r['release']['name'], 'version': r['release']['version'], 'status': 'created',
                                'message': 'Release processed successfully'} for r in body.get('releases', [])]
                    return self._reply(201, {'success': True, 'message': 'synced', 'created': len(results),
                                             'updated': 0, 'unchanged': 0, 'errors': 0, 'results': results})
                if self.path == '/api/v1/graphql':
                    if fake.require_auth and not authed:
                        return self._reply(200, {'data': None, 'errors': [{'message': 'authentication required'}]})
                    return self._reply(200, fake.graphql(body.get('query') or '', body.get('variables') or {}))
                return self._reply(404, {'error': 'not found'})

        self._server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self._server.daemon_threads = True
        threading.Thread(target=self._server.serve_forever, kwargs={'poll_interval': 0.05}, daemon=True).start()
        return self._server.server_address[1]

    def ingest(self, body, raw):
        """POST /releases: the release (name, version, content SHA) gets this SBOM. The same SBOM again
        (same SHA-256 over the raw content bytes) wipes the release's SBOM and vulnerabilities."""
        key = (body.get('name'), body.get('version'))
        sha = body.get('dockersha') if body.get('projecttype') == 'docker' else body.get('gitcommit')
        content = raw_sbom_content(raw)
        sbom = {'contentsha': hashlib.sha256(content).hexdigest(),
                'content': json.dumps(json.loads(content), separators=(',', ':'))}  # stored, re-serialized
        existing = self.releases.get(key)
        stored = existing['record'].get('sbom') if existing else None
        if sha in self.content_shas and stored is not None and stored['contentsha'] == sbom['contentsha']:
            self.wiped.append(key)
            existing['record']['sbom'] = None
            existing['vulnerabilities'] = []
            return
        if sha in self.content_shas:
            self.replaced.append(key)
        self.content_shas.add(sha)
        if existing is None:
            self.add_release(*key, docker_sha=body.get('dockersha'), git_commit=body.get('gitcommit'), sbom=sbom)
        else:
            existing['record']['sbom'] = sbom

    def stop(self):
        if self._server:
            self._server.shutdown()
            self._server.server_close()

    def graphql(self, query, variables):
        if re.search(r'\bsyncedEndpoints\s*\(', query):
            rows = [{'endpoint_name': name, 'endpoint_type': 'cluster', 'environment': e['environment'],
                     'status': 'active', 'last_sync': '2026-12-20T00:00:00Z',
                     'releases': [{'release_name': n, 'release_version': v} for n, v in e['releases']]}
                    for name, e in sorted(self.endpoints.items())]
            return {'data': {'syncedEndpoints': rows}}
        if re.search(r'\baffectedReleases\s*\(', query):
            severity = (variables.get('severity') or '').lower()
            if not severity:
                return {'data': {'affectedReleases': []}}
            latest = {}
            for (name, version) in self.releases:
                if name not in latest or _version_key(version) > _version_key(latest[name]):
                    latest[name] = version
            rows = [dict(v, release_name=name, release_version=version)
                    for name, version in sorted(latest.items())
                    for v in self.releases[(name, version)]['vulnerabilities']
                    if (v.get('severity_rating') or '').lower() == severity]
            return {'data': {'affectedReleases': rows}}
        if re.search(r'\brelease\s*\(', query):
            key = (variables.get('name'), variables.get('version'))
            found = self.releases.get(key)
            if not found:
                return {'data': {'release': None}}
            synced = [{'endpoint_name': name, 'environment': e['environment']}
                      for name, e in sorted(self.endpoints.items()) if key in e['releases']]
            return {'data': {'release': dict(found['record'], vulnerabilities=found['vulnerabilities'],
                                             synced_endpoints=synced)}}
        return {'data': None, 'errors': [{'message': 'unknown query'}]}
