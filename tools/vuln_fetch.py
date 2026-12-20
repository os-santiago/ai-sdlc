"""Deterministic report fetchers: one per provider, each producing one bounded envelope.

An envelope (ai-sdlc.vulnerability-report/v1) records where a report came
from and holds it unchanged:

    {"schema": "ai-sdlc.vulnerability-report/v1", "provider": "dependabot",
     "repository": "owner/name", "name": "dependabot-alerts",
     "format": "dependabot-alerts", "fetchedAt": "...", "data": [...]}

GitHub reads use a read-only credential supplied as a file (a mounted Secret
in Tekton) or, for a local dry run only, the GitHub CLI's active login. The
credential is sent only to api.github.com, never logged, and never written to
an artifact. Redirects are refused, so it cannot follow a response elsewhere.

The Lightwell provider is SIMULATED: AI-SDLC has no access to the Lightwell
API or its export format. It reads a CSAF 2.0 VEX document, the standard
format Red Hat publishes advisories and VEX in, from a report file or one
operator-configured HTTPS URL, with an optional bearer token from a file that
is sent only to that URL. Replace it with the real API client when access
exists (docs/architecture/vulnerability-intake.md).
"""
import datetime
import hashlib
import http.client
import json
from pathlib import Path
import re
import urllib.error
import urllib.parse
import urllib.request

import vuln_parsers as parsers
import vuln_schema as schema

ENVELOPE = 'ai-sdlc.vulnerability-report/v1'
INDEX = 'ai-sdlc.repository-index/v1'
API = 'https://api.github.com'
MAX_PAGE_BYTES = 8 * 1024 * 1024
MAX_PAGES = 30
MAX_REPORT_BYTES = 16 * 1024 * 1024
MAX_INDEX_PATHS = 50_000
TOKEN = re.compile(r'[A-Za-z0-9_]{20,512}')
# A bearer token for a report URL: opaque, JWT or base64 characters only.
BEARER = re.compile(r'[A-Za-z0-9._~+/=-]{16,4096}')
REPORT_URL = re.compile(r'https://[A-Za-z0-9.-]{1,253}(?::[0-9]{1,5})?/[A-Za-z0-9._~/%+=&?:,-]{0,1000}')
REPORT_SECONDS = 60
MODULE_MARKERS = ('pom.xml', 'package.json', 'build.gradle', 'build.gradle.kts', 'go.mod', 'pyproject.toml',
                  'setup.py', 'Cargo.toml', 'Gemfile')


class FetchError(RuntimeError):
    """A provider read failed or exceeded a bound. Messages never carry response bodies. status: the HTTP status
    of an HTTP error answer, else None (no answer, or a failure after it)."""

    def __init__(self, message='', status=None):
        super().__init__(message)
        self.status = status


class NotFound(FetchError):
    """The API answered HTTP 404: the path does not exist at that revision."""


def _complete(raw, length, limit, what):
    """A body shorter than a declared Content-Length is a truncated transfer, even when the bounded
    read raised nothing (a body above the bound is refused by the caller's size check)."""
    if length.isdigit() and len(raw) < min(int(length), limit + 1):
        raise FetchError(f'{what} was truncated')


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def read_token(path):
    """A credential from a file. Its value is validated and never echoed."""
    try:
        token = Path(path).read_text().strip()
    except (OSError, ValueError):  # ValueError: UnicodeDecodeError would echo a byte of the file
        raise FetchError('The credential file is not readable') from None
    if not TOKEN.fullmatch(token):
        raise FetchError('The credential file does not hold a GitHub token')
    return token


# The installer-managed GitHub credential document (credential.json of the ai-sdlc-github-client and
# ai-sdlc-publication-client Secrets, tools/github_client.py; runtime/k8s/internal/forge/github.go
# Load and New): exactly these keys, version 1, mode gh-cli, host github.com, one repository.
CREDENTIAL_KEYS = frozenset({'version', 'mode', 'host', 'repository', 'actorID', 'actorLogin', 'token'})
MAX_CREDENTIAL_BYTES = 16384
CREDENTIAL_LOGIN = re.compile(r'[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})(?:\[bot\])?')


def _unique_keys(pairs):
    keys = [k for k, _ in pairs]
    if len(set(keys)) != len(keys):
        raise ValueError('duplicate key')
    return dict(pairs)


