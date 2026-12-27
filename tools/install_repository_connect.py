"""Audited repository connect (#1757 S7): serve a repository again from an
unbound installation, without a reinstall.

./install.sh repository connect --config LOCAL.json (--to OWNER/NAME
--project-manifest FILE | --restore) (--plan | --confirm TOKEN [--resume]),
or --abandon / --rollback / --recover / --clear-marker --confirm TOKEN, or
--rollback-candidates; ./install.sh openshift repository connect --config
FILE ... is the OpenShift overlay. --plan is read-only and prints the plan
and its --confirm token (the plan's digest). Each phase is recorded in the
intent file the rotation uses (install_repository_rotate.INTENT) before the
next starts:

0. validate: the installation is unbound on every layer (local served
   record, the authority ConfigMap's binding-state, the database's newest
   connected-or-unbound row) and the parked binding equals that row by
   content (Go's policy revision, intake digest, project digest); the
   allowlist, delivery grant, credentials and the render pin (render_pin).
1. snapshot: the unbound release values and the parked documents, locally.
2. mark: the database token (register-connect-plan, store S7a), then the
   create-only cluster marker (ai-sdlc.io/connect-plan, connect-target,
   connect-heartbeat) at the resourceVersion read in the same pass.
3. credentials: --to re-scopes the GitHub credentials from the parked
   repository to the target; --restore verifies them.
4-5. identities and upgrade: the installer run under --rotation-intent, the
   policy frozen and intake paused (Rotation.policy_freeze, release), its
   own barriers before any apply and before the Helm upgrade
   (Rotation.barrier, installer_barrier). At its end the live frozen policy
   and its unfrozen variant are stored (design v4 M2).
6. record: connect-repository records the connection under the token (one
   transaction; forward only from here).
7. verify: unfreeze (apply_values), roll out, resume intake, then remove the
   binding-state annotation and the marker last, confirmed; the served
   record becomes bound.

Before every effectful phase (mark, credentials, identities, upgrade,
record) the token is read again and must be this plan's, active, with its
unbound row still the newest (design v5 V1). The marker is advisory (a
background heartbeat refreshes it); the token decides. --abandon archives an
intent stopped at validate, snapshot or mark (aborting its token, removing
its marker), or one whose token another process aborted once the runtime is
verified parked by content (V2). --rollback returns an intent past mark,
whose token is not connected, to its snapshot's unbound runtime and the
parked repository's credentials. --recover finishes forward a connect whose
token is connected and whose intent is lost. --clear-marker removes a stale
marker (and aborts its token) once the heartbeat stayed unchanged for
HEARTBEAT_TTL seconds and the runtime is verified parked by content (V2).
--rollback-candidates lists the Helm revisions whose stored values bind to
the parked row (installation-modes section 6.10).
"""
import argparse
import copy
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading
import time

import install_repository_disconnect as disconnection
import install_repository_drain as repository_drain
import install_repository_rotate as rotation
import install_options
import project_install
from install_repository_rotate import Refused

PHASES = rotation.CONNECT_PHASES
OPERATION = 'connect'
# store.ConnectActor and store.ConnectReason.
ACTOR = 'repository-connect'
CONNECT_VERSION = 'ai-sdlc.repository-connect/v1'
PLAN_VERSION = 'ai-sdlc.repository-connect-plan/v1'
INSPECTION_VERSION = 'ai-sdlc.repository-connect-inspection/v1'
DIGESTS_VERSION = 'ai-sdlc.binding-digests/v1'
SNAPSHOT_VERSION = 'ai-sdlc.repository-connect-snapshot/v1'
CLOSE_VERSION = 'ai-sdlc.repository-connect-close/v1'
CANDIDATES_VERSION = 'ai-sdlc.repository-connect-candidates/v1'
# Closed connects that did not finish (abandoned, rolled back, marker
# cleared) and recovered ones, apart from the finished history.
CLOSED = 'repository-connects-closed'
SNAPSHOTS = 'connects'
HEARTBEAT_INTERVAL = 60
HEARTBEAT_TTL = 600
WATCH_POLL_SECONDS = 15
POD_WAIT_SECONDS = 300
POD_POLL_SECONDS = 5
EFFECTFUL = ('mark', 'credentials', 'identities', 'upgrade', 'record')
ABANDONABLE = rotation.CONNECT_ABANDONABLE
# Reason classes.
NOT_UNBOUND = 'not-unbound'
LAYERS_DISAGREE = 'layers-disagree'
PARKED_DIFFERS = 'parked-binding-differs'
PARKED_REPOSITORY = 'parked-repository'
HOME_RECORDED = 'home-binding-recorded'
UNVERIFIED = 'unverified'
CONNECT_IN_PROGRESS = 'connect-in-progress'
MARKER_CHANGED = 'marker-changed'
CONNECT_LIVE = 'connect-live'
RUNTIME_DIFFERS = 'runtime-differs'
RUNTIME_UNVERIFIABLE = 'runtime-unverifiable'
RUNTIME_NOT_PARKED = 'runtime-not-parked'
TOKEN_REASONS = ('plan-unknown', 'plan-aborted', 'plan-connected', 'unbound-changed')
MANUAL = 'docs/architecture/installation-modes.md section 6.10'


class ConnectRefused(Refused):
    """A connect refusal with its reason class (the message starts with it)."""

    def __init__(self, reason, message):
        super().__init__(reason + ': ' + message)
        self.reason = reason


def reason_of(target, plan_digest):
    return 'repository connect ' + target + ' plan ' + plan_digest[:16]


# --- the database: token, binding digests, migrations --------------------------

def migrate(adapter, operation, payload):
    """One connect operation of the release's migrator through the forwarded
    database; a store refusal becomes ConnectRefused with its suffix."""
    try:
        with adapter.database() as url:
            return rotation.migrator(adapter, operation, dict(payload, databaseURL=url))
    except rotation.MigratorRefusal as refusal:
        if refusal.suffix == 'unsupported':
            raise Refused('The release\'s migrator predates repository connect (' + operation + '); upgrade the runtime '
                          'first') from None
        raise ConnectRefused(refusal.suffix or 'denied', 'The database refused ' + operation
                             + (' (' + refusal.suffix + ')' if refusal.suffix else '')) from None


def offline(adapter, operation, payload):
    try:
        return rotation.migrator(adapter, operation, payload)
    except rotation.MigratorRefusal as refusal:
        raise Refused('The release\'s migrator refused ' + operation + (' (' + refusal.suffix + ')' if refusal.suffix
                                                                          else '')) from None


def valid_record(value):
    return (isinstance(value, dict) and rotation.DIGEST.fullmatch(str(value.get('planDigest')))
            and value.get('state') in ('active', 'aborted', 'connected')
            and isinstance(value.get('source'), str) and isinstance(value.get('target'), str)
            and type(value.get('restore')) is bool)


def inspect_token(adapter, plan_digest):
    """inspect-connect-plan (read-only, one snapshot): {plan, active, served,
    unboundCurrent}, validated."""
    report = migrate(adapter, 'inspect-connect-plan', {'planDigest': plan_digest})
    served = report.get('served') if isinstance(report, dict) else None
    if (not isinstance(report, dict) or report.get('version') != INSPECTION_VERSION
            or (report.get('plan') is not None and not valid_record(report['plan']))
            or (report.get('active') is not None and not valid_record(report['active']))
            or (served is not None and (not isinstance(served, dict) or served.get('state') not in ('connected', 'unbound')
                                        or not isinstance(served.get('repository'), str)))
            or type(report.get('unboundCurrent')) is not bool):
        raise Refused('The connect token inspection is unreadable')
    return report


def token_refusal(reason, plan_digest, record=None):
    if reason == 'plan-aborted':
        at = (record or {}).get('updatedAt', 'unknown')
        return ConnectRefused(reason, 'The connect plan ' + plan_digest[:16] + ' was aborted (at ' + str(at) + ') by a '
                              'recovery; nothing was changed now; archive it with --abandon or --rollback --confirm '
                              + plan_digest)
    if reason == 'plan-connected':
        return ConnectRefused(reason, 'The connect plan ' + plan_digest[:16] + ' already recorded its connection; it only '
                              'finishes forward: --resume (or --recover) --confirm ' + plan_digest)
    if reason == 'unbound-changed':
        return ConnectRefused(reason, 'The database\'s newest connection record is no longer the unbound record the plan '
                              'started from (a restored backup?); nothing was changed; see ' + MANUAL)
    return ConnectRefused('plan-unknown', 'The database has no connect plan ' + plan_digest[:16] + '; nothing was changed')


def require_token(adapter, intent, allowed=('active',)):
    """V1: the token is this plan's (its repositories), in an allowed state,
    and (active) its unbound row is still the newest. Returns the inspection."""
    plan_ = intent['plan']
    report = inspect_token(adapter, intent['planDigest'])
    record = report['plan']
    if record is None:
        raise token_refusal('plan-unknown', intent['planDigest'])
    if (record['planDigest'] != intent['planDigest'] or record['source'].lower() != plan_['source']['repository'].lower()
            or record['target'].lower() != plan_['target'].lower()):
        raise ConnectRefused('plan-mismatch', 'The database\'s connect plan names other repositories than this intent')
    if record['state'] not in allowed:
        raise token_refusal('plan-' + record['state'] if record['state'] != 'active' else 'plan-unknown',
                            intent['planDigest'], record)
    if record['state'] == 'active' and not report['unboundCurrent']:
        raise token_refusal('unbound-changed', intent['planDigest'])
    return report


def binding_digests(adapter, policy_json, intake_json):
    """Go's revision of policy_json and digest of intake_json (binding-digests,
    no database): what a connection row records."""
    report = offline(adapter, 'binding-digests', {'policyJSON': policy_json, 'intakeConfigJSON': intake_json})
    if (not isinstance(report, dict) or report.get('version') != DIGESTS_VERSION
            or not rotation.DIGEST.fullmatch(str(report.get('revision')))
            or not rotation.DIGEST.fullmatch(str(report.get('intakeDigest'))) or type(report.get('freeze')) is not bool):
        raise Refused('The binding digests are unreadable')
    return report


def migration_identity(adapter):
    """The database's applied migrations equal the release migrator's whole
    catalog, no forward migration (the migration half of the pin): the
    catalog's digest, or runtime-unverifiable."""
    try:
        catalog = offline(adapter, 'describe-migrations', {})
        if (not isinstance(catalog, list) or not catalog or not all(
                isinstance(item, dict) and set(item) == {'filename', 'sha256'} for item in catalog)):
            raise ValueError('catalog')
        with adapter.database() as url:
            name = url.rsplit('/', 1)[-1].split('?', 1)[0]
            report = rotation.migrator(adapter, 'inspect-upgrade-migrations',
                                       {'databaseURL': url, 'database': name, 'sourceCatalog': catalog})
    except Refused:
        raise
    except Exception:
        raise ConnectRefused(RUNTIME_UNVERIFIABLE, 'The database\'s applied migrations cannot be read') from None
    names = [item['filename'] for item in catalog]
    if (not isinstance(report, dict) or report.get('state') != 'source-recorded' or report.get('recordedMigrations') != names
            or report.get('remainingMigrations')):
        raise ConnectRefused(RUNTIME_DIFFERS, 'The database\'s applied migrations are not the release migrator\'s catalog')
    return rotation.digest(catalog)


# --- the parked binding (live cluster and database) -----------------------------

