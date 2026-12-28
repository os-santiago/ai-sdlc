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
   the allowlist (the built-in default: the recorded home repository or
   ``<home owner>/ai-sdlc-eval-*``; or an entry of the operator allowlist,
   ``./install.sh repository allowlist``, pinned to the target manifest's
   digest, #1757), which is read again here and before phase 3,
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

import candidate_install
import github_client
import install_options
import install_repository_drain as repository_drain
import install_rotation
import project_install

VERSION = 'ai-sdlc.repository-rotation/v1'
BINDING_VERSION = 'ai-sdlc.repository-binding/v1'
HOME_VERSION = 'ai-sdlc.repository-home/v1'
# The local home cache once the database records the home (#1757 S8b,
# install_repository_home): written only from the head read back.
HOME_VERSION_V2 = 'ai-sdlc.repository-home/v2'
PHASES = ('validate', 'snapshot', 'drain', 'credentials', 'identities', 'upgrade', 'disconnect', 'verify')
# A rotation that leaves the home repository keeps it connected (the
# installation returns to it); every other departing repository is
# disconnected once the target's connection is recorded.
FROM_HOME_PHASES = tuple(phase for phase in PHASES if phase != 'disconnect')
# repository disconnect's phases (#1757 S6, install_repository_disconnect):
# its intent shares this module's intent file, lock and write block.
DISCONNECT_PHASES = ('validate', 'snapshot', 'drain', 'unbind-release', 'unbind-record', 'verify')
# A repository connect's phases (#1757 S7, install_repository_connect).
CONNECT_PHASES = ('validate', 'snapshot', 'mark', 'credentials', 'identities', 'upgrade', 'record', 'verify')
# A repository set-home's phases (#1757 S8b, install_repository_set_home).
SET_HOME_PHASES = ('validate', 'snapshot', 'mark', 'end-home-work', 'identities', 'upgrade', 'record', 'verify')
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
DISCONNECT_VERSION = 'ai-sdlc.repository-disconnect/v1'
BINDING_INSPECTION_VERSION = 'ai-sdlc.repository-binding-inspection/v1'
# The served record (#1644). v2 (#1757 S5) adds the binding state: bound
# (serving repository) or unbound (parked on repository, serving none). v1
# records are still read, as bound.
SERVED_VERSION = 'ai-sdlc.repository-served/v2'
SERVED_VERSION_V1 = 'ai-sdlc.repository-served/v1'
SERVED_STATES = ('bound', 'unbound')
# The authority ConfigMap annotation of an unbound installation (#1757): the
# in-cluster layer of the unbound gate, which holds when the local state is
# lost. Written by repository disconnect (S6), removed by repository connect.
BINDING_STATE_ANNOTATION = 'ai-sdlc.io/binding-state'
# The cluster marker of a running repository connect (#1757 S7): its plan
# digest and target, and the advisory heartbeat (install_repository_connect).
CONNECT_PLAN_ANNOTATION = 'ai-sdlc.io/connect-plan'
CONNECT_TARGET_ANNOTATION = 'ai-sdlc.io/connect-target'
CONNECT_HEARTBEAT_ANNOTATION = 'ai-sdlc.io/connect-heartbeat'
CONNECT_ANNOTATIONS = (CONNECT_PLAN_ANNOTATION, CONNECT_TARGET_ANNOTATION, CONNECT_HEARTBEAT_ANNOTATION)
# The cluster marker of a running repository set-home (#1757 S8b, design
# v1.1 C4): its plan digest and target (the new home), and the heartbeat.
HOME_PLAN_ANNOTATION = 'ai-sdlc.io/home-plan'
HOME_TARGET_ANNOTATION = 'ai-sdlc.io/home-target'
HOME_HEARTBEAT_ANNOTATION = 'ai-sdlc.io/home-heartbeat'
HOME_ANNOTATIONS = (HOME_PLAN_ANNOTATION, HOME_TARGET_ANNOTATION, HOME_HEARTBEAT_ANNOTATION)
# The reason class of a command refused while a set-home holds the
# installation (design v1.2 N4).
HOME_PLAN_ACTIVE = 'home-plan-active'
STATUS_VERSION = 'ai-sdlc.repository-status/v1'
# The operator allowlist (#1757): its migrator inspection and document.
ALLOWLIST_INSPECTION_VERSION = 'ai-sdlc.repository-allowlist-inspection/v1'
ALLOWLIST_REVISION_VERSION = 'ai-sdlc.repository-allowlist-revision/v1'
ALLOWLIST_DOCUMENT_VERSION = 'ai-sdlc.repository-allowlist/v1'
ALLOWLIST_GENESIS = '0' * 64
MAX_ALLOWLIST_ENTRIES = 64
MAX_ALLOWLIST_DOCUMENT = 32 * 1024
# The named refusals of the allowlist (#1757), each made before any intent
# exists, except allowlist-changed, which phases 0 and 3 make too.
NOT_ALLOWLISTED = 'not-allowlisted'
ALLOWLIST_MANIFEST_DIFFERS = 'allowlist-manifest-differs'
ALLOWLIST_UNREADABLE = 'allowlist-unreadable'
ALLOWLIST_OTHER_CLUSTER = 'allowlist-other-cluster'
ALLOWLIST_CHANGED = 'allowlist-changed'
# Per-target delivery (#1757 S3): the refusals of a non-home target that
# keeps the configuration's delivery options under its allowlist grant.
DELIVERY_COLLISION = 'delivery-collision'
DELIVERY_GRANT_DIFFERS = 'delivery-grant-differs'
DELIVERY_NOT_GRANTED = 'delivery-not-granted'
DELIVERY_SCOPE_INVALID = 'delivery-scope-invalid'
# Why a recorded grant does not keep delivery (the plan says so; delivery is
# then dropped exactly as without a grant).
GRANT_ENVIRONMENT_DIFFERS = 'environment-differs'
GRANT_NO_DELIVERY_SECTION = 'no-delivery-section'
GRANT_OPTIONS_DIFFER = 'options-differ'
MAX_STATUS_ROTATIONS = 10
# The stranding reasons a rotation can cause (a configuration the
# publication no longer meets); a restored binding clears them. 'retried'
# is not one: a newer generation replaced that publication.
CONFIGURATION_STRANDINGS = ('authority', 'intake', 'execution-profile', 'review-profile', 'review-configuration', 'recipe')
# How long a restore waits for the home repository's configuration
# strandings to clear (the release manager's next observations).
STRANDING_CLEAR_SECONDS = 600
STRANDING_POLL_SECONDS = 10
ACTOR = 'repository-rotate'
INTENT = 'repository-rotation.json'
LOCK = 'repository-rotation.lock'
HOME = 'repository-home.json'
BINDINGS = 'repository-bindings'
HISTORY = 'repository-rotations'
# Abandoned intents (#1686), apart from HISTORY: a restore never reads them.
ABANDONED = 'repository-rotations-abandoned'
ABANDON_VERSION = 'ai-sdlc.repository-rotation-abandon/v1'
# An abandon accepts an intent interrupted at one of these phases whose
# completed phases are all EFFECT_FREE: none of them changed the
# installation durably (the drain restores the values it paused).
ABANDONABLE = ('validate', 'snapshot', 'drain')
EFFECT_FREE = ('validate', 'snapshot')
SERVED = 'repository-served.json'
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
# Kubernetes object UIDs (the cluster UID an allowlist document names).
UUID = re.compile(r'[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}')
# The store's repository grammar (store.laneRepository) and delivery
# environment grammar: what a recorded allowlist entry may hold.
ALLOWLIST_REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}')
ALLOWLIST_ENVIRONMENT = re.compile(r'[a-z0-9][a-z0-9-]{0,62}')


class Refused(ValueError):
    """A refusal of the rotation; it names no Secret value."""


class AllowlistRefused(Refused):
    """A named refusal of the operator allowlist (#1757): reason is one of
    NOT_ALLOWLISTED, ALLOWLIST_MANIFEST_DIFFERS, ALLOWLIST_UNREADABLE,
    ALLOWLIST_OTHER_CLUSTER and ALLOWLIST_CHANGED."""

    def __init__(self, reason, message):
        super().__init__(message + ' (' + reason + ')')
        self.reason = reason


class AllowlistUnsupported(ValueError):
    """The release's migrator predates the allowlist commands (#1757): it
    answers "unknown migrator operation"."""


class AllowlistStale(ValueError):
    """record-repository-allowlist refused with ": stale-chain"."""


class AllowlistInvalid(ValueError):
    """The migrator refused with ": invalid-chain": the recorded chain does
    not validate (tamper evidence)."""


class MigratorRefusal(ValueError):
    """A migrator refusal with its fixed reason: unbind-repository's (#1757
    S6: not-frozen, not-bound or busy) and the connect operations' (S7a:
    CONNECT_SUFFIXES, or 'unsupported' for a migrator that predates them),
    or '' for the generic denial (a malformed request, or the maintenance
    lock held by another operation)."""

    def __init__(self, suffix):
        super().__init__('The migrator refused the operation' + (': ' + suffix if suffix else ''))
        self.suffix = suffix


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


# The evaluation suffix (#1817): the store's evaluation class
# (store.evaluationRepository) caps it at 86 characters; this one starts
# with a letter or digit, so every installer evaluation repository is one
# for the store too (tested against the Go pattern).
EVAL_SUFFIX = re.compile(r'[a-z0-9][a-z0-9_.-]{0,85}')


def evaluation(target):
    """Whether target (a strict lowercase OWNER/NAME) names an evaluation
    repository: OWNER/ai-sdlc-eval-<suffix>, the suffix EVAL_SUFFIX."""
    name = repository(target).split('/')[1]
    return name.startswith(EVAL_PREFIX) and EVAL_SUFFIX.fullmatch(name[len(EVAL_PREFIX):]) is not None


def built_in(target, home):
    """The built-in default: the home repository (once recorded in the
    database, its head: install_repository_home), or an evaluation
    repository of the home's owner (<owner>/ai-sdlc-eval-<suffix>). It is
    not configurable: no input widens it. Compared case-insensitively."""
    target, home = repository(target.lower()), repository(home.lower())
    return target == home or (target.split('/')[0] == home.split('/')[0] and evaluation(target))


def allowlist_entry(allowlist, target):
    """The operator allowlist's entry for target (compared
    case-insensitively, as GitHub does), or None. allowlist: read_allowlist's
    result, or None."""
    document = (allowlist or {}).get('document')
    if not document:
        return None
    return next((entry for entry in document['entries'] if entry['repository'].lower() == target.lower()), None)


def allowed(target, home, allowlist=None, manifest_sha256=None):
    """The rotation allowlist (#1757): the built-in default (built_in), or
    an entry of the operator allowlist whose pinned manifest digest is
    manifest_sha256 (the target manifest as loaded, before phase 0 fills its
    ruleset). Only `repository allowlist`, a recorded and attributed
    revision, widens it."""
    if built_in(target, home):
        return True
    entry = allowlist_entry(allowlist, target)
    return entry is not None and manifest_sha256 is not None and entry['manifestSHA256'] == manifest_sha256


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
                               or not isinstance(intent.get('plan'), dict)
                               or digest(intent.get('plan')) != intent['planDigest']):
        raise Refused('Invalid repository rotation intent: ' + str(Path(state) / INTENT))
    if intent is not None:
        # The phase belongs to the intent's own operation (#1757 S6): a
        # disconnect phase in a rotation intent, or the reverse, is refused.
        operation = operation_name(intent)
        phases = (DISCONNECT_PHASES if disconnecting(intent) else CONNECT_PHASES if connecting(intent)
                  else SET_HOME_PHASES if setting_home(intent) else PHASES)
        if intent.get('phase') not in phases + (DONE,):
            raise Refused('Invalid repository ' + operation + ' intent: phase ' + str(intent.get('phase'))[:40]
                          + ' is not one of its phases: ' + str(Path(state) / INTENT))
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


def home_record(state):
    """The local home file, validated: v1 {version, repository} or v2
    {version, repository, epoch, headDigest} (#1757 S8b), or None."""
    record = read_state(Path(state) / HOME)
    if record is None:
        return None
    valid = isinstance(record, dict) and (
        (set(record) == {'version', 'repository'} and record.get('version') == HOME_VERSION)
        or (set(record) == {'version', 'repository', 'epoch', 'headDigest'} and record.get('version') == HOME_VERSION_V2
            and type(record.get('epoch')) is int and record['epoch'] >= 1 and DIGEST.fullmatch(str(record.get('headDigest')))))
    if not valid or not isinstance(record.get('repository'), str):
        raise Refused('Invalid recorded home repository: ' + str(Path(state) / HOME))
    try:
        repository(record['repository'].lower())
    except Refused:
        raise Refused('Invalid recorded home repository: ' + str(Path(state) / HOME)) from None
    return record


def recorded_home(state):
    """The local home file's repository (lowercase), or None. Local state
    only: a reader that decides by it goes through install_repository_home,
    which compares it with the database's head (#1757 S8b)."""
    record = home_record(state)
    return None if record is None else record['repository'].lower()


def home_of(adapter, live, inspection=None):
    """The home repository: the database's head once a home chain exists
    (#1757 S8b, install_repository_home.resolve, which compares the local
    cache with it); before, the recorded home repository, or, before the
    first rotation, the repository the installation serves when its
    configuration names it."""
    import install_repository_home
    resolved = install_repository_home.resolve(adapter, inspection)
    if resolved.chain == install_repository_home.PRESENT:
        return resolved.repository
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


def binding_path(state, repository_):
    return Path(state) / BINDINGS / (binding_name(repository_) + '.json')


def restore_manifest_path(state, home):
    return Path(state) / BINDINGS / 'manifests' / (binding_name(home) + '.restore.project.json')


def record_kind(record):
    """The operation an intent or archived record belongs to: 'rotation'
    (no operation, as every rotation plan), 'disconnect' (#1757 S6) or
    'connect' (S7). Any other operation is refused, never skipped: a
    history reader must handle each kind explicitly."""
    plan_ = record.get('plan') if isinstance(record, dict) else None
    if not isinstance(plan_, dict):
        raise Refused('Invalid repository rotation record')
    operation = plan_.get('operation')
    if operation is None:
        return 'rotation'
    if operation == 'disconnect' and disconnecting(record):
        return 'disconnect'
    if operation == 'connect' and connecting(record):
        return 'connect'
    if operation == 'set-home' and setting_home(record):
        return 'set-home'
    raise Refused('Unsupported repository operation in a rotation record: ' + str(operation)[:40])


def disconnect_binding_path(state, repository_, plan_digest):
    """Where a disconnect's snapshot is recorded (#1757 S7c): apart from
    binding_path, which holds the binding a rotation recorded when it left
    the home repository (home_binding); a home disconnect never overwrites
    it."""
    return Path(state) / BINDINGS / 'disconnects' / (binding_name(repository_) + '.' + plan_digest[:16] + '.json')


def archived(state):
    """The archived rotations of this installation, oldest first."""
    directory = Path(state) / HISTORY
    records = []
    if directory.is_dir():
        for path in sorted(directory.glob('*.json')):
            record = read_state(path)
            if isinstance(record, dict) and isinstance(record.get('plan'), dict):
                records.append(record)
    return sorted(records, key=lambda record: str(record.get('finishedAt', '')))