def read_github_credential(path, repository=None):
    """A GitHub credential from a file: a plain token, or the installer-managed credential.json
    document. Returns {'token', 'repository', 'actorLogin'}; the last two are None for a plain token.
    A document is validated as the Go runtime validates it (forge.Load and New): at most 16 KiB,
    exactly its keys, version 1, mode gh-cli, host github.com, a positive actorID, a login and a token.
    With repository, a document scoped to another repository is refused, so a credential is used only
    for the repository it was imported for. The value is never echoed."""
    try:
        with open(path, 'rb') as handle:
            raw = handle.read(MAX_CREDENTIAL_BYTES + 1)
    except OSError:
        raise FetchError('The credential file is not readable') from None
    if len(raw) > MAX_CREDENTIAL_BYTES:
        raise FetchError('The credential file exceeds its bound')
    try:
        text = raw.decode('utf-8').strip()
    except ValueError:  # never echo a byte of the file
        raise FetchError('The credential file is not readable') from None
    if not text.startswith('{'):
        if not TOKEN.fullmatch(text):
            raise FetchError('The credential file does not hold a GitHub token')
        return {'token': text, 'repository': None, 'actorLogin': None}
    try:
        document = json.loads(text, object_pairs_hook=_unique_keys)
    except ValueError:
        raise FetchError('The credential document is not valid JSON') from None
    if (not isinstance(document, dict) or set(document) != CREDENTIAL_KEYS
            or type(document['version']) is not int or document['version'] != 1
            or document['mode'] != 'gh-cli' or document['host'] != 'github.com'
            or not isinstance(document['repository'], str) or not schema.REPOSITORY.fullmatch(document['repository'])
            or any(part in ('.', '..') for part in document['repository'].split('/'))
            or type(document['actorID']) is not int or document['actorID'] <= 0
            or not isinstance(document['actorLogin'], str) or not CREDENTIAL_LOGIN.fullmatch(document['actorLogin'])
            or not isinstance(document['token'], str) or not TOKEN.fullmatch(document['token'])):
        raise FetchError('The credential document is not an installer-managed GitHub credential '
                         '(version 1, mode gh-cli, host github.com)')
    if repository is not None and document['repository'] != repository:
        raise FetchError('The credential document is scoped to another repository')
    return {'token': document['token'], 'repository': document['repository'], 'actorLogin': document['actorLogin']}


def read_bearer_token(path):
    """A bearer token for a report URL from a file. Its value is validated and never echoed."""
    try:
        token = Path(path).read_text().strip()
    except (OSError, ValueError):  # ValueError: UnicodeDecodeError would echo a byte of the file
        raise FetchError('The bearer token file is not readable') from None
    if not BEARER.fullmatch(token):
        raise FetchError('The bearer token file does not hold a bearer token')
    return token


def gh_token():
    """The GitHub CLI's active credential, for local dry runs only."""
    import github_client
    try:
        return github_client.from_gh()
    except ValueError as error:
        raise FetchError(str(error)) from None