def project_json_of(adapter, values):
    """The installed project manifest and its ConfigMap, which must agree."""
    project = (values.get('project') or {}).get('manifestJSON', '')
    if not isinstance(project, str) or not project:
        raise ConnectRefused(PARKED_DIFFERS, 'The unbound release installs no project manifest')
    name = rotation.project_config_name(rotation.text_digest(project))
    installed = (rotation.read_resource(adapter, 'configmap', name) or {}).get('data', {}).get('manifest.json')
    if installed != project:
        raise ConnectRefused(PARKED_DIFFERS, 'The project ConfigMap ' + name + ' is not the release\'s project manifest')
    return project


def parked_live(adapter, uid):
    """The parked binding as the cluster holds it: the frozen policy, intake
    configuration, project manifest and release values, and Go's digests."""
    live = rotation.live_binding(adapter, uid)
    if live['annotations'].get(rotation.BINDING_STATE_ANNOTATION) != 'unbound':
        raise ConnectRefused(NOT_UNBOUND, 'The authority ConfigMap does not record the installation unbound; nothing to '
                             'connect (./install.sh repository rotate serves another repository)')
    if live['policy'].get('freeze') is not True:
        raise ConnectRefused(PARKED_DIFFERS, 'The parked authority policy is not frozen')
    intake = disconnection.intake_config(adapter)
    values = rotation.helm_values(adapter)
    project = project_json_of(adapter, values)
    digests = binding_digests(adapter, live['policyJSON'], intake)
    return {'repository': rotation.repository(live['policy']['repository']), 'policyJSON': live['policyJSON'],
            'policy': live['policy'], 'intakeJSON': intake, 'projectJSON': project, 'values': values,
            'annotations': live['annotations'], 'digests': digests}


def differences(parked, row):
    """Where the live parked binding differs from the unbound row (by Go's
    digests and the project digest), as names."""
    found = []
    if parked['digests']['revision'] != row.get('authorityRevision'):
        found.append('policy revision')
    if parked['digests']['intakeDigest'] != row.get('intakeDigest'):
        found.append('intake digest')
    if (rotation.text_digest(parked['projectJSON']) != row.get('projectSHA256')
            or parked['policy'].get('projectSHA256') != row.get('projectSHA256')):
        found.append('project digest')
    if parked['repository'].lower() != str(row.get('repository', '')).lower():
        found.append('repository')
    return found


def unbound_row(adapter, parked):
    """The database's newest connected-or-unbound row: unbound, naming the
    parked repository, else layers-disagree."""
    report = rotation.inspect_binding(adapter, parked['repository'], parked['intakeJSON'])
    row = disconnection.served_row(report)
    if report.get('bound') is not False or row is None or row.get('state') != 'unbound' \
            or str(row.get('repository', '')).lower() != parked['repository'].lower():
        raise ConnectRefused(LAYERS_DISAGREE, 'The cluster records the installation unbound (parked on '
                             + parked['repository'] + ') but the database\'s newest connection record is '
                             + ('missing' if row is None else str(row.get('state'))[:20] + ' for '
                                + str(row.get('repository'))[:201]) + '; see ' + MANUAL)
    return row


def parked_content(adapter, uid, row, images_match, migrations=None):
    """V2: the runtime is parked by content: Go's revision of the live policy,
    the intake digest and the project digest equal the row's, the runtime is
    scaled down and frozen, the live images match (images_match(values)),
    and the database's migrations are the release migrator's whole catalog
    (and, migrations given, that catalog's digest). Returns the mismatches
    (empty when parked)."""
    try:
        parked = parked_live(adapter, uid)
    except Refused as refused:
        return [str(refused)]
    found = differences(parked, row)
    try:
        _, blocking = disconnection.scaled_down(adapter)
    except Refused as refused:
        blocking = [str(refused)]
    if blocking:
        found.append('not scaled down (' + '; '.join(blocking[:5]) + ')')
    if not images_match(parked['values']):
        found.append('images')
    try:
        identity = migration_identity(adapter)
        if migrations is not None and identity != migrations:
            found.append('migrations')
    except Refused:
        found.append('migrations')
    return found


# --- the render pin (design v4 section 2.5, v5 N-a, N-b) ------------------------

IMAGE_KEYS = ('image', 'components', 'migrator')


def live_images(values):
    """The image references of release values (the lock's keys)."""
    return {key: values.get(key) for key in IMAGE_KEYS}


def checkout_lock(adapter):
    import install
    path = adapter.options.get('--images')
    if not path:
        raise ConnectRefused(RUNTIME_UNVERIFIABLE, 'The configuration names no image lock')
    try:
        return install.image_lock(Path(path))
    except (OSError, ValueError):
        raise ConnectRefused(RUNTIME_UNVERIFIABLE, 'The image lock cannot be read') from None


def lock_images(lock):
    return {'image': lock['image'], 'components': lock['components'], 'migrator': lock['migrator']}


def same_images(values, lock):
    """The live release runs exactly the lock's images (its components and
    migrator digests, and its image repository and tag)."""
    image = values.get('image') or {}
    if any(image.get(key) != value for key, value in lock['image'].items()):
        return False
    components = values.get('components') or {}
    if any((components.get(name) or {}).get('digest') != entry['digest'] for name, entry in lock['components'].items()):
        return False
    return (values.get('migrator') or {}).get('digest') == lock['migrator']['digest']


def helm_json(adapter, *args):
    raw = adapter.run(adapter.helm + list(args), capture_output=True).stdout
    return json.loads(raw) if raw.strip() else None


def release_history(adapter):
    """[(revision, status)] of the runtime release, oldest first."""
    history = helm_json(adapter, 'history', rotation.RELEASE, '-n', rotation.NAMESPACE, '-o', 'json')
    if not isinstance(history, list) or not history:
        raise ConnectRefused(RUNTIME_UNVERIFIABLE, 'The runtime release history is unreadable')
    return [(entry['revision'], entry.get('status')) for entry in history
            if isinstance(entry, dict) and type(entry.get('revision')) is int]


def revision_values(adapter, revision):
    values = helm_json(adapter, 'get', 'values', rotation.RELEASE, '-n', rotation.NAMESPACE, '--revision', str(revision),
                       '-o', 'json')
    return values if isinstance(values, dict) else {}


def manifest_of(adapter, revision=None):
    args = ['get', 'manifest', rotation.RELEASE, '-n', rotation.NAMESPACE]
    if revision is not None:
        args += ['--revision', str(revision)]
    return adapter.run(adapter.helm + args, capture_output=True).stdout


def rendered(adapter, values):
    """The checkout's chart rendered at values (helm template, the live
    release name and namespace)."""
    import install
    directory = rotation.private_dir(Path(adapter.state) / rotation.BINDINGS)
    with tempfile.NamedTemporaryFile('w', suffix='.json', dir=directory) as handle:
        json.dump(values, handle)
        handle.flush()
        return adapter.run(adapter.helm + ['template', rotation.RELEASE, str(install.CHART), '--namespace',
                                           rotation.NAMESPACE, '-f', handle.name], capture_output=True).stdout


MIGRATOR_JOB = re.compile(r'^(  name: \S+-migrate-)\d+$', re.M)


def documents(text, revision):
    """The manifest's documents, normalized: split on '---', '# Source:'
    comment lines dropped, the migrator Job's revision-named name set to
    revision (the one revision-dependent field, templates/migrator.yaml:5),
    sorted by (apiVersion, kind, namespace, name). Nothing else changes."""
    result = []
    for raw in re.split(r'^---\s*$', text, flags=re.M):
        lines = [line.rstrip() for line in raw.splitlines() if line.strip() and not line.startswith('# Source:')]
        if not lines:
            continue
        body = '\n'.join(lines)
        if re.search(r'^kind: Job$', body, re.M) and re.search(r'app\.kubernetes\.io/component: migrator', body):
            body = MIGRATOR_JOB.sub(lambda match: match.group(1) + str(revision), body)
        key = tuple((re.search(r'^' + field + r': (.*)$', body, re.M) or [None, ''])[1] for field in ('apiVersion', 'kind'))
        meta = tuple((re.search(r'^  ' + field + r': (.*)$', body, re.M) or [None, ''])[1] for field in ('namespace', 'name'))
        result.append((key + meta, body))
    return sorted(result)


def compare_renders(expected, actual, revision):
    """The first 20 (kind/name, line) differences of two manifests."""
    a, b = documents(expected, revision), documents(actual, revision)
    found = []
    left, right = dict(a), dict(b)
    for key in sorted(set(left) | set(right)):
        name = key[1] + '/' + key[3]
        if key not in left or key not in right:
            found.append((name, 'document ' + ('missing' if key not in right else 'added')))
            continue
        if left[key] != right[key]:
            la, lb = left[key].splitlines(), right[key].splitlines()
            line = next((x for x, y in zip(la, lb) if x != y), (la + lb)[min(len(la), len(lb))] if la != lb else '')
            found.append((name, line.strip()[:120]))
        if len(found) >= 20:
            break
    return found


def git(*args):
    """git in the checkout (the chart tree check); stdout, or None on error."""
    import install
    try:
        result = subprocess.run(['git', '-C', str(install.ROOT)] + list(args), capture_output=True, text=True, timeout=30,
                                check=False)
    except (OSError, subprocess.TimeoutExpired):
        return None
    return result.stdout if result.returncode == 0 else None


def chart_paths(adapter):
    import install
    profile = adapter.options.get('--profile', install_options.BY_FLAG['--profile'].value)
    return [str(path) for path in install.chart_tree_files(adapter.platform, profile)]


def require_lock_tree(adapter, lock):
    """--to (v4 2.5c, v5 N-a): the chart and value files equal their tree at
    the image lock's source commit, and the checkout is clean over them."""
    commit = lock['image'].get('tag')
    if not commit:
        raise ConnectRefused(RUNTIME_UNVERIFIABLE, 'The image lock records no source commit to pin the chart to')
    if git('cat-file', '-e', commit + '^{commit}') is None:
        raise ConnectRefused(RUNTIME_UNVERIFIABLE, 'The image lock\'s source commit ' + commit[:12] + ' is not in the '
                             'checkout; fetch it first')
    paths = chart_paths(adapter)
    status = git('status', '--porcelain', '--untracked-files=all', '--', *paths)
    if status is None or status.strip():
        raise ConnectRefused(RUNTIME_DIFFERS, 'The chart or its value files have uncommitted changes in the checkout')
    for path in ('runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime',) + tuple(p for p in paths if '/helm/' not in p):
        if git('rev-parse', commit + ':' + path) != git('rev-parse', 'HEAD:' + path) or git('rev-parse', 'HEAD:' + path) is None:
            raise ConnectRefused(RUNTIME_DIFFERS, 'The checkout\'s ' + path + ' differs from the image lock\'s source commit '
                                 + commit[:12])


def pre_disconnect_revision(history, values_of):
    """The revision before the trailing run of runtime.unbound revisions (S6
    section 6.7): what a restore's bound branches rendered last."""
    revisions = [revision for revision, _ in history]
    index = len(revisions) - 1
    while index >= 0 and (values_of(revisions[index]).get('runtime') or {}).get('unbound') is True:
        index -= 1
    if index < 0 or index == len(revisions) - 1:
        return None
    return revisions[index]