def home_binding(adapter, home, uid, running=False):
    """The recorded binding of the home repository (phase 1 of the rotation
    that left it) and that rotation's archived intent, or Refused. The file
    must be the one that rotation recorded (its digest), complete, and of
    this cluster. running also admits the running rotation's intent as that
    rotation (it is archived only once done), for checks made while it runs."""
    path = binding_path(adapter.state, home)
    binding = read_state(path)
    if (not isinstance(binding, dict) or binding.get('version') != BINDING_VERSION or binding.get('repository') != home
            or binding.get('clusterUID') != uid):
        raise Refused('No recorded binding of the home repository ' + home + ' to restore')
    sha = digest(binding)
    records = archived(adapter.state)
    current = read_intent(adapter.state) if running else None
    if isinstance(current, dict) and isinstance(current.get('plan'), dict):
        records.append(current)
    # Only a rotation records the home binding it left (#1757 S7c): a
    # disconnect's or connect's record is never taken for it, and an
    # unknown operation refuses.
    left = [record for record in records
            if record_kind(record) == 'rotation'
            and record['plan'].get('source', {}).get('repository') == home
            and record.get('completed', {}).get('snapshot', {}).get('path') == str(path)
            and record['completed']['snapshot'].get('sha256') == sha]
    if not left:
        raise Refused('The recorded home binding does not match the rotation that recorded it; it cannot be restored')
    authority, intake, project = binding.get('authority'), binding.get('intake'), binding.get('project')
    if (not isinstance(authority, dict) or not isinstance(intake, dict) or not isinstance(project, dict)
            or not isinstance(authority.get('policyJSON'), str) or text_digest(authority['policyJSON']) != authority.get('policySHA256')
            or not DIGEST.fullmatch(str(authority.get('projectSHA256')))
            or not isinstance(project.get('manifestJSON'), str) or not project['manifestJSON']
            or text_digest(project['manifestJSON']) != project.get('manifestSHA256')
            or not isinstance(intake.get('configJSON'), str) or not intake['configJSON']
            or text_digest(intake['configJSON']) != intake.get('configSHA256')):
        raise Refused('The recorded home binding is incomplete; it cannot be restored byte for byte')
    return path, binding, left[-1]


def recorded_binding(restored):
    """The home binding a restore plan named, refused unless unchanged."""
    binding = read_state(restored['binding'])
    if not isinstance(binding, dict) or digest(binding) != restored['bindingSHA256']:
        raise Refused('The recorded home binding changed since the plan')
    return binding


def project_config_name(manifest_sha256):
    """The chart's project ConfigMap name (projectConfigName): named by the
    manifest JSON's digest."""
    return RELEASE + '-project-' + manifest_sha256[:12]


def restore_checks(adapter, home, uid, live, account):
    """--restore, read-only: the home binding to return to, and the
    refusals that keep a restore from changing anything it cannot reproduce
    byte for byte. The policy keeps its keys, environment and version from
    the live one; its grants, autonomy and freeze follow the configuration,
    so the configuration and installer arguments must be the ones the
    installation left home with; the intake configuration follows the
    repository and the credentials' account."""
    import install
    path, binding, left = home_binding(adapter, home, uid)
    if left['plan'].get('configurationSHA256') != adapter.configuration or \
            left['plan'].get('variant', {}).get('extra') != list(adapter.extra):
        raise Refused('Restore with the configuration and installer arguments the installation left home with')
    recorded = json.loads(binding['authority']['policyJSON'])
    if not isinstance(recorded, dict) or recorded.get('repository') != home \
            or recorded.get('projectSHA256') != binding['authority']['projectSHA256']:
        raise Refused('The recorded home binding is incomplete; it cannot be restored byte for byte')
    kept = ('version', 'environment', 'keys')
    differing = [key for key in kept if live['policy'].get(key) != recorded.get(key)]
    if differing:
        raise Refused('The restore would not reproduce the home authority policy (the installed ' + ', '.join(differing)
                      + ' differ from the recorded home binding)')
    if account.get('actorID') is None or text_digest(install.intake_config_json(home, account['actorID'])) != \
            binding['intake']['configSHA256']:
        raise Refused('The restore would not reproduce the home intake configuration (its account or reviewed intake '
                      'policy changed since the installation left home)')
    return {'binding': str(path), 'bindingSHA256': digest(binding), 'leftWith': left['planDigest'],
            'policySHA256': binding['authority']['policySHA256'], 'projectSHA256': binding['authority']['projectSHA256'],
            'intakeSHA256': binding['intake']['configSHA256'], 'manifestSHA256': binding['project']['manifestSHA256'],
            'projectConfigMap': project_config_name(binding['project']['manifestSHA256'])}, binding


# Reason classes of the plan's immutable-option check (#1689).
IMMUTABLE_DROPPED = 'immutable-option-dropped'
INSTALLED_DIFFERS = 'installed-bound-differs'


def effective_options(options, extra):
    """options ({flag: value}) with the immutable installer options
    (candidate_install.immutable_flags) that the pass-through installer
    arguments carry: what the installer run receives. A local
    LocalInstallation cannot express --model-upstream, so it arrives in
    extra (LOCAL_EXTRA); the same pass-through goes to every installer run,
    the plan's and the rotation's alike. A pass-through flag wins, as it
    comes last on the installer's command line."""
    result, immutable, extra = dict(options), set(candidate_install.immutable_flags()), list(extra)
    for index, word in enumerate(extra):
        option = install_options.BY_FLAG.get(word)
        # Every immutable option takes a value (none is a switch; a test pins it).
        if word not in immutable or option is None or index + 1 >= len(extra):
            continue
        value = extra[index + 1]
        result[word] = int(value) if option.kind == install_options.INT else value
    return result


def require_immutable_kept(adapter, options):
    """The variant's options keep every option the installer never lets a
    run change (candidate_install.immutable_flags, derived from its own
    refusals) as the configuration sets it, and the live installation holds
    what they select (candidate_install.installed_bound_differences), or
    Refused with a reason class. Run by the plan (so at --plan and again at
    --confirm before the intent exists), by phase 0 and before a corrected
    intent resumes: always before phase 3 re-scopes the credentials. Reads
    the execution ConfigMap only."""
    changed = install_rotation.immutable_changes(adapter.options, options)
    # The installer run's effective arguments: the variant's options and the
    # pass-through installer arguments (a local --model-upstream, LOCAL_EXTRA).
    options = effective_options(options, adapter.extra)
    if changed:
        raise Refused('The rotation variant changes installer options no installer run changes (' + IMMUTABLE_DROPPED
                      + ': ' + ', '.join(changed) + '); the installer would refuse it in phase 4, after the '
                      'credentials were re-scoped. Nothing was changed')
    raw = _kubectl(adapter, 'get', 'configmap', candidate_install.EXECUTION_CONFIG, '-n', NAMESPACE, '--ignore-not-found',
                   '-o', 'json')
    try:
        differences = candidate_install.installed_bound_differences(
            candidate_install.execution_config_document(raw), options, adapter.platform)
    except ValueError as error:
        raise Refused('The installed execution configuration cannot be compared with the rotation variant ('
                      + INSTALLED_DIFFERS + '): ' + str(error) + '. Nothing was changed') from None
    if differences:
        raise Refused('The installation differs from the rotation variant in what no installer run changes ('
                      + INSTALLED_DIFFERS + ': ' + ', '.join(bound.name for bound in differences) + '): '
                      + differences[0].refusal + '. Fix the configuration to match the installation; nothing was '
                      'changed')


def plan(adapter, target, manifest_path, park=False, timeout=repository_drain.DEFAULT_TIMEOUT_SECONDS, restore=False):
    """The rotation plan, read-only: every refusal that needs no change is
    made here, and the plan's digest is the --confirm token. restore: return
    to the recorded home binding byte for byte (target and manifest come
    from it), or refuse."""
    if adapter.platform in REFUSED_PLATFORMS:
        raise Refused('Repository rotation is refused on ' + adapter.platform + ': ' + REFUSED_PLATFORMS[adapter.platform])
    if adapter.options.get('--build-bundle') not in (None, False):
        raise Refused('Repository rotation is refused with a build bundle: ' + install_rotation.RULES[3].reason)
    if type(restore) is not bool or (restore and (target is not None or manifest_path is not None)):
        raise Refused('--restore takes no --to and no --project-manifest: it returns to the recorded home binding')
    if not restore:
        target = repository(target)
    if type(park) is not bool or type(timeout) is not int or not 1 <= timeout <= repository_drain.MAX_TIMEOUT_SECONDS:
        raise Refused('Invalid drain bounds')
    uid = cluster_uid(adapter)
    live = live_binding(adapter, uid)
    # The live annotation, not only the local record: a rotation from an
    # unbound installation would re-serve a repository (#1757 S5).
    refuse_unbound_cluster({'metadata': {'annotations': live['annotations']}})
    source = repository(live['policy']['repository'])
    # --project-manifest needs the verification profile; refusing here keeps
    # a profile the installer would reject in phase 4 from stranding a drained
    # installation. Before the home read (#1757 S8b), which forwards the
    # database: an option refusal needs no database.
    if adapter.options.get('--profile', install_options.BY_FLAG['--profile'].value) != 'verification':
        raise Refused('Repository rotation needs the verification profile: a project manifest is only accepted with it')
    # One home inspection serves the home read and N4 (#1757 S8b).
    import install_repository_home
    inspection = install_repository_home.inspect(adapter)
    home = home_of(adapter, source, inspection)
    # Not while a set-home holds the installation (#1757 S8b, N4).
    install_repository_home.refuse_home_plan(adapter, inspection, {'metadata': {'annotations': live['annotations']}})
    if restore:
        target = home
    elif target == home and source != home:
        raise Refused('Returning to the home repository is ./install.sh repository rotate --restore: it restores the '
                      'recorded home binding byte for byte')
    # The operator allowlist (#1757), read-only, before anything else is
    # checked against it, and only when it can admit something: a source or
    # a target outside the built-in default. Between built-in repositories
    # (and on a restore, which returns to the built-in home and only
    # narrows) it is neither read nor rechecked, so an unreadable or changed
    # allowlist never blocks a rotation it could not have widened, nor
    # strands an installation away from home.
    consulted = not restore and not (built_in(target, home) and built_in(source, home))
    allowlist, entry = planned_allowlist(adapter, uid, target, home) if consulted else (None, None)
    if not restore and not built_in(source, home) and allowlist_entry(allowlist, source) is None:
        raise Refused('The installation serves ' + source + ', which is outside the rotation allowlist of ' + home)
    if not built_in(target, home) and entry is None:
        raise AllowlistRefused(NOT_ALLOWLISTED, 'Target ' + target + ' is outside the rotation allowlist: the home '
                               'repository ' + home + ', ' + home.split('/')[0] + '/' + EVAL_PREFIX + '* or an entry '
                               'added with ./install.sh repository allowlist --add')
    if target == source:
        raise Refused('The installation already serves ' + target)
    # A built-in reference home has no project manifest to return to
    # (project_install.REFERENCES): rotating away would strand the
    # installation on the evaluation repository, so it is refused up front.
    if home.lower() in project_install.REFERENCES:
        raise Refused('Repository rotation is refused for a built-in reference installation (' + home + '): it has no '
                      'project manifest to rotate back to')
    restored = None
    if restore:
        account = check_account(adapter, uid, target, source)
        restored, binding = restore_checks(adapter, home, uid, live, account)
        require_home_cursor(adapter, home, binding['intake']['configJSON'])
        manifest_path = restore_manifest_path(adapter.state, home)
        with tempfile.TemporaryDirectory() as scratch:
            candidate = Path(scratch) / 'home.project.json'
            candidate.write_text(binding['project']['manifestJSON'])
            try:
                manifest = project_install.load(candidate, target)
            except ValueError as error:
                raise Refused('The recorded home manifest is not a valid project manifest: ' + str(error)) from None
            # The variant reads the manifest file: the candidate stands in
            # for the path phase 1 writes (--project-manifest is compared
            # without its path).
            document, variant = adapter.variant(target, candidate.resolve(), home)
    else:
        try:
            manifest = project_install.load(manifest_path, target)
        except ValueError as error:
            raise Refused(str(error)) from None
    if not allowed(target, home, allowlist, manifest_digest(manifest)):
        raise AllowlistRefused(ALLOWLIST_MANIFEST_DIFFERS, 'The project manifest of ' + target + ' is not the one its '
                               'allowlist entry pins (' + entry['manifestSHA256'][:16] + '); add it again with this '
                               'manifest')
    # Phase 0 writes the (filled) manifest to the state as write_state renders
    # it, and loads it back under project_install.MAX_BYTES: refused here,
    # before any intent exists (64 bytes leave room for the ruleset ID).
    if len(json.dumps(manifest, sort_keys=True, indent=2).encode()) + 1 + 64 > project_install.MAX_BYTES:
        raise Refused('The target manifest is too large for the installer state copy (over 16 KiB once rendered); '
                      'shorten it')
    if target == home and adapter.options.get('--delivery') and not project_install.has_delivery(manifest):
        raise Refused('Delivery is enabled but the target manifest has no delivery section')
    reader = source_reader_repository(adapter, uid)
    if reader is not None and reader != target:
        raise Refused('The source read credential Secret ' + SOURCE_READER + ' belongs to another repository; replace '
                      'it with one for ' + target + ' (or remove it) before rotating')
    # The target's delivery grant (#1757 S3), offered to the variant only for
    # the live environment: a target shares the environment namespace.
    grant = None
    if not restore and target != home and entry is not None and entry.get('delivery') is not None:
        if entry['delivery'].get('environment') == live['policy'].get('environment'):
            grant = entry['delivery']
    if not restore:
        account = check_account(adapter, uid, target, source)
        document, variant = adapter.variant(target, Path(manifest_path).resolve(), home,
                                            **({'delivery_grant': grant} if grant is not None else {}))
    delivered = any(variant.options.get(flag) not in (None, False) for flag in install_rotation.DELIVERY_FLAGS)
    delivery_grant = planned_delivery_grant(entry if target != home else None, grant, delivered, manifest)
    if target != home and delivered and (delivery_grant is None or delivery_grant['state'] != 'kept'):
        raise Refused('Delivery settings never cross repositories without a matching allowlist delivery grant')
    if delivery_grant is not None and delivery_grant['state'] == 'kept':
        refuse_delivery_scope(adapter.platform, variant.options, manifest, grant['environment'])
        refuse_delivery_collisions(adapter, uid, manifest, target, home)
    # Before any effect (#1689): what phase 4's installer run would refuse
    # after phase 3 re-scoped the credentials.
    require_immutable_kept(adapter, variant.options)
    ruleset = existing_ruleset(manifest) if _merge(variant.options) else None
    # Last of the read-only checks, at --plan and again at --confirm before
    # the intent exists: the drain's inspection must work (#1686).
    probe_quiescence(adapter, source)
    plan_ = {'version': VERSION, 'platform': adapter.platform, 'cluster': adapter.cluster, 'clusterUID': uid,
            'configurationSHA256': adapter.configuration, 'home': home, 'target': target,
            'source': {'repository': source, 'policySHA256': text_digest(live['policyJSON']),
                       'projectSHA256': live['policy'].get('projectSHA256', '')},
            'manifest': {'path': str(Path(manifest_path).resolve()), 'sha256': manifest_digest(manifest)},
            'ruleset': ({'action': 'adopt', 'id': ruleset} if ruleset else {'action': 'create'}) if _merge(variant.options)
            else {'action': 'none'},
            'account': account,
            # The manifest flag names the plan's manifest path (a restore's
            # variant read a temporary copy): the --confirm token is stable.
            'variant': {'options': {flag: (str(Path(manifest_path).resolve()) if flag == '--project-manifest' else
                                           plain(value)) for flag, value in sorted(variant.options.items())},
                        'dropped': sorted(variant.dropped), 'extra': list(adapter.extra)},
            'delivery': ('kept' if variant.options.get('--delivery') else
                         'dropped' if adapter.options.get('--delivery') else 'off'),
            'residual': residual(variant.dropped),
            'drain': {'parkAwaitingMerge': park, 'timeoutSeconds': timeout},
            'restore': restored,
            # The allowlist the target was admitted by (#1757): phases 0 and 3
            # refuse once its head changes.
            'allowlist': (None if allowlist is None else
                          {'revision': allowlist['revision'], 'digest': allowlist['digest'], 'entry': entry}),
            'phases': list(FROM_HOME_PHASES if source == home else PHASES)}
    if delivery_grant is not None:
        # The target's delivery grant (#1757 S3): kept, or not applied and
        # why. Absent without one, so that plan (and its --confirm token) is
        # byte for byte the pre-S3 plan.
        plan_['deliveryGrant'] = delivery_grant
    return plan_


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


