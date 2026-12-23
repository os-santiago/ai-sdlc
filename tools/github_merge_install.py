"""Install one additive protection rule. Existing rules are never overwritten."""
import fcntl
import hashlib
import json
import os
from pathlib import Path
import subprocess
import stat
import tempfile

import github_merge_policy as floor

ROOT = Path(__file__).resolve().parents[1]
BODY = json.loads((ROOT / 'runtime/k8s/deploy/github/homedir-merge-ruleset.json').read_text())
NAME = 'AI-SDLC low-risk merge protection'
BASE = 'repos/os-santiago/homedir/rulesets'
HASH = hashlib.sha256(json.dumps(BODY, sort_keys=True).encode()).hexdigest()


def configuration(repository):
    manifest = floor.manifest_for(repository)
    body = floor.project_ruleset(repository)
    if body is None:
        name = repository.split('/')[1]
        body = json.loads((ROOT / f'runtime/k8s/deploy/github/{name}-merge-ruleset.json').read_text())
    return (manifest, body, f'repos/{repository}/rulesets',
            hashlib.sha256(json.dumps(body, sort_keys=True).encode()).hexdigest())


def validate(value, repository=floor.REPOSITORY):
    manifest, body, _, _ = configuration(repository)
    required = {(c['Context'], c['AppID']) for c in manifest['required']}

    if (type(value.get('id')) is not int or value['id'] <= 0
            or value.get('name') != NAME or value.get('source') != repository
            or value.get('source_type') != 'Repository' or value.get('target') != 'branch'
            or value.get('enforcement') != 'active' or value.get('bypass_actors') != []
            or value.get('conditions') != body['conditions']):
        raise ValueError('Dedicated native merge protection has invalid scope')
    rules = value.get('rules', [])
    if not isinstance(rules, list) or len(rules) != 2 or {r.get('type') for r in rules} != {'pull_request', 'required_status_checks'}:
        raise ValueError('Dedicated merge protection rules changed')
    for rule in rules:
        p = rule.get('parameters', {})
        if rule['type'] == 'pull_request':
            if p.get('required_review_thread_resolution') is not True or type(p.get('required_approving_review_count')) is not int or p['required_approving_review_count'] != 0:
                raise ValueError('Dedicated native review policy changed')
        else:
            checks = p.get('required_status_checks', [])
            if (p.get('strict_required_status_checks_policy') is not True
                    or len(checks) != len(required)
                    or {(c.get('context'), c.get('integration_id')) for c in checks} != required):
                raise ValueError('Dedicated native check policy changed')
    return {'RulesetID': value['id'], 'Required': manifest['required'], 'Name': NAME, 'Repository': repository}


def request(method, path, body=None, repository=floor.REPOSITORY):
    _, wanted, base, _ = configuration(repository)
    if not ((method == 'GET' and (path == base + '?per_page=100&includes_parents=true' or path.startswith(base + '/') and path.removeprefix(base + '/').isdigit()))
            or (method == 'POST' and path == base and body == wanted)):
        raise ValueError('Unsupported native protection operation')
    args = ['gh', 'api', '--hostname', 'github.com', '--include', '--method', method, path,
            '-H', 'X-GitHub-Api-Version: 2022-11-28']
    if body is not None:
        args += ['--input', '-']
    try:
        result = subprocess.run(args, input=None if body is None else json.dumps(body),
                                text=True, capture_output=True, timeout=20)
        if result.returncode or len(result.stdout) > 131072:
            raise ValueError('Native protection request failed; no write retry')
        headers, sep, raw = result.stdout.replace('\r\n', '\n').partition('\n\n')
        if not sep or any(line.lower().startswith('link:') for line in headers.splitlines()):
            raise ValueError('Native protection response is incomplete')
        return json.loads(raw)
    except (OSError, subprocess.TimeoutExpired, json.JSONDecodeError):
        raise ValueError('Native protection unavailable; no write retry') from None


def candidates(repository=floor.REPOSITORY):
    _, _, base, _ = configuration(repository)
    rows = request('GET', base + '?per_page=100&includes_parents=true', repository=repository)
    if not isinstance(rows, list) or len(rows) >= 100:
        raise ValueError('Native protection inventory unavailable')
    found = [r for r in rows if r.get('name') == NAME]
    if len(found) > 1:
        raise ValueError('Ambiguous dedicated native protection')
    return found


def _save(path, value):
    fd, name = tempfile.mkstemp(dir=path.parent, prefix='.merge-protection-')
    try:
        with os.fdopen(fd, 'w') as file:
            json.dump(value, file, sort_keys=True)
            file.flush()
            os.fsync(file.fileno())
        os.replace(name, path)
        fd = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    finally:
        if os.path.exists(name):
            os.unlink(name)


SCOPED_RECEIPTS = 'merge-protection'