def render_pin(adapter, plan_, upto=None):
    """The runtime is pinned to the live release (v4 2.5, v5 N-a/N-b), or
    runtime-differs / runtime-unverifiable naming what differs: the live
    images are the lock's; installer.chartTreeSHA, when the release records
    it, is the checkout's; the checkout renders the live values to the live
    manifest; --to: the chart tree equals the lock commit's; --restore: the
    pre-disconnect revision renders equal too. Returns the pin."""
    import install
    lock = checkout_lock(adapter)
    values = helm_json(adapter, 'get', 'values', rotation.RELEASE, '-n', rotation.NAMESPACE, '-o', 'json') or {}
    if not same_images(values, lock):
        raise ConnectRefused(RUNTIME_DIFFERS, 'The live release does not run the checkout\'s image lock (images); check out '
                             'the revision the cluster runs')
    profile = adapter.options.get('--profile', install_options.BY_FLAG['--profile'].value)
    tree = install.chart_tree_sha(adapter.platform, profile)
    recorded = (values.get('installer') or {}).get('chartTreeSHA')
    if recorded is not None and recorded != tree:
        raise ConnectRefused(RUNTIME_DIFFERS, 'The release was installed from another chart (installer.chartTreeSHA)')
    history = release_history(adapter)
    revision = history[-1][0]
    found = compare_renders(manifest_of(adapter), rendered(adapter, values), revision)
    if found:
        raise ConnectRefused(RUNTIME_DIFFERS, 'The checkout\'s chart renders the live values differently: '
                             + '; '.join(name + ' ' + line for name, line in found))
    if plan_.get('restore') is True:
        cache = {}

        def values_of(number):
            if number not in cache:
                cache[number] = revision_values(adapter, number)
            return cache[number]
        # A resumed (or recovered) connect's own upgrades come after the
        # planned revision (upto), or after the last unbound one: the
        # disconnect is looked up before them.
        if upto is None:
            unbound = [number for number, _ in history if (values_of(number).get('runtime') or {}).get('unbound') is True]
            upto = unbound[-1] if unbound else 0
        before = pre_disconnect_revision([item for item in history if item[0] <= upto], values_of)
        if before is None:
            raise ConnectRefused(RUNTIME_UNVERIFIABLE, 'The revision before the disconnect is not in the release history '
                                 '(pruned past --history-max?); see ' + MANUAL)
        found = compare_renders(manifest_of(adapter, before), rendered(adapter, values_of(before)), before)
        if found:
            raise ConnectRefused(RUNTIME_DIFFERS, 'The checkout\'s chart renders the pre-disconnect revision differently: '
                                 + '; '.join(name + ' ' + line for name, line in found))
    else:
        require_lock_tree(adapter, lock)
    return {'images': live_images(values), 'chartTreeSHA': tree, 'helmRevision': revision}


# --- the cluster marker and its heartbeat ---------------------------------------

def authority(adapter):
    resource = rotation.read_resource(adapter, 'configmap', rotation.AUTHORITY)
    if resource is None:
        raise Refused('The authority ConfigMap is missing')
    return resource


def version_of(resource):
    return str((resource.get('metadata') or {}).get('resourceVersion', ''))


def annotate(adapter, resource, *pairs, overwrite=False):
    """One conditional annotate of the authority ConfigMap at the
    resourceVersion of resource: True when it applied, False on a conflict
    (another writer, or an existing key without overwrite)."""
    args = ['annotate', 'configmap', rotation.AUTHORITY, '-n', rotation.NAMESPACE,
            '--resource-version=' + version_of(resource)] + (['--overwrite'] if overwrite else []) + list(pairs)
    return adapter.run(adapter.kubectl + args, capture_output=True, check=False).returncode == 0


def epoch(context):
    return str(int(context.get('wallclock', time.time)()))


def mark_cluster(adapter, intent, context):
    """Create the marker (create-only, at the read resourceVersion, no
    overwrite), or accept this plan's on resume; another plan's refuses."""
    expected = (intent['planDigest'], intent['plan']['target'])
    for _ in range(2):
        resource = authority(adapter)
        marker = rotation.connect_marker(resource)
        if marker == expected:
            return
        if marker is not None:
            raise ConnectRefused(CONNECT_IN_PROGRESS, 'Another repository connect (plan ' + marker[0] + ', to ' + marker[1]
                                 + ') holds the authority ConfigMap; finish it, or clear it with ./install.sh repository '
                                 'connect --clear-marker --confirm ' + marker[0])
        if annotate(adapter, resource, rotation.CONNECT_PLAN_ANNOTATION + '=' + expected[0],
                    rotation.CONNECT_TARGET_ANNOTATION + '=' + expected[1],
                    rotation.CONNECT_HEARTBEAT_ANNOTATION + '=' + epoch(context)):
            if rotation.connect_marker(authority(adapter)) == expected:
                return
    raise ConnectRefused(MARKER_CHANGED, 'The connect marker could not be written (the authority ConfigMap changed '
                         'concurrently); resume to try again')


def require_marker(adapter, intent, resource=None):
    marker = rotation.connect_marker(resource if resource is not None else authority(adapter))
    if marker != (intent['planDigest'], intent['plan']['target']):
        raise ConnectRefused(MARKER_CHANGED, 'The cluster\'s connect marker is ' + ('gone' if marker is None else
                             'another plan\'s (' + marker[0][:16] + ')') + '; refusing before any effect')


def remove_marker(adapter, keys, plan_digest=None):
    """Remove keys (those present) in one conditional annotate, re-read and
    require them absent; one retry on a conflict. plan_digest: only this
    plan's marker is removed (another's refuses)."""
    for _ in range(3):
        resource = authority(adapter)
        marker = rotation.connect_marker(resource)
        if plan_digest is not None and marker is not None and marker[0] != plan_digest:
            raise ConnectRefused(MARKER_CHANGED, 'The connect marker names another plan (' + marker[0][:16] + '); it is '
                                 'not removed')
        annotations = (resource.get('metadata') or {}).get('annotations') or {}
        present = [key for key in keys if key in annotations]
        if not present:
            return
        annotate(adapter, resource, *[key + '-' for key in present])
    resource = authority(adapter)
    if any(key in ((resource.get('metadata') or {}).get('annotations') or {}) for key in keys):
        raise ConnectRefused(MARKER_CHANGED, 'The connect marker removal was not confirmed; nothing was archived; run the '
                             'same command again')


class Heartbeat:
    """The marker's advisory heartbeat (design v4 L1): a background thread
    refreshes connect-heartbeat every HEARTBEAT_INTERVAL seconds,
    conditional on the resourceVersion it read, while the connect runs (long
    installer and Helm calls included). A marker no longer this plan's
    stops it and marks it lost: the next barrier refuses."""

    def __init__(self, adapter, intent, context):
        self.adapter, self.intent, self.context = adapter, intent, context
        self.stopped = threading.Event()
        self.lost = False
        self.ticks = 0
        self.thread = None

    def tick(self):
        expected = (self.intent['planDigest'], self.intent['plan']['target'])
        for _ in range(2):
            try:
                resource = authority(self.adapter)
                if rotation.connect_marker(resource) != expected:
                    self.lost = True
                    return False
                if annotate(self.adapter, resource, rotation.CONNECT_HEARTBEAT_ANNOTATION + '=' + epoch(self.context),
                            overwrite=True):
                    self.ticks += 1
                    return True
            except Exception:
                pass
        return False

    def run(self):
        wait = self.context.get('heartbeatWait', self.stopped.wait)
        while not self.stopped.is_set():
            if wait(self.context.get('heartbeatSeconds', HEARTBEAT_INTERVAL)) is True and self.stopped.is_set():
                return
            if self.stopped.is_set() or not self.tick() and self.lost:
                return

    def start(self):
        if self.thread is None:
            self.thread = threading.Thread(target=self.run, name='connect-heartbeat', daemon=True)
            self.thread.start()
        return self

    def stop(self):
        self.stopped.set()
        if self.thread is not None:
            self.thread.join(timeout=30)
            self.thread = None


def wait_unchanged(adapter, plan_digest, context):
    """L1: the recovering machine's own monotonic clock watches the marker
    and the ConfigMap's resourceVersion stay unchanged for HEARTBEAT_TTL
    seconds; a change refuses connect-live (a connect may be running)."""
    sleep = context.get('sleep', time.sleep)
    clock = context.get('clock', time.monotonic)
    ttl = context.get('heartbeatTTL', HEARTBEAT_TTL)
    first = authority(adapter)
    observed = (version_of(first), rotation.connect_marker(first),
                ((first.get('metadata') or {}).get('annotations') or {}).get(rotation.CONNECT_HEARTBEAT_ANNOTATION))
    if observed[1] is not None and observed[1][0] != plan_digest:
        raise ConnectRefused(MARKER_CHANGED, 'The connect marker names another plan (' + observed[1][0][:16] + ')')
    start = clock()
    while clock() - start < ttl:
        sleep(min(WATCH_POLL_SECONDS, ttl))
        current = authority(adapter)
        now = (version_of(current), rotation.connect_marker(current),
               ((current.get('metadata') or {}).get('annotations') or {}).get(rotation.CONNECT_HEARTBEAT_ANNOTATION))
        if now != observed:
            raise ConnectRefused(CONNECT_LIVE, 'The authority ConfigMap changed while it was watched (heartbeat %s): a '
                                 'connect may be running; try again once it has stayed unchanged for %d seconds'
                                 % (now[2], ttl))
    return observed


# --- the phase-aware expectation table (design v3 2.6, v4 L5) -------------------

# For each phase, what the layers must hold when the connect's own resume
# reaches it: local (the served record: unbound on the parked repository, or
# absent), cluster (binding-state), marker (absent, or this plan's) and token
# (the states admitted). Only tightens: every value is tied to this plan.
EXPECTATIONS = {
    'validate': {'cluster': 'unbound', 'marker': ('absent', 'plan'), 'token': ('none', 'active')},
    'snapshot': {'cluster': 'unbound', 'marker': ('absent', 'plan'), 'token': ('none', 'active')},
    'mark': {'cluster': 'unbound', 'marker': ('absent', 'plan'), 'token': ('none', 'active')},
    'credentials': {'cluster': 'unbound', 'marker': ('plan',), 'token': ('active',)},
    'identities': {'cluster': 'unbound', 'marker': ('plan',), 'token': ('active',)},
    'upgrade': {'cluster': 'unbound', 'marker': ('plan',), 'token': ('active',)},
    'record': {'cluster': 'unbound', 'marker': ('plan',), 'token': ('active', 'connected')},
    'verify': {'cluster': 'unbound', 'marker': ('plan',), 'token': ('connected',)},
    rotation.DONE: {'cluster': 'bound', 'marker': ('absent',), 'token': ('connected',)},
}


def annotations_removed(adapter, intent, phase, resource):
    """Whether verify may find the unbound annotation and the marker already
    removed: from step 3 on (it recorded the removal), and at step 2 when a
    crash fell between the removal and its save. Step 2 is admitted only on
    that crash's exact signature, the binding-state annotation and the
    marker both absent (remove_marker drops them in one annotate), so a
    concurrent disconnect's unbound is never removed by this resume (#1801);
    and only when the database proves the connect this intent's: its token
    connected with the connection id the intent recorded, and that row the
    newest served one (verify_steps re-checks both and redoes the removal,
    which is idempotent)."""
    if phase != 'verify':
        return False
    step = intent.get('verifyStep', 0)
    if step >= 3:
        return True
    if step != 2:
        return False
    # Literally absent: an explicit binding-state=bound is not the crash's
    # signature either (binding_state_annotation reads it as None).
    annotations = ((resource or {}).get('metadata') or {}).get('annotations') or {}
    if rotation.BINDING_STATE_ANNOTATION in annotations or rotation.connect_marker(resource) is not None:
        return False
    recorded = (intent.get('completed') or {}).get('record') or {}
    report = inspect_token(adapter, intent['planDigest'])
    token, served = report['plan'], report.get('served') or {}
    return (token is not None and token['state'] == 'connected' and bool(recorded.get('connectionID'))
            and token['connectionID'] == recorded['connectionID'] and served.get('id') == recorded['connectionID']
            and served.get('state') == 'connected')


