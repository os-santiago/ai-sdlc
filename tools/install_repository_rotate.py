"""Audited sequential repository rotation (issue #1643, epic #1639).

``./install.sh repository rotate`` re-points one installation at another
repository (an evaluation repository, then back home) without removing it:
the database, identities, keys, backups and namespaces stay. This module is
the shared base for every install mode; each front door is a thin overlay
that only says how to read its configuration, derive the rotation variant
(install_rotation.rotation_variant through its own overlay) and run its
installer:

- local (kind): ``./install.sh repository rotate --config LOCAL.json ...``
  (local_adapter, below);
- OpenShift: ``./install.sh openshift repository rotate --config FILE ...``
  (openshift_up.repository_rotate).

Phases, each recorded in a resumable intent file before the next starts:

0. validate: no cluster change. The target is checked strictly and against
   the allowlist (the recorded home repository or ``<home owner>/ai-sdlc-eval-*``),
   the source-reader Secret must not belong to another repository, the same
   gh account is re-checked against the target, the target's native merge
   ruleset is reconciled (its own receipt) and the manifest filled with it.
1. snapshot: the live binding of the departing repository is saved to
   ``<state>/repository-bindings/<owner>__<name>.json``: references and
   public digests only (policy, revision, manifest, intake configuration,
   merge receipt, credential references), never a Secret value.
2. drain: install_repository_drain (#1642) pauses intake and waits until the
   departing repository is quiescent.
3. credentials: both GitHub credentials are re-scoped through the explicit
   rescope path (github_client.rescope), and the target's merge-protection
   receipt is checked.
4. identities and 5. upgrade: the front door's installer runs with the
   variant under ``--rotation-intent``: configure_identities accepts the
   repository and project change only as the intent names it (keys are
   kept, an environment change is refused), Helm upgrades the release with
   intake still paused; then the connection is recorded in
   ``repository_connections`` and on the authority ConfigMap.
6. verify: the runtime serves the new revision; then intake is resumed
   (when the drain paused it).

``--plan`` prints the plan, read-only and deterministic for the same inputs
and live state; ``--confirm`` must carry its digest. An interrupted rotation
refuses every new one, and a plain ``local`` run, until it is resumed with
``--resume --confirm <its digest>``.

No output, log or state file of this module carries Secret content.
"""
import argparse
from collections import namedtuple
import contextlib
import copy
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile
import urllib.parse

import github_client
import install_options
import install_repository_drain as repository_drain
import install_rotation
import project_install

VERSION = 'ai-sdlc.repository-rotation/v1'
BINDING_VERSION = 'ai-sdlc.repository-binding/v1'
HOME_VERSION = 'ai-sdlc.repository-home/v1'
PHASES = ('validate', 'snapshot', 'drain', 'credentials', 'identities', 'upgrade', 'verify')
DONE = 'done'
NAMESPACE = 'ai-sdlc-runtime'
RELEASE = 'ai-sdlc'
AUTHORITY = 'ai-sdlc-authority'
INTAKE = 'ai-sdlc-intake'
CREDENTIALS = ('ai-sdlc-github-client', 'ai-sdlc-publication-client')
SOURCE_READER = 'ai-sdlc-source-reader'
DATABASE = 'ai-sdlc-postgres-app'
EVAL_PREFIX = 'ai-sdlc-eval-'
SERVED_ANNOTATION = 'ai-sdlc.io/served-repository'
ROTATION_ANNOTATION = 'ai-sdlc.io/repository-rotation'
CONNECTION_VERSION = 'ai-sdlc.repository-connection/v1'
ACTOR = 'repository-rotate'
INTENT = 'repository-rotation.json'
LOCK = 'repository-rotation.lock'
HOME = 'repository-home.json'
BINDINGS = 'repository-bindings'
HISTORY = 'repository-rotations'
MAX_STATE_BYTES = 1024 * 1024
DEPLOYMENTS = ('intake', 'admission-controller', 'orchestrator', 'worker', 'release-manager', 'relay')
REFUSED_PLATFORMS = {'konflux': 'a Konflux installation is the reviewed Saferus build scope: it does not rotate'}

# GitHub's owner (login) and repository name grammar, lowercase only (the
# runtime accepts only lowercase repositories): no leading hyphen or dot, so
# a name can never be read as an option of helm, kubectl, gh or podman, and
# no path segment such as . or .. in an API path.
OWNER = re.compile(r'[a-z0-9](?:[a-z0-9]|-(?=[a-z0-9])){0,38}')
NAME = re.compile(r'[a-z0-9_][a-z0-9_.-]{0,99}')
DIGEST = re.compile(r'[a-f0-9]{64}')


class Refused(ValueError):
    """A refusal of the rotation; it names no Secret value."""


def repository(value):
    """value when it is a strict lowercase owner/name, else Refused."""
    if not isinstance(value, str) or value.count('/') != 1:
        raise Refused('Invalid repository: use lowercase OWNER/NAME')
    owner, name = value.split('/')
    if (not OWNER.fullmatch(owner) or not NAME.fullmatch(name) or name.endswith('.git')
            or name in ('.', '..') or not project_install.REPOSITORY.fullmatch(value)):
        raise Refused('Invalid repository: use lowercase OWNER/NAME')
    return value


def binding_name(value):
    return repository(value).replace('/', '__')


def allowed(target, home):
    """The epic's allowlist: the recorded home repository, or an evaluation
    repository of the home's owner (<owner>/ai-sdlc-eval-<suffix>). It is
    not configurable: no input widens it."""
    target, home = repository(target), repository(home)
    owner, name = target.split('/')
    suffix = name[len(EVAL_PREFIX):]
    return target == home or (owner == home.split('/')[0] and name.startswith(EVAL_PREFIX)
                              and re.fullmatch(r'[a-z0-9][a-z0-9_.-]*', suffix) is not None)


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(',', ':')).encode()


def digest(value):
    return hashlib.sha256(value if isinstance(value, bytes) else canonical(value)).hexdigest()


def text_digest(value):
    return hashlib.sha256(value.encode()).hexdigest()


# --- private state files -------------------------------------------------------

def private_dir(path):
    path = Path(path)
    missing = []
    while not os.path.lexists(path if not missing else missing[-1].parent):
        missing.append(path if not missing else missing[-1].parent)
    for directory in reversed(missing):
        directory.mkdir(mode=0o700)
    metadata = path.lstat()
    if not stat.S_ISDIR(metadata.st_mode) or metadata.st_uid != os.getuid() or metadata.st_mode & 0o077:
        raise Refused('Rotation state must be an owned private directory: ' + str(path))
    return path


