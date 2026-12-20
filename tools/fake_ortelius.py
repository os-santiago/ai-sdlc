"""Test doubles for the inventory tools: an in-process fake Ortelius v12 API and a host-rewriting opener.

FakeOrtelius serves the four calls AI-SDLC uses (auth/login, releases, sync,
graphql: syncedEndpoints, endpointDetails, release) on 127.0.0.1 and records
every request. LocalOpener lets code under test keep its real https:// URLs
(and their validation) while the requests go to local plain-HTTP servers; it
refuses redirects like the production openers. Standard library only.
"""
import http.server
import json
import re
import secrets
import threading
import urllib.error
import urllib.parse
import urllib.request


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
        self.fail_paths = {}  # path -> HTTP status to return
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
                authed = self.headers.get('Cookie') == f'auth_token={fake.cookie}'
                if self.path == '/api/v1/auth/login':
                    if body.get('username') == fake.username and body.get('password') == fake.password:
                        return self._reply(200, {'message': 'Login successful'}, cookie=fake.cookie)
                    return self._reply(401, {'error': 'Invalid credentials'})
                if self.path == '/api/v1/releases':
                    fake.posted_releases.append(body)
                    return self._reply(201, {'success': True, 'message': 'Release and SBOM processed successfully'})
                if self.path == '/api/v1/sync':
                    fake.posted_syncs.append(body)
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
        if re.search(r'\bendpointDetails\s*\(', query):
            endpoint = self.endpoints.get(variables.get('name'))
            if endpoint is None:
                return {'data': {'endpointDetails': None}}
            releases = [{'release_name': n, 'release_version': v, 'last_sync': '2026-12-20T00:00:00Z',
                         'vulnerabilities': self.releases.get((n, v), {}).get('vulnerabilities', [])}
                        for n, v in endpoint['releases']]
            return {'data': {'endpointDetails': {'endpoint_name': variables['name'], 'endpoint_type': 'cluster',
                                                 'environment': endpoint['environment'],
                                                 'last_sync': '2026-12-20T00:00:00Z', 'releases': releases}}}
        if re.search(r'\brelease\s*\(', query):
            found = self.releases.get((variables.get('name'), variables.get('version')))
            return {'data': {'release': found['record'] if found else None}}
        return {'data': None, 'errors': [{'message': 'unknown query'}]}