class GitHub:
    """A minimal bounded GitHub REST reader and writer."""

    def __init__(self, token, opener=None, user_agent='ai-sdlc-vulnerability-intake'):
        if token is not None and not TOKEN.fullmatch(token):
            raise FetchError('Invalid GitHub credential format')
        self._token = token
        self._opener = opener or urllib.request.build_opener(_NoRedirect())
        self._agent = user_agent

    def _request(self, method, path, body=None, accept='application/vnd.github+json', max_bytes=MAX_PAGE_BYTES):
        if not path.startswith('/') or '//' in path or '..' in path:
            raise FetchError('Invalid API path')
        headers = {'Accept': accept, 'X-GitHub-Api-Version': '2022-11-28', 'User-Agent': self._agent}
        if self._token:
            headers['Authorization'] = 'Bearer ' + self._token
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            headers['Content-Type'] = 'application/json'
        req = urllib.request.Request(API + path, data=data, headers=headers, method=method)
        try:
            with self._opener.open(req, timeout=30) as response:
                raw = response.read(max_bytes + 1)
                link = response.headers.get('Link', '') if response.headers else ''
                length = (response.headers.get('Content-Length') if response.headers else None) or ''
                status = response.status
        except urllib.error.HTTPError as error:
            error.close()
            failure = NotFound if error.code == 404 else FetchError
            raise failure(f'GitHub {method} {path.split("?")[0]} failed with HTTP {error.code}',
                          status=error.code) from None
        except (OSError, ValueError, http.client.HTTPException):  # IncompleteRead on a truncated response
            raise FetchError(f'GitHub {method} {path.split("?")[0]} failed') from None
        if len(raw) > max_bytes:
            raise FetchError('GitHub response exceeded the size bound')
        _complete(raw, length, max_bytes, 'The GitHub response')
        return status, raw, link

    def get_json(self, path, accept='application/vnd.github+json'):
        _, raw, _ = self._request('GET', path, accept=accept)
        try:
            return json.loads(raw)
        except ValueError:
            raise FetchError('GitHub returned invalid JSON') from None

    def get_pages(self, path, max_pages=MAX_PAGES):
        """Follow rel="next" links on api.github.com only; bounded pages and bytes."""
        items, total, page = [], 0, 0
        while path:
            page += 1
            if page > max_pages:
                raise FetchError('GitHub listing exceeded the page bound')
            _, raw, link = self._request('GET', path)
            total += len(raw)
            if total > MAX_REPORT_BYTES:
                raise FetchError('GitHub listing exceeded the size bound')
            try:
                value = json.loads(raw)
            except ValueError:
                raise FetchError('GitHub returned invalid JSON') from None
            if not isinstance(value, list):
                raise FetchError('GitHub listing is not an array')
            items.extend(value)
            path = next_page(link)
        return items

    def get_raw(self, path, max_bytes=MAX_PAGE_BYTES):
        """A file's raw content (contents API with the raw media type), bounded."""
        _, raw, _ = self._request('GET', path, accept='application/vnd.github.raw', max_bytes=max_bytes)
        if len(raw) > max_bytes:
            raise FetchError('GitHub file exceeded the size bound')
        return raw

    def post_json(self, path, body):
        status, raw, _ = self._request('POST', path, body=body)
        try:
            return status, json.loads(raw)
        except ValueError:
            raise FetchError('GitHub returned invalid JSON') from None

    def patch_json(self, path, body):
        status, raw, _ = self._request('PATCH', path, body=body)
        try:
            return status, json.loads(raw)
        except ValueError:
            raise FetchError('GitHub returned invalid JSON') from None


def next_page(link):
    for part in (link or '').split(','):
        match = re.fullmatch(r'\s*<(https://api\.github\.com(/[^>]*))>;\s*rel="next"\s*', part)
        if match:
            return match.group(2)
    return None


def validate_repository(repository):
    if (not isinstance(repository, str) or not schema.REPOSITORY.fullmatch(repository)
            or any(p in ('.', '..') for p in repository.split('/'))):
        raise FetchError('Repository must be owner/name')
    return repository


def now():
    return datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


def envelope(provider, repository, name, fmt, data):
    return {'schema': ENVELOPE, 'provider': provider, 'repository': repository, 'name': name,
            'format': fmt, 'fetchedAt': now(), 'data': data}


def fetch_code_scanning_alerts(client, repository):
    validate_repository(repository)
    alerts = client.get_pages(f'/repos/{repository}/code-scanning/alerts?state=open&per_page=100')
    return envelope('github-code-scanning', repository, 'code-scanning-alerts', 'github-code-scanning-alerts', alerts)


def default_branch(client, repository):
    meta = client.get_json(f'/repos/{repository}')
    branch = meta.get('default_branch') if isinstance(meta, dict) else None
    if not isinstance(branch, str) or not re.fullmatch(r'[A-Za-z0-9._/-]{1,200}', branch):
        raise FetchError('Repository default branch is unavailable')
    return branch