def write_state(path, value):
    """Atomic, owner-only, never through a link."""
    path = Path(path)
    private_dir(path.parent)
    raw = json.dumps(value, sort_keys=True, indent=2).encode() + b'\n'
    if len(raw) > MAX_STATE_BYTES:
        raise Refused('Rotation state exceeds its bound')
    fd, name = tempfile.mkstemp(dir=path.parent, prefix='.rotation-')
    try:
        with os.fdopen(fd, 'wb') as handle:
            handle.write(raw)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(name, path)
        directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        if os.path.exists(name):
            os.unlink(name)


def read_state(path):
    """The JSON document at path, or None when absent: an owned regular file,
    never through a link."""
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    except FileNotFoundError:
        return None
    except OSError:
        raise Refused('Rotation state is not an owned regular file: ' + str(path)) from None
    try:
        metadata = os.fstat(fd)
        if not stat.S_ISREG(metadata.st_mode) or metadata.st_uid != os.getuid() or metadata.st_size > MAX_STATE_BYTES:
            raise Refused('Rotation state is not an owned regular file: ' + str(path))
        with os.fdopen(os.dup(fd), 'rb') as handle:
            raw = handle.read(MAX_STATE_BYTES + 1)
    finally:
        os.close(fd)
    try:
        return json.loads(raw)
    except ValueError:
        raise Refused('Invalid rotation state: ' + str(path)) from None


def read_intent(state):
    intent = read_state(Path(state) / INTENT)
    if intent is not None and (not isinstance(intent, dict) or intent.get('version') != VERSION
                               or not DIGEST.fullmatch(str(intent.get('planDigest')))
                               or intent.get('phase') not in PHASES + (DONE,)
                               or digest(intent.get('plan')) != intent['planDigest']):
        raise Refused('Invalid repository rotation intent: ' + str(Path(state) / INTENT))
    return intent