def expect_layers(adapter, intent, phase):
    """The owning command's resume check: each layer holds what the phase
    expects for this plan, else layers-disagree naming the layer."""
    expected = EXPECTATIONS[phase]
    plan_ = intent['plan']
    record = rotation.unbound_record(adapter.state)
    served = rotation.served_record(adapter.state)
    if phase != rotation.DONE and served is not None and record is None and served['clusterUID'] in rotation.owned_cluster_uids(adapter.state):
        raise ConnectRefused(LAYERS_DISAGREE, 'The local served record says bound (' + served['repository'] + ')')
    if record is not None and record['repository'].lower() != plan_['source']['repository'].lower():
        raise ConnectRefused(LAYERS_DISAGREE, 'The local served record is parked on another repository ('
                             + record['repository'] + ')')
    resource = authority(adapter)
    removed = annotations_removed(adapter, intent, phase, resource)
    state = rotation.binding_state_annotation(resource) or 'bound'
    if state != expected['cluster'] and not removed:
        raise ConnectRefused(LAYERS_DISAGREE, 'The authority ConfigMap records the installation ' + state + ', but phase '
                             + phase + ' expects ' + expected['cluster'])
    marker = rotation.connect_marker(resource)
    seen = 'absent' if marker is None else 'plan' if marker == (intent['planDigest'], plan_['target']) else 'other'
    if seen not in expected['marker'] and not (removed and seen == 'absent'):
        raise ConnectRefused(LAYERS_DISAGREE if seen != 'other' else MARKER_CHANGED, 'The connect marker is ' + seen
                             + ' (phase ' + phase + ' expects ' + ' or '.join(expected['marker']) + ')')
    report = inspect_token(adapter, intent['planDigest'])
    token = 'none' if report['plan'] is None else report['plan']['state']
    if token not in expected['token']:
        if token in ('aborted', 'connected'):
            raise token_refusal('plan-' + token, intent['planDigest'], report['plan'])
        raise ConnectRefused(LAYERS_DISAGREE, 'The connect token is ' + token + ' (phase ' + phase + ' expects '
                             + ' or '.join(expected['token']) + ')')
    if token == 'none' and report['active'] is not None:
        raise ConnectRefused(CONNECT_IN_PROGRESS, 'Another connect plan is active in the database ('
                             + report['active']['planDigest'][:16] + '); finish or clear it first')
    return report


# --- the plan --------------------------------------------------------------------

def home_recorded(adapter, home, uid):
    try:
        rotation.home_binding(adapter, home, uid)
        return True
    except Refused:
        return False


def served_before(adapter, target, account_id):
    """Whether the database's recent connection records show the target
    connected (decision 3's verification of a built-in target)."""
    import install
    try:
        report = rotation.inspect_binding(adapter, target, install.intake_config_json(target, account_id))
    except Exception:
        return False
    return any(isinstance(row, dict) and row.get('state') == 'connected'
               and str(row.get('repository', '')).lower() == target.lower() for row in report['connections'])


def plan(adapter, target=None, manifest_path=None, restore=False):
    """The connect plan, read-only and deterministic: its digest is the
    --confirm token."""
    if adapter.platform in rotation.REFUSED_PLATFORMS:
        raise Refused('Repository connect is refused on ' + adapter.platform + ': ' + rotation.REFUSED_PLATFORMS[adapter.platform])
    if adapter.options.get('--build-bundle') not in (None, False):
        raise Refused('Repository connect is refused with a build bundle: ' + rotation.install_rotation.RULES[3].reason)
    if adapter.options.get('--profile', install_options.BY_FLAG['--profile'].value) != 'verification':
        raise Refused('Repository connect needs the verification profile: a project manifest is only accepted with it')
    if type(restore) is not bool or (restore and (target is not None or manifest_path is not None)):
        raise Refused('--restore takes no --to and no --project-manifest: it serves the parked binding again')
    uid = rotation.cluster_uid(adapter)
    served = rotation.served_record(adapter.state)
    record = rotation.unbound_record(adapter.state)
    if served is not None and record is None and served['clusterUID'] in rotation.owned_cluster_uids(adapter.state):
        raise ConnectRefused(NOT_UNBOUND, 'The installation serves ' + served['repository'] + '; nothing to connect')
    parked = parked_live(adapter, uid)
    source = parked['repository']
    if record is not None and record['repository'].lower() != source.lower():
        raise ConnectRefused(LAYERS_DISAGREE, 'The local served record is parked on ' + record['repository']
                             + ' but the cluster on ' + source)
    row = unbound_row(adapter, parked)
    found = differences(parked, row)
    if found:
        raise ConnectRefused(PARKED_DIFFERS, 'The parked binding differs from the database\'s unbound record ('
                             + ', '.join(found) + '); see ' + MANUAL)
    marker = rotation.connect_marker({'metadata': {'annotations': parked['annotations']}})
    if marker is not None:
        raise ConnectRefused(CONNECT_IN_PROGRESS, 'A repository connect (plan ' + marker[0] + ', to ' + marker[1]
                             + ') holds the authority ConfigMap; resume, recover or clear it first')
    if rotation.home_marker({'metadata': {'annotations': parked['annotations']}}) is not None:
        raise ConnectRefused(rotation.HOME_PLAN_ACTIVE, 'A repository set-home holds the authority ConfigMap; finish or '
                             'clear it first')
    # The database's head once a home chain exists (#1757 S8b); before, the
    # local record or the configuration (S7's interim rule below).
    import install_repository_home
    home = install_repository_home.interim_home(adapter)
    if not home:
        raise Refused('No home repository is recorded; it cannot be planned')
    home = rotation.repository(home)
    if home.lower() in project_install.REFERENCES:
        raise Refused('Repository connect is refused for a built-in reference installation (' + home + ')')
    account = disconnection.account_of(adapter, uid, source)
    if restore:
        target = source
    else:
        target = rotation.repository(target)
        if target.lower() == source.lower():
            raise ConnectRefused(PARKED_REPOSITORY, target + ' is the parked repository: serve it again with '
                                 './install.sh repository connect --restore')
        if target.lower() == home.lower() and home_recorded(adapter, home, uid):
            raise ConnectRefused(HOME_RECORDED, 'The home binding of ' + home + ' is recorded: return to it with '
                                 './install.sh repository connect --restore, then ./install.sh repository rotate --restore')
    allowlist, granting = rotation.planned_allowlist(adapter, uid, target, home)
    # The store reads the head entry of every target, built-in ones too
    # (ConnectRepository): the plan admits and pins by the same entry. A
    # delivery grant stays the rotation's (none for a built-in target).
    entry = rotation.allowlist_entry(allowlist, target)
    if entry is None and not restore:
        if not rotation.built_in(target, home) or target.lower() == home.lower():
            raise rotation.AllowlistRefused(rotation.NOT_ALLOWLISTED, 'Target ' + target + ' is outside the allowlist; add '
                                            'it with ./install.sh repository allowlist --add ' + target)
        if not served_before(adapter, target, account['actorID']):
            raise ConnectRefused(UNVERIFIED, target + ' is unverified: the database has never recorded it served, and the '
                                 'built-in class trusts only local state; add it to the allowlist with ./install.sh '
                                 'repository allowlist --add ' + target + ' ...')
    with tempfile.TemporaryDirectory() as scratch:
        if restore:
            candidate = Path(scratch) / 'parked.project.json'
            candidate.write_text(parked['projectJSON'])
            manifest_path = restore_manifest_path(adapter.state, source)
            try:
                manifest = project_install.load(candidate, target)
            except ValueError as error:
                raise Refused('The parked project manifest is not a valid project manifest: ' + str(error)) from None
            variant_from = candidate.resolve()
        else:
            try:
                manifest = project_install.load(manifest_path, target)
            except ValueError as error:
                raise Refused(str(error)) from None
            variant_from = Path(manifest_path).resolve()
        pin_ = restore_pin(manifest, entry) if restore else rotation.manifest_digest(manifest)
        if entry is not None and entry['manifestSHA256'] != pin_:
            raise rotation.AllowlistRefused(rotation.ALLOWLIST_MANIFEST_DIFFERS, 'The project manifest of ' + target
                                            + ' is not the one its allowlist entry pins')
        if len(json.dumps(manifest, sort_keys=True, indent=2).encode()) + 65 > project_install.MAX_BYTES:
            raise Refused('The target manifest is too large for the installer state copy')
        reader = rotation.source_reader_repository(adapter, uid)
        if reader is not None and reader != target:
            raise Refused('The source read credential Secret ' + rotation.SOURCE_READER + ' belongs to another repository')
        grant = None
        if target != home and granting is not None and granting.get('delivery') is not None:
            if granting['delivery'].get('environment') == parked['policy'].get('environment'):
                grant = granting['delivery']
        account = rotation.check_account(adapter, uid, target, source)
        document, variant = adapter.variant(target, variant_from, home,
                                            **({'delivery_grant': grant} if grant is not None else {}))
    delivered = any(variant.options.get(flag) not in (None, False) for flag in rotation.install_rotation.DELIVERY_FLAGS)
    delivery_grant = rotation.planned_delivery_grant(granting if target != home else None, grant, delivered, manifest)
    if target != home and delivered and (delivery_grant is None or delivery_grant['state'] != 'kept'):
        raise Refused('Delivery settings never cross repositories without a matching allowlist delivery grant')
    if delivery_grant is not None and delivery_grant['state'] == 'kept':
        rotation.refuse_delivery_scope(adapter.platform, variant.options, manifest, grant['environment'])
        rotation.refuse_delivery_collisions(adapter, uid, manifest, target, home)
    rotation.require_immutable_kept(adapter, variant.options)
    ruleset = rotation.existing_ruleset(manifest) if rotation._merge(variant.options) else None
    pin = render_pin(adapter, {'restore': restore})
    manifest_file = str(Path(manifest_path).resolve())
    plan_ = {'version': rotation.VERSION, 'operation': OPERATION, 'connect': True, 'platform': adapter.platform,
             'cluster': adapter.cluster, 'clusterUID': uid, 'configurationSHA256': adapter.configuration, 'home': home,
             'target': target, 'restore': restore,
             'source': {'repository': source, 'parked': True, 'policySHA256': rotation.text_digest(parked['policyJSON']),
                        'projectSHA256': parked['policy'].get('projectSHA256', '')},
             'unboundRow': {key: row.get(key) for key in ('authorityRevision', 'projectSHA256', 'intakeDigest', 'actor',
                                                           'reason')},
             'manifest': {'path': manifest_file, 'sha256': rotation.manifest_digest(manifest), 'pin': pin_},
             'ruleset': ({'action': 'adopt', 'id': ruleset} if ruleset else {'action': 'create'})
             if rotation._merge(variant.options) else {'action': 'none'},
             'account': account,
             'variant': {'options': {flag: (manifest_file if flag == '--project-manifest' else rotation.plain(value))
                                     for flag, value in sorted(variant.options.items())},
                         'dropped': sorted(variant.dropped), 'extra': list(adapter.extra)},
             'delivery': ('kept' if variant.options.get('--delivery') else
                          'dropped' if adapter.options.get('--delivery') else 'off'),
             'residual': rotation.residual(variant.dropped),
             'allowlist': (None if allowlist is None else
                           {'revision': allowlist['revision'], 'digest': allowlist['digest'], 'entry': entry}),
             'runtime': pin,
             'phases': list(PHASES)}
    if delivery_grant is not None:
        plan_['deliveryGrant'] = delivery_grant
    return plan_


