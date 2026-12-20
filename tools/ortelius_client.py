"""A minimal, bounded client for the Ortelius v12 API (deployment and SBOM inventory).

Ortelius (https://ortelius.io, CDF) records which component versions, with
which SBOM, run on which endpoint in which environment, and matches them with
OSV vulnerability data. AI-SDLC uses four of its calls:

  POST /api/v1/auth/login   {"username", "password"} -> cookie auth_token (JWT)
  POST /api/v1/releases     a release with an inline CycloneDX SBOM
  POST /api/v1/sync         the releases deployed on an endpoint (with its environment)
  POST /api/v1/graphql      syncedEndpoints, endpointDetails, release

Ortelius authenticates with a cookie only (no API keys). The password is read
from a file, sent only in the login request body to the configured Ortelius
origin, and never logged; the cookie stays in memory. Redirects are refused,
responses are size- and time-bounded, and errors name the host, path and HTTP
status only. Plain http:// is accepted only for in-cluster Service names
(*.svc, *.svc.cluster.local), whose traffic a NetworkPolicy confines.

Standard library only. Field names follow ortelius/ortelius v12 (graphql/
modules/*/type.go, model/api.go); see docs/operations/inventory-driven-remediation.md.
"""
import http.client
import json
from pathlib import Path
import re
import urllib.error
import urllib.parse
import urllib.request

MAX_RESPONSE_BYTES = 8 * 1024 * 1024
MAX_PASSWORD_BYTES = 1024
SECONDS = 30
USERNAME = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.@+-]{0,127}')
COOKIE = re.compile(r'(?:^|[\s,;])auth_token=([A-Za-z0-9._~+/=-]{16,8192})')
HOST = re.compile(r'[A-Za-z0-9.-]{1,253}')
CLUSTER_HOST = re.compile(r'[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.svc(\.cluster\.local)?')

SYNCED_ENDPOINTS = '''query SyncedEndpoints($limit: Int, $org: String) {
  syncedEndpoints(limit: $limit, org: $org) {
    endpoint_name endpoint_type environment status last_sync
    releases { release_name release_version }
  }
}'''
ENDPOINT_DETAILS = '''query EndpointDetails($name: String!) {
  endpointDetails(name: $name) {
    endpoint_name endpoint_type environment last_sync
    releases {
      release_name release_version last_sync
      vulnerabilities { cve_id aliases package affected_version full_purl fixed_in severity_rating }
    }
  }
}'''
RELEASE = '''query Release($name: String!, $version: String!) {
  release(name: $name, version: $version) { name version git_url git_repo git_commit docker_sha }
}'''


class OrteliusError(RuntimeError):
    """An Ortelius call failed or exceeded a bound. Messages never carry bodies, cookies or passwords."""


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def validate_base_url(url):
    """The Ortelius origin: https://HOST[:PORT], or http:// for an in-cluster Service name only."""
    parts = urllib.parse.urlsplit(url if isinstance(url, str) else '')
    try:
        port = parts.port
    except ValueError:
        port = -1
    if (parts.scheme not in ('https', 'http') or not parts.hostname or not HOST.fullmatch(parts.hostname)
            or parts.username or parts.password or parts.query or parts.fragment
            or parts.path not in ('', '/') or port == -1):
        raise OrteliusError('The Ortelius URL must be an origin (scheme://host[:port]) without credentials or path')
    if parts.scheme == 'http' and not CLUSTER_HOST.fullmatch(parts.hostname):
        raise OrteliusError('Plain http:// is accepted only for an in-cluster Service (*.svc or *.svc.cluster.local)')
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

    def _post(self, path, body, what):
        headers = {'Accept': 'application/json', 'Content-Type': 'application/json', 'User-Agent': self._agent}
        if self._cookie:
            headers['Cookie'] = 'auth_token=' + self._cookie
        request = urllib.request.Request(self.base + path, data=json.dumps(body).encode('utf-8'),
                                         headers=headers, method='POST')
        try:
            with self._opener.open(request, timeout=self._seconds) as response:
                status = response.status
                length = (response.headers.get('Content-Length') if response.headers else None) or ''
                cookies = response.headers.get_all('Set-Cookie') if response.headers else None
                if length.isdigit() and int(length) > MAX_RESPONSE_BYTES:
                    raise OrteliusError(f'Ortelius {what} on {self.host} exceeds the size bound')
                raw = response.read(MAX_RESPONSE_BYTES + 1)
        except OrteliusError:
            raise
        except urllib.error.HTTPError as error:
            error.close()
            raise OrteliusError(f'Ortelius {what} on {self.host} failed with HTTP {error.code}') from None
        except (OSError, ValueError, http.client.HTTPException):
            raise OrteliusError(f'Ortelius {what} on {self.host} could not be read') from None
        if len(raw) > MAX_RESPONSE_BYTES:
            raise OrteliusError(f'Ortelius {what} on {self.host} exceeds the size bound')
        if length.isdigit() and len(raw) < int(length):
            raise OrteliusError(f'Ortelius {what} on {self.host} was truncated')
        if status not in (200, 201, 207):  # 207: Ortelius sync with per-release errors
            raise OrteliusError(f'Ortelius {what} on {self.host} returned HTTP {status}')
        try:
            data = json.loads(raw.decode('utf-8')) if raw.strip() else {}
        except (ValueError, RecursionError):
            raise OrteliusError(f'Ortelius {what} on {self.host} did not return JSON') from None
        return data, cookies or []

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

    def graphql(self, query, variables, what):
        data, _ = self._post('/api/v1/graphql', {'query': query, 'variables': variables}, what)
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

    def synced_endpoints(self, org='', limit=1000):
        rows = self.graphql(SYNCED_ENDPOINTS, {'limit': limit, 'org': org or ''}, 'syncedEndpoints').get('syncedEndpoints')
        return [r for r in rows if isinstance(r, dict)] if isinstance(rows, list) else []

    def endpoint_details(self, name):
        row = self.graphql(ENDPOINT_DETAILS, {'name': name}, 'endpointDetails').get('endpointDetails')
        return row if isinstance(row, dict) else None

    def release(self, name, version):
        row = self.graphql(RELEASE, {'name': name, 'version': version}, 'release').get('release')
        return row if isinstance(row, dict) else None

    def post_release(self, payload):
        data, _ = self._post('/api/v1/releases', payload, 'release ingest')
        return data

    def post_sync(self, payload):
        data, _ = self._post('/api/v1/sync', payload, 'sync')
        return data