def receipt_path(state, repository, create=False):
    """The receipt of repository's native protection in state.

    The first repository an installation protects keeps the original
    merge-protection.json. An audited repository rotation (`repository
    rotate`, #1643) protects another repository with its own receipt,
    merge-protection/<owner>__<name>.json, which only the rotation creates
    (create=True); once it exists, a later installer run for that repository
    reads it. Without one, a run for a repository other than the original's
    still meets the original receipt and is refused (the scope changed)."""
    state = Path(state)
    legacy = state / 'merge-protection.json'
    current = read_receipt(legacy)
    if current is None or current.get('repository') == repository:
        return legacy
    scoped = state / SCOPED_RECEIPTS / (repository.replace('/', '__') + '.json')
    if create or os.path.lexists(scoped):
        return scoped
    return legacy


def reconcile(state, repository=floor.REPOSITORY, scoped=False):
    """The local installer owns this lock and receipt; neither enters a workspace.

    scoped (the rotation only) lets a repository other than the original's
    get its own receipt (receipt_path)."""
    configuration(repository)  # Reject unsupported scope before filesystem effects.
    state = Path(state)
    if not state.is_absolute():
        raise ValueError('Native protection state must be absolute')
    state.mkdir(mode=0o700, parents=True, exist_ok=True)
    metadata = state.lstat()
    if not stat.S_ISDIR(metadata.st_mode) or metadata.st_uid != os.getuid() or metadata.st_mode & 0o022:
        raise ValueError('Native protection state must be an owned directory')
    # Persist every newly-created ancestor entry before any remote POST. Syncing
    # only the receipt's directory does not persist that directory in its parent.
    for directory in [state, *state.parents]:
        parent_fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            os.fsync(parent_fd)
        finally:
            os.close(parent_fd)
    fd = os.open(state / 'merge-protection.lock', os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
    try:
        metadata = os.fstat(fd)
        if not stat.S_ISREG(metadata.st_mode) or metadata.st_uid != os.getuid():
            raise ValueError('Native protection lock is not owned regular state')
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise ValueError('Native protection installation already running') from None
        path = receipt_path(state, repository, create=scoped)
        if path.parent != state:
            path.parent.mkdir(mode=0o700, exist_ok=True)
            metadata = path.parent.lstat()
            if not stat.S_ISDIR(metadata.st_mode) or metadata.st_uid != os.getuid() or metadata.st_mode & 0o077:
                raise ValueError('Native protection receipts must be an owned private directory')
            parent_fd = os.open(state, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
            try:
                os.fsync(parent_fd)
            finally:
                os.close(parent_fd)
        return _reconcile(path, repository)
    finally:
        os.close(fd)


def read_receipt(path):
    """The native protection receipt, or None when absent: an owned regular
    file (never through a link) of at most 4 KiB."""
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    except FileNotFoundError:
        return None
    try:
        metadata = os.fstat(fd)
        if not stat.S_ISREG(metadata.st_mode) or metadata.st_uid != os.getuid() or metadata.st_size > 4096:
            raise ValueError('Invalid native protection receipt')
        raw = os.read(fd, 4097)
        if len(raw) > 4096:
            raise ValueError('Native protection receipt exceeds limit')
        receipt = json.loads(raw)
    finally:
        os.close(fd)
    if not isinstance(receipt, dict):
        raise ValueError('Invalid native protection receipt')
    return receipt


def body_sha256(body):
    """The receipt's manifestSHA256 of a ruleset body (configuration())."""
    return hashlib.sha256(json.dumps(body, sort_keys=True).encode()).hexdigest()


def _reconcile(path, repository):
    _, body, base, manifest_hash = configuration(repository)
    # Validate the reviewed manifest itself against the runtime floor before I/O.
    validate(dict(body, id=1, source=repository, source_type='Repository'), repository)
    receipt = read_receipt(path)
    if receipt is not None:
        if (set(receipt) != {'repository', 'manifestSHA256', 'state', 'id'}
                or receipt['repository'] != repository or receipt['manifestSHA256'] != manifest_hash
                or receipt['state'] != 'ready' or type(receipt['id']) is not int or receipt['id'] <= 0):
            raise ValueError('Native protection installation is uncertain or has changed scope')
    matches = candidates(repository)
    if receipt is not None and (len(matches) != 1 or matches[0].get('id') != receipt['id']):
        raise ValueError('Native protection identity changed')
    if matches:
        ruleset = request('GET', base + '/' + str(matches[0]['id']), repository=repository)
    else:
        # Durable pre-send intent: a lost response cannot trigger another POST.
        intent = {'repository': repository, 'manifestSHA256': manifest_hash, 'state': 'sending', 'id': 0}
        _save(path, intent)
        ruleset = request('POST', base, body, repository=repository)
    policy = validate(ruleset, repository)
    observed = request('GET', base + '/' + str(policy['RulesetID']), repository=repository)
    if validate(observed, repository) != policy:
        raise ValueError('Native protection changed before activation')
    matches = candidates(repository)
    if len(matches) != 1 or matches[0].get('id') != policy['RulesetID']:
        raise ValueError('Native protection identity became ambiguous')
    _save(path, {'repository': repository, 'manifestSHA256': manifest_hash, 'state': 'ready', 'id': policy['RulesetID']})
    return policy