def restore_pin(manifest, entry):
    """The reviewed-manifest digest a restore presents to the allowlist
    (store ConnectRequest.ManifestSHA256): an entry pins the manifest as
    reviewed, before phase 0 filled its merge rule, so the parked (filled)
    manifest is also tried with the placeholder rule (1). Without an entry,
    the parked manifest's own digest."""
    candidates = [rotation.manifest_digest(manifest)]
    merge = manifest.get('merge') if isinstance(manifest, dict) else None
    if isinstance(merge, dict) and merge.get('rulesetID') not in (None, 1):
        candidates.append(rotation.manifest_digest(dict(manifest, merge=dict(merge, rulesetID=1))))
    if entry is None:
        return candidates[0]
    for candidate in candidates:
        if candidate == entry['manifestSHA256']:
            return candidate
    raise rotation.AllowlistRefused(rotation.ALLOWLIST_MANIFEST_DIFFERS, 'The parked project manifest of '
                                    + manifest.get('repository', '?') + ' is not the one its allowlist entry pins')


def restore_manifest_path(state, repository_):
    return Path(state) / rotation.BINDINGS / 'manifests' / (rotation.binding_name(repository_) + '.connect.project.json')


# --- phases ------------------------------------------------------------------------

def recheck_pin(adapter, intent):
    planned = intent['plan']['runtime']
    pin = render_pin(adapter, intent['plan'], planned['helmRevision'])
    if (pin['images'], pin['chartTreeSHA']) != (planned['images'], planned['chartTreeSHA']):
        raise ConnectRefused(RUNTIME_DIFFERS, 'The runtime pin changed since the plan (images or chart)')
    snapshot = intent['completed'].get('snapshot')
    if snapshot is not None and migration_identity(adapter) != snapshot['migrations']:
        raise ConnectRefused(RUNTIME_DIFFERS, 'The database\'s migrations changed since the snapshot')
    return pin


def phase_validate(adapter, intent, context):
    plan_ = intent['plan']
    uid = rotation.cluster_uid(adapter)
    if uid != plan_['clusterUID']:
        raise Refused('Cluster identity changed since the plan')
    parked = parked_live(adapter, uid)
    if rotation.text_digest(parked['policyJSON']) != plan_['source']['policySHA256']:
        raise ConnectRefused(PARKED_DIFFERS, 'The parked authority policy changed since the plan')
    found = differences(parked, dict(plan_['unboundRow'], repository=plan_['source']['repository']))
    if found:
        raise ConnectRefused(PARKED_DIFFERS, 'The parked binding differs from the planned unbound record (' + ', '.join(found)
                             + ')')
    row = unbound_row(adapter, parked)
    if {key: row.get(key) for key in plan_['unboundRow']} != plan_['unboundRow']:
        raise ConnectRefused(LAYERS_DISAGREE, 'The database\'s unbound record changed since the plan')
    if plan_['restore']:
        rotation.write_state(Path(plan_['manifest']['path']), json.loads(parked['projectJSON']))
    manifest = project_install.load(plan_['manifest']['path'], plan_['target'])
    if rotation.manifest_digest(manifest) != plan_['manifest']['sha256']:
        raise Refused('The target manifest changed since the plan')
    rotation.recheck_allowlist(adapter, plan_, 'validate')
    rotation.recheck_delivery_grant(adapter, plan_, 'validate')
    reader = rotation.source_reader_repository(adapter, uid)
    if reader is not None and reader != plan_['target']:
        raise Refused('The source read credential Secret ' + rotation.SOURCE_READER + ' belongs to another repository')
    if rotation.check_account(adapter, uid, plan_['target'], plan_['source']['repository']) != plan_['account']:
        raise Refused('The installed GitHub credentials changed since the plan')
    # The v1 record only while the database records no home, else only the
    # v2 cache from its head (#1757 S8b, H5).
    import install_repository_home
    install_repository_home.require_home(adapter, plan_['home'])
    recheck_pin(adapter, intent)
    return rotation.validated_target(adapter, intent, manifest)


def snapshot_path(state, intent):
    return Path(state) / rotation.BINDINGS / SNAPSHOTS / (
        rotation.binding_name(intent['plan']['source']['repository']) + '.' + intent['planDigest'][:16] + '.json')


def phase_snapshot(adapter, intent, context):
    """The unbound release values (rollback re-applies them), the parked
    documents (the restore's byte checks), the credential versions (the
    re-scope's), and the pin's migration identity."""
    plan_ = intent['plan']
    parked = parked_live(adapter, plan_['clusterUID'])
    if rotation.text_digest(parked['policyJSON']) != plan_['source']['policySHA256']:
        raise ConnectRefused(PARKED_DIFFERS, 'The parked authority policy changed since the plan')
    credentials, _ = rotation.stored_credentials(adapter, plan_['clusterUID'], plan_['source']['repository'])
    if sorted(credentials) != plan_['account']['credentials'] or any(
            found['repository'] != plan_['source']['repository'] for found in credentials.values()):
        raise Refused('The installed GitHub credentials changed since the plan')
    document = {'version': SNAPSHOT_VERSION, 'planDigest': intent['planDigest'], 'repository': plan_['source']['repository'],
                'policyJSON': parked['policyJSON'], 'intakeJSON': parked['intakeJSON'], 'projectJSON': parked['projectJSON'],
                'values': parked['values']}
    path = snapshot_path(adapter.state, intent)
    rotation.write_state(path, document)
    return {'path': str(path), 'sha256': rotation.digest(document), 'migrations': migration_identity(adapter),
            'valuesSHA256': rotation.digest(parked['values']),
            'credentialVersions': {name: found['resourceVersion'] for name, found in sorted(credentials.items())}}


def parked_document(intent):
    """The snapshot phase 1 recorded, unchanged (Rotation's restore checks
    and the rollback read it)."""
    snapshot = (intent.get('completed') or {}).get('snapshot')
    document = rotation.read_state(snapshot['path']) if snapshot else None
    if not isinstance(document, dict) or rotation.digest(document) != snapshot['sha256'] \
            or document.get('planDigest') != intent['planDigest']:
        raise Refused('The connect\'s snapshot is missing or changed since phase 1; see ' + MANUAL)
    return document


def phase_mark(adapter, intent, context):
    plan_ = intent['plan']
    report = migrate(adapter, 'register-connect-plan', {'planDigest': intent['planDigest'],
                                                        'source': plan_['source']['repository'], 'target': plan_['target']})
    if not isinstance(report, dict) or report.get('version') != PLAN_VERSION or not valid_record(report.get('plan')) \
            or report['plan']['state'] != 'active':
        raise Refused('The connect plan was not registered')
    # V1, after the register committed and before the marker.
    require_token(adapter, intent)
    mark_cluster(adapter, intent, context)
    return {'registered': report['plan']['unboundConnectionID'], 'marked': True}


def barrier(adapter, intent, phase, heartbeat=None):
    """Before an effectful phase (V1): the heartbeat still holds the marker,
    the marker is this plan's, the token is active (record also admits
    connected: a retry), and the pin holds."""
    if heartbeat is not None and heartbeat.lost:
        raise ConnectRefused(MARKER_CHANGED, 'The connect marker was taken over while the connect ran; refusing')
    require_marker(adapter, intent)
    require_token(adapter, intent, ('active', 'connected') if phase == 'record' else ('active',))
    if phase != 'record':
        recheck_pin(adapter, intent)


def installer_barrier(reader, intent, phase):
    """Rotation.barrier: the same marker and token checks from inside the
    installer run (reader: install.py's migrator reader)."""
    import types
    adapter = types.SimpleNamespace(state=reader.state, run=reader.run, kubectl=reader.kubectl, helm=reader.helm,
                                    provider=reader.provider, database=reader.database)
    require_marker(adapter, intent)
    require_token(adapter, intent)


def phase_credentials(adapter, intent, context):
    import github_client
    plan_ = intent['plan']
    source, target, uid = plan_['source']['repository'], plan_['target'], plan_['clusterUID']
    rotation.recheck_allowlist(adapter, plan_, 'credentials')
    rotation.recheck_delivery_grant(adapter, plan_, 'credentials')
    account = (plan_['account']['actorID'], plan_['account']['actorLogin'])
    versions = intent['completed']['snapshot']['credentialVersions']
    rescoped = {}
    for name in plan_['account']['credentials']:
        if plan_['restore']:
            found, _ = rotation.stored_credentials(adapter, uid, source)
            if found[name]['repository'] != source:
                raise Refused('The credential ' + name + ' is not scoped to ' + source)
            rescoped[name] = {'name': name, 'repository': source, 'rescoped': False}
        else:
            rescoped[name] = github_client.rescope(rotation.secrets_api(adapter), adapter.kubectl, uid, name, source, target,
                                                   intent, account, versions[name])
        rescoped[name]['resourceVersion'] = (rotation.read_resource(adapter, 'secret', name) or {}).get(
            'metadata', {}).get('resourceVersion', '')
    receipt = None
    validated = intent['completed']['validate']
    if validated['rulesetID'] is not None:
        import github_merge_install
        path = github_merge_install.receipt_path(adapter.state, target)
        found = github_merge_install.read_receipt(path)
        if (not isinstance(found, dict) or found.get('repository') != target or found.get('state') != 'ready'
                or found.get('id') != validated['rulesetID']):
            raise Refused('The target\'s merge-protection receipt does not confirm its rule')
        receipt = {'path': str(path), 'id': found['id']}
    return {'credentials': rescoped, 'mergeReceipt': receipt}


def unfrozen_variant(frozen_json):
    """The frozen policy with freeze reverted (the verification profile's
    false): every other key unchanged (store freezeVariant)."""
    document = json.loads(frozen_json)
    if not isinstance(document, dict) or document.get('freeze') is not True:
        raise Refused('The installed policy is not frozen')
    document['freeze'] = False
    return json.dumps(document, sort_keys=True)


def phase_install(adapter, intent, context):
    """Phases 4 and 5: the installer run (its own barriers inside), then the
    live frozen policy and its unfrozen variant (M2)."""
    validated = intent['completed']['validate']
    document = rotation.read_state(validated['variantPath'])
    if rotation.digest(document) != validated['variantSHA256']:
        raise Refused('The connect variant document changed')
    rotation.recheck_delivery_grant(adapter, intent['plan'], 'upgrade')
    adapter.install(Path(validated['variantPath']), intent['planDigest'])
    current = rotation.read_intent(adapter.state)
    if current is None or current['planDigest'] != intent['planDigest'] or 'identities' not in current['completed']:
        raise Refused('The installer did not configure the identities under this connect')
    intent['completed']['identities'] = current['completed']['identities']
    plan_ = intent['plan']
    live = rotation.live_binding(adapter, plan_['clusterUID'])
    if (live['policy'].get('repository') != plan_['target'] or live['policy'].get('freeze') is not True
            or rotation.text_digest(live['policyJSON']) != intent['completed']['identities']['policySHA256']):
        raise Refused('The runtime release does not hold the connect\'s frozen policy')
    if (rotation.helm_values(adapter).get('runtime') or {}).get('unbound'):
        raise Refused('The runtime release is still unbound')
    if plan_['restore'] and json.loads(live['policyJSON']) != json.loads(parked_document(intent)['policyJSON']):
        raise Refused('The restored policy is not the parked one')
    return {'frozenPolicyJSON': live['policyJSON'], 'policyJSON': unfrozen_variant(live['policyJSON']),
            'policySHA256': rotation.text_digest(live['policyJSON'])}