def fetch_code_scanning_sarif(client, repository, ref=None):
    """The SARIF of the latest default-branch analysis per category, reconciled with open alerts.

    Only analyses of one ref are read (the default branch unless ref is
    given), never pull-request merge refs, and only the newest page of them.
    Results are kept only when they carry the number of a currently open
    alert, so dismissed and fixed alerts never re-enter the intake."""
    validate_repository(repository)
    ref = ref or 'refs/heads/' + default_branch(client, repository)
    if not re.fullmatch(r'refs/heads/[A-Za-z0-9._/-]{1,200}', ref):
        raise FetchError('SARIF fetch needs a branch ref')
    analyses = client.get_json(f'/repos/{repository}/code-scanning/analyses?per_page=100'
                               f'&ref={urllib.parse.quote(ref, safe="")}')
    if not isinstance(analyses, list):
        raise FetchError('Code scanning analyses listing is not an array')
    latest = {}
    for analysis in analyses:
        if not isinstance(analysis, dict) or type(analysis.get('id')) is not int:
            raise FetchError('Malformed code scanning analysis')
        if analysis.get('ref') not in (None, ref):
            continue
        category = analysis.get('category') or ''
        if category not in latest and not analysis.get('error'):
            latest[category] = analysis
    open_alerts = client.get_pages(f'/repos/{repository}/code-scanning/alerts?state=open&per_page=100'
                                   f'&ref={urllib.parse.quote(ref, safe="")}')
    open_numbers = {a['number'] for a in open_alerts if isinstance(a, dict) and type(a.get('number')) is int}
    runs = []
    for category in sorted(latest):
        sarif = client.get_json(f'/repos/{repository}/code-scanning/analyses/{latest[category]["id"]}',
                                accept='application/sarif+json')
        if not isinstance(sarif, dict) or sarif.get('version') != '2.1.0':
            raise FetchError('Code scanning analysis is not SARIF 2.1.0')
        for run in sarif.get('runs') or []:
            if isinstance(run, dict):
                run = dict(run, results=[r for r in run.get('results') or [] if isinstance(r, dict)
                                         and (r.get('properties') or {}).get('github/alertNumber') in open_numbers])
                runs.append(run)
    return envelope('github-code-scanning', repository, 'code-scanning-sarif', 'sarif',
                    {'version': '2.1.0', 'runs': runs})


def fetch_dependabot_alerts(client, repository):
    validate_repository(repository)
    alerts = client.get_pages(f'/repos/{repository}/dependabot/alerts?state=open&per_page=100')
    return envelope('dependabot', repository, 'dependabot-alerts', 'dependabot-alerts', alerts)


def _read_report(path):
    source = Path(path)
    try:
        size = source.stat().st_size
        if size > MAX_REPORT_BYTES:
            raise FetchError('Report file exceeds the size bound')
        raw = source.read_bytes()[:MAX_REPORT_BYTES + 1]
    except OSError:
        raise FetchError('Report file is not readable') from None
    if len(raw) > MAX_REPORT_BYTES:
        raise FetchError('Report file exceeds the size bound')
    return raw


def fetch_file(path, repository, name=None):
    """A report produced by a scanner task or uploaded by an operator.

    JSON content is kept as JSON (SARIF and other known formats are parsed
    deterministically later); anything else is kept as bounded text."""
    validate_repository(repository)
    raw = _read_report(path)
    text = raw.decode('utf-8', errors='replace')
    original = name or Path(path).name
    label = re.sub(r'[^A-Za-z0-9_.-]', '-', original)[:96] or 'report'
    if label != original:
        # Two names that normalize alike (a+1.json, a 1.json) keep distinct report namespaces.
        label = label[:79] + '-' + hashlib.sha256(original.encode()).hexdigest()[:16]
    try:
        return envelope('file', repository, label, 'json', json.loads(text))
    except RecursionError:
        raise FetchError('Report file nests JSON too deeply') from None
    except ValueError:
        return envelope('file', repository, label, 'text', text)