def planned_variant(intent):
    """The variant options (plain, without --project-manifest) and dropped
    flags the intent's plan names, with its #1689 correction applied."""
    plan_ = intent['plan']
    options = {flag: value for flag, value in plan_['variant']['options'].items() if flag != '--project-manifest'}
    dropped = list(plan_['variant']['dropped'])
    correction = intent.get('variantCorrection')
    if correction:
        options.update(correction['restored'])
        dropped = [flag for flag in dropped if flag not in correction['undropped']]
    return options, sorted(dropped)


def same_variant(variant, intent):
    """Whether a derived variant is the one the intent planned."""
    options, dropped = planned_variant(intent)
    return ({flag: plain(value) for flag, value in variant.options.items() if flag != '--project-manifest'} == options
            and sorted(variant.dropped) == dropped)


# Plans written before #1689 dropped the generator tool budget for a target
# whose manifest declares no tekton.tools; the installer refuses that in
# phase 4, after phase 3 re-scoped the credentials (the live I6 rotation
# stopped at identities). Such an intent resumes with its own token: an
# interrupted rotation is never re-planned, so its plan and planDigest stay
# as confirmed. Only its variant is corrected, once and checked: every
# immutable option the plan dropped is restored with the configuration's
# value (the configuration digest is the plan's, checked by rotate), nothing
# else may differ, and the correction is recorded in the intent
# (variantCorrection). A new rotation of the same inputs plans a different
# digest under the fixed derivation, so it is planned again with --plan.
VARIANT_CORRECTION_ISSUE = 1689


def recheck_validated_variant(adapter, intent):
    """Before a resumed rotation runs another phase, while its installer run
    is still to come (phase 0 done, phase 5 not): the variant derived again
    from the validated manifest is still the plan's, and the live
    installation still holds what it selects (require_immutable_kept). A
    model upstream document edited during the pause is refused here, before
    phase 3 re-scopes the credentials or phase 4 runs the installer. Writes
    nothing. Once the installer run completed, no later phase runs the
    installer again, so the check would only strand an applied rotation.
    correct_dropped_immutables makes the same checks for a corrected intent."""
    plan_ = intent['plan']
    validated = intent['completed'].get('validate')
    if validated is None or intent['phase'] == DONE or 'upgrade' in intent['completed']:
        return
    manifest = project_install.load(validated['manifestPath'], plan_['target'])
    if manifest_digest(manifest) != validated['manifestSHA256']:
        raise Refused('The validated target manifest changed since phase 0')
    recheck_delivery_grant(adapter, plan_, 'resume')
    _, variant = adapter.variant(plan_['target'], Path(validated['manifestPath']), plan_['home'], **grant_arguments(plan_))
    if not same_variant(variant, intent):
        raise Refused('The rotation variant changed since the plan')
    require_immutable_kept(adapter, variant.options)


def correct_dropped_immutables(adapter, intent):
    """Correct a pre-#1689 intent's variant before it resumes (above). With
    phase 0 done, the variant document is derived again from the validated
    manifest and must equal the corrected plan; it replaces the recorded one
    (deterministic, so a crash part-way is corrected again on the next
    resume) and the live installation is checked against it (Refused
    otherwise, before any later phase runs). Returns the correction, or None
    for an intent that dropped no immutable option."""
    plan_ = intent['plan']
    undropped = sorted(set(plan_['variant']['dropped']) & set(candidate_install.immutable_flags()))
    if not undropped:
        return None
    restored = {flag: plain(adapter.options[flag]) for flag in undropped if adapter.options.get(flag) is not None}
    recorded = intent.get('variantCorrection')
    correction = {'issue': VARIANT_CORRECTION_ISSUE, 'undropped': undropped, 'restored': restored}
    if recorded is not None and {key: recorded.get(key) for key in correction} != correction:
        raise Refused('The rotation intent records another variant correction; resume it with the configuration it '
                      'was planned with')
    if recorded is not None and 'previousVariantSHA256' in recorded:
        correction['previousVariantSHA256'] = recorded['previousVariantSHA256']
    intent['variantCorrection'] = correction
    validated = intent['completed'].get('validate')
    if validated is not None and intent['phase'] != DONE:
        manifest = project_install.load(validated['manifestPath'], plan_['target'])
        if manifest_digest(manifest) != validated['manifestSHA256']:
            raise Refused('The validated target manifest changed since phase 0')
        document, variant = adapter.variant(plan_['target'], Path(validated['manifestPath']), plan_['home'],
                                            **grant_arguments(plan_))
        if not same_variant(variant, intent):
            raise Refused('The corrected rotation variant differs from the plan beyond the immutable options it '
                          'restores')
        require_immutable_kept(adapter, variant.options)
        correction.setdefault('previousVariantSHA256', validated['variantSHA256'])
        write_state(Path(validated['variantPath']), document)
        validated['variantSHA256'] = digest(document)
    save(adapter, intent)
    print('repository rotate: the plan dropped ' + ', '.join(undropped) + ', which the installer keeps immutable; '
          'resuming with ' + (', '.join(sorted(restored)) or 'none of them') + ' kept as configured (#1689)',
          file=sys.stderr, flush=True)
    return correction


def phase_validate(adapter, intent, context):
    plan_ = intent['plan']
    target, home = plan_['target'], plan_['home']
    uid = cluster_uid(adapter)
    if uid != plan_['clusterUID']:
        raise Refused('Cluster identity changed since the plan')
    # Again before the first GitHub write (the ruleset here, the credentials
    # in phase 3), also on --resume: unbound since the plan is refused.
    refuse_unbound_cluster(read_resource(adapter, 'configmap', AUTHORITY), intent)
    if plan_.get('restore'):
        # The home manifest is the recorded one, written from the binding
        # the plan named (unchanged since).
        binding = recorded_binding(plan_['restore'])
        write_state(Path(plan_['manifest']['path']), json.loads(binding['project']['manifestJSON']))
    manifest = project_install.load(plan_['manifest']['path'], target)
    if manifest_digest(manifest) != plan_['manifest']['sha256']:
        raise Refused('The target manifest changed since the plan')
    recheck_allowlist(adapter, plan_, 'validate')
    recheck_delivery_grant(adapter, plan_, 'validate')
    reader = source_reader_repository(adapter, uid)
    if reader is not None and reader != target:
        raise Refused('The source read credential Secret ' + SOURCE_READER + ' belongs to another repository')
    check_account(adapter, uid, target, plan_['source']['repository'])
    # The home is still the planned one; the v1 record is written only while
    # the database records no home, else only the v2 cache (#1757 S8b, H5).
    import install_repository_home
    install_repository_home.require_home(adapter, home)
    return validated_target(adapter, intent, manifest)


def validated_target(adapter, intent, manifest):
    """Phase 0's last step, a rotation's and a connect's (#1757 S7c): the
    target's merge rule reconciled (when the plan merges), the filled
    manifest written by its digest, and the variant derived again from it,
    equal to the plan's, written for the installer run."""
    plan_ = intent['plan']
    target, home = plan_['target'], plan_['home']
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
    # Named by its digest: a later rotation to the same target writes its
    # own copy, so an archived rotation's validated manifest (the delivery
    # collision history reads it) is never overwritten.
    path = Path(adapter.state) / BINDINGS / 'manifests' / (binding_name(target) + '.' + manifest_digest(manifest)[:16]
                                                           + '.project.json')
    write_state(path, manifest)
    document, variant = adapter.variant(target, path, home, **grant_arguments(plan_))
    if not same_variant(variant, intent):
        raise Refused('The rotation variant changed since the plan')
    require_immutable_kept(adapter, variant.options)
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
                                    '--wait=legacy', '--timeout', '10m', '--history-max', str(install.HELM_HISTORY_MAX)],
                    capture_output=True)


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
               # The installed project manifest (public configuration): a
               # restore installs exactly this document again.
               'project': {'manifestSHA256': text_digest(project) if project else '', 'manifestJSON': project},
               'intake': {'configJSON': intake, 'configSHA256': text_digest(intake) if intake else ''},
               'mergeReceipt': receipt if isinstance(receipt, dict) and receipt.get('repository') == source else None,
               # References only: name, version, scope and account; never a value.
               'credentials': {name: {key: value for key, value in found.items()} for name, found in credentials.items()},
               'release': {'valuesSHA256': digest(values), 'intakePaused': values['runtime']['intakePaused']}}
    if disconnecting(intent):
        # Apart from the home binding a rotation recorded (#1757 S7c).
        path = disconnect_binding_path(adapter.state, source, intent['planDigest'])
    else:
        path = Path(adapter.state) / BINDINGS / (binding_name(source) + '.json')
    write_state(path, binding)
    return {'path': str(path), 'sha256': digest(binding), 'intakePaused': values['runtime']['intakePaused'],
            'credentialVersions': {name: found['resourceVersion'] for name, found in sorted(credentials.items())}}


UNBIND_CONTAINER = re.compile(r'ai-sdlc-unbind-[a-f0-9]{16}-[1-9][0-9]{0,3}')
UNBIND_LABEL = 'ai-sdlc.io/unbind'


def migrator(adapter, operation, payload, container=None):
    """One call of the pinned migrator with the database connection on
    private stdin. Its output is parsed, its stderr never shown: only the
    permanent identity refusal is told apart. container (unbind-repository
    only, #1770): the run's name, ai-sdlc-unbind-<plan digest 16>-<attempt>,
    labelled UNBIND_LABEL=<plan digest 16>, so a container that outlives its
    killed client can be found by identity."""
    if operation not in ('inspect-repository-quiescence', 'record-repository-connection', 'disconnect-repository',
                         'inspect-repository-binding', 'inspect-repository-allowlist', 'record-repository-allowlist',
                         'unbind-repository') + CONNECT_OPERATIONS + OFFLINE_OPERATIONS + HOME_OPERATIONS:
        raise Refused('Unsupported migrator operation')
    values = helm_values(adapter)
    image = str((values.get('image') or {}).get('repository', '')) + '@' + str((values.get('migrator') or {}).get('digest', ''))
    if not re.fullmatch(r'quay\.io/os-santiago/ai-sdlc@sha256:[a-f0-9]{64}', image) or adapter.provider not in ('podman', 'docker'):
        raise Refused('The release\'s pinned reviewed migrator image is required')
    if operation in OFFLINE_OPERATIONS:
        # No database: no network at all (#1757 S7c).
        if 'databaseURL' in payload:
            raise Refused('The migrator\'s offline operations take no database')
        network = 'none'
    else:
        parsed = urllib.parse.urlsplit(payload.get('databaseURL', ''))
        if parsed.scheme != 'postgresql' or parsed.hostname != '127.0.0.1':
            raise Refused('The migrator reaches only the forwarded database')
        network = 'host'
    identity = []
    if container is not None:
        if operation != 'unbind-repository' or not isinstance(container, str) or not UNBIND_CONTAINER.fullmatch(container):
            raise Refused('Invalid migrator container name')
        identity = ['--name', container, '--label', UNBIND_LABEL + '=' + container.split('-')[3]]
    argv = [adapter.provider, 'run', '--rm', '-i', '--network', network, '--read-only', '--cap-drop=ALL',
            '--security-opt=no-new-privileges', '--memory=256m', '--cpus=1', '--log-driver=none'] + identity + [
                image, operation]
    quiescence = operation == 'inspect-repository-quiescence'
    try:
        result = subprocess.run(argv, input=json.dumps(payload), capture_output=True, text=True, timeout=60, check=False)
    except (OSError, subprocess.TimeoutExpired):
        if quiescence:
            raise repository_drain.InspectionUnavailable('migrator-unavailable') from None
        raise ValueError('The migrator is unavailable for ' + operation) from None
    if result.returncode:
        if quiescence:
            # Only the reason class is read from stderr, never shown (#1686).
            reason = repository_drain.migrator_reason(result.stderr)
            if reason in repository_drain.PERMANENT_REASONS:
                raise repository_drain.InspectionDenied(reason)
            raise repository_drain.InspectionUnavailable(reason)
        if operation == 'disconnect-repository' and result.stderr.rstrip().endswith(': served'):
            raise Refused('The departing repository is still the one the installation serves; it is disconnected only '
                          'after the target connection is recorded')
        if operation == 'disconnect-repository' and result.stderr.rstrip().endswith(': busy'):
            raise Refused('The departing repository has work in flight again; drain it, then resume')
        if operation == 'unbind-repository':
            # Only the fixed suffix is read, never the rest of stderr.
            raise MigratorRefusal(next((suffix for suffix in ('not-frozen', 'not-bound', 'busy')
                                        if result.stderr.rstrip().endswith(': ' + suffix)), ''))
        if operation in CONNECT_OPERATIONS + OFFLINE_OPERATIONS + HOME_OPERATIONS:
            # The store's fixed refusal suffixes (#1757 S7a, S8a); only the
            # class is read from stderr, never shown.
            ending = result.stderr.rstrip()
            if ending.endswith('unknown migrator operation'):
                raise MigratorRefusal('unsupported')
            suffixes = HOME_SUFFIXES if operation in HOME_OPERATIONS else CONNECT_SUFFIXES
            raise MigratorRefusal(next((suffix for suffix in suffixes if ending.endswith(': ' + suffix)), ''))
        # The allowlist commands' fixed refusal suffixes (#1757); only the
        # class is read from stderr, never shown.
        if operation in ('inspect-repository-allowlist', 'record-repository-allowlist'):
            ending = result.stderr.rstrip()
            if ending.endswith('unknown migrator operation'):
                raise AllowlistUnsupported(operation)
            if ending.endswith(': invalid-chain'):
                raise AllowlistInvalid(operation)
            if operation == 'record-repository-allowlist' and ending.endswith(': stale-chain'):
                raise AllowlistStale(operation)
        raise ValueError('The migrator refused ' + operation)
    if len(result.stdout) > 65536:
        if quiescence:
            raise repository_drain.InspectionUnavailable('invalid-output')
        raise ValueError('The migrator output exceeds its bound')
    try:
        return json.loads(result.stdout)
    except ValueError:
        if quiescence:
            raise repository_drain.InspectionUnavailable('invalid-output') from None
        raise ValueError('The migrator output is invalid') from None


# The connect's migrator operations (#1757 S7a, S7c) and their fixed refusal
# suffixes; the offline ones run without a database (and without network).
CONNECT_OPERATIONS = ('register-connect-plan', 'abort-connect-plan', 'inspect-connect-plan', 'connect-repository',
                      'inspect-upgrade-migrations')
OFFLINE_OPERATIONS = ('policy-revision', 'binding-digests', 'describe-migrations')
CONNECT_SUFFIXES = ('not-unbound', 'other-active', 'plan-unknown', 'plan-aborted', 'plan-connected', 'plan-mismatch',
                    'unbound-changed', 'binding', 'not-allowed', 'not-frozen-variant', 'revoked', 'maintenance-identity',
                    HOME_PLAN_ACTIVE)
# The home operations (#1757 S8a, migrator repository_home.go) and their
# fixed refusal suffixes (homeRefusals), each a named reason (N5).
HOME_OPERATIONS = ('inspect-repository-home', 'record-home-genesis', 'register-home-plan', 'abort-home-plan',
                   'set-repository-home')
HOME_SUFFIXES = ('chain-exists', 'home-unverified', 'no-chain', 'already-home', 'evaluation-home', 'not-served',
                 'connect-plan-active', 'other-active', 'plan-unknown', 'plan-aborted', 'plan-done', 'plan-mismatch',
                 'home-changed', 'not-allowed', 'revoked', 'home-work')


def inspect_quiescence(adapter, repository_):
    """One read-only inspect-repository-quiescence report of repository_
    (decoded, not yet validated). Raises InspectionUnavailable or
    InspectionDenied with a reason class: a failure to forward the database
    (reading its connection, the port-forward, the Pod check around it) is
    port-forward-failed, told apart from the migrator's own refusals."""
    report, inner = None, None
    try:
        with adapter.database() as url:
            try:
                report = migrator(adapter, 'inspect-repository-quiescence', {'databaseURL': url, 'repository': repository_})
            except ValueError as failure:  # Refused and the reason classes included
                inner = failure
    except Refused:
        raise
    except Exception as failure:
        # The forward failed: before the migrator ran, or while closing (the
        # Pod changed under it). A migrator failure already recorded wins.
        # The kubectl error class (Forbidden, ...) is kept, never its text.
        if inner is None:
            raise repository_drain.InspectionUnavailable('port-forward-failed',
                                                         getattr(failure, 'failure', 'error')) from None
    if inner is not None:
        raise inner
    return report