def phase_record(adapter, intent, context):
    plan_ = intent['plan']
    upgraded = intent['completed']['upgrade']
    live = rotation.live_binding(adapter, plan_['clusterUID'])
    if live['policyJSON'] != upgraded['frozenPolicyJSON']:
        raise Refused('The live policy is no longer the frozen policy the upgrade installed')
    intake = disconnection.intake_config(adapter)
    report = migrate(adapter, 'connect-repository', {'planDigest': intent['planDigest'],
                                                     'frozenPolicyJSON': upgraded['frozenPolicyJSON'],
                                                     'policyJSON': upgraded['policyJSON'], 'intakeConfigJSON': intake,
                                                     'manifestSHA256': plan_['manifest']['pin']})
    if (not isinstance(report, dict) or report.get('version') != CONNECT_VERSION or report.get('state') != 'connected'
            or str(report.get('repository', '')).lower() != plan_['target'].lower()
            or not rotation.DIGEST.fullmatch(str(report.get('authorityRevision')))
            or not rotation.DIGEST.fullmatch(str(report.get('frozenRevision')))
            or not isinstance(report.get('connectionID'), str) or not report['connectionID']):
        raise Refused('The connection was not recorded for the target')
    if plan_['restore'] and report['frozenRevision'] != plan_['unboundRow']['authorityRevision']:
        raise Refused('The recorded frozen revision is not the parked one')
    rotation._kubectl(adapter, 'annotate', '--overwrite', 'configmap', rotation.AUTHORITY, '-n', rotation.NAMESPACE,
                      rotation.SERVED_ANNOTATION + '=' + plan_['target'], rotation.ROTATION_ANNOTATION + '=' + intent['planDigest'])
    return {key: report[key] for key in ('connectionID', 'authorityRevision', 'frozenRevision', 'projectSHA256',
                                         'intakeDigest', 'recovered')}


def wait_rolled_out(adapter, context):
    sleep = context.get('sleep', time.sleep)
    clock = context.get('clock', time.monotonic)
    deadline = clock() + context.get('podSeconds', POD_WAIT_SECONDS)
    while True:
        try:
            rotation.rolled_out(adapter)
            return
        except Refused:
            if clock() >= deadline:
                raise
        sleep(POD_POLL_SECONDS)


def verify_steps(adapter, state, context, save=None, heartbeat=None):
    """Verify's steps, each idempotent and re-checked (state: target, home,
    restore, intake setting, policyJSON, connectionID, authorityRevision,
    planDigest, step). save(step) records progress."""
    report = inspect_token(adapter, state['planDigest'])
    record = report['plan']
    served = report.get('served') or {}
    if (record is None or record['state'] != 'connected' or record['connectionID'] != state['connectionID']
            or served.get('id') != state['connectionID'] or served.get('authorityRevision') != state['authorityRevision']):
        raise ConnectRefused(LAYERS_DISAGREE, 'The database does not record this connect\'s connection as the newest')
    step = state.get('step', 0)
    if step < 1:
        values = rotation.helm_values(adapter)
        current = (values.get('authority') or {}).get('policyJSON')
        if current != state['policyJSON']:
            if not isinstance(current, str) or not disconnection.same_but_freeze(json.loads(current), json.loads(state['policyJSON'])) \
                    and not disconnection.same_but_freeze(json.loads(state['policyJSON']), json.loads(current)):
                raise Refused('The release policy differs from the connect\'s beyond freeze')
            values['authority']['policyJSON'] = state['policyJSON']
            rotation.apply_values(adapter, values)
        wait_rolled_out(adapter, context)
        live = rotation.live_binding(adapter, state['clusterUID'])
        if live['policyJSON'] != state['policyJSON']:
            raise Refused('The runtime does not hold the unfrozen policy')
        step = 1
        save and save(step)
    if step < 2:
        if state['restore']:
            rotation.require_home_cursor(adapter, state['target'], disconnection.intake_config(adapter), pause=True)
        values = rotation.helm_values(adapter)
        if values['runtime'].get('intakePaused') is not False:
            values['runtime']['intakePaused'] = False
            rotation.apply_values(adapter, values)
        step = 2
        save and save(step)
    if step < 3:
        if heartbeat is not None:
            heartbeat.stop()
        remove_marker(adapter, (rotation.BINDING_STATE_ANNOTATION,) + rotation.CONNECT_ANNOTATIONS, state['planDigest'])
        step = 3
        save and save(step)
    resource = authority(adapter)
    if rotation.binding_state_annotation(resource) is not None or rotation.connect_marker(resource) is not None:
        raise Refused('The authority ConfigMap still carries the unbound annotation or the marker')
    return {'revision': state['authorityRevision'], 'intakeResumed': True, 'step': step}


def phase_verify(adapter, intent, context, heartbeat=None):
    plan_ = intent['plan']
    upgraded, recorded = intent['completed']['upgrade'], intent['completed']['record']

    def save(step):
        intent['verifyStep'] = step
        rotation.save(adapter, intent)
    state = {'planDigest': intent['planDigest'], 'clusterUID': plan_['clusterUID'], 'target': plan_['target'],
             'restore': plan_['restore'], 'policyJSON': upgraded['policyJSON'], 'connectionID': recorded['connectionID'],
             'authorityRevision': recorded['authorityRevision'], 'step': intent.get('verifyStep', 0)}
    return verify_steps(adapter, state, context, save, heartbeat)


PHASE_FUNCTIONS = {'validate': phase_validate, 'snapshot': phase_snapshot, 'mark': phase_mark,
                   'credentials': phase_credentials, 'identities': phase_install, 'upgrade': phase_install,
                   'record': phase_record, 'verify': phase_verify}


def execute(adapter, intent, context=None):
    """Run the intent's remaining phases, saving after each; every pass
    re-reads the cluster identity and the layers (expect_layers), and every
    effectful phase passes its barrier first."""
    context = context or {}
    if tuple(intent['plan'].get('phases', ())) != PHASES or not rotation.connecting(intent):
        raise Refused('Unsupported repository connect intent')
    heartbeat = None
    try:
        while intent['phase'] != rotation.DONE:
            phase = intent['phase']
            print('repository connect: phase %d %s' % (PHASES.index(phase), phase), file=sys.stderr, flush=True)
            if rotation.cluster_uid(adapter) != intent['plan']['clusterUID']:
                raise Refused('Cluster identity changed since the plan')
            expect_layers(adapter, intent, phase)
            if 'mark' in intent['completed'] and heartbeat is None and context.get('heartbeat', True):
                heartbeat = Heartbeat(adapter, intent, context).start()
            if 'credentials' in intent['completed'] and phase != 'verify':
                rotation.verify_credentials(adapter, intent)
            if phase in EFFECTFUL and phase != 'mark':
                barrier(adapter, intent, phase, heartbeat)
            if phase in ('identities', 'upgrade'):
                intent['completed']['upgrade'] = PHASE_FUNCTIONS[phase](adapter, intent, context)
                following = 'record'
            elif phase == 'verify':
                intent['completed']['verify'] = PHASE_FUNCTIONS['verify'](adapter, intent, context, heartbeat)
                following = rotation.DONE
            else:
                intent['completed'][phase] = PHASE_FUNCTIONS[phase](adapter, intent, context)
                following = PHASES[PHASES.index(phase) + 1]
            intent['phase'] = following
            rotation.save(adapter, intent)
    finally:
        if heartbeat is not None:
            heartbeat.stop()
    if rotation.cluster_uid(adapter) != intent['plan']['clusterUID']:
        raise Refused('Cluster identity changed since the plan')
    expect_layers(adapter, intent, rotation.DONE)
    live = rotation.live_binding(adapter, intent['plan']['clusterUID'])
    if live['policyJSON'] != intent['completed']['upgrade']['policyJSON']:
        raise Refused('The runtime no longer holds the connect\'s unfrozen policy')
    intent['finishedAt'] = rotation.utc_now()
    history = rotation.private_dir(Path(adapter.state) / rotation.HISTORY)
    rotation.write_state(history / (intent['planDigest'] + '.json'), intent)
    rotation.write_served(adapter.state, intent['plan']['target'], intent['planDigest'], intent['plan']['clusterUID'])
    os.unlink(Path(adapter.state) / rotation.INTENT)
    return {'version': rotation.VERSION, 'connected': True, 'target': intent['plan']['target'],
            'restore': intent['plan']['restore'], 'source': intent['plan']['source']['repository'],
            'planDigest': intent['planDigest'], 'revision': intent['completed']['record']['authorityRevision'],
            'connectionID': intent['completed']['record']['connectionID']}


MAX_ATTEMPTS = 64


def attempt_token(adapter, planned):
    """The plan's attempt and its digest (the --confirm token). The plan's
    inputs repeat after a closed attempt (--abandon, --rollback and
    --clear-marker abort its token; a later disconnect can park the same
    binding again), and the store never registers a digest again: the
    attempt is the first, from 0, whose token the database does not hold
    closed (aborted or connected). Between --plan and --confirm nothing
    registers, so both compute the same attempt; a closed token is never
    replayed (the store and the barriers still refuse it)."""
    for attempt in range(MAX_ATTEMPTS):
        planned['attempt'] = attempt
        token = rotation.digest(planned)
        record = inspect_token(adapter, token)['plan']
        if record is None or record['state'] not in ('aborted', 'connected'):
            return token
    raise Refused('This connect was closed %d times with the same inputs; see %s' % (MAX_ATTEMPTS, MANUAL))


def connect(adapter, target=None, manifest_path=None, confirm=None, show_plan=False, resume=False, restore=False,
            context=None):
    """The command: the plan, or the confirmed (or resumed) connect."""
    if show_plan and (confirm is not None or resume):
        raise Refused('--plan is read-only; it takes no --confirm or --resume')
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        intent = rotation.read_intent(adapter.state)
        if intent is not None and not rotation.connecting(intent):
            raise Refused('An interrupted repository ' + rotation.operation_name(intent) + ' (plan ' + intent['planDigest']
                          + ') must be finished first: ' + rotation.resume_command(intent) + ' --resume --confirm '
                          + intent['planDigest'])
        if intent is not None and not resume:
            raise Refused('An interrupted repository connect (plan ' + intent['planDigest'] + ', phase ' + intent['phase']
                          + ') must be resumed first: --resume --confirm ' + intent['planDigest'] + rotation.abandon_hint(intent))
        if intent is not None:
            plan_ = intent['plan']
            if (restore != plan_['restore'] or (not restore and (rotation.repository(target) != plan_['target']
                                                                  or str(Path(manifest_path).resolve()) != plan_['manifest']['path']))
                    or adapter.configuration != plan_['configurationSHA256'] or list(adapter.extra) != plan_['variant']['extra']):
                raise Refused('The resumed connect must use the same inputs as its plan')
            if confirm != intent['planDigest']:
                raise Refused('The plan-digest token does not match the interrupted connect')
            if 'validate' in intent['completed'] and 'upgrade' not in intent['completed']:
                rotation.recheck_validated_variant(adapter, intent)
            return execute(adapter, intent, context)
        if resume:
            raise Refused('No interrupted repository connect to resume')
        planned = plan(adapter, target, manifest_path, restore)
        token = attempt_token(adapter, planned)
        if show_plan:
            return {'plan': planned, 'confirm': token}
        if confirm != token:
            raise Refused('The plan-digest token does not match the current plan; review it again with --plan')
        intent = {'version': rotation.VERSION, 'planDigest': token, 'plan': planned, 'phase': PHASES[0], 'completed': {},
                  'startedAt': rotation.utc_now()}
        rotation.save(adapter, intent)
        return execute(adapter, intent, context)


