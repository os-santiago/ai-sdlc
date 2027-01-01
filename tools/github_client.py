"""Explicit local GitHub client bootstrap. Never used by generated workloads."""
import http.client
import json
import re
import subprocess
import urllib.error
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def validate_token(token):
    if not isinstance(token, str) or not re.fullmatch(r'[A-Za-z0-9_]{20,512}', token):
        raise ValueError('GitHub client credential has an invalid format')


def from_gh():
    # Keep stdout/stderr private even on authentication failures. The command
    # retrieves the active credential; it does not mint or narrow a new token.
    try:
        result = subprocess.run(['gh', 'auth', 'token', '--hostname', 'github.com'],
                                capture_output=True, text=True, timeout=20)
    except (OSError, subprocess.TimeoutExpired):
        raise ValueError('GitHub CLI credential lookup failed; authenticate gh first') from None
    if result.returncode:
        raise ValueError('GitHub CLI credential unavailable; authenticate gh first')
    token = result.stdout.strip()
    validate_token(token)
    return token


def request(token, path, headers=False):
    """GET path; with headers=True also return the response headers."""
    return _get(token, path, dict, headers)


def _get(token, path, shape, headers=False):
    opener = urllib.request.build_opener(NoRedirect())
    req = urllib.request.Request('https://api.github.com' + path, headers={
        'Authorization': 'Bearer ' + token,
        'Accept': 'application/vnd.github+json',
        'X-GitHub-Api-Version': '2022-11-28',
        'User-Agent': 'ai-sdlc-local-installer'})
    try:
        with opener.open(req, timeout=20) as response:
            raw = response.read(1024 * 1024 + 1)
            received = {key.lower(): value for key, value in response.headers.items()}
        if len(raw) > 1024 * 1024:
            raise ValueError('response size')
        value = json.loads(raw)
        if not isinstance(value, shape):
            raise ValueError('response shape')
        return (value, received) if headers else value
    except (OSError, ValueError, http.client.HTTPException):
        # API bodies, redirects and credentials never enter diagnostic output;
        # a truncated response (IncompleteRead) is the same refusal.
        raise ValueError('GitHub client validation failed; check authentication and repository access') from None


# The only branch a publication pushes to (internal/publication.BranchName).
PUBLICATION_BRANCH = re.compile(r'ai-sdlc/issue-([1-9][0-9]{0,9})-[a-f0-9]{32}')
# 100 open pull requests per page; a repository with more open pull requests
# than this bound is refused rather than read partially.
MAX_PULL_PAGES = 10