def probe_quiescence(adapter, repository_):
    """The plan's read-only probe (#1686): one quiescence inspection of the
    departing repository, so an inspection that cannot work is refused
    before the plan is confirmed and before the drain pauses intake. Work in
    flight is fine here (the drain waits for it); only availability counts."""
    try:
        repository_drain.counts_of(inspect_quiescence(adapter, repository_), repository_)
    except repository_drain.InspectionUnavailable as failure:
        raise Refused('The quiescence inspection of ' + repository_ + ' is unavailable (' + failure.label + ': '
                      + repository_drain.REASONS[failure.reason] + '), so its drain could not finish; nothing was '
                      'paused or changed') from None
    except Refused:
        raise
    except ValueError:
        raise Refused('The quiescence inspection of ' + repository_ + ' returned an invalid report; nothing was paused '
                      'or changed') from None


# --- the operator allowlist (#1757) -----------------------------------------------

def allowlist_document(value):
    """value when it is an allowlist document (ai-sdlc.repository-allowlist/v1)
    as the store validates it (store.RepositoryAllowlist.Validate), else
    ValueError: the cluster UID, at most MAX_ALLOWLIST_ENTRIES entries sorted
    by repository (byte order) with no repository twice (case-insensitive),
    each an exact owner/name pinned to a manifest digest with a delivery
    grant or none."""
    if (not isinstance(value, dict) or set(value) != {'clusterUID', 'entries', 'version'}
            or value['version'] != ALLOWLIST_DOCUMENT_VERSION or not isinstance(value['clusterUID'], str)
            or not UUID.fullmatch(value['clusterUID']) or not isinstance(value['entries'], list)
            or len(value['entries']) > MAX_ALLOWLIST_ENTRIES):
        raise ValueError('invalid allowlist document')
    seen, previous = set(), None
    for entry in value['entries']:
        if (not isinstance(entry, dict) or set(entry) != {'delivery', 'manifestSHA256', 'repository'}
                or not isinstance(entry['repository'], str) or not ALLOWLIST_REPOSITORY.fullmatch(entry['repository'])
                or not isinstance(entry['manifestSHA256'], str) or not DIGEST.fullmatch(entry['manifestSHA256'])
                or entry['repository'].lower() in seen
                or (previous is not None and previous.encode() >= entry['repository'].encode())):
            raise ValueError('invalid allowlist entry')
        delivery = entry['delivery']
        if delivery is not None and (
                not isinstance(delivery, dict) or set(delivery) != {'environment', 'optionsSHA256'}
                or not isinstance(delivery['environment'], str) or not ALLOWLIST_ENVIRONMENT.fullmatch(delivery['environment'])
                or not isinstance(delivery['optionsSHA256'], str) or not DIGEST.fullmatch(delivery['optionsSHA256'])):
            raise ValueError('invalid allowlist delivery grant')
        seen.add(entry['repository'].lower())
        previous = entry['repository']
    if len(canonical(value)) > MAX_ALLOWLIST_DOCUMENT:
        raise ValueError('allowlist document exceeds its bound')
    return value


def read_allowlist(adapter, uid):
    """The operator allowlist, read-only, through the release's migrator
    (inspect-repository-allowlist, as the quiescence probe reads): {revision,
    digest, document}, the document None for an empty chain (the built-in
    default only). The migrator validates the whole chain; the head is
    validated again here (its digest is the SHA-256 of its canonical JSON)
    and must name this cluster. Raises AllowlistUnsupported for a migrator
    that predates the command, AllowlistRefused otherwise."""
    try:
        with adapter.database() as url:
            report = migrator(adapter, 'inspect-repository-allowlist', {'databaseURL': url})
    except AllowlistUnsupported:
        raise
    except AllowlistInvalid:
        raise AllowlistRefused(ALLOWLIST_UNREADABLE, 'The recorded repository allowlist does not validate (its hash chain '
                               'is broken: tamper evidence); nothing was changed') from None
    except Refused:
        raise
    except Exception:  # the forward, the migrator or its output; never its text
        raise AllowlistRefused(ALLOWLIST_UNREADABLE, 'The repository allowlist could not be read; nothing was '
                               'changed') from None
    try:
        if (not isinstance(report, dict) or report.get('version') != ALLOWLIST_INSPECTION_VERSION
                or type(report.get('revisions')) is not int or report['revisions'] < 0
                or not isinstance(report.get('headDigest'), str) or not DIGEST.fullmatch(report['headDigest'])
                or not isinstance(report.get('history'), list)):
            raise ValueError('invalid report')
        document = report.get('document')
        if document is None:
            if report['revisions'] != 0 or report['headDigest'] != ALLOWLIST_GENESIS:
                raise ValueError('invalid empty chain')
        elif report['revisions'] < 1 or digest(allowlist_document(document)) != report['headDigest']:
            raise ValueError('invalid head')
    except ValueError:
        raise AllowlistRefused(ALLOWLIST_UNREADABLE, 'The repository allowlist inspection returned an invalid report; '
                               'nothing was changed') from None
    if document is not None and document['clusterUID'] != uid:
        raise AllowlistRefused(ALLOWLIST_OTHER_CLUSTER, 'The repository allowlist names another cluster ('
                               + document['clusterUID'] + ') than this installation\'s; it is not used here')
    return {'revision': report['revisions'], 'digest': report['headDigest'], 'document': document}


def planned_allowlist(adapter, uid, target, home):
    """The plan's allowlist and the target's entry (None for a built-in
    target), for a rotation whose source or target is outside the built-in
    default: it needs a readable allowlist, so a migrator that predates the
    allowlist is refused (allowlist-unreadable)."""
    try:
        allowlist = read_allowlist(adapter, uid)
    except AllowlistUnsupported:
        raise AllowlistRefused(ALLOWLIST_UNREADABLE, 'The release\'s migrator predates the repository allowlist, so '
                               'this rotation cannot be checked against it; upgrade the runtime first') from None
    entry = None if built_in(target, home) else allowlist_entry(allowlist, target)
    return allowlist, entry


def recheck_allowlist(adapter, plan_, phase):
    """Phases 0 and 3 (#1757): the allowlist the plan was confirmed against is
    still the recorded head (its digest: recording the planned document again
    restores it), and the entry the plan admitted the target by is in it as
    recorded (the intent is local state: an entry written into it is not
    the database's). A plan without an allowlist record (written before
    #1757, or between built-in repositories: nothing it admits) is not
    checked."""
    planned = plan_.get('allowlist')
    if planned is None:
        return
    try:
        current = read_allowlist(adapter, plan_['clusterUID'])
    except AllowlistUnsupported:
        raise AllowlistRefused(ALLOWLIST_UNREADABLE, 'The repository allowlist is no longer readable in phase '
                               + phase) from None
    if current['digest'] != planned['digest']:
        raise AllowlistRefused(ALLOWLIST_CHANGED, 'The repository allowlist changed since the plan (revision %d, now '
                               '%d); record the planned allowlist again to resume, or abandon the rotation'
                               % (planned['revision'], current['revision']))
    require_recorded_entry(current, planned.get('entry'), phase)


def require_recorded_entry(allowlist, entry, phase):
    """The entry (grant included) is in the recorded allowlist document, as
    it is: a plan's entry is local state, the database chain is the record."""
    if entry is None:
        return
    entries = ((allowlist.get('document') or {}).get('entries') or []) if isinstance(allowlist, dict) else []
    if entry not in entries:
        raise AllowlistRefused(ALLOWLIST_CHANGED, 'The allowlist entry of ' + str(entry.get('repository'))
                               + ' the rotation names is not the recorded one (phase ' + phase + '); it is not '
                               'used')


def planned_delivery_grant(entry, offered, delivered, manifest):
    """The plan's record of a non-home target's delivery grant (#1757 S3):
    None when the target has none (delivery dropped as before), else
    {state, reason, environment, optionsSHA256}: kept when the variant kept
    the delivery options under it, otherwise not applied, with the first
    condition that failed (the delivery options are then dropped)."""
    if entry is None or entry.get('delivery') is None:
        return None
    grant = entry['delivery']
    record = {'environment': grant.get('environment'), 'optionsSHA256': grant.get('optionsSHA256')}
    if delivered and offered is not None:
        return dict(record, state='kept', reason=None)
    if offered is None:
        reason = GRANT_ENVIRONMENT_DIFFERS
    elif not project_install.has_delivery(manifest):
        reason = GRANT_NO_DELIVERY_SECTION
    else:
        reason = GRANT_OPTIONS_DIFFER
    return dict(record, state='not-applied', reason=reason)


def kept_delivery_grant(plan_):
    """The grant a plan kept a non-home target's delivery under, or None.
    The grant is the plan's allowlist entry's (deliveryGrant only says it was
    applied): a deliveryGrant that disagrees with the entry, names the home
    or another repository is refused, never trusted."""
    granted = plan_.get('deliveryGrant') if isinstance(plan_, dict) else None
    if not isinstance(granted, dict) or granted.get('state') != 'kept':
        return None
    entry = (plan_.get('allowlist') or {}).get('entry')
    grant = entry.get('delivery') if isinstance(entry, dict) else None
    target = str(plan_.get('target', ''))
    if (not isinstance(grant, dict) or target.lower() == str(plan_.get('home', '')).lower()
            or not isinstance(entry.get('repository'), str) or entry['repository'].lower() != target.lower()
            or (granted.get('environment'), granted.get('optionsSHA256'))
            != (grant.get('environment'), grant.get('optionsSHA256'))):
        raise AllowlistRefused(DELIVERY_GRANT_DIFFERS, 'The rotation\'s delivery grant is not the one its allowlist '
                               'entry records; it is not used')
    return {'environment': grant['environment'], 'optionsSHA256': grant['optionsSHA256']}


def grant_arguments(plan_):
    """adapter.variant's keyword for the plan's kept grant (none otherwise,
    so a plan without one derives the pre-S3 variant)."""
    grant = kept_delivery_grant(plan_)
    return {'delivery_grant': grant} if grant is not None else {}


def delivery_modules(manifest):
    """{module names}, {deployment names}, {node ports} of a project
    manifest's delivery modules (empty without a delivery section). A module
    name is its image repository (registry/<name>), a Deployment what its
    rollout patches, a NodePort what its production Service exposes."""
    delivery = manifest.get('delivery') if isinstance(manifest, dict) else None
    modules = [module for module in ((delivery.get('modules') if isinstance(delivery, dict) else None) or [])
               if isinstance(module, dict)]
    names = {module['name'] for module in modules if isinstance(module.get('name'), str)}
    deployments = {module['deployment'] for module in modules if isinstance(module.get('deployment'), str)}
    ports = {module['nodePort'] for module in modules if type(module.get('nodePort')) is int and module['nodePort'] != 0}
    return names, deployments, ports


def delivered_manifests(adapter, uid, home, previous=()):
    """(repository, manifest) of every repository whose production may run
    in the shared environment namespace: the installed manifest, the
    recorded home binding's (when home is not installed), the recorded
    binding of each previous home a set-home leaves (when one was recorded:
    a genesis home that never rotated away has none), every earlier home's
    binding a set-home moved to BINDINGS/epoch-<e>/ (#1757 S8b: those
    homes' production keeps running too; one of another, recreated
    cluster is skipped, its production does not run here; a previous
    home's binding a rotation recorded and nobody moved aside, missing,
    is refused) and the validated manifest of every finished rotation
    that kept a delivery grant (its Deployments keep running after it
    rotated away; an abandoned one, archived apart, installed nothing). A record that cannot be verified is refused: the
    set is never silently smaller."""
    found = []
    installed = (helm_values(adapter).get('project') or {}).get('manifestJSON', '')
    try:
        document = json.loads(installed) if installed else {}
    except ValueError:
        raise AllowlistRefused(DELIVERY_COLLISION, 'The installed project manifest cannot be read to check delivery '
                               'collisions') from None
    installed_repository = str((document or {}).get('repository', '')).lower()
    found.append((installed_repository, document))
    if installed_repository != home.lower():
        _, binding, _ = home_binding(adapter, home, uid, running=True)
        found.append((home.lower(), json.loads(binding['project']['manifestJSON'])))
    for left in previous:
        if left.lower() in (installed_repository, home.lower()):
            continue
        path = binding_path(adapter.state, left)
        if path.exists():
            _, binding, _ = home_binding(adapter, left, uid, running=True)
            found.append((left.lower(), json.loads(binding['project']['manifestJSON'])))
        elif not any((Path(adapter.state) / BINDINGS).glob('epoch-*/' + path.name)) and any(
                record_kind(record) == 'rotation' and record['plan'].get('source', {}).get('repository') == left
                and (record.get('completed') or {}).get('snapshot', {}).get('path') == str(path)
                for record in strict_history(adapter.state)):
            # Recorded, and not moved aside by a set-home (the epoch loop
            # below reads a moved one): lost.
            raise AllowlistRefused(DELIVERY_COLLISION, 'The binding a rotation recorded for the previous home ' + left
                                   + ' is missing; its production cannot be checked for delivery collisions')
    for path in sorted((Path(adapter.state) / BINDINGS).glob('epoch-*/*.json')):
        name = path.parent.name + '/' + path.name
        try:
            moved = read_state(path)
            if not isinstance(moved, dict) or moved.get('version') != BINDING_VERSION \
                    or not isinstance(moved.get('clusterUID'), str) or not moved['clusterUID']:
                raise ValueError('not a binding')
            if moved['clusterUID'] != uid:
                # Another (recreated) cluster's: its production does not
                # run here, as a served record of another cluster is stale.
                continue
            # Its content is the one a rotation recorded (the snapshot's
            # digest; the move keeps the bytes), and its manifest is the
            # one the binding digests: an edited file is never read.
            sha = digest(moved)
            if text_digest(moved['project']['manifestJSON']) != moved['project']['manifestSHA256'] or not any(
                    record_kind(record) == 'rotation'
                    and str(record['plan'].get('source', {}).get('repository', '')).lower()
                    == str(moved['repository']).lower()
                    and (record.get('completed') or {}).get('snapshot', {}).get('sha256') == sha
                    for record in strict_history(adapter.state)):
                raise ValueError('not the binding a rotation recorded')
            found.append((str(moved['repository']).lower(), json.loads(moved['project']['manifestJSON'])))
        except (Refused, KeyError, TypeError, ValueError, OSError):
            raise AllowlistRefused(DELIVERY_COLLISION, 'An earlier home\'s binding (' + name + ') cannot be read or is '
                                   'not the one a rotation recorded, to check delivery collisions') from None
    for record in strict_history(adapter.state):
        plan_ = record['plan']
        if not isinstance(plan_.get('deliveryGrant'), dict) or plan_['deliveryGrant'].get('state') != 'kept':
            continue
        validated = (record.get('completed') or {}).get('validate') or {}
        try:
            manifest = project_install.load(validated['manifestPath'], plan_['target'])
            if manifest_digest(manifest) != validated['manifestSHA256']:
                raise ValueError('changed')
        except (KeyError, TypeError, ValueError, OSError):
            raise AllowlistRefused(DELIVERY_COLLISION, 'The manifest of an earlier granted delivery ('
                                   + str(plan_.get('target')) + ') cannot be verified to check delivery '
                                   'collisions') from None
        found.append((str(plan_['target']).lower(), manifest))
    return found