# --- closing a connect that did not finish ----------------------------------------

def archive(adapter, kind, record):
    """A closed connect's audit record (CLOSED/<digest>-<kind>-<at>.json)."""
    at = rotation.utc_now()
    path = rotation.private_dir(Path(adapter.state) / CLOSED) / (
        record['planDigest'] + '-' + kind + '-' + re.sub(r'[^0-9A-Za-z]', '', at) + '.json')
    rotation.write_state(path, dict(record, closed={'version': CLOSE_VERSION, 'kind': kind, 'at': at, 'actor': ACTOR}))
    return str(path), at


def scope_credentials(adapter, uid, names, account, parked, current_target):
    """The credentials scoped to the parked repository: each one scoped to
    current_target is re-scoped back (github_client.rescope, at its live
    resourceVersion); one scoped elsewhere refuses."""
    import github_client
    moved = []
    for name in names:
        found, _ = rotation.stored_credentials(adapter, uid, parked)
        if name not in found:
            raise Refused('The credential ' + name + ' is missing')
        if found[name]['repository'] == parked:
            continue
        if current_target is None or found[name]['repository'] != current_target:
            raise Refused('The credential ' + name + ' is scoped to neither the parked repository nor the connect target')
        scope = {'phase': github_client.ROTATION_PHASE,
                 'plan': {'source': {'repository': current_target}, 'target': parked}}
        github_client.rescope(rotation.secrets_api(adapter), adapter.kubectl, uid, name, current_target, parked, scope,
                              account, found[name]['resourceVersion'])
        moved.append(name)
    found, _ = rotation.stored_credentials(adapter, uid, parked)
    if any(found[name]['repository'] != parked for name in names):
        raise Refused('The credentials are not all scoped to ' + parked + ' again')
    return moved


def abandon(adapter, confirm, context=None):
    """--abandon: an intent stopped at validate, snapshot or mark (its token
    aborted when registered, its marker removed, confirmed), or one whose
    token was aborted elsewhere once V2 verifies the runtime parked and the
    credentials scoped to the parked repository."""
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        intent = rotation.read_intent(adapter.state)
        if intent is None or not rotation.connecting(intent):
            raise Refused('No interrupted repository connect to abandon')
        if confirm != intent['planDigest']:
            raise Refused('The plan-digest token does not match the interrupted connect')
        plan_ = intent['plan']
        if rotation.cluster_uid(adapter) != plan_['clusterUID']:
            raise Refused('Cluster identity changed since the plan')
        report = inspect_token(adapter, intent['planDigest'])
        token = 'none' if report['plan'] is None else report['plan']['state']
        early = intent['phase'] in ABANDONABLE and set(intent['completed']) <= set(rotation.EFFECT_FREE)
        checked = {}
        if token == 'connected':
            raise token_refusal('plan-connected', intent['planDigest'])
        if token == 'aborted' or not early:
            if token != 'aborted':
                raise Refused('The interrupted connect reached phase ' + intent['phase'] + ': the runtime or credentials '
                              'may have changed; roll it back: --rollback --confirm ' + intent['planDigest'])
            row = dict(plan_['unboundRow'], repository=plan_['source']['repository'])
            snapshot = intent['completed'].get('snapshot') or {}
            mismatches = parked_content(adapter, plan_['clusterUID'], row,
                                        lambda values: live_images(values) == plan_['runtime']['images'],
                                        snapshot.get('migrations'))
            found, _ = rotation.stored_credentials(adapter, plan_['clusterUID'], plan_['source']['repository'])
            if any(item['repository'] != plan_['source']['repository'] for item in found.values()):
                mismatches.append('credentials not scoped to ' + plan_['source']['repository'])
            if mismatches:
                raise ConnectRefused(RUNTIME_NOT_PARKED, 'The runtime is not verified parked (' + '; '.join(mismatches)
                                     + '); roll back instead: --rollback --confirm ' + intent['planDigest'])
            checked['parked'] = True
        elif token == 'active':
            migrate(adapter, 'abort-connect-plan', {'planDigest': intent['planDigest']})
        remove_marker(adapter, rotation.CONNECT_ANNOTATIONS, intent['planDigest'])
        path, at = archive(adapter, 'abandoned', dict(intent, checked=dict(checked, token=token)))
        os.unlink(Path(adapter.state) / rotation.INTENT)
    return {'version': rotation.VERSION, 'abandoned': True, 'planDigest': intent['planDigest'], 'phase': intent['phase'],
            'token': token, 'record': path, 'at': at}


def rollback(adapter, confirm, context=None):
    """--rollback: an intent past mark whose token is not connected returns
    to its snapshot's unbound runtime (the same pinned chart), then the
    credentials to the parked repository, then the token is aborted (unless
    it already is), then the marker is removed, confirmed; then archived."""
    context = context or {}
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        intent = rotation.read_intent(adapter.state)
        if intent is None or not rotation.connecting(intent):
            raise Refused('No interrupted repository connect to roll back')
        if confirm != intent['planDigest']:
            raise Refused('The plan-digest token does not match the interrupted connect')
        plan_ = intent['plan']
        if rotation.cluster_uid(adapter) != plan_['clusterUID']:
            raise Refused('Cluster identity changed since the plan')
        if 'mark' not in intent['completed']:
            raise Refused('The interrupted connect stopped before its effects: abandon it instead (--abandon --confirm '
                          + intent['planDigest'] + ')')
        report = inspect_token(adapter, intent['planDigest'])
        token = 'none' if report['plan'] is None else report['plan']['state']
        if token == 'connected':
            raise token_refusal('plan-connected', intent['planDigest'])
        if token == 'none':
            raise token_refusal('plan-unknown', intent['planDigest'])
        document = parked_document(intent)
        resource = authority(adapter)
        if rotation.binding_state_annotation(resource) != 'unbound':
            raise ConnectRefused(LAYERS_DISAGREE, 'The authority ConfigMap no longer records the installation unbound; '
                                 'see ' + MANUAL)
        recheck_pin(adapter, intent)
        values = rotation.helm_values(adapter)
        if rotation.digest(values) != intent['completed']['snapshot']['valuesSHA256']:
            rotation.apply_values(adapter, copy.deepcopy(document['values']))
        disconnection.wait_scaled_down(adapter, context)
        live = rotation.live_binding(adapter, plan_['clusterUID'])
        if live['policyJSON'] != document['policyJSON'] or live['policy'].get('freeze') is not True:
            raise Refused('The runtime does not hold the parked frozen policy again; roll back again')
        account = (plan_['account']['actorID'], plan_['account']['actorLogin'])
        moved = scope_credentials(adapter, plan_['clusterUID'], plan_['account']['credentials'], account,
                                  plan_['source']['repository'], None if plan_['restore'] else plan_['target'])
        if token == 'active':
            migrate(adapter, 'abort-connect-plan', {'planDigest': intent['planDigest']})
        remove_marker(adapter, rotation.CONNECT_ANNOTATIONS, intent['planDigest'])
        path, at = archive(adapter, 'rolled-back', dict(intent, rolledBack={'token': token, 'credentials': moved}))
        os.unlink(Path(adapter.state) / rotation.INTENT)
    return {'version': rotation.VERSION, 'rolledBack': True, 'planDigest': intent['planDigest'], 'phase': intent['phase'],
            'parkedOn': plan_['source']['repository'], 'record': path, 'at': at}


def no_intent_for(adapter, plan_digest, command):
    intent = rotation.read_intent(adapter.state)
    if intent is None:
        return
    if intent['planDigest'] == plan_digest:
        raise Refused('The connect intent ' + plan_digest[:16] + ' is still here: --resume, --rollback or --abandon it '
                      'instead of ' + command)
    raise Refused('An interrupted repository ' + rotation.operation_name(intent) + ' (plan ' + intent['planDigest']
                  + ') must be finished first')


def clear_marker(adapter, confirm, context=None):
    """--clear-marker --confirm D (intent lost; design v4 section 6, v5 V2):
    the token D active or aborted, the database still unbound on its
    source, the marker D (or absent) unchanged for HEARTBEAT_TTL, the
    runtime parked by content and the checkout's pin; then the credentials
    scoped back to the parked repository, the token aborted, the marker
    removed (confirmed) and a marker-cleared record archived."""
    context = context or {}
    if not rotation.DIGEST.fullmatch(str(confirm)):
        raise Refused('--clear-marker needs --confirm <the marker\'s plan digest>')
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        no_intent_for(adapter, confirm, '--clear-marker')
        uid = rotation.cluster_uid(adapter)
        report = inspect_token(adapter, confirm)
        record = report['plan']
        if record is None or record['state'] == 'connected':
            raise ConnectRefused('plan-unknown' if record is None else 'plan-connected',
                                 'The connect plan ' + confirm[:16] + ' is ' + ('unknown' if record is None else
                                 'connected: finish it with --recover --confirm ' + confirm))
        served = report.get('served') or {}
        if served.get('state') != 'unbound' or str(served.get('repository', '')).lower() != record['source'].lower():
            raise ConnectRefused(LAYERS_DISAGREE, 'The database is no longer unbound on ' + record['source'])
        wait_unchanged(adapter, confirm, context)
        lock = checkout_lock(adapter)
        mismatches = parked_content(adapter, uid, served, lambda values: same_images(values, lock))
        if mismatches:
            raise ConnectRefused(RUNTIME_NOT_PARKED, 'The runtime is not verified parked (' + '; '.join(mismatches)
                                 + '); the marker stays; see ' + MANUAL + ' (S7b residual: helm rollback to a revision '
                                 '--rollback-candidates lists, then clear again)')
        found, _ = rotation.stored_credentials(adapter, uid, record['source'])
        actors = {(item['actorID'], item['actorLogin']) for item in found.values()}
        if len(actors) > 1:
            raise Refused('The installed GitHub credentials name more than one account')
        moved = scope_credentials(adapter, uid, sorted(found), next(iter(actors)) if actors else (None, None),
                                  record['source'], None if record['restore'] else record['target'])
        if record['state'] == 'active':
            migrate(adapter, 'abort-connect-plan', {'planDigest': confirm})
        remove_marker(adapter, rotation.CONNECT_ANNOTATIONS, confirm)
        path, at = archive(adapter, 'marker-cleared', {'planDigest': confirm, 'plan': {
            'operation': OPERATION, 'connect': True, 'source': {'repository': record['source']}, 'target': record['target']},
            'credentials': moved, 'token': record['state']})
    return {'version': rotation.VERSION, 'markerCleared': True, 'planDigest': confirm, 'parkedOn': record['source'],
            'record': path, 'at': at}