def open_publication_pulls(token, repository):
    """The open pull requests of repository that ai-sdlc published (head on a
    publication branch of the same repository), oldest first, as
    {'pullRequest': N, 'issue': M}. Read-only; titles, bodies and authors are
    never returned."""
    validate_token(token)
    if (not re.fullmatch(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+', repository)
            or any(part in ('.', '..') for part in repository.split('/'))):
        raise ValueError('Invalid GitHub repository scope')
    found = []
    for page in range(1, MAX_PULL_PAGES + 1):
        pulls = _get(token, '/repos/' + repository + '/pulls?state=open&sort=created&direction=asc&per_page=100&page='
                     + str(page), list)
        for pull in pulls:
            head = pull.get('head') if isinstance(pull, dict) else None
            repo = (head or {}).get('repo') or {}
            match = PUBLICATION_BRANCH.fullmatch(str((head or {}).get('ref', '')))
            number = pull.get('number') if isinstance(pull, dict) else None
            if (match and type(number) is int and number > 0
                    and str(repo.get('full_name', '')).lower() == repository.lower()):
                found.append({'pullRequest': number, 'issue': int(match.group(1))})
        if len(pulls) < 100:
            return found
    raise ValueError('More open pull requests than the installer reads; check them on GitHub before upgrading')


def inspect(token, repository):
    validate_token(token)
    if (not re.fullmatch(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+', repository)
            or any(part in ('.', '..') for part in repository.split('/'))):
        raise ValueError('Invalid GitHub repository scope')
    account = request(token, '/user')
    repo = request(token, '/repos/' + repository)
    if (type(account.get('id')) is not int or account['id'] <= 0
            or not isinstance(account.get('login'), str) or not account['login']
            or repo.get('full_name', '').lower() != repository.lower()
            or repo.get('permissions', {}).get('push') is not True
            or repo.get('archived') is not False):
        raise ValueError('GitHub client must identify an account with write access to the configured repository')
    return {'version': 1, 'mode': 'gh-cli', 'host': 'github.com',
            'repository': repository, 'actorID': account['id'],
            'actorLogin': account['login'], 'token': token}


PULL_REQUEST_WRITE_REFUSED = ('External review repair needs a publication credential verified to write pull request '
                              'comments and resolve review threads: a gh OAuth or classic token with the repo scope '
                              '(public_repo for a public repository) and write access to the repository')


def verify_pull_request_write(token, repository):
    """Verify pull_requests write (reply to and resolve review threads).

    GitHub reports the granted OAuth scopes of gh and classic tokens in
    X-OAuth-Scopes. A credential that reports none (for example a
    fine-grained token) cannot be verified and is refused rather than
    assumed to have the permission.
    """
    validate_token(token)
    repo, headers = request(token, '/repos/' + repository, headers=True)
    scopes = headers.get('x-oauth-scopes')
    if not isinstance(scopes, str):
        raise ValueError(PULL_REQUEST_WRITE_REFUSED)
    granted = {scope.strip() for scope in scopes.split(',') if scope.strip()}
    scoped = 'repo' in granted or (repo.get('private') is False and 'public_repo' in granted)
    if (not scoped or repo.get('full_name', '').lower() != repository.lower()
            or repo.get('permissions', {}).get('push') is not True or repo.get('archived') is not False):
        raise ValueError(PULL_REQUEST_WRITE_REFUSED)
    return True


ISSUE_WRITE_REFUSED = ('Admission feedback needs a publication credential verified to comment on issues: a gh OAuth '
                       'or classic token with the repo scope (public_repo for a public repository) and write '
                       'access to the repository. Use such a credential, or turn admission feedback off: '
                       'install.admissionFeedback false (OpenShift up), --no-admission-feedback (quickstart), or '
                       'omit --admission-feedback (local); docs/operations/admission-feedback.md#turn-it-off')


def verify_issue_write(token, repository):
    """Verify issues write (create an issue comment) by the same reported
    OAuth scopes as verify_pull_request_write. A credential that reports no
    scopes (for example a fine-grained token) is refused rather than assumed
    to have the permission."""
    try:
        return verify_pull_request_write(token, repository)
    except ValueError as error:
        if str(error) == PULL_REQUEST_WRITE_REFUSED:
            raise ValueError(ISSUE_WRITE_REFUSED) from None
        raise


def configure(installer, kubectl, cluster_uid, repository, refresh=False, name='ai-sdlc-github-client',
              pull_request_write=False, issue_write=False):
    """Import or revalidate the credential. pull_request_write, set only when
    external review repair is enabled, also verifies pull_requests write;
    issue_write, set only when admission feedback is enabled, verifies issue
    comment write."""
    status = _configure(installer, kubectl, cluster_uid, repository, refresh, name)
    if pull_request_write or issue_write:
        if name != 'ai-sdlc-publication-client':
            raise ValueError('Only the publication credential writes review replies or issue comments')
        stored = json.loads(installer.owned_secret(kubectl, name, cluster_uid)['credential.json'])
        if pull_request_write:
            verify_pull_request_write(stored['token'], repository)
            status['pullRequestWriteVerified'] = True
        if issue_write:
            verify_issue_write(stored['token'], repository)
            status['issueWriteVerified'] = True
    return status


def _configure(installer, kubectl, cluster_uid, repository, refresh=False, name='ai-sdlc-github-client'):
    if name not in ('ai-sdlc-github-client', 'ai-sdlc-publication-client'):
        raise ValueError('Unsupported GitHub credential destination')
    current = installer.owned_secret(kubectl, name, cluster_uid)
    if current is not None:
        if set(current) != {'credential.json'}:
            raise ValueError('Unexpected GitHub client Secret shape')
        try:
            credential = json.loads(current['credential.json'])
        except ValueError:
            raise ValueError('Invalid GitHub client Secret') from None
        if (not isinstance(credential, dict)
                or set(credential) != {'version', 'mode', 'host', 'repository', 'actorID', 'actorLogin', 'token'}
                or credential.get('version') != 1 or credential.get('mode') != 'gh-cli'
                or credential.get('host') != 'github.com' or credential.get('repository') != repository):
            raise ValueError('Existing GitHub client scope or mode differs')
        if not refresh:
            observed = inspect(credential['token'], repository)
            if observed != credential:
                raise ValueError('GitHub client identity changed; explicitly refresh the credential')
            return {'mode': 'gh-cli', 'repository': repository, 'credentialReady': True,
                    'accountWriteRoleVerified': True, 'writeCapabilitiesVerified': False}
    credential = inspect(from_gh(), repository)
    values = {'credential.json': json.dumps(credential, sort_keys=True)}
    if current is None:
        installer.create_owned_secret(kubectl, name, values, cluster_uid)
    else:
        resource = installer.read_resource(kubectl, 'secret', name)
        # Preserve resourceVersion for optimistic concurrency; never overwrite a
        # credential replaced or re-owned since the first read.
        if (resource.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid
                or installer.owned_secret(kubectl, name, cluster_uid) != current):
            raise ValueError('GitHub client Secret changed during refresh')
        resource.pop('data', None)
        resource['stringData'] = values
        installer.run(kubectl + ['replace', '-f', '-'], input=json.dumps(resource),
                      capture_output=True)
    return {'mode': 'gh-cli', 'repository': repository, 'credentialReady': True,
            'accountWriteRoleVerified': True, 'writeCapabilitiesVerified': False}


ROTATION_PHASE = 'credentials'


def _stored(installer, kubectl, cluster_uid, name):
    current = installer.owned_secret(kubectl, name, cluster_uid)
    if current is None:
        return None, None
    if set(current) != {'credential.json'}:
        raise ValueError('Unexpected GitHub client Secret shape')
    try:
        credential = json.loads(current['credential.json'])
    except ValueError:
        raise ValueError('Invalid GitHub client Secret') from None
    if (not isinstance(credential, dict)
            or set(credential) != {'version', 'mode', 'host', 'repository', 'actorID', 'actorLogin', 'token'}
            or credential.get('version') != 1 or credential.get('mode') != 'gh-cli'
            or credential.get('host') != 'github.com'):
        raise ValueError('Existing GitHub client scope or mode differs')
    return current, credential


def rescope(installer, kubectl, cluster_uid, name, source, target, intent, account, version):
    """Re-scope an installed GitHub credential from source to target: the
    explicit rescope path of an audited repository rotation (`repository
    rotate`, #1643, and `repository connect`, #1757 S7c, whose recovery
    scopes it back to the parked repository), the only callers (a test keeps
    it so). Every other path
    refuses a credential of another repository (_configure).

    intent is the rotation's live intent document in its credentials phase,
    naming source and target. The stored token is re-checked against the
    target (github.com reports the same account with write access to the
    target, not archived): the same gh account is re-checked per target, and
    a token is never imported, minted or taken from the ambient gh here. A
    credential already scoped to the target (a resumed rotation) is only
    re-checked. The write replaces the Secret at the resourceVersion it was
    read at. account: the (actorID, actorLogin) the rotation's plan
    recorded; a credential of any other account is refused, whatever the
    Secret itself claims. version: the Secret's resourceVersion the
    rotation's snapshot recorded; a credential still naming the source at
    another version (replaced since the snapshot) is refused. Returns the
    scope fields, never the token."""
    if name not in ('ai-sdlc-github-client', 'ai-sdlc-publication-client'):
        raise ValueError('Unsupported GitHub credential destination')
    plan = intent.get('plan') if isinstance(intent, dict) else None
    if (not isinstance(plan, dict) or intent.get('phase') != ROTATION_PHASE
            or plan.get('source', {}).get('repository') != source or plan.get('target') != target or source == target):
        raise ValueError('A credential is re-scoped only by the rotation that names its source and target')
    current, credential = _stored(installer, kubectl, cluster_uid, name)
    if current is None:
        raise ValueError('No installed GitHub credential to re-scope: ' + name)
    if credential['repository'] not in (source, target):
        raise ValueError('The installed GitHub credential belongs to neither repository of the rotation: ' + name)
    if (credential['actorID'], credential['actorLogin']) != tuple(account):
        raise ValueError('The installed GitHub credential is not the account the rotation planned with: ' + name)
    observed = inspect(credential['token'], target)
    if observed['actorID'] != credential['actorID'] or observed['actorLogin'] != credential['actorLogin']:
        raise ValueError('The GitHub account of the installed credential changed; refusing to re-scope it: ' + name)
    scope = {'name': name, 'repository': target, 'actorID': observed['actorID']}
    if credential['repository'] == target:
        if observed != credential:
            raise ValueError('GitHub client identity changed; explicitly refresh the credential')
        return dict(scope, rescoped=False)
    resource = installer.read_resource(kubectl, 'secret', name)
    if (resource is None or resource.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid
            or not resource.get('metadata', {}).get('resourceVersion')
            or installer.owned_secret(kubectl, name, cluster_uid) != current):
        raise ValueError('GitHub client Secret changed during the rotation')
    if resource['metadata']['resourceVersion'] != version:
        raise ValueError('GitHub client Secret was replaced since the rotation\'s snapshot: ' + name)
    resource.pop('data', None)
    resource['stringData'] = {'credential.json': json.dumps(observed, sort_keys=True)}
    # Replace, never apply: a credential replaced since the read is refused.
    installer.run(kubectl + ['replace', '-f', '-'], input=json.dumps(resource), capture_output=True)
    return dict(scope, rescoped=True)