def download_report(url, token=None, opener=None, what='Report', max_bytes=None, accept='application/json',
                    seconds=None):
    """One bounded GET of an operator-configured HTTPS URL. Redirects are refused, so the token is
    only ever sent to that URL. Errors name the host and status only: never the body, the query
    or the token. max_bytes and seconds default to MAX_REPORT_BYTES and REPORT_SECONDS."""
    max_bytes = MAX_REPORT_BYTES if max_bytes is None else max_bytes
    seconds = REPORT_SECONDS if seconds is None else seconds
    parts = urllib.parse.urlsplit(url if isinstance(url, str) else '')
    if not REPORT_URL.fullmatch(url or '') or parts.username or parts.password or not parts.hostname:
        raise FetchError(f'{what} URL must be an https:// URL without credentials or fragment')
    if token is not None and not BEARER.fullmatch(token):
        raise FetchError('Invalid bearer token format')
    host = parts.hostname
    headers = {'Accept': accept, 'User-Agent': 'ai-sdlc-vulnerability-intake'}
    if token:
        headers['Authorization'] = 'Bearer ' + token
    request = urllib.request.Request(url, headers=headers, method='GET')
    opener = opener or urllib.request.build_opener(_NoRedirect())
    try:
        with opener.open(request, timeout=seconds) as response:
            status = response.status
            length = (response.headers.get('Content-Length') if response.headers else None) or ''
            if status != 200:
                raise FetchError(f'{what} from {host} returned HTTP {status}')
            if length.isdigit() and int(length) > max_bytes:
                raise FetchError(f'{what} from {host} exceeds the size bound')
            raw = response.read(max_bytes + 1)
    except FetchError:
        raise
    except urllib.error.HTTPError as error:
        error.close()
        raise FetchError(f'{what} from {host} failed with HTTP {error.code}', status=error.code) from None
    except (OSError, ValueError, http.client.HTTPException):
        raise FetchError(f'{what} from {host} could not be read') from None
    if len(raw) > max_bytes:
        raise FetchError(f'{what} from {host} exceeds the size bound')
    _complete(raw, length, max_bytes, f'{what} from {host}')
    return raw


def fetch_lightwell(repository, report=None, url=None, token_file=None, opener=None, name='lightwell-csaf-vex'):
    """A SIMULATED Lightwell export: one CSAF 2.0 VEX or security advisory document read from a
    report file or an HTTPS URL. The real Lightwell API and format are not known; this reads the
    standard CSAF format only and claims nothing about Lightwell's own interface."""
    validate_repository(repository)
    if (report is None) == (url is None):
        raise FetchError('The Lightwell provider needs exactly one of a report file or a URL')
    if report is not None:
        if token_file:
            raise FetchError('A bearer token is only used with a Lightwell URL')
        raw = _read_report(report)
    else:
        token = read_bearer_token(token_file) if token_file else None
        raw = download_report(url, token, opener, what='Lightwell report')
    try:
        data = json.loads(raw.decode('utf-8'))
    except RecursionError:
        raise FetchError('The Lightwell report nests JSON too deeply') from None
    except ValueError:
        raise FetchError('The Lightwell report is not JSON') from None
    if parsers.detect_format(data) != 'csaf-vex':
        raise FetchError('The Lightwell report is not a CSAF 2.0 VEX or security advisory document')
    return envelope('lightwell', repository, re.sub(r'[^A-Za-z0-9_.-]', '-', name)[:96] or 'lightwell-csaf-vex',
                    'csaf-vex', data)


def read_repository_file(client, repository, revision, path, max_bytes):
    """One file of the repository at a commit, for the platform upgrade's pom.xml (bounded)."""
    validate_repository(repository)
    if not isinstance(revision, str) or not schema.REVISION.fullmatch(revision):
        raise FetchError('Reading a repository file needs the indexed commit')
    if not isinstance(path, str) or not schema.PATH.fullmatch(path) or ' ' in path or any(
            p in ('.', '..') for p in path.split('/')):
        raise FetchError('Invalid repository file path')
    return client.get_raw(f'/repos/{repository}/contents/{urllib.parse.quote(path)}?ref={revision}', max_bytes)


def repository_index(client, repository, revision=None):
    """Paths and module roots of one commit, for cheap correlation without a checkout."""
    validate_repository(repository)
    if revision is None:
        branch = default_branch(client, repository)
        commit = client.get_json(f'/repos/{repository}/commits/{urllib.parse.quote(branch, safe="")}')
        revision = commit.get('sha') if isinstance(commit, dict) else None
    if not isinstance(revision, str) or not schema.REVISION.fullmatch(revision):
        raise FetchError('Revision must be a full commit SHA')
    tree = client.get_json(f'/repos/{repository}/git/trees/{revision}?recursive=1')
    if not isinstance(tree, dict) or not isinstance(tree.get('tree'), list):
        raise FetchError('Repository tree is malformed')
    return build_index(repository, revision, tree)