def recover(adapter, confirm, context=None):
    """--recover --confirm D (intent lost, forward only): the token D
    connected, its row the newest connected record by repository-connect
    with D's reason; verify's barriers (allowlist, delivery grant,
    credentials scoped to the target only, render pin, the policy's Go
    revision equal to the row's), then verify's steps; archived recovered."""
    context = context or {}
    if not rotation.DIGEST.fullmatch(str(confirm)):
        raise Refused('--recover needs --confirm <the marker\'s plan digest>')
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        no_intent_for(adapter, confirm, '--recover')
        uid = rotation.cluster_uid(adapter)
        resource = authority(adapter)
        marker = rotation.connect_marker(resource)
        if marker is not None and marker[0] != confirm:
            raise ConnectRefused(MARKER_CHANGED, 'The connect marker names another plan (' + marker[0][:16] + ')')
        report = inspect_token(adapter, confirm)
        record = report['plan']
        if record is None or record['state'] != 'connected':
            raise ConnectRefused('plan-unknown' if record is None else 'plan-' + record['state'],
                                 'The connect plan ' + confirm[:16] + ' is ' + ('unknown' if record is None else record['state'])
                                 + ': --recover only finishes a recorded connect forward; an active plan without its intent is '
                                 'the S7b residual: see ' + MANUAL + ' and --clear-marker')
        target = record['target']
        live = rotation.live_binding(adapter, uid)
        intake = disconnection.intake_config(adapter)
        binding = rotation.inspect_binding(adapter, target, intake)
        newest = disconnection.served_row(binding)
        served = report.get('served') or {}
        if (newest is None or newest.get('state') != 'connected' or newest.get('actor') != ACTOR
                or newest.get('reason') != reason_of(target, confirm) or served.get('id') != record['connectionID']):
            raise ConnectRefused(LAYERS_DISAGREE, 'The database\'s newest connection record is not this connect\'s')
        import install_repository_home
        home = install_repository_home.interim_home(adapter)
        allowlist = rotation.read_allowlist(adapter, uid)
        entry = rotation.allowlist_entry(allowlist, target)
        values = rotation.helm_values(adapter)
        if not record['restore']:
            if entry is None and not rotation.built_in(target, home):
                raise rotation.AllowlistRefused(rotation.ALLOWLIST_CHANGED, 'The allowlist no longer admits ' + target
                                                + '; finish by hand or disconnect it after recovery')
            if (values.get('delivery') or {}).get('enabled') and target.lower() != str(home).lower() and (
                    entry is None or entry.get('delivery') is None):
                raise rotation.AllowlistRefused(rotation.DELIVERY_NOT_GRANTED, 'The release delivers for ' + target
                                                + ' without an allowlist delivery grant')
        found, _ = rotation.stored_credentials(adapter, uid, target)
        if any(item['repository'] != target for item in found.values()):
            raise Refused('The GitHub credentials are not scoped to ' + target + ' only')
        render_pin(adapter, {'restore': record['restore']})
        policy_json = live['policyJSON']
        unfrozen = unfrozen_variant(policy_json) if live['policy'].get('freeze') is True else policy_json
        if binding_digests(adapter, unfrozen, intake)['revision'] != newest.get('authorityRevision'):
            raise ConnectRefused(LAYERS_DISAGREE, 'The live policy is not the recorded connection\'s (Go revision)')
        state = {'planDigest': confirm, 'clusterUID': uid, 'target': target, 'restore': record['restore'],
                 'policyJSON': unfrozen, 'connectionID': record['connectionID'],
                 'authorityRevision': newest['authorityRevision'], 'step': 0}
        # Built before verify's steps: a grant whose manifest cannot be
        # recorded refuses before any effect.
        finished = recovered_record(adapter, uid, confirm, record, home, allowlist, entry, values, live, state)
        result = verify_steps(adapter, state, context)
        finished['completed']['verify'], finished['finishedAt'] = result, rotation.utc_now()
        history = rotation.private_dir(Path(adapter.state) / rotation.HISTORY)
        rotation.write_state(history / (confirm + '.json'), finished)
        rotation.write_served(adapter.state, target, confirm, uid)
        path, at = archive(adapter, 'recovered', {'planDigest': confirm, 'plan': {
            'operation': OPERATION, 'connect': True, 'source': {'repository': record['source']}, 'target': target},
            'verify': result})
    return {'version': rotation.VERSION, 'recovered': True, 'planDigest': confirm, 'target': target, 'record': path,
            'at': at}


def recovered_record(adapter, uid, confirm, record, home, allowlist, entry, values, live, state):
    """The finished connect's history record a recovery writes, as execute
    archives one (HISTORY/<digest>.json, phase done): the readers of finished
    connects (rotation.archived, granting_plan, kept_delivery_grant and the
    delivery collision history) accept it. The grant is the allowlist head
    entry's, kept only as the plan would have kept it: a non-home target
    whose entry grants delivery for the live policy's environment, with the
    release delivering. The installed manifest is copied under its digest
    as validate's would be, so the collision history can verify it."""
    target = record['target']
    plan_ = {'version': rotation.VERSION, 'operation': OPERATION, 'connect': True, 'platform': adapter.platform,
             'cluster': adapter.cluster, 'clusterUID': uid, 'home': home, 'target': target, 'restore': record['restore'],
             'source': {'repository': record['source'], 'parked': True},
             'allowlist': (None if allowlist is None else
                           {'revision': allowlist['revision'], 'digest': allowlist['digest'], 'entry': entry}),
             'phases': list(PHASES), 'recovered': True}
    completed = {'record': {'connectionID': state['connectionID'], 'authorityRevision': state['authorityRevision'],
                            'recovered': True}}
    grant = entry.get('delivery') if isinstance(entry, dict) else None
    if (isinstance(grant, dict) and (values.get('delivery') or {}).get('enabled') and target.lower() != str(home).lower()
            and grant.get('environment') == live['policy'].get('environment')):
        plan_['deliveryGrant'] = {'environment': grant.get('environment'), 'optionsSHA256': grant.get('optionsSHA256'),
                                  'state': 'kept', 'reason': None}
        installed = (values.get('project') or {}).get('manifestJSON')
        try:
            manifest = json.loads(installed)
            path = Path(adapter.state) / rotation.BINDINGS / 'manifests' / (
                rotation.binding_name(target) + '.' + rotation.manifest_digest(manifest)[:16] + '.project.json')
            rotation.write_state(path, manifest)
            # Read back as the collision history reads it.
            if rotation.manifest_digest(project_install.load(path, target)) != rotation.manifest_digest(manifest):
                raise ValueError('changed')
        except (TypeError, ValueError, OSError):
            raise Refused('The installed project manifest cannot be recorded for the recovered delivery grant') from None
        completed['validate'] = {'manifestPath': str(path), 'manifestSHA256': rotation.manifest_digest(manifest)}
    return {'version': rotation.VERSION, 'planDigest': confirm, 'plan': plan_, 'phase': rotation.DONE,
            'completed': completed}


def rollback_candidates(adapter):
    """--rollback-candidates (read-only, v5 N-c): each Helm revision of the
    runtime release with its binding verdict against the parked row."""
    uid = rotation.cluster_uid(adapter)
    live = rotation.live_binding(adapter, uid)
    repository_ = rotation.repository(live['policy']['repository'])
    report = rotation.inspect_binding(adapter, repository_, disconnection.intake_config(adapter))
    row = next((item for item in report['connections'] if isinstance(item, dict) and item.get('state') == 'unbound'), None)
    if row is None:
        raise ConnectRefused(LAYERS_DISAGREE, 'The database records no unbound connection')
    candidates = []
    for revision, status in release_history(adapter):
        values = revision_values(adapter, revision)
        reasons = []
        policy = (values.get('authority') or {}).get('policyJSON')
        intake = (values.get('intake') or {}).get('configJSON')
        project = (values.get('project') or {}).get('manifestJSON')
        if (values.get('runtime') or {}).get('unbound') is not True:
            reasons.append('not unbound')
        if not isinstance(policy, str) or not isinstance(intake, str):
            reasons.append('no policy or intake')
        else:
            try:
                digests = binding_digests(adapter, policy, intake)
                if digests['revision'] != row.get('authorityRevision') or digests['freeze'] is not True:
                    reasons.append('policy revision')
                if digests['intakeDigest'] != row.get('intakeDigest'):
                    reasons.append('intake digest')
            except Refused:
                reasons.append('unreadable policy or intake')
        if not isinstance(project, str) or rotation.text_digest(project) != row.get('projectSHA256'):
            reasons.append('project digest')
        candidates.append({'revision': revision, 'status': status, 'binds': not reasons, 'differs': reasons})
    return {'version': CANDIDATES_VERSION, 'parkedOn': repository_, 'row': {key: row.get(key) for key in (
        'authorityRevision', 'projectSHA256', 'intakeDigest')}, 'candidates': candidates}


# --- the front doors ---------------------------------------------------------------

def add_arguments(parser):
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument('--to', help='The repository to serve: allowlisted, or an evaluation repository served before')
    target.add_argument('--restore', action='store_true', help='Serve the parked repository again, byte for byte')
    target.add_argument('--abandon', action='store_true', help='Archive an interrupted connect that changed no runtime '
                        'or credential (with its --confirm)')
    target.add_argument('--rollback', action='store_true', help='Return an interrupted connect past mark, not recorded, '
                        'to the unbound runtime (with its --confirm)')
    target.add_argument('--recover', action='store_true', help='Finish forward a recorded connect whose intent is lost '
                        '(with the marker\'s --confirm)')
    target.add_argument('--clear-marker', action='store_true', help='Remove a stale connect marker and abort its plan, '
                        'once the runtime is verified parked (with the marker\'s --confirm)')
    target.add_argument('--rollback-candidates', action='store_true', help='List the Helm revisions that bind to the '
                        'parked record; read-only')
    parser.add_argument('--project-manifest', type=Path, help='With --to: the target\'s reviewed project manifest')
    parser.add_argument('--plan', action='store_true', help='Print the plan and its --confirm token; read-only')
    parser.add_argument('--confirm', help='The plan digest --plan printed (or the marker\'s)')
    parser.add_argument('--resume', action='store_true', help='Resume an interrupted connect (with its --confirm)')


def run_from_args(adapter, args, context=None):
    closing = {'abandon': abandon, 'rollback': rollback, 'recover': recover, 'clear_marker': clear_marker}
    for name, command in closing.items():
        if getattr(args, name, False):
            if args.project_manifest is not None or args.plan or args.resume:
                raise Refused('--' + name.replace('_', '-') + ' takes only --confirm')
            if args.confirm is None:
                raise Refused('--' + name.replace('_', '-') + ' needs --confirm')
            return command(adapter, args.confirm, context)
    if args.rollback_candidates:
        if args.project_manifest is not None or args.plan or args.resume or args.confirm is not None:
            raise Refused('--rollback-candidates is read-only and takes no other option')
        return rollback_candidates(adapter)
    if args.restore and args.project_manifest is not None:
        raise Refused('--restore takes no --project-manifest: it serves the parked manifest')
    if not args.restore and args.project_manifest is None:
        raise Refused('--to needs --project-manifest: the target\'s reviewed project manifest')
    return connect(adapter, None if args.restore else args.to, args.project_manifest, args.confirm, args.plan, args.resume,
                   args.restore, context)


def main(argv):
    selected = list(argv)
    extra = []
    if '--' in selected:
        extra = selected[selected.index('--') + 1:]
        selected = selected[:selected.index('--')]
    parser = argparse.ArgumentParser(prog='install.sh repository connect', description=__doc__.split('\n\n')[0])
    parser.add_argument('--config', type=Path, required=True, help='The installation\'s reviewed LocalInstallation JSON')
    add_arguments(parser)
    args = parser.parse_args(selected)
    extra = rotation.extra_arguments(extra)
    adapter = rotation.local_adapter(args.config, extra)
    runs_installer = (args.to is not None or args.restore) and not args.plan
    if runs_installer and (adapter.options.get('--merge') or adapter.options.get('--publication')) and \
            ('--github-auth' not in extra or extra[extra.index('--github-auth') + 1] != 'gh-cli'):
        # As repository rotate: the installer run (phase 4) would refuse it
        # after the marker and token.
        raise Refused('Publication and merge need the GitHub CLI credential path: add -- --github-auth gh-cli')
    return rotation.report(run_from_args(adapter, args))