@contextlib.contextmanager
def rotation_lock(state, private=True):
    """The installation's rotation lock (non-blocking). private=False is the
    plain local run's hold: it takes the same lock in the state directory the
    installer created, without the rotation's own private-directory check."""
    if private:
        private_dir(state)
    fd = os.open(Path(state) / LOCK, os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Refused('A repository rotation or installer run of this installation is running') from None
        yield
    finally:
        os.close(fd)


# --- the overlay contract ---------------------------------------------------------

# platform, cluster, state: the installation; marker: its ownership record
# in state. options: its configuration as registry flags ({flag: value}).
# configuration: the digest of the reviewed configuration file. kubectl and
# helm: argv prefixes bound to the cluster. provider: the container runtime
# that runs the release's own pinned migrator image.
# run(argv, **kwargs): install.run. database(): a context manager yielding
# the maintenance database URL forwarded to the host (never printed).
# variant(target, manifest, home): (document, install_rotation.Variant), the
# front door's own overlay. install(document, plan_digest): runs the front
# door's installer for the variant document under --rotation-intent.
# extra: installer arguments the configuration cannot express (in the plan).
Adapter = namedtuple('Adapter', 'platform cluster state marker options configuration kubectl helm provider run database '
                                'variant install extra')


def _kubectl(adapter, *args, **kwargs):
    return adapter.run(adapter.kubectl + list(args), capture_output=True, **kwargs).stdout


def read_resource(adapter, kind, name):
    raw = _kubectl(adapter, 'get', kind, name, '-n', NAMESPACE, '--ignore-not-found', '-o', 'json')
    return json.loads(raw) if raw.strip() else None


def owned_secret(adapter, name, cluster_uid):
    import base64
    resource = read_resource(adapter, 'secret', name)
    if resource is None:
        return None
    if (resource.get('type') != 'Opaque'
            or resource.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != cluster_uid):
        raise Refused('Refusing a Secret without matching installation ownership: ' + name)
    return {key: base64.b64decode(value, validate=True).decode('utf-8') for key, value in resource.get('data', {}).items()}


def secrets_api(adapter):
    """The installer interface github_client expects, over this adapter."""
    from types import SimpleNamespace
    return SimpleNamespace(owned_secret=lambda kubectl, name, uid: owned_secret(adapter, name, uid),
                           read_resource=lambda kubectl, kind, name: read_resource(adapter, kind, name),
                           run=adapter.run)


def cluster_uid(adapter):
    """The live cluster's UID, refused unless it is the one this state owns."""
    uid = _kubectl(adapter, 'get', 'namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}').strip()
    record = read_state(Path(adapter.state) / adapter.marker)
    if not uid or not isinstance(record, dict) or record.get('clusterUID') != uid or record.get('cluster') != adapter.cluster:
        raise Refused('Cluster identity differs from its ownership record; refusing to rotate it')
    return uid


def live_binding(adapter, uid):
    """The authority policy the installation serves, from its ConfigMap."""
    resource = read_resource(adapter, 'configmap', AUTHORITY)
    if resource is None or resource.get('metadata', {}).get('annotations', {}).get('ai-sdlc.io/cluster-uid') != uid:
        raise Refused('No installed authority policy of this installation to rotate')
    text = resource.get('data', {}).get('policy.json', '')
    try:
        policy = json.loads(text)
    except ValueError:
        raise Refused('Invalid installed authority policy') from None
    if not isinstance(policy, dict) or not isinstance(policy.get('repository'), str):
        raise Refused('Invalid installed authority policy')
    return {'policyJSON': text, 'policy': policy, 'annotations': resource.get('metadata', {}).get('annotations', {})}


def recorded_home(state):
    record = read_state(Path(state) / HOME)
    if record is None:
        return None
    if not isinstance(record, dict) or set(record) != {'version', 'repository'} or record['version'] != HOME_VERSION:
        raise Refused('Invalid recorded home repository: ' + str(Path(state) / HOME))
    return repository(record['repository'])


def home_of(adapter, live):
    """The recorded home repository, or, before the first rotation, the
    repository the installation serves when its configuration names it."""
    home = recorded_home(adapter.state)
    if home is not None:
        return home
    if read_state(Path(adapter.state) / INTENT) is not None or (Path(adapter.state) / HISTORY).exists():
        raise Refused('The home repository record is missing although a rotation ran; restore it before rotating')
    if live != adapter.options.get('--repository'):
        raise Refused('The installation serves ' + live + ', not the configuration\'s repository; no home repository '
                      'can be recorded')
    return repository(live)


def source_reader_repository(adapter, uid):
    """The repository the administrator's source read credential names, or
    None without one. Only its repository field is read here; the token
    never leaves owned_secret's result."""
    current = owned_secret(adapter, SOURCE_READER, uid)
    if current is None:
        return None
    try:
        document = json.loads(current.get('credential.json', ''))
    except ValueError:
        document = None
    if not isinstance(document, dict) or not isinstance(document.get('repository'), str):
        raise Refused('Invalid source read credential Secret ' + SOURCE_READER)
    return document['repository']


def stored_credentials(adapter, uid, live):
    """{name: {repository, actorID, actorLogin, resourceVersion}} of the
    installed GitHub credentials, and the token of the first, in memory
    only, for the per-target account check."""
    found, token = {}, None
    for name in CREDENTIALS:
        current, credential = github_client._stored(secrets_api(adapter), adapter.kubectl, uid, name)
        if current is None:
            continue
        resource = read_resource(adapter, 'secret', name) or {}
        found[name] = {'repository': credential['repository'], 'actorID': credential['actorID'],
                       'actorLogin': credential['actorLogin'],
                       'resourceVersion': resource.get('metadata', {}).get('resourceVersion', '')}
        token = token or credential['token']
    return found, token


def gh_account(run=subprocess.run):
    """The id of the account the ambient gh CLI acts as (it writes the target
    ruleset). Output is parsed, never printed."""
    try:
        result = run(['gh', 'api', '--hostname', 'github.com', 'user'], capture_output=True, text=True, timeout=20, check=False)
    except (OSError, subprocess.TimeoutExpired):
        raise Refused('The gh CLI account is unavailable; authenticate gh first') from None
    try:
        account = json.loads(result.stdout) if result.returncode == 0 else None
    except ValueError:
        account = None
    if not isinstance(account, dict) or type(account.get('id')) is not int or account['id'] <= 0:
        raise Refused('The gh CLI account is unavailable; authenticate gh first')
    return account['id']


def check_account(adapter, uid, target, live):
    """The same gh account, re-checked against the target: every installed
    credential names the departing repository (or, resumed, the target) and
    one account; that account has write access to the target (github.com,
    with the stored token, never the ambient credential); and the ambient gh
    CLI, which reconciles the target ruleset, is the same account."""
    credentials, token = stored_credentials(adapter, uid, live)
    if not credentials:
        return {'credentials': [], 'actorID': None, 'actorLogin': None}
    actors = {(c['actorID'], c['actorLogin']) for c in credentials.values()}
    if len(actors) != 1 or any(c['repository'] not in (live, target) for c in credentials.values()):
        raise Refused('The installed GitHub credentials must name the served repository and one account')
    observed = github_client.inspect(token, target)
    (actor_id, login), = actors
    if observed['actorID'] != actor_id or observed['actorLogin'] != login:
        raise Refused('The GitHub account of the installed credentials changed; refusing to rotate')
    if gh_account() != actor_id:
        raise Refused('The gh CLI acts as another account than the installed credentials; use the same account')
    return {'credentials': sorted(credentials), 'actorID': actor_id, 'actorLogin': login}


def manifest_digest(manifest):
    return digest(manifest)


def plain(value):
    """value with paths as strings, for the plan."""
    if isinstance(value, Path):
        return str(value)
    if isinstance(value, (list, tuple)):
        return [plain(item) for item in value]
    return value


def _merge(options):
    return bool(options.get('--merge'))


def existing_ruleset(manifest):
    """The target's dedicated native protection rule, read-only (gh api
    GET): its ID or None when it does not exist yet."""
    import github_merge_install
    import github_merge_policy
    github_merge_policy.register_project(manifest)
    found = github_merge_install.candidates(manifest['repository'])
    return found[0]['id'] if found else None


def residual(dropped):
    """What a variant drops that the upgrade does not uninstall."""
    notes = []
    if '--vulnerability-intake' in dropped:
        notes.append('vulnerability-intake: installed outside the chart, it keeps filing issues in the home '
                     'repository; they wait for the return home')
    return notes


def plan(adapter, target, manifest_path, park=False, timeout=repository_drain.DEFAULT_TIMEOUT_SECONDS):
    """The rotation plan, read-only: every refusal that needs no change is
    made here, and the plan's digest is the --confirm token."""
    if adapter.platform in REFUSED_PLATFORMS:
        raise Refused('Repository rotation is refused on ' + adapter.platform + ': ' + REFUSED_PLATFORMS[adapter.platform])
    if adapter.options.get('--build-bundle') not in (None, False):
        raise Refused('Repository rotation is refused with a build bundle: ' + install_rotation.RULES[3].reason)
    target = repository(target)
    if type(park) is not bool or type(timeout) is not int or not 1 <= timeout <= repository_drain.MAX_TIMEOUT_SECONDS:
        raise Refused('Invalid drain bounds')
    uid = cluster_uid(adapter)
    live = live_binding(adapter, uid)
    source = repository(live['policy']['repository'])
    home = home_of(adapter, source)
    if not allowed(source, home):
        raise Refused('The installation serves ' + source + ', which is outside the rotation allowlist of ' + home)
    if not allowed(target, home):
        raise Refused('Target ' + target + ' is outside the rotation allowlist: the home repository ' + home
                      + ' or ' + home.split('/')[0] + '/' + EVAL_PREFIX + '*')
    if target == source:
        raise Refused('The installation already serves ' + target)
    # A built-in reference home has no project manifest to return to
    # (project_install.REFERENCES): rotating away would strand the
    # installation on the evaluation repository, so it is refused up front.
    if home.lower() in project_install.REFERENCES:
        raise Refused('Repository rotation is refused for a built-in reference installation (' + home + '): it has no '
                      'project manifest to rotate back to')
    # --project-manifest needs the verification profile; refusing here keeps
    # a profile the installer would reject in phase 4 from stranding a drained
    # installation.
    if adapter.options.get('--profile', install_options.BY_FLAG['--profile'].value) != 'verification':
        raise Refused('Repository rotation needs the verification profile: a project manifest is only accepted with it')
    try:
        manifest = project_install.load(manifest_path, target)
    except ValueError as error:
        raise Refused(str(error)) from None
    if target == home and adapter.options.get('--delivery') and not project_install.has_delivery(manifest):
        raise Refused('Delivery is enabled but the target manifest has no delivery section')
    reader = source_reader_repository(adapter, uid)
    if reader is not None and reader != target:
        raise Refused('The source read credential Secret ' + SOURCE_READER + ' belongs to another repository; replace '
                      'it with one for ' + target + ' (or remove it) before rotating')
    account = check_account(adapter, uid, target, source)
    document, variant = adapter.variant(target, Path(manifest_path).resolve(), home)
    if target != home and any(variant.options.get(flag) not in (None, False) for flag in install_rotation.DELIVERY_FLAGS):
        raise Refused('Delivery settings never cross repositories')
    ruleset = existing_ruleset(manifest) if _merge(variant.options) else None
    return {'version': VERSION, 'platform': adapter.platform, 'cluster': adapter.cluster, 'clusterUID': uid,
            'configurationSHA256': adapter.configuration, 'home': home, 'target': target,
            'source': {'repository': source, 'policySHA256': text_digest(live['policyJSON']),
                       'projectSHA256': live['policy'].get('projectSHA256', '')},
            'manifest': {'path': str(Path(manifest_path).resolve()), 'sha256': manifest_digest(manifest)},
            'ruleset': ({'action': 'adopt', 'id': ruleset} if ruleset else {'action': 'create'}) if _merge(variant.options)
            else {'action': 'none'},
            'account': account,
            'variant': {'options': {flag: plain(value) for flag, value in sorted(variant.options.items())},
                        'dropped': sorted(variant.dropped), 'extra': list(adapter.extra)},
            'delivery': ('kept' if variant.options.get('--delivery') else
                         'dropped' if adapter.options.get('--delivery') else 'off'),
            'residual': residual(variant.dropped),
            'drain': {'parkAwaitingMerge': park, 'timeoutSeconds': timeout},
            'phases': list(PHASES)}


# --- phases -----------------------------------------------------------------------

def save(adapter, intent):
    write_state(Path(adapter.state) / INTENT, intent)


def filled_manifest(manifest, ruleset_id):
    """The manifest with merge.rulesetID set to the reconciled rule: a
    placeholder (1) or the same ID is filled, another ID is refused."""
    current = manifest['merge'].get('rulesetID')
    if current not in (1, ruleset_id):
        raise Refused('The target manifest names merge ruleset %d but the target\'s rule is %d' % (current, ruleset_id))
    result = copy.deepcopy(manifest)
    result['merge']['rulesetID'] = ruleset_id
    return result


def phase_validate(adapter, intent, context):
    plan_ = intent['plan']
    target, home = plan_['target'], plan_['home']
    uid = cluster_uid(adapter)
    if uid != plan_['clusterUID']:
        raise Refused('Cluster identity changed since the plan')
    manifest = project_install.load(plan_['manifest']['path'], target)
    if manifest_digest(manifest) != plan_['manifest']['sha256']:
        raise Refused('The target manifest changed since the plan')
    reader = source_reader_repository(adapter, uid)
    if reader is not None and reader != target:
        raise Refused('The source read credential Secret ' + SOURCE_READER + ' belongs to another repository')
    check_account(adapter, uid, target, plan_['source']['repository'])
    recorded = recorded_home(adapter.state)
    if recorded is None:
        write_state(Path(adapter.state) / HOME, {'version': HOME_VERSION, 'repository': home})
    elif recorded != home:
        raise Refused('The recorded home repository changed since the plan')
    ruleset = None
    if plan_['ruleset']['action'] != 'none':
        import github_merge_install
        import github_merge_policy
        github_merge_policy.register_project(manifest)
        policy = github_merge_install.reconcile(adapter.state, target, scoped=True)
        ruleset = policy['RulesetID']
        if plan_['ruleset']['action'] == 'adopt' and ruleset != plan_['ruleset']['id']:
            raise Refused('The target\'s merge rule changed since the plan')
        manifest = filled_manifest(manifest, ruleset)
    path = Path(adapter.state) / BINDINGS / 'manifests' / (binding_name(target) + '.project.json')
    write_state(path, manifest)
    document, variant = adapter.variant(target, path, home)
    if {flag: plain(value) for flag, value in variant.options.items() if flag != '--project-manifest'} != {
            flag: value for flag, value in plan_['variant']['options'].items() if flag != '--project-manifest'} \
            or sorted(variant.dropped) != plan_['variant']['dropped']:
        raise Refused('The rotation variant changed since the plan')
    variant_path = Path(adapter.state) / BINDINGS / 'variants' / (binding_name(target) + '.json')
    write_state(variant_path, document)
    return {'manifestPath': str(path), 'manifestSHA256': manifest_digest(manifest), 'rulesetID': ruleset,
            'variantPath': str(variant_path), 'variantSHA256': digest(document)}


def helm_values(adapter):
    raw = adapter.run(adapter.helm + ['get', 'values', RELEASE, '-n', NAMESPACE, '-o', 'json'], capture_output=True).stdout
    values = json.loads(raw) if raw.strip() else {}
    if not isinstance(values, dict):
        raise Refused('Unreadable runtime release values')
    # The chart's defaults made explicit (an equal render): the drain needs
    # an explicit runtime setting.
    runtime = values.setdefault('runtime', {})
    runtime.setdefault('paused', False)
    runtime.setdefault('intakePaused', False)
    return values


def apply_values(adapter, values):
    """Upgrade the runtime release to exactly these values (the drain's and
    the resume's apply). The values file is private and removed."""
    import install
    directory = private_dir(Path(adapter.state) / BINDINGS)
    with tempfile.NamedTemporaryFile('w', suffix='.json', dir=directory) as handle:
        json.dump(values, handle)
        handle.flush()
        adapter.run(adapter.helm + ['upgrade', RELEASE, str(install.CHART), '-n', NAMESPACE, '-f', handle.name,
                                    '--wait=legacy', '--timeout', '10m'], capture_output=True)


def phase_snapshot(adapter, intent, context):
    plan_ = intent['plan']
    source = plan_['source']['repository']
    uid = plan_['clusterUID']
    live = live_binding(adapter, uid)
    if text_digest(live['policyJSON']) != plan_['source']['policySHA256']:
        raise Refused('The installed authority policy changed since the plan')
    intake = (read_resource(adapter, 'configmap', INTAKE) or {}).get('data', {}).get('config.json', '')
    values = helm_values(adapter)
    project = (values.get('project') or {}).get('manifestJSON', '')
    import github_merge_install
    receipt_path = github_merge_install.receipt_path(adapter.state, source)
    receipt = github_merge_install.read_receipt(receipt_path)
    credentials, _ = stored_credentials(adapter, uid, source)
    planned = plan_['account']
    if (sorted(credentials) != planned['credentials']
            or any((found['repository'], found['actorID'], found['actorLogin'])
                   != (source, planned['actorID'], planned['actorLogin']) for found in credentials.values())):
        raise Refused('The installed GitHub credentials changed since the plan')
    binding = {'version': BINDING_VERSION, 'repository': source, 'clusterUID': uid,
               'authority': {'policyJSON': live['policyJSON'], 'policySHA256': text_digest(live['policyJSON']),
                             'projectSHA256': live['policy'].get('projectSHA256', '')},
               'project': {'manifestSHA256': text_digest(project) if project else ''},
               'intake': {'configJSON': intake, 'configSHA256': text_digest(intake) if intake else ''},
               'mergeReceipt': receipt if isinstance(receipt, dict) and receipt.get('repository') == source else None,
               # References only: name, version, scope and account; never a value.
               'credentials': {name: {key: value for key, value in found.items()} for name, found in credentials.items()},
               'release': {'valuesSHA256': digest(values), 'intakePaused': values['runtime']['intakePaused']}}
    path = Path(adapter.state) / BINDINGS / (binding_name(source) + '.json')
    write_state(path, binding)
    return {'path': str(path), 'sha256': digest(binding), 'intakePaused': values['runtime']['intakePaused'],
            'credentialVersions': {name: found['resourceVersion'] for name, found in sorted(credentials.items())}}


def migrator(adapter, operation, payload):
    """One call of the pinned migrator with the database connection on
    private stdin. Its output is parsed, its stderr never shown: only the
    permanent identity refusal is told apart."""
    if operation not in ('inspect-repository-quiescence', 'record-repository-connection'):
        raise Refused('Unsupported migrator operation')
    values = helm_values(adapter)
    image = str((values.get('image') or {}).get('repository', '')) + '@' + str((values.get('migrator') or {}).get('digest', ''))
    if not re.fullmatch(r'quay\.io/os-santiago/ai-sdlc@sha256:[a-f0-9]{64}', image) or adapter.provider not in ('podman', 'docker'):
        raise Refused('The release\'s pinned reviewed migrator image is required')
    parsed = urllib.parse.urlsplit(payload.get('databaseURL', ''))
    if parsed.scheme != 'postgresql' or parsed.hostname != '127.0.0.1':
        raise Refused('The migrator reaches only the forwarded database')
    argv = [adapter.provider, 'run', '--rm', '-i', '--network', 'host', '--read-only', '--cap-drop=ALL',
            '--security-opt=no-new-privileges', '--memory=256m', '--cpus=1', '--log-driver=none', image, operation]
    try:
        result = subprocess.run(argv, input=json.dumps(payload), capture_output=True, text=True, timeout=60, check=False)
    except (OSError, subprocess.TimeoutExpired):
        raise ValueError('The migrator is unavailable for ' + operation) from None
    if result.returncode:
        if operation == 'inspect-repository-quiescence' and result.stderr.rstrip().endswith(': maintenance-identity'):
            raise repository_drain.InspectionDenied('The repository quiescence inspection is denied for the database '
                                                    'identity (maintenance-identity); the drain cannot succeed')
        raise ValueError('The migrator refused ' + operation)
    if len(result.stdout) > 65536:
        raise ValueError('The migrator output exceeds its bound')
    try:
        return json.loads(result.stdout)
    except ValueError:
        raise ValueError('The migrator output is invalid') from None


def phase_drain(adapter, intent, context):
    plan_ = intent['plan']
    source = plan_['source']['repository']

    def inspect():
        with adapter.database() as url:
            return migrator(adapter, 'inspect-repository-quiescence', {'databaseURL': url, 'repository': source})

    result = context.get('drain', repository_drain.drain)(
        helm_values(adapter), lambda values: apply_values(adapter, values), inspect, source,
        park_awaiting_merge=plan_['drain']['parkAwaitingMerge'], timeout=plan_['drain']['timeoutSeconds'])
    return result


def phase_credentials(adapter, intent, context):
    plan_ = intent['plan']
    source, target, uid = plan_['source']['repository'], plan_['target'], plan_['clusterUID']
    api = secrets_api(adapter)
    account = (plan_['account']['actorID'], plan_['account']['actorLogin'])
    versions = intent['completed']['snapshot']['credentialVersions']
    rescoped = {}
    for name in plan_['account']['credentials']:
        rescoped[name] = github_client.rescope(api, adapter.kubectl, uid, name, source, target, intent, account,
                                               versions[name])
        # The version the rotation left: later phases and --resume re-verify it.
        rescoped[name]['resourceVersion'] = (read_resource(adapter, 'secret', name) or {}).get(
            'metadata', {}).get('resourceVersion', '')
    receipt = None
    validated = intent['completed']['validate']
    if validated['rulesetID'] is not None:
        import github_merge_install
        path = github_merge_install.receipt_path(adapter.state, target)
        receipt = github_merge_install.read_receipt(path)
        if (not isinstance(receipt, dict) or receipt.get('repository') != target or receipt.get('state') != 'ready'
                or receipt.get('id') != validated['rulesetID']):
            raise Refused('The target\'s merge-protection receipt does not confirm its rule')
        receipt = {'path': str(path), 'id': receipt['id']}
    return {'credentials': rescoped, 'mergeReceipt': receipt}


def phase_install(adapter, intent, context):
    """Phases 4 and 5's installer run: the front door's installer with the
    variant under --rotation-intent. configure_identities records phase 4
    through the intent file (Rotation.identities); this records phase 5."""
    validated = intent['completed']['validate']
    document = read_state(validated['variantPath'])
    if digest(document) != validated['variantSHA256']:
        raise Refused('The rotation variant document changed')
    adapter.install(Path(validated['variantPath']), intent['planDigest'])
    current = read_intent(adapter.state)
    if current is None or current['planDigest'] != intent['planDigest'] or 'identities' not in current['completed']:
        raise Refused('The installer did not configure the identities under this rotation')
    intent['completed']['identities'] = current['completed']['identities']
    plan_ = intent['plan']
    target, uid = plan_['target'], plan_['clusterUID']
    live = live_binding(adapter, uid)
    if live['policy'].get('repository') != target or text_digest(live['policyJSON']) != intent['completed']['identities']['policySHA256']:
        raise Refused('The runtime release does not hold the rotated authority policy')
    intake = (read_resource(adapter, 'configmap', INTAKE) or {}).get('data', {}).get('config.json', '')
    with adapter.database() as url:
        report = migrator(adapter, 'record-repository-connection', {
            'databaseURL': url, 'policyJSON': live['policyJSON'], 'intakeConfigJSON': intake, 'actor': ACTOR,
            'reason': 'repository rotate ' + plan_['source']['repository'] + ' -> ' + target + ' plan ' + intent['planDigest'][:16]})
    if (not isinstance(report, dict) or report.get('version') != CONNECTION_VERSION or report.get('state') != 'connected'
            or report.get('repository') != target or report.get('projectSHA256') != live['policy'].get('projectSHA256')
            or not DIGEST.fullmatch(str(report.get('authorityRevision'))) or not DIGEST.fullmatch(str(report.get('intakeDigest')))):
        raise Refused('The repository connection was not recorded for the target')
    _kubectl(adapter, 'annotate', '--overwrite', 'configmap', AUTHORITY, '-n', NAMESPACE,
             SERVED_ANNOTATION + '=' + target, ROTATION_ANNOTATION + '=' + intent['planDigest'])
    return {'connection': {key: report[key] for key in ('repository', 'authorityRevision', 'projectSHA256', 'intakeDigest')},
            'policySHA256': text_digest(live['policyJSON'])}


def rolled_out(adapter):
    for name in DEPLOYMENTS:
        resource = read_resource(adapter, 'deployment', 'ai-sdlc-' + name)
        if resource is None:
            raise Refused('The runtime deployment ai-sdlc-' + name + ' is missing')
        spec, status = resource.get('spec', {}), resource.get('status', {})
        wanted = spec.get('replicas', 1)
        if (status.get('observedGeneration', 0) < resource.get('metadata', {}).get('generation', 1)
                or status.get('updatedReplicas', 0) != wanted or status.get('availableReplicas', 0) < wanted):
            raise Refused('The runtime deployment ai-sdlc-' + name + ' has not rolled out the rotated revision')


def phase_verify(adapter, intent, context):
    plan_ = intent['plan']
    target, uid = plan_['target'], plan_['clusterUID']
    upgraded = intent['completed']['upgrade']
    live = live_binding(adapter, uid)
    if (live['policy'].get('repository') != target or text_digest(live['policyJSON']) != upgraded['policySHA256']
            or live['annotations'].get(SERVED_ANNOTATION) != target
            or live['annotations'].get(ROTATION_ANNOTATION) != intent['planDigest']):
        raise Refused('The runtime does not report the rotated revision')
    rolled_out(adapter)
    resumed = False
    if intent['completed']['snapshot']['intakePaused'] is False:
        values = helm_values(adapter)
        if values['runtime']['intakePaused'] is True:
            values['runtime']['intakePaused'] = False
            apply_values(adapter, values)
            resumed = True
    return {'revision': upgraded['connection']['authorityRevision'], 'intakeResumed': resumed}


PHASE_FUNCTIONS = {'validate': phase_validate, 'snapshot': phase_snapshot, 'drain': phase_drain,
                   'credentials': phase_credentials, 'identities': phase_install, 'upgrade': phase_install,
                   'verify': phase_verify}


def verify_credentials(adapter, intent):
    """Phase 3's result still holds: every planned credential names the
    target, the planned account and the resourceVersion phase 3 left. Run
    before every later phase, so a resumed rotation never trusts a stored
    "done" (a credential re-scoped or replaced meanwhile is refused)."""
    plan_ = intent['plan']
    left = intent['completed']['credentials']['credentials']
    found, _ = stored_credentials(adapter, plan_['clusterUID'], plan_['target'])
    if sorted(found) != plan_['account']['credentials'] or any(
            (current['repository'], current['actorID'], current['actorLogin'], current['resourceVersion'])
            != (plan_['target'], plan_['account']['actorID'], plan_['account']['actorLogin'], left[name]['resourceVersion'])
            for name, current in found.items()):
        raise Refused('The GitHub credentials changed since the rotation re-scoped them; restore them for '
                      + plan_['target'] + ' before resuming')


def execute(adapter, intent, context=None):
    """Run the intent's remaining phases, saving it after each."""
    context = context or {}
    while intent['phase'] != DONE:
        phase = intent['phase']
        print('repository rotate: phase %d %s' % (PHASES.index(phase), phase), file=sys.stderr, flush=True)
        if 'credentials' in intent['completed']:
            verify_credentials(adapter, intent)
        if phase in ('identities', 'upgrade'):
            result = PHASE_FUNCTIONS[phase](adapter, intent, context)
            intent['completed']['upgrade'] = result
            intent['phase'] = 'verify'
        else:
            intent['completed'][phase] = PHASE_FUNCTIONS[phase](adapter, intent, context)
            intent['phase'] = PHASES[PHASES.index(phase) + 1] if phase != 'verify' else DONE
        save(adapter, intent)
    history = private_dir(Path(adapter.state) / HISTORY)
    write_state(history / (intent['planDigest'] + '.json'), intent)
    os.unlink(Path(adapter.state) / INTENT)
    return {'version': VERSION, 'rotated': True, 'source': intent['plan']['source']['repository'],
            'target': intent['plan']['target'], 'planDigest': intent['planDigest'],
            'revision': intent['completed']['verify']['revision'],
            'intakeResumed': intent['completed']['verify']['intakeResumed'],
            'drain': {key: intent['completed']['drain'].get(key) for key in ('quiescent', 'parkedAwaitingMerge')}}


def rotate(adapter, target, manifest_path, confirm=None, show_plan=False, resume=False, park=False,
           timeout=repository_drain.DEFAULT_TIMEOUT_SECONDS, context=None):
    """The command: the plan, or the confirmed (or resumed) rotation."""
    if show_plan and (confirm is not None or resume):
        raise Refused('--plan is read-only; it takes no --confirm or --resume')
    with rotation_lock(adapter.state):
        intent = read_intent(adapter.state)
        if intent is not None and not resume:
            raise Refused('An interrupted repository rotation (plan ' + intent['planDigest'] + ', phase '
                          + intent['phase'] + ') must be resumed first: --resume --confirm ' + intent['planDigest'])
        if intent is not None:
            plan_ = intent['plan']
            if (repository(target) != plan_['target'] or str(Path(manifest_path).resolve()) != plan_['manifest']['path']
                    or adapter.configuration != plan_['configurationSHA256'] or list(adapter.extra) != plan_['variant']['extra']
                    or park != plan_['drain']['parkAwaitingMerge'] or timeout != plan_['drain']['timeoutSeconds']):
                raise Refused('The resumed rotation must use the same inputs as its plan')
            if confirm != intent['planDigest']:
                raise Refused('The plan-digest token does not match the interrupted rotation')
            return execute(adapter, intent, context)
        if resume:
            raise Refused('No interrupted repository rotation to resume')
        planned = plan(adapter, target, manifest_path, park, timeout)
        token = digest(planned)
        if show_plan:
            return {'plan': planned, 'confirm': token}
        if confirm != token:
            raise Refused('The plan-digest token does not match the current plan; review it again with --plan')
        intent = {'version': VERSION, 'planDigest': token, 'plan': planned, 'phase': PHASES[0], 'completed': {}}
        save(adapter, intent)
        return execute(adapter, intent, context)


# --- the installer side of phase 4 (install.py local --rotation-intent) ---------

class Rotation:
    """What install.py local holds under --rotation-intent: the intent's
    scope, checked by configure_identities, and the phase 4 record."""

    def __init__(self, state, intent):
        self.state, self.intent = Path(state), intent
        plan_ = intent['plan']
        self.source, self.target, self.home = plan_['source']['repository'], plan_['target'], plan_['home']
        self.source_project = plan_['source']['projectSHA256']
        self.manifest_sha256 = intent['completed']['validate']['manifestSHA256']

    def allows_scope(self, policy, repository_, environment):
        """The one scope change a rotation makes: the policy's repository
        from the source to the target, in the same environment."""
        return (policy.get('repository') == self.source and repository_ == self.target
                and policy.get('environment') == environment and allowed(self.target, self.home))

    def allows_project(self, policy, manifest):
        """The project binding moves only from the source's digest, to the
        filled target manifest of this intent."""
        return (policy.get('projectSHA256', '') == self.source_project and isinstance(manifest, dict)
                and manifest.get('repository') == self.target and manifest_digest(manifest) == self.manifest_sha256)

    def identities(self, policy_json):
        """Phase 4 is done: record the rotated policy's digest."""
        policy = json.loads(policy_json)
        if policy.get('repository') != self.target:
            raise Refused('The configured identities do not serve the rotation target')
        self.intent['completed']['identities'] = {'policySHA256': text_digest(policy_json), 'repository': self.target}
        self.intent['phase'] = 'upgrade'
        write_state(self.state / INTENT, self.intent)


def lock_held(state):
    """Whether another process (or open file) holds this installation's
    rotation lock, without taking it."""
    try:
        fd = os.open(Path(state) / LOCK, os.O_RDWR | os.O_NOFOLLOW)
    except FileNotFoundError:
        return False
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        return True
    finally:
        os.close(fd)
    return False


def refuse_interrupted(state):
    """A command that changes the installation is refused while a rotation
    is interrupted: it could undo a completed phase (a credential re-scoped
    back, a policy or intake restored) under the rotation's stored "done"."""
    intent = read_intent(state)
    if intent is not None:
        raise Refused('A repository rotation is interrupted (plan ' + intent['planDigest'] + ', phase '
                      + intent['phase'] + '); resume it: ./install.sh repository rotate --resume --confirm '
                      + intent['planDigest'])


def writing_gate(state, stack):
    """The gate of every command that changes an installation (install.py
    COMMAND_EFFECTS WRITES): the rotation lock for the whole run, then no
    interrupted rotation."""
    stack.enter_context(rotation_lock(state, private=False))
    refuse_interrupted(state)


def front_gate(argv, stack):
    """install.py's gate for the WRITES commands with their own front door:
    their required --cluster names the installation. Without one (the
    command refuses it itself) or before the installation has state, there
    is no rotation to protect."""
    import install
    parser = argparse.ArgumentParser(add_help=False)
    parser.add_argument('--cluster')
    known, _ = parser.parse_known_args(argv)
    if not known.cluster:
        return
    try:
        state = install.state_dir(known.cluster)
    except ValueError:
        return
    if state.is_dir():
        writing_gate(state, stack)


def local_gate(state, args, stack=None):
    """install.py's argparse commands: the Rotation under --rotation-intent,
    or None. A command that changes the installation (install.COMMAND_EFFECTS
    WRITES: local, credentials, sandbox) holds the rotation lock for its whole
    run and is refused while a rotation is interrupted (writing_gate). Only
    local takes --rotation-intent, only inside the running rotation that
    holds the lock, and only for this state's live intent in phase 4 or 5."""
    import install
    token = getattr(args, 'rotation_intent', None)
    if token is None:
        if install.COMMAND_EFFECTS.get(args.command) == install.WRITES:
            if stack is None:
                raise Refused('A command that changes the installation runs under the rotation gate')
            writing_gate(state, stack)
        return None
    intent = read_intent(state)
    if not lock_held(state):
        raise Refused('--rotation-intent is only for the installer run inside a running repository rotation')
    if (args.command != 'local' or intent is None or intent['planDigest'] != token
            or intent['phase'] not in ('identities', 'upgrade') or 'validate' not in intent['completed']):
        raise Refused('--rotation-intent is only for the installer run of an interrupted or running repository rotation')
    validated = intent['completed']['validate']
    if (args.repository != intent['plan']['target'] or args.project_manifest is None
            or str(Path(args.project_manifest).resolve()) != validated['manifestPath']
            or getattr(args, 'refresh_github_credential', False)):
        raise Refused('The installer run does not match the repository rotation intent')
    return Rotation(state, intent)


# --- the local front door (thin overlay) ------------------------------------------

def add_arguments(parser):
    parser.add_argument('--to', required=True, help='The repository to serve: the recorded home repository or '
                        'OWNER/ai-sdlc-eval-* of the home owner')
    parser.add_argument('--project-manifest', required=True, type=Path, help='The target\'s reviewed project manifest')
    parser.add_argument('--plan', action='store_true', help='Print the plan and its --confirm token; read-only')
    parser.add_argument('--confirm', help='The plan digest --plan printed')
    parser.add_argument('--resume', action='store_true', help='Resume an interrupted rotation (with its --confirm)')
    parser.add_argument('--park-awaiting-merge', action='store_true',
                        help='Let publications awaiting merge stay open (they resume when the repository is served again)')
    parser.add_argument('--drain-timeout', type=int, default=repository_drain.DEFAULT_TIMEOUT_SECONDS,
                        help='Seconds the drain waits for quiescence (1 to %d)' % repository_drain.MAX_TIMEOUT_SECONDS)


def report(result):
    print(json.dumps(result, indent=2, sort_keys=True))
    return 0


# Installer arguments a LocalInstallation document cannot express; any other
# argument is refused, so the rotation variant cannot be widened from here.
LOCAL_EXTRA = {'--tekton-ci': False, '--github-auth': True, '--model-upstream': True, '--model-credential-file': True,
               '--codex-auth-file': True, '--skip-model-probe': False, '--timeout': True}


def extra_arguments(values):
    result, pending = [], None
    for value in values:
        if pending is not None:
            if value.startswith('-'):
                raise Refused('Installer argument ' + pending + ' needs a value')
            result.append(value)
            pending = None
            continue
        if value not in LOCAL_EXTRA:
            raise Refused('Installer argument not accepted by repository rotate: ' + value[:64])
        result.append(value)
        pending = value if LOCAL_EXTRA[value] else None
    if pending is not None:
        raise Refused('Installer argument ' + pending + ' needs a value')
    if '--github-auth' in result and result[result.index('--github-auth') + 1] not in ('none', 'gh-cli'):
        raise Refused('--github-auth takes none or gh-cli')
    return tuple(result)


def container_provider(name):
    if name in (None, 'auto'):
        import shutil
        return next((p for p in ('docker', 'podman') if shutil.which(p)), 'podman')
    return name


def database(kubectl):
    """The maintenance database URL forwarded to the host (port-forward to
    the database Pod, bootstrap_database_forward), for one migrator call.
    The connection is read from its Secret and never printed."""
    @contextlib.contextmanager
    def forwarded():
        import base64
        import bootstrap_database_forward
        import install
        raw = install.read_resource(kubectl, 'secret', DATABASE)
        uri = base64.b64decode(((raw or {}).get('data') or {}).get('uri', ''), validate=True).decode()
        pod = install.read_resource(kubectl, 'pod', 'ai-sdlc-postgres-0') or {}
        with bootstrap_database_forward.original_database(install.run, kubectl, uri, pod.get('metadata', {}).get('uid')) as (url, _):
            yield url
    return forwarded


def local_adapter(config_path, extra=()):
    import install
    import install_config
    import install_options
    path = Path(config_path).resolve()
    # Read once: the bytes validated are the bytes digested and rotated.
    with path.open('rb') as source:
        raw = source.read(16385)
    if len(raw) > 16384:
        raise Refused('Installation configuration exceeds 16 KiB')
    try:
        config = json.loads(raw)
    except ValueError:
        raise Refused('Invalid installation configuration JSON') from None
    if not isinstance(config, dict):
        raise Refused('Invalid installation configuration JSON')
    # The variant document lives in the state directory: its paths become
    # absolute, resolved as the installer resolves them (beside the document).
    for option in install_options.OPTIONS:
        if option.local in config and option.kind == install_options.PATH and isinstance(config[option.local], str):
            config[option.local] = str((path.parent / config[option.local]).resolve())
    # The installer's own validation of the document (on a private copy).
    with tempfile.TemporaryDirectory() as scratch:
        checked = Path(scratch) / 'configuration.json'
        checked.write_text(json.dumps(config))
        install_config.load(checked)
    platform = config.get('platform', 'kind')
    flags = {option.local: option.flag for option in install_options.OPTIONS if option.local}
    options = {flags[key]: value for key, value in config.items() if key in flags}
    cluster = config['cluster']
    state = install.state_dir(cluster)
    binaries = install.tools(install.tool_cache(), ['kubectl', 'helm']) if platform not in REFUSED_PLATFORMS else {}
    kubeconfig, context = str(state / 'kubeconfig'), 'kind-' + cluster
    kubectl = [binaries.get('kubectl', 'kubectl'), '--kubeconfig', kubeconfig, '--context', context]
    helm = [binaries.get('helm', 'helm'), '--kubeconfig', kubeconfig, '--kube-context', context]
    provider = container_provider(config['provider'])

    def variant(target, manifest, home):
        document = install_config.rotation_variant(config, target, manifest, home)
        # The installer's own contract, checked at plan time on a private copy.
        with tempfile.TemporaryDirectory() as scratch:
            checked = Path(scratch) / 'variant.json'
            checked.write_text(json.dumps(document))
            try:
                install_config.load(checked)
            except ValueError as error:
                raise Refused('The rotation variant is not a valid installation: ' + str(error)) from None
        flags_ = {flags[key]: value for key, value in config.items() if key in flags}
        return document, install_rotation.rotation_variant(flags_, target, manifest, home)

    def run_installer(document, token):
        code = install.main(['local', '--config', str(document), '--rotation-intent', token, *extra])
        if code:
            raise Refused('./install.sh local failed under the rotation (exit %d); resume once the cause is fixed' % code)

    return Adapter(platform, cluster, state, 'ownership.json', options, digest(raw), kubectl, helm, provider,
                   install.run, database(kubectl), variant, run_installer, tuple(extra))


def main(argv=None):
    selected = list(sys.argv[1:] if argv is None else argv)
    if not selected or selected[0] != 'rotate':
        raise ValueError('Usage: ./install.sh repository rotate --config LOCAL.json --to OWNER/NAME '
                         '--project-manifest FILE [--plan | --confirm TOKEN [--resume]] [-- INSTALLER-ARGS]')
    selected = selected[1:]
    extra = []
    if '--' in selected:
        extra = selected[selected.index('--') + 1:]
        selected = selected[:selected.index('--')]
    parser = argparse.ArgumentParser(prog='install.sh repository rotate', description=__doc__.split('\n\n')[0])
    parser.add_argument('--config', type=Path, required=True, help='The installation\'s reviewed LocalInstallation JSON')
    add_arguments(parser)
    args = parser.parse_args(selected)
    extra = extra_arguments(extra)
    adapter = local_adapter(args.config, extra)
    if (adapter.options.get('--merge') or adapter.options.get('--publication')) and \
            ('--github-auth' not in extra or extra[extra.index('--github-auth') + 1] != 'gh-cli'):
        # Refused before the plan: the installer run (phase 4) would refuse it
        # after the drain.
        raise Refused('Publication and merge need the GitHub CLI credential path: add -- --github-auth gh-cli')
    return report(rotate(adapter, args.to, args.project_manifest, args.confirm, args.plan, args.resume,
                         args.park_awaiting_merge, args.drain_timeout))