def strict_history(state):
    """Every archived rotation record, refused (never skipped, as archived()
    does) when one is not a record: the collision history is never silently
    smaller."""
    directory = Path(state) / HISTORY
    records = []
    if directory.is_dir():
        for path in sorted(directory.glob('*.json')):
            try:
                record = read_state(path)
            except Refused:
                record = None
            try:
                record_kind(record)
            except Refused:
                record = None
            if not isinstance(record, dict) or not isinstance(record.get('plan'), dict):
                raise AllowlistRefused(DELIVERY_COLLISION, 'The archived rotation record ' + path.name + ' cannot be read '
                                       'to check delivery collisions; if it is not a rotation record, move it out of '
                                       + str(directory) + ' and retry')
            records.append(record)
    return records


def refuse_delivery_scope(platform, options, manifest, environment):
    """The target's delivery section installs with the kept delivery options:
    the registry they select on this platform, and the environment namespace,
    are the ones the manifest names (what install.py refuses in phase 4, after
    phase 3 re-scoped the credentials, is refused before any effect)."""
    import delivery_registry
    try:
        selection = delivery_registry.select(
            options.get('--delivery-registry'), platform, environment, host=options.get('--delivery-registry-host'),
            push_secret=options.get('--delivery-registry-push-secret'),
            insecure=bool(options.get('--delivery-registry-insecure')),
            egress_cidrs=options.get('--delivery-registry-egress-cidr'))
        project_install.delivery_scope(manifest, environment, selection['registry'])
    except ValueError as error:
        raise AllowlistRefused(DELIVERY_SCOPE_INVALID, 'The target\'s delivery cannot be installed with the delivery '
                               'options its grant keeps: ' + str(error)) from None


def refuse_delivery_collisions(adapter, uid, manifest, target, home, previous=()):
    """A non-home target that delivers shares the environment namespace with
    every production delivered there (delivered_manifests, its own earlier
    deliveries excepted): its modules must name no module (image
    repository), Deployment or NodePort theirs do, or its delivery would
    push over another repository's image, roll another repository's
    production Deployment to its own image, or collide on a node port."""
    names, deployments, ports = delivery_modules(manifest)
    for name, other in delivered_manifests(adapter, uid, home, previous):
        if name == target.lower():
            continue
        taken_names, taken_deployments, taken_ports = delivery_modules(other)
        for kind, clash in (('module', sorted(names & taken_names)), ('Deployment', sorted(deployments & taken_deployments)),
                            ('NodePort', sorted(map(str, ports & taken_ports)))):
            if clash:
                raise AllowlistRefused(DELIVERY_COLLISION, 'The delivery modules of the target name the ' + kind + ' '
                                       + ', '.join(clash) + ' that ' + name + ' delivers in the shared environment '
                                       'namespace; choose another in the target manifest')


def delivery_options_of(options, grant, phase, target, contents=None):
    """The configuration's delivery options digest is the grant's, with every
    file an option names read again (an unreadable file is refused), or
    hashed from contents, the bytes the caller read and uses."""
    try:
        current = install_rotation.delivery_options_digest(options, contents)
    except ValueError:
        raise AllowlistRefused(DELIVERY_GRANT_DIFFERS, 'A delivery option file cannot be read (phase ' + phase
                               + '); the allowlist grant of ' + target + ' cannot be checked') from None
    if current != grant['optionsSHA256']:
        raise AllowlistRefused(DELIVERY_GRANT_DIFFERS, 'The delivery options changed since the plan (phase ' + phase
                               + '): they are no longer the ones the allowlist grant of ' + target
                               + ' records; restore them, or abandon the rotation')


def verify_delivery_grant(adapter, uid, plan_, options, manifest, phase, contents=None):
    """Everything a kept grant rests on, again (#1757 S3): the plan's grant
    is its entry's, the options digest is the grant's, the entry is in the
    recorded allowlist chain (read now), and the target's modules collide
    with no production in the shared namespace. Nothing for a plan that
    kept none."""
    grant = kept_delivery_grant(plan_)
    if grant is None:
        return
    delivery_options_of(options, grant, phase, plan_['target'], contents)
    refuse_delivery_scope(plan_.get('platform', 'kind'), options, manifest, grant['environment'])
    try:
        current = read_allowlist(adapter, uid)
    except AllowlistUnsupported:
        raise AllowlistRefused(ALLOWLIST_UNREADABLE, 'The repository allowlist is not readable (phase ' + phase
                               + '); the delivery grant cannot be checked') from None
    require_recorded_entry(current, plan_['allowlist']['entry'], phase)
    refuse_delivery_collisions(adapter, uid, manifest, plan_['target'], plan_['home'])


def delivery_arguments(args):
    """{flag: value} of an install.py run's delivery options
    (install_rotation.DELIVERY_FLAGS), as argparse holds them."""
    return {flag: getattr(args, flag[2:].replace('-', '_'), None) for flag in install_rotation.DELIVERY_FLAGS}


def granting_plan(state, args, rotation_):
    """The plan whose kept grant must admit this installer run's delivery:
    the running rotation's, else the newest finished rotation's when it left
    this cluster serving the run's repository; None when there is none."""
    if rotation_ is not None:
        return rotation_.intent['plan']
    records = [record for record in archived(state) if record.get('phase') == DONE]
    if records and str((records[-1].get('plan') or {}).get('target', '')).lower() == str(args.repository).lower():
        return records[-1]['plan']
    return None


def current_epoch(records):
    """The archived records since the newest finished set-home (#1757 S8b),
    which moved the home: earlier records name the home they ran under."""
    kinds = [record_kind(record) for record in records]
    if 'set-home' not in kinds:
        return records
    return records[len(kinds) - 1 - kinds[::-1].index('set-home'):]


def delivery_gate(state, args, rotation_=None, reader=None, uid=None, contents=None, authority=None):
    """install.py local's delivery gate (#1757 S3): delivery for a repository
    other than the recorded home only under a kept allowlist grant, in a
    rotation's installer run or in a plain run after it. Offline (reader
    None, from local_gate before any effect): the plan's grant is its
    entry's and the run's delivery options digest is the grant's. With the
    cluster (reader, before any apply): the entry is in the recorded chain
    and the target's modules collide with no production in the shared
    namespace."""
    if getattr(args, 'command', None) != 'local' or not getattr(args, 'delivery', False):
        return
    if rotation_ is not None and getattr(rotation_, 'set_home', False):
        # A set-home's run (#1757 S8b) installs its target as the home: the
        # home-only options are the new home's (refuse_delivery_collisions
        # checked the shared namespace at its plan).
        return
    home = recorded_home(state)
    if reader is not None and (home is not None or read_state(Path(state) / INTENT) is not None
                               or (Path(state) / HISTORY).exists() or authority is not None):
        # With the cluster, once this state records a home or a rotation:
        # the database's head when a home chain exists, compared with the
        # local cache (#1757 S8b, H2); also once a runtime is installed
        # (authority, the ConfigMap install.py read), even with the local
        # files lost. Only a first deployment (no runtime, no record, no
        # rotation) serves its configured repository without a database
        # read: no database exists yet.
        import install_repository_home
        resolved = install_repository_home.resolve(reader)
        if resolved.chain == install_repository_home.PRESENT:
            home = resolved.repository
    if home is None:
        # Before the first rotation the served repository is the home; once
        # one ran, a missing home record is refused, never read as "home".
        if read_state(Path(state) / INTENT) is not None or (Path(state) / HISTORY).exists():
            raise AllowlistRefused(DELIVERY_NOT_GRANTED, 'The home repository record is missing although a rotation ran; '
                                   'delivery cannot be admitted until it is restored')
        return
    if any(str(record['plan'].get('home', home)).lower() != home.lower() for record in current_epoch(archived(state))):
        raise AllowlistRefused(DELIVERY_NOT_GRANTED, 'The home repository record is not the home the archived rotations '
                               'name; delivery cannot be admitted')
    if not getattr(args, 'repository', None) or repository(args.repository) == home:
        return
    target = repository(args.repository)
    plan_ = granting_plan(state, args, rotation_)
    grant = kept_delivery_grant(plan_) if plan_ is not None else None
    if grant is None or str(plan_.get('target', '')).lower() != target:
        raise AllowlistRefused(DELIVERY_NOT_GRANTED, 'Delivery for ' + target + ', which is not the home repository '
                               + home + ', needs the allowlist delivery grant a repository rotation kept; none '
                               'admits this run')
    options = delivery_arguments(args)
    if reader is None:
        delivery_options_of(options, grant, 'installer', target, contents)
        return
    manifest = project_install.load(args.project_manifest, target)
    verify_delivery_grant(reader, uid, plan_, options, manifest, 'installer', contents)


def recheck_delivery_grant(adapter, plan_, phase):
    """Before a phase that acts on a kept grant (validate, every resume,
    before the credentials are re-scoped and before the installer runs):
    verify_delivery_grant against the validated manifest (the plan's before
    phase 0 wrote it)."""
    if kept_delivery_grant(plan_) is None:
        return
    validated = None
    intent = read_intent(adapter.state)
    if intent is not None and intent.get('planDigest') and intent.get('plan', {}).get('target') == plan_['target']:
        validated = (intent.get('completed') or {}).get('validate')
    path = validated['manifestPath'] if validated else plan_['manifest']['path']
    manifest = project_install.load(path, plan_['target'])
    verify_delivery_grant(adapter, plan_['clusterUID'], plan_, adapter.options, manifest, phase)


def phase_drain(adapter, intent, context):
    plan_ = intent['plan']
    source = plan_['source']['repository']

    def inspect():
        return inspect_quiescence(adapter, source)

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
    # Before the credentials move to the target (#1757).
    recheck_allowlist(adapter, plan_, 'credentials')
    recheck_delivery_grant(adapter, plan_, 'credentials')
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
    # The installer reads the delivery option files now: still the grant's.
    recheck_delivery_grant(adapter, intent['plan'], 'upgrade')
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


def phase_disconnect(adapter, intent, context):
    """The departing repository (never the home one) is disconnected once the
    target's connection is recorded: its remaining work ends terminally and
    the disconnect is recorded (store.DisconnectRepository, as the
    maintenance identity). Its binding is the one phase 1 recorded."""
    plan_ = intent['plan']
    departing = plan_['source']['repository']
    if departing == plan_['home']:
        raise Refused('The home repository is never disconnected')
    snapshot = intent['completed']['snapshot']
    binding = read_state(snapshot['path'])
    if not isinstance(binding, dict) or digest(binding) != snapshot['sha256'] or binding.get('repository') != departing:
        raise Refused('The departing repository\'s recorded binding changed since phase 1')
    with adapter.database() as url:
        report = migrator(adapter, 'disconnect-repository', {
            'databaseURL': url, 'policyJSON': binding['authority']['policyJSON'],
            'intakeConfigJSON': binding['intake']['configJSON'], 'actor': ACTOR,
            'reason': 'repository rotate ' + departing + ' -> ' + plan_['target'] + ' plan ' + intent['planDigest'][:16]})
    counts = ('workItems', 'executions', 'strandings', 'staleIntents')
    if (not isinstance(report, dict) or report.get('version') != DISCONNECT_VERSION or report.get('state') != 'disconnected'
            or report.get('repository') != departing
            or report.get('projectSHA256') != binding['authority']['projectSHA256']
            or not all(type(report.get(key)) is int and report[key] >= 0 for key in counts)):
        raise Refused('The departing repository\'s disconnect was not recorded')
    return {'repository': departing, **{key: report[key] for key in counts}}


def inspect_binding(adapter, repository_, intake_json):
    with adapter.database() as url:
        report = migrator(adapter, 'inspect-repository-binding',
                          {'databaseURL': url, 'repository': repository_, 'intakeConfigJSON': intake_json})
    if (not isinstance(report, dict) or report.get('version') != BINDING_INSPECTION_VERSION
            or report.get('repository') != repository_ or not isinstance(report.get('stranded'), dict)
            or not isinstance(report.get('cursor'), dict) or not isinstance(report.get('connections'), list)):
        raise Refused('The repository binding inspection is unreadable')
    return report


CURSOR_MISSING = ('The home repository\'s intake cursor for the restored configuration is missing: its intake would '
                  'start over (and could admit old issues again); intake stays paused')


def require_home_cursor(adapter, home, intake_json, pause=False):
    """The home intake cursor for this configuration exists, so intake
    resumes from it instead of rescanning the repository. pause: when it is
    missing, pause intake first (verify: intake may already run, after an
    earlier verify or on resume); the plan only reads."""
    if inspect_binding(adapter, home, intake_json)['cursor'].get('present') is not True:
        if pause:
            pause_intake(adapter)
        raise Refused(CURSOR_MISSING)


def pause_intake(adapter):
    values = helm_values(adapter)
    if values['runtime']['intakePaused'] is not True:
        values['runtime']['intakePaused'] = True
        apply_values(adapter, values)


def restored_home(adapter, intent, context):
    """A restore's last check, once intake runs again: the home repository's
    intake cursor for the restored configuration exists (the intake resumes
    from it, not from the start), and its configuration strandings clear
    (the restored binding is the one they were generated for)."""
    plan_ = intent['plan']
    binding = recorded_binding(plan_['restore'])
    sleep = context.get('sleep', __import__('time').sleep)
    clock = context.get('clock', __import__('time').monotonic)
    deadline = clock() + context.get('strandingSeconds', STRANDING_CLEAR_SECONDS)
    while True:
        report = inspect_binding(adapter, plan_['target'], binding['intake']['configJSON'])
        if report['cursor'].get('present') is not True:
            pause_intake(adapter)
            raise Refused(CURSOR_MISSING)
        stranded = {reason: report['stranded'].get(reason, 0) for reason in CONFIGURATION_STRANDINGS
                    if report['stranded'].get(reason, 0)}
        if not stranded:
            return {'intakeCursor': 'resumed', 'strandingsCleared': True}
        if clock() >= deadline:
            raise Refused('The home repository still has stranded publications after the restore ('
                          + ', '.join('%s %d' % item for item in sorted(stranded.items())) + '); resume to check again')
        sleep(STRANDING_POLL_SECONDS)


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
    restored = plan_.get('restore')
    if restored:
        binding = recorded_binding(restored)
        intake = (read_resource(adapter, 'configmap', INTAKE) or {}).get('data', {}).get('config.json', '')
        project = (read_resource(adapter, 'configmap', restored['projectConfigMap']) or {}).get('data', {}).get('manifest.json', '')
        if (live['policyJSON'] != binding['authority']['policyJSON'] or text_digest(intake) != restored['intakeSHA256']
                or text_digest(project) != restored['manifestSHA256']):
            raise Refused('The runtime does not serve the recorded home binding byte for byte')
        # Before intake resumes: a missing cursor keeps it paused.
        require_home_cursor(adapter, target, binding['intake']['configJSON'], pause=True)
    rolled_out(adapter)
    resumed = False
    if intent['completed']['snapshot']['intakePaused'] is False:
        values = helm_values(adapter)
        if values['runtime']['intakePaused'] is True:
            values['runtime']['intakePaused'] = False
            apply_values(adapter, values)
            resumed = True
    result = {'revision': upgraded['connection']['authorityRevision'], 'intakeResumed': resumed}
    if restored:
        result['home'] = restored_home(adapter, intent, context)
    return result


PHASE_FUNCTIONS = {'validate': phase_validate, 'snapshot': phase_snapshot, 'drain': phase_drain,
                   'credentials': phase_credentials, 'identities': phase_install, 'upgrade': phase_install,
                   'disconnect': phase_disconnect, 'verify': phase_verify}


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


def utc_now():
    import datetime
    return datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


# The phases #1643 (#1678) wrote into every plan: validate..verify without a
# disconnect, identical to FROM_HOME_PHASES.
PRE_1644_PHASES = ('validate', 'snapshot', 'drain', 'credentials', 'identities', 'upgrade', 'verify')


def pre_1644_plan(plan_):
    """Whether the plan was written before #1644: it names no phases, or
    (#1678's shape) names the seven pre-#1644 phases for a rotation whose
    source is not the home repository. A current plan never names those for
    such a rotation (it needs the disconnect), and a restore never predates
    #1644."""
    if plan_.get('restore'):
        return False
    if 'phases' not in plan_:
        return True
    return (tuple(plan_['phases']) == PRE_1644_PHASES
            and plan_['source']['repository'] != plan_['home'])