SYMLINK_MODE = '120000'


# Directories of vendored third-party code: a marker below one is not a repository module. Matched
# against whole path components (vuln_parsers.VENDOR_DIRECTORIES mirrors this).
VENDOR_DIRECTORIES = ('node_modules',)


def _modules(paths):
    """Module roots: the directories of the module markers, excluding any path with a vendor directory
    component (my_node_modules/ is a module, node_modules/ and a/node_modules/ are not)."""
    return sorted({p.rsplit('/', 1)[0] for p in paths
                   if '/' in p and p.rsplit('/', 1)[1] in MODULE_MARKERS
                   and not any(part in VENDOR_DIRECTORIES for part in p.split('/')[:-1])})


def _legacy_modules(paths):
    """The module list indexes held before #1538, which excluded "node_modules/" as a substring.
    Accepted on validation only; the validated index carries the rebuilt list (_modules)."""
    return sorted({p.rsplit('/', 1)[0] for p in paths
                   if '/' in p and p.rsplit('/', 1)[1] in MODULE_MARKERS and 'node_modules/' not in p})


def build_index(repository, revision, tree):
    """The index of one commit's tree. truncated and unindexed record whether the paths are the
    whole tree: unindexed counts the entries the paths cannot stand for (a path outside the path
    grammar, a submodule, a symbolic link, a malformed entry), so a consumer that infers from the
    absence of a file can refuse to."""
    paths, unindexed = [], 0
    for entry in tree['tree']:
        kind = entry.get('type') if isinstance(entry, dict) else None
        if kind == 'tree' and isinstance(entry.get('path'), str) and schema.PATH.fullmatch(entry['path']):
            continue
        if kind == 'blob' and isinstance(entry.get('path'), str) and schema.PATH.fullmatch(entry['path']):
            paths.append(entry['path'])
            if entry.get('mode') == SYMLINK_MODE:
                unindexed += 1  # a link may stand for a directory whose files are not listed
            continue
        unindexed += 1
    paths = sorted(set(paths))
    if len(paths) > MAX_INDEX_PATHS:
        raise FetchError('Repository tree exceeds the path bound')
    # Completeness is certified only by GitHub's literal false; true is truncated, and anything else
    # (omitted, null, 0, "false") is recorded as not certified (None).
    truncated = tree.get('truncated')
    truncated = truncated if isinstance(truncated, bool) else None
    return {'schema': INDEX, 'repository': repository, 'revision': revision, 'truncated': truncated,
            'unindexed': unindexed, 'modules': _modules(paths), 'paths': paths}


def validate_index(index):
    """A validated copy of a serialized index: every entry is checked and every derived field is
    rebuilt from the paths. Fields this module does not write, such as in-memory caches, are dropped.
    truncated (true, false, or null for not certified) and unindexed may be absent (indexes written
    before they existed): consumers then treat completeness as unproven. A module list written by the
    earlier substring rule for vendor directories is accepted and replaced by the rebuilt one."""
    if (not isinstance(index, dict) or index.get('schema') != INDEX or not isinstance(index.get('paths'), list)
            or not isinstance(index.get('modules'), list) or len(index['paths']) > MAX_INDEX_PATHS
            or not isinstance(index.get('revision'), str) or not schema.REVISION.fullmatch(index['revision'])):
        raise FetchError('Invalid repository index')
    paths = index['paths']
    if (not all(isinstance(p, str) and schema.PATH.fullmatch(p) for p in paths) or paths != sorted(set(paths))
            or index['modules'] not in (_modules(paths), _legacy_modules(paths))):
        raise FetchError('Invalid repository index')
    try:
        validate_repository(index.get('repository'))
    except FetchError:
        raise FetchError('Invalid repository index') from None
    truncated, unindexed = index.get('truncated'), index.get('unindexed')
    if ('truncated' in index and truncated is not None and not isinstance(truncated, bool)) or ('unindexed' in index and not (
            type(unindexed) is int and unindexed >= 0)):
        raise FetchError('Invalid repository index')
    validated = {'schema': INDEX, 'repository': index['repository'], 'revision': index['revision'],
                 'modules': _modules(paths), 'paths': list(paths)}
    validated.update({k: index[k] for k in ('truncated', 'unindexed') if k in index})
    return validated