def intent_phases(intent):
    """The intent's phases. An intent written before #1644 ran
    validate..verify without a disconnect: it resumes with the phases its
    rotation needs now, so a departing evaluation repository is still
    disconnected."""
    plan_ = intent['plan']
    if pre_1644_plan(plan_):
        return FROM_HOME_PHASES if plan_['source']['repository'] == plan_['home'] else PHASES
    if 'phases' in plan_:
        return tuple(plan_['phases'])
    raise Refused('Unsupported rotation intent')


def execute(adapter, intent, context=None):
    """Run the intent's remaining phases (its plan's), saving it after each."""
    context = context or {}
    phases = intent_phases(intent)
    if phases not in (PHASES, FROM_HOME_PHASES):
        raise Refused('Unsupported rotation phases')
    if (pre_1644_plan(intent['plan']) and 'disconnect' in phases and intent['phase'] == 'verify'
            and 'disconnect' not in intent['completed']):
        # A pre-#1644 intent interrupted before verify: the departing
        # repository's disconnect comes first.
        intent['phase'] = 'disconnect'
        save(adapter, intent)
    import install_repository_home
    while intent['phase'] != DONE:
        phase = intent['phase']
        print('repository rotate: phase %d %s' % (phases.index(phase), phase), file=sys.stderr, flush=True)
        # Every pass: not while a set-home holds the installation (N4).
        install_repository_home.refuse_home_plan(adapter)
        if 'credentials' in intent['completed']:
            verify_credentials(adapter, intent)
        if phase in ('identities', 'upgrade'):
            # Phases 4 and 5 are one installer run.
            intent['completed']['upgrade'] = PHASE_FUNCTIONS[phase](adapter, intent, context)
            following = phases[phases.index('upgrade') + 1]
        else:
            intent['completed'][phase] = PHASE_FUNCTIONS[phase](adapter, intent, context)
            following = phases[phases.index(phase) + 1] if phase != phases[-1] else DONE
        intent['phase'] = following
        save(adapter, intent)
    intent['finishedAt'] = utc_now()
    history = private_dir(Path(adapter.state) / HISTORY)
    write_state(history / (intent['planDigest'] + '.json'), intent)
    # What the installation serves now, for the installer's early refusal of
    # a run for another repository (local_gate).
    # Bound to the cluster: a recreated cluster (a new UID) ignores it.
    write_served(adapter.state, intent['plan']['target'], intent['planDigest'], intent['plan']['clusterUID'])
    os.unlink(Path(adapter.state) / INTENT)
    result = {'version': VERSION, 'rotated': True, 'source': intent['plan']['source']['repository'],
              'target': intent['plan']['target'], 'planDigest': intent['planDigest'],
              'revision': intent['completed']['verify']['revision'],
              'intakeResumed': intent['completed']['verify']['intakeResumed'],
              'drain': {key: intent['completed']['drain'].get(key) for key in ('quiescent', 'parkedAwaitingMerge')}}
    if 'disconnect' in intent['completed']:
        result['disconnected'] = intent['completed']['disconnect']
    if intent['plan'].get('restore'):
        result['restored'] = {key: intent['plan']['restore'][key] for key in ('policySHA256', 'intakeSHA256', 'projectConfigMap')}
        result['home'] = intent['completed']['verify']['home']
    return result


def rotate(adapter, target, manifest_path, confirm=None, show_plan=False, resume=False, park=False,
           timeout=repository_drain.DEFAULT_TIMEOUT_SECONDS, context=None, restore=False):
    """The command: the plan, or the confirmed (or resumed) rotation.
    restore: return to the recorded home binding (target and manifest None)."""
    if show_plan and (confirm is not None or resume):
        raise Refused('--plan is read-only; it takes no --confirm or --resume')
    with rotation_lock(adapter.state), evaluation_exclusion(adapter.state):
        intent = read_intent(adapter.state)
        if intent is not None and disconnecting(intent):
            raise Refused('An interrupted repository disconnect (plan ' + intent['planDigest'] + ', phase '
                          + intent['phase'] + ') must be resumed with ' + resume_command(intent) + ' --resume --confirm '
                          + intent['planDigest'] + abandon_hint(intent))
        if intent is not None and not resume:
            raise Refused('An interrupted repository rotation (plan ' + intent['planDigest'] + ', phase '
                          + intent['phase'] + ') must be resumed first: --resume --confirm ' + intent['planDigest']
                          + abandon_hint(intent))
        if intent is not None:
            plan_ = intent['plan']
            if (restore != bool(plan_.get('restore'))
                    or (not restore and (repository(target) != plan_['target']
                                         or str(Path(manifest_path).resolve()) != plan_['manifest']['path']))
                    or (restore and (target is not None or manifest_path is not None))
                    or adapter.configuration != plan_['configurationSHA256'] or list(adapter.extra) != plan_['variant']['extra']
                    or park != plan_['drain']['parkAwaitingMerge'] or timeout != plan_['drain']['timeoutSeconds']):
                raise Refused('The resumed rotation must use the same inputs as its plan')
            if confirm != intent['planDigest']:
                raise Refused('The plan-digest token does not match the interrupted rotation')
            if correct_dropped_immutables(adapter, intent) is None:
                recheck_validated_variant(adapter, intent)
            return execute(adapter, intent, context)
        if resume:
            raise Refused('No interrupted repository rotation to resume')
        planned = plan(adapter, target, manifest_path, park, timeout, restore)
        token = digest(planned)
        if show_plan:
            return {'plan': planned, 'confirm': token}
        if confirm != token:
            raise Refused('The plan-digest token does not match the current plan; review it again with --plan')
        intent = {'version': VERSION, 'planDigest': token, 'plan': planned, 'phase': planned['phases'][0], 'completed': {},
                  'startedAt': utc_now()}
        save(adapter, intent)
        return execute(adapter, intent, context)


# --- abandoning an interrupted rotation that changed nothing durable (#1686) ----

def abandon_checks(adapter, intent, uid):
    """The live installation equals what the rotation found: the snapshot
    when phase 1 completed (release values, intake setting, policy, intake
    configuration and credential versions), else the plan's policy. Returns
    the digests checked, or Refused naming the first difference."""
    plan_ = intent['plan']
    source = plan_['source']['repository']
    live = live_binding(adapter, uid)
    policy_sha = text_digest(live['policyJSON'])
    if live['policy'].get('repository') != source or policy_sha != plan_['source']['policySHA256']:
        raise Refused('The installed authority policy is no longer the one the rotation planned from; it cannot be '
                      'abandoned')
    checked = {'policySHA256': policy_sha}
    snapshot = intent['completed'].get('snapshot')
    if snapshot is None:
        # Phases 0 and 1 change nothing in the cluster before the snapshot
        # completes; the release was never touched.
        return dict(checked, snapshot=False)
    binding = read_state(snapshot['path'])
    if not isinstance(binding, dict) or digest(binding) != snapshot['sha256']:
        raise Refused('The snapshot the rotation recorded is missing or changed; it cannot be abandoned')
    if binding['authority']['policySHA256'] != policy_sha:
        raise Refused('The installed authority policy differs from the snapshot; it cannot be abandoned')
    values = helm_values(adapter)
    if values['runtime']['intakePaused'] != snapshot['intakePaused']:
        raise Refused('Intake is %s, but it was %s when the rotation took its snapshot (an interrupted drain?); restore '
                      'the intake setting, or resume the rotation'
                      % ('paused' if values['runtime']['intakePaused'] else 'running',
                         'paused' if snapshot['intakePaused'] else 'running'))
    if digest(values) != binding['release']['valuesSHA256']:
        raise Refused('The runtime release values differ from the snapshot; it cannot be abandoned')
    intake = (read_resource(adapter, 'configmap', INTAKE) or {}).get('data', {}).get('config.json', '')
    if (text_digest(intake) if intake else '') != binding['intake']['configSHA256']:
        raise Refused('The installed intake configuration differs from the snapshot; it cannot be abandoned')
    found, _ = stored_credentials(adapter, uid, source)
    versions = {name: current['resourceVersion'] for name, current in sorted(found.items())}
    if versions != snapshot['credentialVersions'] or any(current['repository'] != source for current in found.values()):
        raise Refused('The GitHub credentials changed since the snapshot (the credentials phase may have run); resume '
                      'the rotation instead')
    if snapshot['intakePaused'] is False:
        intake_deployment = read_resource(adapter, 'deployment', 'ai-sdlc-intake')
        if intake_deployment is None:
            raise Refused('The intake deployment is missing although the snapshot recorded intake running; it cannot be '
                          'abandoned')
        if intake_deployment.get('spec', {}).get('replicas', 1) == 0:
            raise Refused('The intake deployment is scaled to zero although the snapshot recorded intake running; it '
                          'cannot be abandoned')
    return dict(checked, snapshot=True, valuesSHA256=binding['release']['valuesSHA256'],
                intakeSHA256=binding['intake']['configSHA256'], intakePaused=snapshot['intakePaused'],
                credentialVersions=versions)


def abandon(adapter, confirm):
    """repository rotate --abandon --confirm <intent digest>: archive an
    interrupted rotation that changed nothing durable, and release the
    write block it holds. Accepted only for an intent interrupted at
    validate, snapshot or drain whose completed phases are validate and
    snapshot alone, and only when the live installation equals the snapshot
    (abandon_checks). Host side only: it reads the cluster and runs no
    migrator. The archived intent, with what was checked, is the audit
    record (<state>/repository-rotations-abandoned/<digest>-<attempt start>.json)."""
    with rotation_lock(adapter.state), evaluation_exclusion(adapter.state):
        intent = read_intent(adapter.state)
        if intent is None:
            raise Refused('No interrupted repository rotation to abandon')
        if confirm != intent['planDigest']:
            raise Refused('The plan-digest token does not match the interrupted rotation')
        phases = intent_phases(intent)
        completed = sorted(intent['completed'])
        if (intent['phase'] not in ABANDONABLE or not set(completed) <= set(EFFECT_FREE)
                or tuple(phases[:len(ABANDONABLE)]) != ABANDONABLE):
            raise Refused('The interrupted rotation reached phase ' + intent['phase'] + ' (completed: '
                          + (', '.join(completed) or 'none') + '): a durable phase may have run, so it cannot be '
                          'abandoned; resume it: --resume --confirm ' + intent['planDigest'])
        uid = cluster_uid(adapter)
        if uid != intent['plan']['clusterUID']:
            raise Refused('Cluster identity changed since the plan')
        checked = abandon_checks(adapter, intent, uid)
        # One record per attempt: the same inputs give the same plan digest,
        # so the attempt's start names it too.
        started = str(intent.get('startedAt', 'unknown'))
        path = private_dir(Path(adapter.state) / ABANDONED) / (
            intent['planDigest'] + '-' + re.sub(r'[^0-9A-Za-z-]', '', started) + '.json')
        existing = read_state(path) if os.path.lexists(path) else None
        if existing is not None:
            # This attempt's abandon was archived and then interrupted before
            # the intent was removed: keep that record, finish the removal.
            if (not isinstance(existing, dict) or existing.get('planDigest') != intent['planDigest']
                    or existing.get('startedAt') != intent.get('startedAt')
                    or not isinstance(existing.get('abandoned'), dict)):
                raise Refused('Another abandoned rotation record has this name; it is kept: ' + str(path))
            at = existing['abandoned'].get('at')
        else:
            at = utc_now()
            record = dict(intent, abandoned={'version': ABANDON_VERSION, 'at': at, 'actor': ACTOR, 'phase': intent['phase'],
                                             'completed': completed, 'checked': checked})
            write_state(path, record)
        os.unlink(Path(adapter.state) / INTENT)
    print('repository rotate: abandoned plan %s at phase %s (completed: %s); the live installation equals %s'
          % (intent['planDigest'], intent['phase'], ', '.join(completed) or 'none',
             'the snapshot' if checked['snapshot'] else 'the plan'), file=sys.stderr, flush=True)
    return {'version': VERSION, 'abandoned': True, 'planDigest': intent['planDigest'], 'phase': intent['phase'],
            'completed': completed, 'source': intent['plan']['source']['repository'], 'target': intent['plan']['target'],
            'checked': checked, 'record': str(path), 'at': at}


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
        # A connect (#1757 S7) serves from unbound; its restore is a flag
        # (the parked binding, read live), not a rotation's recorded home.
        self.connect = connecting(intent)
        # A set-home (#1757 S8b) keeps the repository and moves the home to
        # it: its run holds every home-only component (design addendum 1,
        # v1.1 C5) until the database records the new home.
        self.set_home = setting_home(intent)
        self.restore = None if self.connect or self.set_home else plan_.get('restore')
        self.reader = None
        # The allowlist entry the plan admitted the target by (#1757), with
        # the unfilled manifest digest it pins.
        self.allowlist = plan_.get('allowlist')
        self.planned_manifest = (plan_.get('manifest') or {}).get('sha256')

    def allows_scope(self, policy, repository_, environment):
        """The one scope change a rotation makes: the policy's repository
        from the source to the target, in the same environment, to a target
        the built-in default or the plan's allowlist entry admits."""
        entry = (getattr(self, 'allowlist', None) or {}).get('entry')
        admitted = built_in(self.target, self.home) or (
            entry is not None and allowed(self.target, self.home, {'document': {'entries': [entry]}},
                                    getattr(self, 'planned_manifest', None)))
        return (policy.get('repository') == self.source and repository_ == self.target
                and policy.get('environment') == environment and admitted)

    def allows_delivery(self, delivery_namespace):
        """Whether the installer may configure the delivery station under
        this rotation (#1757 S3): always without it and back home; for
        another target only under the delivery grant the plan kept."""
        if delivery_namespace is None or self.target == self.home:
            return True
        return kept_delivery_grant(self.intent['plan']) is not None

    def allows_project(self, policy, manifest):
        """The project binding moves only from the source's digest, to the
        filled target manifest of this intent."""
        return (policy.get('projectSHA256', '') == self.source_project and isinstance(manifest, dict)
                and manifest.get('repository') == self.target and manifest_digest(manifest) == self.manifest_sha256)

    def policy_freeze(self, requested):
        """The policy freeze the installer configures (L-a, #1757 S7): a
        connect keeps the policy frozen through identities, upgrade and
        record whatever the profile asks; verify unfreezes it once the
        database records the connection. Otherwise requested."""
        if (self.connect or self.set_home) and self.intent['phase'] in ('identities', 'upgrade', 'record'):
            return True
        return requested

    def barrier(self, reader, phase):
        """A connect's barrier inside its installer run (V1, #1757 S7c):
        before any apply (identities) and again before the Helm upgrade
        (upgrade, from release), the cluster marker must still be this
        plan's and the database token still active. reader is install.py's
        migrator reader (state, run, kubectl, helm, provider, database). A
        rotation's run has no barrier. A set-home's run has the set-home's
        (#1757 S8b): its marker, its token active, the head unchanged."""
        if not self.connect and not self.set_home:
            return
        if reader is None:
            raise Refused('The repository ' + operation_name(self.intent) + '\'s installer run has no database reader for '
                          'its barrier')
        self.reader = reader
        if self.set_home:
            import install_repository_set_home
            install_repository_set_home.installer_barrier(reader, self.intent, phase)
            return
        import install_repository_connect
        install_repository_connect.installer_barrier(reader, self.intent, phase)

    def identities(self, policy_json):
        """Phase 4 is done: record the rotated policy's digest. A restore
        accepts only the recorded home policy, byte for byte, before Helm
        changes anything. A connect's policy must be frozen (policy_freeze),
        and a connect --restore's must be the parked policy as a JSON
        document (the store compares Go's revision at record)."""
        policy = json.loads(policy_json)
        if policy.get('repository') != self.target:
            raise Refused('The configured identities do not serve the rotation target')
        if self.set_home and policy.get('freeze') is not True:
            raise Refused('The repository set-home\'s configured policy is not frozen; nothing was upgraded')
        if self.connect:
            if policy.get('freeze') is not True:
                raise Refused('The repository connect\'s configured policy is not frozen; nothing was upgraded')
            if self.intent['plan'].get('restore') is True:
                import install_repository_connect
                if policy != json.loads(install_repository_connect.parked_document(self.intent)['policyJSON']):
                    raise Refused('The restored authority policy is not the parked policy; nothing was upgraded')
        if self.restore and policy_json != recorded_binding(self.restore)['authority']['policyJSON']:
            raise Refused('The restored authority policy is not byte-identical to the recorded home binding; nothing '
                          'was upgraded')
        self.intent['completed']['identities'] = {'policySHA256': text_digest(policy_json), 'repository': self.target}
        self.intent['phase'] = 'upgrade'
        write_state(self.state / INTENT, self.intent)

    def hold_external_review(self, values):
        """The external review hold (#1757 S8b, addendum 1, v1.1 decision 5):
        the release manager's external review step has no freeze check, so
        the set-home's run renders its policy file absent
        (merge.externalReviewJSON unset, the documented disabled state; its
        checksum restarts the release manager) and records the held value in
        the intent; verify renders it again once the database records the
        new home."""
        merge = values.get('merge')
        held = merge.pop('externalReviewJSON', None) if isinstance(merge, dict) else None
        recorded = self.intent.setdefault('held', {})
        if 'externalReviewJSON' in recorded and held is None:
            # A resumed run: the value held before stays the one to restore.
            held = recorded['externalReviewJSON']
        recorded['externalReviewJSON'] = held
        write_state(self.state / INTENT, self.intent)

    def intake_hold(self):
        """The vulnerability intake hold of a set-home's run (#1757 S8b, v1.1
        C5, v1.2 N2), or None: the label value (the plan digest's first 16
        characters) and the journal of the objects the run creates, each
        recorded in the intent (kind, name, UID) before the next step, for
        --rollback."""
        if not self.set_home:
            return None

        def journal(entries):
            recorded = self.intent.setdefault('intakeJournal', [])
            for entry in entries:
                if entry not in recorded:
                    recorded.append(dict(entry))
            write_state(self.state / INTENT, self.intent)
        return {'label': self.intent['planDigest'][:16], 'journal': journal}

    def release(self, values):
        """The values the installer is about to upgrade the release with
        (intake paused). A restore accepts only the recorded home intake
        configuration and project manifest, byte for byte, so the project
        ConfigMap keeps its name and the intake its cursor."""
        values.setdefault('runtime', {})['intakePaused'] = True
        if self.set_home:
            if values['runtime'].get('unbound'):
                raise Refused('The repository set-home\'s release values keep the runtime unbound; nothing was upgraded')
            self.hold_external_review(values)
            # The last barrier before the Helm upgrade (V1).
            self.barrier(self.reader, 'upgrade')
            return
        if self.connect:
            if values['runtime'].get('unbound'):
                raise Refused('The repository connect\'s release values keep the runtime unbound; nothing was upgraded')
            # The last barrier before the Helm upgrade (V1).
            self.barrier(self.reader, 'upgrade')
            if self.intent['plan'].get('restore') is True:
                import install_repository_connect
                parked = install_repository_connect.parked_document(self.intent)
                intake = (values.get('intake') or {}).get('configJSON')
                project = (values.get('project') or {}).get('manifestJSON')
                if intake != parked['intakeJSON'] or project != parked['projectJSON']:
                    raise Refused('The restored intake configuration or project manifest is not the parked one, byte for '
                                  'byte; nothing was upgraded')
            return
        if not self.restore:
            return
        intake = (values.get('intake') or {}).get('configJSON')
        project = (values.get('project') or {}).get('manifestJSON')
        if not isinstance(intake, str) or text_digest(intake) != self.restore['intakeSHA256']:
            raise Refused('The restored intake configuration is not byte-identical to the recorded home binding; nothing '
                          'was upgraded')
        if not isinstance(project, str) or text_digest(project) != self.restore['manifestSHA256']:
            raise Refused('The restored project manifest is not byte-identical to the recorded home binding; nothing '
                          'was upgraded')


# The evaluation kit's per-cluster lock (tools/evaluation/kit.py
# ClusterLock), held for a whole evaluation cell (recreate, install, run).
EVALUATION_LOCK = 'eval-kit.lock'


@contextlib.contextmanager
def evaluation_exclusion(state):
    """A rotation holds the evaluation kit's cluster lock for its whole run:
    an evaluation run of the cluster (its recreate included) and a rotation
    never overlap, and the kit checks for an interrupted rotation inside its
    lock. Only the rotation takes it: the installer run the kit starts
    (WRITES, under the rotation lock) does not, so it never refuses itself."""
    fd = os.open(Path(state) / EVALUATION_LOCK, os.O_CREAT | os.O_WRONLY | os.O_NOFOLLOW, 0o600)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Refused('An evaluation run (./install.sh eval) of this cluster is running; rotate after it ends') from None
        yield
    finally:
        os.close(fd)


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


def disconnecting(intent):
    """Whether intent is a repository disconnect's (#1757 S6)."""
    return isinstance(intent.get('plan'), dict) and intent['plan'].get('operation') == 'disconnect'


def connecting(intent):
    """Whether intent is a repository connect's (#1757 S7): its plan names
    the connect operation and says connect: true."""
    return (isinstance(intent, dict) and isinstance(intent.get('plan'), dict)
            and intent['plan'].get('operation') == 'connect' and intent['plan'].get('connect') is True)


def setting_home(intent):
    """Whether intent is a repository set-home's (#1757 S8b): its plan
    names the set-home operation and says setHome: true."""
    return (isinstance(intent, dict) and isinstance(intent.get('plan'), dict)
            and intent['plan'].get('operation') == 'set-home' and intent['plan'].get('setHome') is True)


def operation_name(intent):
    return ('disconnect' if disconnecting(intent) else 'connect' if connecting(intent)
            else 'set-home' if setting_home(intent) else 'rotation')


def resume_command(intent):
    return './install.sh repository ' + ('disconnect' if disconnecting(intent) else 'connect' if connecting(intent)
                                         else 'set-home' if setting_home(intent) else 'rotate')


# A connect's intent abandon accepts by its phases (install_repository_connect
# .abandon): the mark phase's effects (the token and the marker) are undone
# by the abandon itself.
CONNECT_ABANDONABLE = ('validate', 'snapshot', 'mark')


def abandon_hint(intent):
    """For an intent abandon would accept (by its phases): the pointer."""
    if setting_home(intent):
        if intent['phase'] in CONNECT_ABANDONABLE and set(intent.get('completed', {})) <= set(EFFECT_FREE):
            return '; or, since it changed no runtime yet, abandon it: --abandon --confirm ' + intent['planDigest']
        return ''
    if connecting(intent):
        if intent['phase'] in CONNECT_ABANDONABLE and set(intent.get('completed', {})) <= set(EFFECT_FREE):
            return ('; or, since it changed no runtime or credential yet, abandon it: --abandon --confirm '
                    + intent['planDigest'])
        return ''
    if intent['phase'] in ABANDONABLE and set(intent.get('completed', {})) <= set(EFFECT_FREE):
        return ('; or, since it changed nothing durable yet, abandon it: --abandon --confirm ' + intent['planDigest'])
    return ''


def refuse_interrupted(state):
    """A command that changes the installation is refused while a rotation
    is interrupted: it could undo a completed phase (a credential re-scoped
    back, a policy or intake restored) under the rotation's stored "done"."""
    intent = read_intent(state)
    if intent is not None:
        raise Refused('A repository ' + operation_name(intent) + ' is interrupted '
                      '(plan ' + intent['planDigest'] + ', phase ' + intent['phase'] + '); resume it: '
                      + resume_command(intent) + ' --resume --confirm ' + intent['planDigest'] + abandon_hint(intent))


# The front doors' ownership records (install.py local and
# openshift_install.MARKER): the cluster a served record must belong to.
OWNERSHIP_MARKERS = ('ownership.json', 'openshift-ownership.json')


def owned_cluster_uids(state):
    uids = set()
    for marker in OWNERSHIP_MARKERS:
        try:
            record = read_state(Path(state) / marker)
        except Refused:
            continue
        if isinstance(record, dict) and isinstance(record.get('clusterUID'), str) and record['clusterUID']:
            uids.add(record['clusterUID'])
    return uids


def write_served(state, repository_, plan_digest, cluster_uid, binding_state='bound'):
    """Record what the installation serves (v2): bound to repository_, or
    unbound and parked on it. Bound to the cluster: a recreated cluster (a
    new UID) ignores it."""
    if binding_state not in SERVED_STATES:
        raise Refused('Invalid binding state: ' + str(binding_state))
    write_state(Path(state) / SERVED, {'version': SERVED_VERSION, 'state': binding_state, 'repository': repository_,
                                       'planDigest': plan_digest, 'clusterUID': cluster_uid})


def served_record(state):
    """The served repository record (validated) or None. A v1 record (no
    binding state) reads as bound."""
    record = read_state(Path(state) / SERVED)
    if record is None:
        return None
    fields = {'version', 'repository', 'planDigest', 'clusterUID'}
    if not isinstance(record, dict) or not isinstance(record.get('clusterUID'), str) or not (
            (record.get('version') == SERVED_VERSION_V1 and set(record) == fields)
            or (record.get('version') == SERVED_VERSION and set(record) == fields | {'state'}
                and record['state'] in SERVED_STATES)):
        raise Refused('Invalid served repository record: ' + str(Path(state) / SERVED))
    repository(record['repository'])
    return dict(record, state=record.get('state', 'bound'))


def served_repository(state):
    """The repository the last finished rotation left this cluster serving,
    or None before any rotation or while unbound (unbound_record). A record
    of another cluster (the cluster was recreated, its ownership record
    removed or replaced) is stale: it is ignored, because that cluster and
    its binding are gone."""
    record = served_record(state)
    if record is None or record['clusterUID'] not in owned_cluster_uids(state) or record['state'] != 'bound':
        return None
    return record['repository']


def unbound_record(state):
    """This cluster's served record when it is unbound (parked on its
    repository, serving none), else None. A record of another cluster is
    stale, as for served_repository."""
    record = served_record(state)
    if record is None or record['clusterUID'] not in owned_cluster_uids(state) or record['state'] != 'unbound':
        return None
    return record


UNBOUND_WAY_OUT = ('connect it first: ./install.sh repository connect --to OWNER/NAME --project-manifest F, or '
                   './install.sh repository connect --restore to serve the parked repository again')


def refuse_unbound(state, command):
    """The local layer of the unbound gate (#1757 S5): while the
    installation is unbound, a command that would serve a repository again
    (install.py COMMAND_EFFECTS WRITES outside install.UNBOUND_SAFE, openshift
    up, repository rotate, eval's install phase) is refused before any
    effect, with the way out. READS commands and the UNBOUND_SAFE ones
    (uninstall, openshift down and bridge-sync, runtime-upgrade status) run.
    The connect's own installer run passes through local_gate's
    --rotation-intent branch instead."""
    import install
    if command in install.UNBOUND_SAFE or install.COMMAND_EFFECTS.get(command) == install.READS:
        return
    record = unbound_record(state)
    if record is not None:
        raise Refused('The installation is unbound (parked on ' + record['repository'] + ', serving no repository): '
                      + command + ' is refused; ' + UNBOUND_WAY_OUT)


def binding_state_annotation(resource):
    """The binding state an authority ConfigMap (kubectl JSON, or None)
    records in its annotation: 'unbound', or None (bound, as before #1757)."""
    annotations = ((resource or {}).get('metadata') or {}).get('annotations') or {}
    value = annotations.get(BINDING_STATE_ANNOTATION)
    if value is None or value == 'bound':
        return None
    if value != 'unbound':
        raise Refused('Invalid ' + BINDING_STATE_ANNOTATION + ' annotation on the authority ConfigMap')
    return value


def connect_rotation(rotation):
    """Whether rotation (a Rotation, an intent, or None) is a repository
    connect's (connecting). Local state only: refuse_unbound_cluster also
    requires the cluster marker of that plan (#1757 S7)."""
    return connecting(getattr(rotation, 'intent', rotation))


def connect_marker(resource):
    """The connect marker an authority ConfigMap (kubectl JSON, or None)
    carries: (plan digest, target), or None without one. A partial or
    malformed marker refuses (it is never taken for no marker)."""
    annotations = ((resource or {}).get('metadata') or {}).get('annotations') or {}
    plan_digest, target = annotations.get(CONNECT_PLAN_ANNOTATION), annotations.get(CONNECT_TARGET_ANNOTATION)
    if plan_digest is None and target is None:
        return None
    if not isinstance(plan_digest, str) or not DIGEST.fullmatch(plan_digest) or not isinstance(target, str) \
            or not ALLOWLIST_REPOSITORY.fullmatch(target):
        raise Refused('Invalid repository connect marker (' + CONNECT_PLAN_ANNOTATION + ', ' + CONNECT_TARGET_ANNOTATION
                      + ') on the authority ConfigMap')
    return plan_digest, target


def home_marker(resource):
    """The set-home marker an authority ConfigMap (kubectl JSON, or None)
    carries: (plan digest, target), or None without one (#1757 S8b). A
    partial or malformed marker refuses (it is never taken for no marker)."""
    annotations = ((resource or {}).get('metadata') or {}).get('annotations') or {}
    plan_digest, target = annotations.get(HOME_PLAN_ANNOTATION), annotations.get(HOME_TARGET_ANNOTATION)
    if plan_digest is None and target is None:
        return None
    if not isinstance(plan_digest, str) or not DIGEST.fullmatch(plan_digest) or not isinstance(target, str) \
            or not ALLOWLIST_REPOSITORY.fullmatch(target):
        raise Refused('Invalid repository set-home marker (' + HOME_PLAN_ANNOTATION + ', ' + HOME_TARGET_ANNOTATION
                      + ') on the authority ConfigMap')
    return plan_digest, target


def refuse_home_marker(resource, rotation=None):
    """The set-home marker's gate (#1757 S8b, design v1.1 C4): while the
    authority ConfigMap carries a home-plan marker, every installer run and
    live writer is refused (home-plan-active), except the set-home's own
    installer run: a set-home intent naming exactly that plan and target.
    A set-home's run without its marker is refused too, so a local intent
    alone (copied, hand-written, stale) admits nothing."""
    marker = home_marker(resource)
    intent = getattr(rotation, 'intent', rotation)
    own = setting_home(intent) if isinstance(intent, dict) else False
    if marker is None:
        if own:
            raise Refused('The repository set-home\'s installer run needs its cluster marker (' + HOME_PLAN_ANNOTATION + '='
                          + intent['planDigest'][:16] + '...), which only ./install.sh repository set-home writes; nothing '
                          'was changed')
        return
    if not own:
        raise Refused(HOME_PLAN_ACTIVE + ': A repository set-home (plan ' + marker[0] + ', to ' + marker[1] + ') holds the '
                      'authority ConfigMap: every other installer run and repository command is refused; finish it with '
                      './install.sh repository set-home --resume or --recover, or clear it with --clear-marker')
    if marker != (intent['planDigest'], intent['plan']['target']):
        raise Refused('The cluster\'s repository set-home marker names another plan or target (plan ' + marker[0] + ', to '
                      + marker[1] + '): this installer run is not that set-home\'s (marker-changed); nothing was changed')


def refuse_unbound_cluster(resource, rotation=None):
    """The in-cluster layer of the unbound gate: the authority ConfigMap
    (kubectl JSON, or None before the first install) of an unbound
    installation refuses every installer run but a connect's, even when the
    local state that refuse_unbound reads is lost. A connect's run is
    admitted only when the ConfigMap carries that plan's marker (#1757 S7):
    connect-plan equal to the intent's digest and connect-target to its
    target, so a local intent alone (copied, hand-written, stale) admits
    nothing. A marker also refuses every run but its own connect's while the
    installation is bound (a connect between its last two steps)."""
    # The set-home marker first (#1757 S8b, C4): it refuses every run but
    # its own set-home's, and a set-home's run needs it.
    refuse_home_marker(resource, rotation)
    if setting_home(getattr(rotation, 'intent', rotation)):
        if binding_state_annotation(resource) == 'unbound' or connect_marker(resource) is not None:
            raise Refused('A repository set-home runs only on a bound installation without a connect marker; nothing '
                          'was changed')
        return
    marker = connect_marker(resource)
    connect = connect_rotation(rotation)
    if binding_state_annotation(resource) == 'unbound' and not connect:
        raise Refused('The cluster\'s authority ConfigMap records the installation unbound (' + BINDING_STATE_ANNOTATION
                      + '=unbound): an installer run would serve a repository again; ' + UNBOUND_WAY_OUT)
    if not connect and marker is None:
        return
    intent = getattr(rotation, 'intent', rotation)
    if marker is None:
        raise Refused('The repository connect\'s installer run needs its cluster marker (' + CONNECT_PLAN_ANNOTATION + '='
                      + intent['planDigest'][:16] + '...), which only ./install.sh repository connect writes; nothing was '
                      'changed')
    if not connect:
        raise Refused('A repository connect (plan ' + marker[0] + ', to ' + marker[1] + ') holds the authority ConfigMap: '
                      'an installer run outside it is refused; finish it with ./install.sh repository connect --resume or '
                      '--recover, or clear it with --clear-marker')
    if marker != (intent['planDigest'], intent['plan']['target']):
        raise Refused('The cluster\'s repository connect marker names another plan or target (plan ' + marker[0] + ', to '
                      + marker[1] + '): this installer run is not that connect\'s (marker-changed); nothing was changed')


def refuse_unbound_live(run, kubectl, rotation=None):
    """refuse_unbound_cluster over the live authority ConfigMap, for the
    writers that render the chart outside install.py local (runtime-upgrade,
    initial-runtime, prepare, local --configure-prepared). A read error
    (RBAC, API, invalid JSON) raises: the gate fails closed."""
    import install
    result = run(kubectl + ['get', 'configmap', AUTHORITY, '-n', install.NAMESPACE, '--ignore-not-found', '-o', 'json'],
                 capture_output=True)
    refuse_unbound_cluster(json.loads(result.stdout) if result.stdout.strip() else None, rotation)


def refuse_other_repository(state, repository_):
    """After a rotation, an installer run for another repository than the
    one served is refused before any effect (its scope check would refuse it
    only after it reached the identities), with the way back."""
    record = served_record(state)
    served = served_repository(state)
    if record is not None and served is None:
        print('repository rotate: ignoring the served repository record of a previous cluster (UID '
              + record['clusterUID'] + ', serving ' + record['repository'] + '); this cluster has another identity',
              file=sys.stderr)
    if served is not None and repository_ is not None and repository_ != served:
        home = recorded_home(state)
        raise Refused('The installation serves ' + served + ' (repository rotate), not ' + repository_ + '; '
                      + ('return home with ./install.sh repository rotate --restore'
                         if repository_ == home else 'rotate it with ./install.sh repository rotate'))


def writing_gate(state, stack):
    """The gate of every command that changes an installation (install.py
    COMMAND_EFFECTS WRITES): the rotation lock for the whole run, then no
    interrupted rotation."""
    stack.enter_context(rotation_lock(state, private=False))
    refuse_interrupted(state)


def positional(argv):
    """The first positional argument of a runtime-upgrade argv, wherever the
    options stand: every runtime-upgrade option takes a value (--cluster X or
    --cluster=X). None when there is none."""
    value = False
    for token in argv:
        if value:
            value = False
        elif token.startswith('-'):
            value = '=' not in token
        else:
            return token
    return None


def front_gate(argv, stack, command=None):
    """install.py's gate for the WRITES commands with their own front door:
    their required --cluster names the installation. Without one (the
    command refuses it itself) or before the installation has state, there
    is no rotation to protect. command (install.py's) is checked against the
    unbound gate (refuse_unbound); a runtime-upgrade status subcommand only
    reads."""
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
        if command is not None:
            if command == 'runtime-upgrade' and (positional(argv) or '').endswith('status'):
                command = 'runtime-upgrade status'
            refuse_unbound(state, command)


def local_gate(state, args, stack=None, contents=None):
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
            refuse_unbound(state, args.command)
            refuse_other_repository(state, getattr(args, 'repository', None))
            delivery_gate(state, args, contents=contents)
        return None
    intent = read_intent(state)
    if not lock_held(state):
        raise Refused('--rotation-intent is only for the installer run inside a running repository rotation')
    if intent is not None and disconnecting(intent):
        # A disconnect runs no installer (#1757 S6): its intent never admits one.
        raise Refused('--rotation-intent never applies to a repository disconnect (plan ' + intent['planDigest'] + ')')
    if (args.command != 'local' or intent is None or intent['planDigest'] != token
            or intent['phase'] not in ('identities', 'upgrade') or 'validate' not in intent['completed']):
        raise Refused('--rotation-intent is only for the installer run of an interrupted or running repository rotation')
    if unbound_record(state) is not None and not connecting(intent):
        # Only a connect (#1757 S7) serves a repository again from unbound.
        raise Refused('The installation is unbound: only a repository connect\'s installer run serves a repository again; '
                      + UNBOUND_WAY_OUT)
    validated = intent['completed']['validate']
    if (args.repository != intent['plan']['target'] or args.project_manifest is None
            or str(Path(args.project_manifest).resolve()) != validated['manifestPath']
            or getattr(args, 'refresh_github_credential', False)):
        raise Refused('The installer run does not match the repository rotation intent')
    gate = Rotation(state, intent)
    delivery_gate(state, args, gate, contents=contents)
    return gate


# --- the local front door (thin overlay) ------------------------------------------

def add_arguments(parser):
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument('--to', help='The evaluation repository to serve: OWNER/ai-sdlc-eval-* of the home owner')
    target.add_argument('--restore', action='store_true', help='Return to the recorded home binding byte for byte (or '
                        'refuse) and disconnect the departing repository')
    target.add_argument('--abandon', action='store_true', help='Archive an interrupted rotation that changed nothing '
                        'durable (stopped at validate, snapshot or drain, live state equal to its snapshot) and '
                        'release its write block (with its --confirm)')
    parser.add_argument('--project-manifest', type=Path, help='With --to: the target\'s reviewed project manifest')
    parser.add_argument('--plan', action='store_true', help='Print the plan and its --confirm token; read-only')
    parser.add_argument('--confirm', help='The plan digest --plan printed')
    parser.add_argument('--resume', action='store_true', help='Resume an interrupted rotation (with its --confirm)')
    parser.add_argument('--park-awaiting-merge', action='store_true',
                        help='Let publications awaiting merge stay open (they resume when the repository is served again)')
    parser.add_argument('--drain-timeout', type=int, default=repository_drain.DEFAULT_TIMEOUT_SECONDS,
                        help='Seconds the drain waits for quiescence (1 to %d)' % repository_drain.MAX_TIMEOUT_SECONDS)


def binding_summary(state, served=None, authority=None):
    """What the installation's local state records about its repository
    binding (no cluster access): the served repository (as given, from the
    installed policy), the recorded home, an interrupted rotation, and the
    newest finished rotations. Public names and digests only.

    bound (#1757): false while the installation is unbound, by its local
    served record or by the authority ConfigMap's binding-state annotation
    (authority: the ConfigMap as read, when the caller has it); parkedOn is
    then the repository it left (the record's, else the policy's) and served
    is None, since nothing is served."""
    try:
        home = recorded_home(state)
    except Refused:
        home = 'unreadable'
    try:
        intent = read_intent(state)
    except Refused:
        intent = {'planDigest': 'unreadable', 'phase': 'unreadable', 'plan': {}}
    interrupted = None
    if intent is not None:
        interrupted = {'planDigest': intent['planDigest'], 'phase': intent['phase'],
                       'source': intent['plan'].get('source', {}).get('repository'), 'target': intent['plan'].get('target'),
                       'restore': bool(intent['plan'].get('restore'))}
    rotations = []
    try:
        records = archived(state)
    except Refused:
        records = []
    for record in records[-MAX_STATUS_ROTATIONS:]:
        rotations.append({'planDigest': record.get('planDigest'), 'source': record['plan'].get('source', {}).get('repository'),
                          'target': record['plan'].get('target'), 'restore': bool(record['plan'].get('restore')),
                          'startedAt': record.get('startedAt'), 'finishedAt': record.get('finishedAt'),
                          # A rotation's disconnect phase, or a disconnect's unbind (#1757 S6).
                          'disconnected': (record.get('completed', {}).get('disconnect')
                                           or record.get('completed', {}).get('unbind-record') or {}).get('repository')})
    try:
        parked = unbound_record(state)
    except Refused:
        parked = None
    try:
        annotated = binding_state_annotation(authority) == 'unbound'
    except Refused:
        annotated = True
    if parked is not None or annotated:
        return {'served': None, 'bound': False, 'parkedOn': parked['repository'] if parked is not None else served,
                'home': home, 'interrupted': interrupted, 'rotations': rotations}
    return {'served': served, 'bound': True, 'parkedOn': None, 'home': home, 'interrupted': interrupted,
            'rotations': rotations}


def repository_status(adapter):
    """./install.sh repository status: the bound repository (the installed
    policy, its digests and the serving annotation), the local rotation
    record (binding_summary) and the database's connection history, newest
    first, with the served repository's intake cursor and strandings.
    Read-only."""
    uid = cluster_uid(adapter)
    live = live_binding(adapter, uid)
    served = repository(live['policy']['repository'])
    intake = (read_resource(adapter, 'configmap', INTAKE) or {}).get('data', {}).get('config.json', '')
    summary = binding_summary(adapter.state, served, {'metadata': {'annotations': live['annotations']}})
    result = {'version': STATUS_VERSION, 'cluster': adapter.cluster, **summary,
              'policySHA256': text_digest(live['policyJSON']), 'projectSHA256': live['policy'].get('projectSHA256', ''),
              'intakeSHA256': text_digest(intake) if intake else '',
              'servedAnnotation': live['annotations'].get(SERVED_ANNOTATION)}
    if intake:
        report = inspect_binding(adapter, served, intake)
        result.update(connections=report['connections'], intakeCursor=report['cursor'], stranded=report['stranded'])
    # The database's home record and the local cache's agreement (#1757 S8b).
    import install_repository_home
    result['homeRecord'] = install_repository_home.status(adapter)
    return result


def run_from_args(adapter, args, context=None):
    """The rotate command of a front door's parsed arguments (add_arguments)."""
    if getattr(args, 'abandon', False):
        if (args.project_manifest is not None or args.plan or args.resume or args.park_awaiting_merge
                or args.drain_timeout != repository_drain.DEFAULT_TIMEOUT_SECONDS):
            raise Refused('--abandon takes only --confirm <the interrupted rotation\'s digest>')
        if args.confirm is None:
            raise Refused('--abandon needs --confirm <the interrupted rotation\'s digest>')
        return abandon(adapter, args.confirm)
    # A rotation serves its target: from unbound only a connect does (#1757).
    refuse_unbound(adapter.state, 'repository rotate')
    if args.restore and args.project_manifest is not None:
        raise Refused('--restore takes no --project-manifest: it installs the recorded home manifest')
    if not args.restore and args.project_manifest is None:
        raise Refused('--to needs --project-manifest: the target\'s reviewed project manifest')
    return rotate(adapter, None if args.restore else args.to, args.project_manifest, args.confirm, args.plan, args.resume,
                  args.park_awaiting_merge, args.drain_timeout, context=context, restore=args.restore)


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

    def variant(target, manifest, home, delivery_grant=None):
        document = install_config.rotation_variant(config, target, manifest, home, delivery_grant)
        # The installer's own contract, checked at plan time on a private copy.
        with tempfile.TemporaryDirectory() as scratch:
            checked = Path(scratch) / 'variant.json'
            checked.write_text(json.dumps(document))
            try:
                install_config.load(checked)
            except ValueError as error:
                raise Refused('The rotation variant is not a valid installation: ' + str(error)) from None
        flags_ = {flags[key]: value for key, value in config.items() if key in flags}
        return document, install_rotation.rotation_variant(flags_, target, manifest, home, delivery_grant)

    def run_installer(document, token):
        code = install.main(['local', '--config', str(document), '--rotation-intent', token, *extra])
        if code:
            raise Refused('./install.sh local failed under the rotation (exit %d); resume once the cause is fixed' % code)

    return Adapter(platform, cluster, state, 'ownership.json', options, digest(raw), kubectl, helm, provider,
                   install.run, database(kubectl), variant, run_installer, tuple(extra))


USAGE = ('Usage: ./install.sh repository rotate --config LOCAL.json (--to OWNER/NAME --project-manifest FILE | --restore) '
         '[--plan | --confirm TOKEN [--resume]] [-- INSTALLER-ARGS], ./install.sh repository rotate --config LOCAL.json '
         '--abandon --confirm TOKEN, ./install.sh repository disconnect --config LOCAL.json [--end-home-work] '
         '[--plan | --confirm TOKEN [--resume] | --abandon --confirm TOKEN | --rollback --confirm TOKEN], ./install.sh repository '
         'connect --config LOCAL.json (--to OWNER/NAME --project-manifest FILE | --restore) [--plan | --confirm TOKEN '
         '[--resume]] [-- INSTALLER-ARGS], ./install.sh repository connect --config LOCAL.json (--abandon | --rollback | '
         '--recover | --clear-marker) --confirm TOKEN, ./install.sh repository connect --config LOCAL.json '
         '--rollback-candidates, ./install.sh repository home --config LOCAL.json --init --reason TEXT (--plan | --confirm '
         'TOKEN), ./install.sh repository set-home --config LOCAL.json [--end-home-work] [--plan | --confirm TOKEN '
         '[--resume]] [-- INSTALLER-ARGS], ./install.sh repository set-home --config LOCAL.json (--abandon | --rollback | '
         '--recover | --clear-marker) --confirm TOKEN, ./install.sh repository status --config '
         'LOCAL.json, or ./install.sh repository allowlist --config LOCAL.json (--add OWNER/NAME --project-manifest FILE '
         '[--grant-delivery] | --remove OWNER/NAME) --reason TEXT (--plan | --confirm TOKEN) | --show')


def main(argv=None):
    selected = list(sys.argv[1:] if argv is None else argv)
    if not selected or selected[0] not in ('rotate', 'status', 'allowlist', 'disconnect', 'connect', 'home', 'set-home'):
        raise ValueError(USAGE)
    if selected[0] == 'home':
        # The home chain's genesis (#1757 S8b): install_repository_home.
        import install_repository_home
        return install_repository_home.main(selected[1:])
    if selected[0] == 'set-home':
        # repository set-home (#1757 S8b): install_repository_set_home.
        import install_repository_set_home
        return install_repository_set_home.main(selected[1:])
    if selected[0] == 'connect':
        # repository connect (#1757 S7c): install_repository_connect.
        import install_repository_connect
        return install_repository_connect.main(selected[1:])
    if selected[0] == 'allowlist':
        # The operator allowlist (#1757): install_repository_allowlist.
        import install_repository_allowlist
        return install_repository_allowlist.main(selected[1:])
    if selected[0] == 'disconnect':
        # repository disconnect (#1757 S6): install_repository_disconnect.
        import install_repository_disconnect
        return install_repository_disconnect.main(selected[1:])
    if selected[0] == 'status':
        parser = argparse.ArgumentParser(prog='install.sh repository status', description=repository_status.__doc__.split('\n')[0])
        parser.add_argument('--config', type=Path, required=True, help='The installation\'s reviewed LocalInstallation JSON')
        args = parser.parse_args(selected[1:])
        return report(repository_status(local_adapter(args.config)))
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
    if not args.abandon and (adapter.options.get('--merge') or adapter.options.get('--publication')) and \
            ('--github-auth' not in extra or extra[extra.index('--github-auth') + 1] != 'gh-cli'):
        # Refused before the plan: the installer run (phase 4) would refuse it
        # after the drain.
        raise Refused('Publication and merge need the GitHub CLI credential path: add -- --github-auth gh-cli')
    return report(run_from_args(adapter, args))
