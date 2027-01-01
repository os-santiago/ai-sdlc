"""Audited repository set-home (#1757 S8b): make the repository the
installation serves its home, without a reinstall.

./install.sh repository set-home --config LOCAL.json [--end-home-work]
(--plan | --confirm TOKEN [--resume]), or --abandon / --rollback / --recover
/ --clear-marker --confirm TOKEN, or --rollback-candidates; ./install.sh
openshift repository set-home --config FILE ... is the OpenShift overlay.
The configuration is the operator's reviewed configuration for the new home
B: its --repository must be B, and its home-only options (delivery,
vulnerability intake, external review repair) are the ones B gets.

It runs only while the installation is bound and serves B (a verified
connect or rotate to B), B is on the operator allowlist pinned to the
installed manifest, and the database records the current home A (the chain
from repository home --init). Each phase is recorded in the intent file the
rotation uses before the next starts:

0. validate: every layer serves B; the head and the local cache agree;
   B's allowlist pin, the configuration, the credentials and the render pin.
1. snapshot: the release values, the live policy and A's remaining work.
2. mark: the database token (register-home-plan, store S8a), then the
   create-only cluster marker (ai-sdlc.io/home-plan, home-target,
   home-heartbeat).
3. end-home-work: with --end-home-work and work left for A, A's work ends
   (disconnect-repository with A's recorded home binding). Irreversible:
   from here the only exit before the record is --rollback (design v1.1 C1).
4-5. identities and upgrade: the installer run under --rotation-intent with
   the new home's options, every home-only component held (addendum 1,
   v1.1 C5): the policy frozen, intake paused, the external review policy
   rendered absent, and the vulnerability intake CronJob applied suspended,
   each object it creates labelled ai-sdlc.io/home-plan=<D16> and journaled.
6. record: set-repository-home records the new home under the token (one
   transaction; forward only from here).
7. verify: unfreeze and roll out, render the external review policy again,
   resume intake, write the local cache from the head read back and move
   the old home's bindings aside, then remove the marker last, confirmed.
   The intake CronJob stays suspended: the operator creates B's scoped
   Secrets, then unsuspends it.

Before every effectful phase the token is read again and must be this
plan's, active, from the planned head and B's connection row, the
credentials still scoped to B (design v1.2 N4). --abandon archives an
intent stopped before any runtime effect; --rollback returns an intent past
mark, not recorded, to its snapshot's values and deletes what its run
created outside the release; --recover finishes forward a recorded set-home
whose intent is lost; --clear-marker removes a stale marker once the
runtime is verified on the token's connection row (design v1.2 N1) and the
labelled objects are gone (N2, N2a).
"""
import argparse
import copy
import json
import os
from pathlib import Path
import re
import sys
import tempfile
import threading
import time

import install_options
import install_repository_connect as connection
import install_repository_home as home_chain
import install_repository_rotate as rotation
import project_install
from install_repository_rotate import Refused

PHASES = rotation.SET_HOME_PHASES
OPERATION = 'set-home'
ACTOR = 'repository-set-home'
SNAPSHOT_VERSION = 'ai-sdlc.repository-set-home-snapshot/v1'
CLOSE_VERSION = 'ai-sdlc.repository-set-home-close/v1'
CANDIDATES_VERSION = 'ai-sdlc.repository-set-home-candidates/v1'
CLOSED = home_chain.CLOSED
SNAPSHOTS = 'set-homes'
HEARTBEAT_INTERVAL = 60
HEARTBEAT_TTL = 600
WATCH_POLL_SECONDS = 15
EFFECTFUL = ('mark', 'end-home-work', 'identities', 'upgrade', 'record')
ABANDONABLE = ('validate', 'snapshot', 'mark', 'end-home-work')
MAX_ATTEMPTS = 64
INTAKE_NAMESPACE = 'ai-sdlc-vuln-intake'
INTAKE_SETTINGS = 'vulnerability-intake-settings'
INTAKE_CRONJOB = 'vulnerability-intake'
# Reason classes (design v1 section 1).
NOT_BOUND = 'not-bound'
ALREADY_HOME = 'already-home'
EVALUATION_HOME = 'evaluation-home'
NOT_ALLOWED = 'not-allowed'
MANIFEST_PIN = 'manifest-pin'
CONFIGURATION = home_chain.CONFIGURATION
HOME_WORK = 'home-work'
INTAKE_INSTALLED = 'vulnerability-intake-installed'
HOME_CHANGED = home_chain.CHANGED
REFERENCE = 'reference-installation'
NO_CHAIN = 'no-chain'
NOT_SERVED = 'not-served'
LAYERS_DISAGREE = 'layers-disagree'
MARKER_CHANGED = 'marker-changed'
HOME_LIVE = 'home-live'
CREDENTIALS_MOVED = 'credentials-moved'
RUNTIME_NOT_PARKED = 'runtime-not-parked'
USE_ROLLBACK = 'use-rollback'
UNVERIFIED_BINDING = 'unverified-home-binding'
MANUAL = home_chain.MANUAL


class SetHomeRefused(Refused):
    """A set-home refusal with its reason class (the message starts with it)."""

    def __init__(self, reason, message):
        super().__init__(reason + ': ' + message)
        self.reason = reason


def reason_of(target, plan_digest):
    return 'repository set-home ' + target + ' plan ' + plan_digest[:16]


def label_of(plan_digest):
    """The out-of-Helm objects' label value (design v1.2 N2)."""
    return plan_digest[:16]


# --- the database token ----------------------------------------------------------

def token_refusal(state, plan_digest):
    if state == 'aborted':
        return SetHomeRefused('plan-aborted', 'The set-home plan ' + plan_digest[:16] + ' was aborted; nothing was changed '
                              'now; archive it with --abandon or --rollback --confirm ' + plan_digest)
    if state == 'done':
        return SetHomeRefused('plan-done', 'The set-home plan ' + plan_digest[:16] + ' already recorded the new home; it '
                              'only finishes forward: --resume (or --recover) --confirm ' + plan_digest)
    return SetHomeRefused('plan-unknown', 'The database has no set-home plan ' + plan_digest[:16] + '; nothing was changed')


def require_token(adapter, intent, allowed=('active',)):
    """V1: the token is this plan's (its repositories, head and connection
    row), in an allowed state; active, the head is still the planned one
    (home-changed) and B's row still the newest served one (not-served).
    Returns the inspection."""
    plan_ = intent['plan']
    report = home_chain.inspect(adapter, intent['planDigest'])
    record = report['plan']
    if record is None:
        raise token_refusal('unknown', intent['planDigest'])
    if (record['planDigest'] != intent['planDigest'] or record['target'].lower() != plan_['target'].lower()
            or record['sourceHome'].lower() != plan_['sourceHome'].lower()
            or record['headDigest'] != plan_['head']['digest'] or record['connectionID'] != plan_['connection']['id']):
        raise SetHomeRefused('plan-mismatch', 'The database\'s set-home plan is not this intent\'s')
    if record['state'] not in allowed:
        raise token_refusal(record['state'], intent['planDigest'])
    if record['state'] == 'active':
        if report['chain'] != home_chain.PRESENT or report['head']['digest'] != plan_['head']['digest']:
            raise SetHomeRefused(HOME_CHANGED, 'The database\'s home moved since the plan; nothing was changed now')
        served = report.get('served') or {}
        if served.get('id') != plan_['connection']['id'] or served.get('state') != 'connected':
            raise SetHomeRefused(NOT_SERVED, 'The database\'s newest connection record is no longer ' + plan_['target']
                                 + '\'s; nothing was changed now')
    return report


def require_credentials(adapter, intent):
    """N4: every installed credential is still scoped to the target (a
    rotate or disconnect that slipped in before the marker moved them)."""
    plan_ = intent['plan']
    found, _ = rotation.stored_credentials(adapter, plan_['clusterUID'], plan_['target'])
    if sorted(found) != plan_['account']['credentials'] or any(
            item['repository'].lower() != plan_['target'].lower() for item in found.values()):
        raise SetHomeRefused(CREDENTIALS_MOVED, 'The installed GitHub credentials are no longer scoped to '
                             + plan_['target'] + ' alone; nothing was changed now')


# --- the cluster marker and its heartbeat ---------------------------------------

def authority(adapter):
    resource = rotation.read_resource(adapter, 'configmap', rotation.AUTHORITY)
    if resource is None:
        raise Refused('The authority ConfigMap is missing')
    return resource


def annotations_of(resource):
    return ((resource or {}).get('metadata') or {}).get('annotations') or {}


def mark_cluster(adapter, intent, context):
    """Create the marker (create-only, at the read resourceVersion), or
    accept this plan's on resume; another plan's, or a connect's, refuses."""
    expected = (intent['planDigest'], intent['plan']['target'])
    for _ in range(2):
        resource = authority(adapter)
        marker = rotation.home_marker(resource)
        if marker == expected:
            return
        if marker is not None:
            raise SetHomeRefused(rotation.HOME_PLAN_ACTIVE, 'Another repository set-home (plan ' + marker[0][:16]
                                 + ') holds the authority ConfigMap')
        if rotation.connect_marker(resource) is not None or rotation.binding_state_annotation(resource) is not None:
            raise SetHomeRefused(NOT_BOUND, 'A repository connect or disconnect holds the authority ConfigMap')
        if connection.annotate(adapter, resource, rotation.HOME_PLAN_ANNOTATION + '=' + expected[0],
                               rotation.HOME_TARGET_ANNOTATION + '=' + expected[1],
                               rotation.HOME_HEARTBEAT_ANNOTATION + '=' + connection.epoch(context)):
            if rotation.home_marker(authority(adapter)) == expected:
                return
    raise SetHomeRefused(MARKER_CHANGED, 'The set-home marker could not be written (the authority ConfigMap changed '
                         'concurrently); resume to try again')


def require_marker(adapter, intent, resource=None):
    marker = rotation.home_marker(resource if resource is not None else authority(adapter))
    if marker != (intent['planDigest'], intent['plan']['target']):
        raise SetHomeRefused(MARKER_CHANGED, 'The cluster\'s set-home marker is ' + ('gone' if marker is None else
                             'another plan\'s (' + marker[0][:16] + ')') + '; refusing before any effect')


def remove_marker(adapter, plan_digest):
    """Remove this plan's marker (the keys present) in one conditional
    annotate, re-read and require it absent; another plan's refuses."""
    for _ in range(3):
        resource = authority(adapter)
        marker = rotation.home_marker(resource)
        if marker is not None and marker[0] != plan_digest:
            raise SetHomeRefused(MARKER_CHANGED, 'The set-home marker names another plan (' + marker[0][:16] + '); it is '
                                 'not removed')
        present = [key for key in rotation.HOME_ANNOTATIONS if key in annotations_of(resource)]
        if not present:
            return
        connection.annotate(adapter, resource, *[key + '-' for key in present])
    if any(key in annotations_of(authority(adapter)) for key in rotation.HOME_ANNOTATIONS):
        raise SetHomeRefused(MARKER_CHANGED, 'The set-home marker removal was not confirmed; run the same command again')


class Heartbeat(connection.Heartbeat):
    """The set-home marker's advisory heartbeat (as the connect's)."""

    def tick(self):
        expected = (self.intent['planDigest'], self.intent['plan']['target'])
        for _ in range(2):
            try:
                resource = authority(self.adapter)
                if rotation.home_marker(resource) != expected:
                    self.lost = True
                    return False
                if connection.annotate(self.adapter, resource, rotation.HOME_HEARTBEAT_ANNOTATION + '='
                                       + connection.epoch(self.context), overwrite=True):
                    self.ticks += 1
                    return True
            except Exception:
                pass
        return False

    def start(self):
        if self.thread is None:
            self.thread = threading.Thread(target=self.run, name='set-home-heartbeat', daemon=True)
            self.thread.start()
        return self


def wait_unchanged(adapter, plan_digest, context):
    """The 600 s watch (design v1 section 6): the recovering machine's own
    monotonic clock sees the marker and the ConfigMap's resourceVersion
    unchanged for HEARTBEAT_TTL seconds, counted from the last observed
    change; a change refuses home-live (a set-home may be running)."""
    sleep = context.get('sleep', time.sleep)
    clock = context.get('clock', time.monotonic)
    ttl = context.get('heartbeatTTL', HEARTBEAT_TTL)

    def observe():
        resource = authority(adapter)
        return (connection.version_of(resource), rotation.home_marker(resource),
                annotations_of(resource).get(rotation.HOME_HEARTBEAT_ANNOTATION))
    observed = observe()
    if observed[1] is not None and observed[1][0] != plan_digest:
        raise SetHomeRefused(MARKER_CHANGED, 'The set-home marker names another plan (' + observed[1][0][:16] + ')')
    start = clock()
    while clock() - start < ttl:
        sleep(min(WATCH_POLL_SECONDS, ttl))
        now = observe()
        if now != observed:
            raise SetHomeRefused(HOME_LIVE, 'The authority ConfigMap changed while it was watched (heartbeat %s): a '
                                 'set-home may be running; try again once it has stayed unchanged for %d seconds'
                                 % (now[2], ttl))
    return observed


# --- the vulnerability intake held outside the release ------------------------------

def intake_get(adapter, kind, name):
    raw = rotation._kubectl(adapter, 'get', kind, name, '-n', INTAKE_NAMESPACE, '--ignore-not-found', '-o', 'json')
    return json.loads(raw) if raw.strip() else None


def refuse_intake_installed(adapter):
    """C5: the set-home creates the new home's intake itself (labelled,
    journaled): an intake already installed (for the old home, or left
    over) refuses, naming its repository."""
    settings, cronjob = intake_get(adapter, 'configmap', INTAKE_SETTINGS), intake_get(adapter, 'cronjob', INTAKE_CRONJOB)
    if settings is None and cronjob is None:
        return
    try:
        installed = json.loads(((settings or {}).get('data') or {}).get('schedule.json', ''))['repository']
    except (ValueError, KeyError, TypeError):
        installed = 'unreadable settings'
    raise SetHomeRefused(INTAKE_INSTALLED, 'The vulnerability intake is installed (' + str(installed)[:201] + ', '
                         + INTAKE_NAMESPACE + '); remove it (docs/architecture/vulnerability-intake.md) before moving the '
                         'home: the set-home installs the new home\'s, held')


def intake_kinds(repository_):
    """N2a: the (apiVersion, kind) of every object the intake render holds,
    derived from the render itself."""
    import vulnerability_intake_install
    text = vulnerability_intake_install.render(repository_, intake_login='ai-sdlc-intake', api_endpoints=('10.0.0.1:6443',))
    return vulnerability_intake_install.stream_kinds(text)


def resource_name(api_version, kind):
    import vulnerability_intake_install
    plural = vulnerability_intake_install.PLURALS[kind]
    return plural + ('.' + api_version.split('/')[0] if '/' in api_version else '')


def labelled(adapter, plan_digest, kinds):
    """Every object labelled ai-sdlc.io/home-plan=<D16>, of the given kinds,
    in the intake namespace (and the namespace itself when it carries it):
    [{apiVersion, kind, name, uid}]."""
    import vulnerability_intake_install
    selector = vulnerability_intake_install.HOME_PLAN_LABEL + '=' + label_of(plan_digest)
    found = []
    for api_version, kind in kinds:
        if kind == 'Namespace':
            raw = rotation._kubectl(adapter, 'get', 'namespace', INTAKE_NAMESPACE, '--ignore-not-found', '-o', 'json')
            item = json.loads(raw) if raw.strip() else None
            if item is not None and ((item.get('metadata') or {}).get('labels') or {}).get(
                    vulnerability_intake_install.HOME_PLAN_LABEL) == label_of(plan_digest):
                found.append({'apiVersion': api_version, 'kind': kind, 'name': INTAKE_NAMESPACE,
                              'uid': item['metadata'].get('uid', '')})
            continue
        raw = rotation._kubectl(adapter, 'get', resource_name(api_version, kind), '-n', INTAKE_NAMESPACE, '-l', selector,
                                '-o', 'json')
        for item in (json.loads(raw) if raw.strip() else {}).get('items', []):
            found.append({'apiVersion': api_version, 'kind': kind, 'name': item['metadata']['name'],
                          'uid': item['metadata'].get('uid', '')})
    return found


def delete_object(adapter, entry):
    """Delete one object with its UID as a precondition (C5: never by name
    alone); an object already gone is fine, a conflict (another object of
    that name now) refuses."""
    import vulnerability_intake_install
    if not isinstance(entry.get('uid'), str) or not entry['uid']:
        raise Refused('A journaled intake object has no UID; it is never deleted by name alone')
    path = vulnerability_intake_install.api_path(entry['apiVersion'], entry['kind'], entry['name'])
    body = json.dumps({'apiVersion': 'v1', 'kind': 'DeleteOptions', 'preconditions': {'uid': entry['uid']}})
    result = adapter.run(adapter.kubectl + ['delete', '--raw', path, '-f', '-'], input=body, capture_output=True,
                         check=False)
    if result.returncode != 0 and 'NotFound' not in (result.stderr or '') and 'not found' not in (result.stderr or ''):
        raise Refused('The intake object ' + entry['kind'] + '/' + entry['name'] + ' could not be deleted with its UID '
                      'precondition (another object of that name?); nothing more was deleted')


def remove_held_objects(adapter, plan_digest, journal, kinds, created_namespace):
    """--rollback and --clear-marker (C5, N2): the journaled objects, then
    every object still labelled for this plan, each with its UID
    precondition; then the labelled listing must be empty. The Namespace is
    never deleted, even when this run created it: its deletion cascades to
    every object in it, an operator's own (a Secret the installer may not
    even list, N3) included, and no precondition guards contents. Returns
    (deleted, kept): kept names the namespace this run created, for the
    operator to delete once it holds nothing of theirs."""
    deleted = []
    entries = [entry for entry in journal if entry['kind'] != 'Namespace']
    entries += [entry for entry in labelled(adapter, plan_digest, [k for k in kinds if k[1] != 'Namespace'])
                if entry not in entries]
    for entry in entries:
        delete_object(adapter, entry)
        deleted.append(entry)
    left = [entry for entry in labelled(adapter, plan_digest, kinds) if entry['kind'] != 'Namespace']
    if left:
        raise Refused('Objects labelled for this set-home are still present (' + ', '.join(
            entry['kind'] + '/' + entry['name'] for entry in left[:5]) + '); run the same command again')
    namespace = [entry for entry in journal if entry['kind'] == 'Namespace']
    namespace += [entry for entry in labelled(adapter, plan_digest, [k for k in kinds if k[1] == 'Namespace'])
                  if entry not in namespace]
    kept = next((entry for entry in namespace if created_namespace(entry)), None)
    if kept is not None:
        kept = dict(kept, manual='kubectl get all,configmaps,secrets -n ' + INTAKE_NAMESPACE + ' (check it holds '
                    'nothing of yours), then kubectl delete namespace ' + INTAKE_NAMESPACE)
    return deleted, kept


# --- the plan --------------------------------------------------------------------

def installed_manifest(adapter, values):
    project = (values.get('project') or {}).get('manifestJSON', '')
    if not isinstance(project, str) or not project:
        raise SetHomeRefused(NOT_BOUND, 'The release installs no project manifest')
    return project


def manifest_path(state, target):
    return Path(state) / rotation.BINDINGS / 'manifests' / (rotation.binding_name(target) + '.set-home.project.json')


def plan(adapter, end_home_work=False):
    """The set-home plan, read-only and deterministic: its digest (with the
    attempt) is the --confirm token. Every refusal that needs no change."""
    import install_repository_allowlist as allowlist_command
    import install_repository_disconnect as disconnection
    if adapter.platform in rotation.REFUSED_PLATFORMS:
        raise Refused('Repository set-home is refused on ' + adapter.platform + ': '
                      + rotation.REFUSED_PLATFORMS[adapter.platform])
    if adapter.options.get('--build-bundle') not in (None, False):
        raise Refused('Repository set-home is refused with a build bundle: ' + rotation.install_rotation.RULES[3].reason)
    if adapter.options.get('--profile', install_options.BY_FLAG['--profile'].value) != 'verification':
        raise Refused('Repository set-home needs the verification profile: a project manifest is only accepted with it')
    if type(end_home_work) is not bool:
        raise Refused('Invalid --end-home-work')
    uid = rotation.cluster_uid(adapter)
    report = home_chain.inspect(adapter)
    if report['chain'] != home_chain.PRESENT:
        raise SetHomeRefused(NO_CHAIN, 'The database records no home yet: record it first with ./install.sh repository '
                             'home --init')
    resolved = home_chain.resolve(adapter, report)
    source_home = resolved.repository
    live = rotation.live_binding(adapter, uid)
    resource = {'metadata': {'annotations': live['annotations']}}
    if rotation.binding_state_annotation(resource) == 'unbound' or rotation.unbound_record(adapter.state) is not None \
            or rotation.connect_marker(resource) is not None:
        raise SetHomeRefused(NOT_BOUND, 'The installation is unbound or a connect holds it: set-home runs only while it '
                             'serves the repository, after a verified connect')
    marker = rotation.home_marker(resource)
    if marker is not None or report.get('active') is not None:
        raise SetHomeRefused(rotation.HOME_PLAN_ACTIVE, 'A repository set-home (plan '
                             + (marker[0] if marker is not None else report['active']['planDigest'])[:16]
                             + ') holds the installation; resume, recover or clear it first')
    if report['connectPlanActive']:
        raise SetHomeRefused(home_chain.CONNECT_PLAN_ACTIVE, 'A repository connect plan is active in the database; finish '
                             'or clear it first')
    try:
        target = rotation.repository(str(live['policy']['repository']).lower())
    except Refused:
        raise SetHomeRefused(NOT_BOUND, 'The installed authority policy names an invalid repository') from None
    annotated = live['annotations'].get(rotation.SERVED_ANNOTATION)
    served = report.get('served') or {}
    local = rotation.served_record(adapter.state)
    if (annotated is not None and str(annotated).lower() != target) or served.get('state') != 'connected' \
            or str(served.get('repository', '')).lower() != target or not served.get('id'):
        raise SetHomeRefused(NOT_SERVED, 'The layers do not all show ' + target + ' served (the served annotation, the '
                             'database\'s newest connection record); connect it first')
    if local is not None and local['clusterUID'] in rotation.owned_cluster_uids(adapter.state) and (
            local['state'] != 'bound' or local['repository'].lower() != target):
        raise SetHomeRefused(LAYERS_DISAGREE, 'The local served record (' + local['repository'] + ') is not ' + target)
    if target == source_home:
        raise SetHomeRefused(ALREADY_HOME, target + ' is already the home (epoch ' + str(resolved.epoch) + ')')
    if rotation.evaluation(target):
        raise SetHomeRefused(EVALUATION_HOME, target + ' is an evaluation repository: evaluation repositories are '
                             'throwaway and never the home')
    if target in project_install.REFERENCES or source_home in project_install.REFERENCES:
        raise SetHomeRefused(REFERENCE, 'Repository set-home is refused for a built-in reference installation')
    configured = adapter.options.get('--repository')
    if not isinstance(configured, str) or configured.lower() != target:
        raise SetHomeRefused(CONFIGURATION, 'The configuration names ' + str(configured) + ': set-home takes the new '
                             'home\'s reviewed configuration, whose --repository is ' + target)
    allowlist = rotation.read_allowlist(adapter, uid)
    entry = rotation.allowlist_entry(allowlist, target)
    if entry is None:
        raise SetHomeRefused(NOT_ALLOWED, target + ' is not on the operator allowlist: the new home must be an operator '
                             'decision recorded in its chain (./install.sh repository allowlist --add)')
    values = rotation.helm_values(adapter)
    project = installed_manifest(adapter, values)
    with tempfile.TemporaryDirectory() as scratch:
        candidate = Path(scratch) / 'installed.project.json'
        candidate.write_text(project)
        try:
            manifest = project_install.load(candidate, target)
        except ValueError as error:
            raise Refused('The installed project manifest is not a valid project manifest: ' + str(error)) from None
        try:
            pin = connection.restore_pin(manifest, entry)
        except rotation.AllowlistRefused:
            raise SetHomeRefused(MANIFEST_PIN, 'The allowlist entry of ' + target + ' pins another reviewed manifest than '
                                 'the installed one') from None
        refuse_intake_installed(adapter)
        quiescence = repository_drain_counts(adapter, source_home)
        busy = any(count for name, count in quiescence.items() if name != 'awaitingMerge')
        if busy and not end_home_work:
            raise SetHomeRefused(HOME_WORK, 'The home ' + source_home + ' still has work; end it with --end-home-work '
                                 '(irreversible), or let it finish first')
        if busy:
            try:
                rotation.home_binding(adapter, source_home, uid)
            except Refused:
                raise SetHomeRefused(HOME_WORK, 'The home ' + source_home + ' has work but no recorded home binding to end '
                                     'it with; return home and let it finish first') from None
        account = rotation.check_account(adapter, uid, target, target)
        actor = allowlist_command.account_actor(adapter, uid, target, target)
        document, variant = adapter.variant(target, candidate.resolve(), target)
    delivered = any(variant.options.get(flag) not in (None, False) for flag in rotation.install_rotation.DELIVERY_FLAGS)
    if delivered:
        rotation.refuse_delivery_scope(adapter.platform, variant.options, manifest, live['policy'].get('environment'))
        # The home it leaves keeps its production too (its binding, when a
        # rotation recorded one): B is installed and becomes the home, so
        # neither the installed manifest nor the home binding names A's. A
        # binding file no finished rotation recorded cannot be checked.
        stale = unverified_binding(adapter, source_home, uid)
        if stale is not None:
            raise SetHomeRefused(UNVERIFIED_BINDING, 'The binding file of the home ' + source_home + ' (' + stale
                                 + ') was not recorded by a finished rotation (a rotation abandoned after its snapshot '
                                 'leaves it), so its production cannot be checked for delivery collisions: set the home '
                                 'without delivery (the file stays and is reported), then enable delivery once that '
                                 'production is clear of collisions (installation-modes.md 6.13)')
        rotation.refuse_delivery_collisions(adapter, uid, manifest, target, target, (source_home,))
    rotation.require_immutable_kept(adapter, variant.options)
    pin_runtime = connection.render_pin(adapter, {'restore': False})
    path = str(manifest_path(adapter.state, target))
    intake = bool(variant.options.get('--vulnerability-intake'))
    import vulnerability_intake_install
    return {'version': rotation.VERSION, 'operation': OPERATION, 'setHome': True, 'platform': adapter.platform,
            'cluster': adapter.cluster, 'clusterUID': uid, 'configurationSHA256': adapter.configuration,
            'home': target, 'target': target, 'sourceHome': source_home,
            'source': {'repository': target, 'policySHA256': rotation.text_digest(live['policyJSON']),
                       'projectSHA256': live['policy'].get('projectSHA256', '')},
            'head': {'epoch': resolved.epoch, 'digest': resolved.head_digest, 'repository': source_home},
            'connection': {key: served.get(key) for key in ('id', 'authorityRevision', 'projectSHA256', 'intakeDigest')},
            'manifest': {'path': path, 'sha256': rotation.manifest_digest(manifest), 'pin': pin},
            'allowlist': {'revision': allowlist['revision'], 'digest': allowlist['digest'], 'entry': entry},
            'optionsDigest': home_chain.home_options_digest(adapter.options),
            'endHomeWork': end_home_work, 'homeWork': quiescence, 'actor': actor, 'account': account,
            'ruleset': {'action': 'none'},
            'variant': {'options': {flag: (path if flag == '--project-manifest' else rotation.plain(value))
                                    for flag, value in sorted(variant.options.items())},
                        'dropped': sorted(variant.dropped), 'extra': list(adapter.extra)},
            'intake': ({'cronJob': 'held suspended until the operator unsuspends it',
                        'secrets': vulnerability_intake_install.scoped_secret_names(target)} if intake else None),
            'revokes': source_home.split('/')[0] + '/' + rotation.EVAL_PREFIX + '* (unless ' + target.split('/')[0]
            + ' is the same owner) and ' + source_home + ' leave the built-in class',
            'irreversible': ['the genesis and every set-home are permanent records', '--end-home-work ends '
                             + source_home + '\'s work; a rollback does not undo it'] if end_home_work else
            ['the genesis and every set-home are permanent records'],
            'runtime': pin_runtime, 'phases': list(PHASES)}


def repository_drain_counts(adapter, repository_):
    import install_repository_drain as repository_drain
    try:
        return repository_drain.counts_of(rotation.inspect_quiescence(adapter, repository_), repository_)
    except (repository_drain.InspectionUnavailable, ValueError):
        raise Refused('The quiescence inspection of ' + repository_ + ' is unavailable; nothing was changed') from None


# --- phases ------------------------------------------------------------------------

def recheck_pin(adapter, intent):
    planned = intent['plan']['runtime']
    pin = connection.render_pin(adapter, {'restore': False}, planned['helmRevision'])
    if (pin['images'], pin['chartTreeSHA']) != (planned['images'], planned['chartTreeSHA']):
        raise Refused('The runtime pin changed since the plan (images or chart)')
    return pin


def phase_validate(adapter, intent, context):
    plan_ = intent['plan']
    uid = rotation.cluster_uid(adapter)
    if uid != plan_['clusterUID']:
        raise Refused('Cluster identity changed since the plan')
    report = home_chain.inspect(adapter)
    resolved = home_chain.resolve(adapter, report)
    if resolved.chain != home_chain.PRESENT or resolved.head_digest != plan_['head']['digest']:
        raise SetHomeRefused(HOME_CHANGED, 'The database\'s home moved since the plan')
    live = rotation.live_binding(adapter, uid)
    if rotation.text_digest(live['policyJSON']) != plan_['source']['policySHA256']:
        raise Refused('The installed authority policy changed since the plan')
    served = report.get('served') or {}
    if served.get('id') != plan_['connection']['id'] or served.get('state') != 'connected':
        raise SetHomeRefused(NOT_SERVED, 'The database\'s newest connection record changed since the plan')
    if report.get('active') is not None and report['active']['planDigest'] != intent['planDigest']:
        raise SetHomeRefused(rotation.HOME_PLAN_ACTIVE, 'Another set-home plan is active in the database')
    if report['connectPlanActive']:
        raise SetHomeRefused(home_chain.CONNECT_PLAN_ACTIVE, 'A repository connect plan is active in the database')
    if str(adapter.options.get('--repository', '')).lower() != plan_['target']:
        raise SetHomeRefused(CONFIGURATION, 'The configuration no longer names ' + plan_['target'])
    if home_chain.home_options_digest(adapter.options) != plan_['optionsDigest']:
        raise Refused('The configuration\'s home-only options changed since the plan')
    rotation.recheck_allowlist(adapter, plan_, 'validate')
    require_credentials(adapter, intent)
    refuse_intake_installed(adapter)
    values = rotation.helm_values(adapter)
    rotation.write_state(Path(plan_['manifest']['path']), json.loads(installed_manifest(adapter, values)))
    manifest = project_install.load(plan_['manifest']['path'], plan_['target'])
    if rotation.manifest_digest(manifest) != plan_['manifest']['sha256']:
        raise Refused('The installed project manifest changed since the plan')
    recheck_pin(adapter, intent)
    return rotation.validated_target(adapter, intent, manifest)


def snapshot_path(state, intent):
    return Path(state) / rotation.BINDINGS / SNAPSHOTS / (rotation.binding_name(intent['plan']['target']) + '.'
                                                          + intent['planDigest'][:16] + '.json')


def phase_snapshot(adapter, intent, context):
    """The release values (rollback re-applies them), the live policy and
    the old home's remaining work, locally."""
    plan_ = intent['plan']
    live = rotation.live_binding(adapter, plan_['clusterUID'])
    if rotation.text_digest(live['policyJSON']) != plan_['source']['policySHA256']:
        raise Refused('The installed authority policy changed since the plan')
    values = rotation.helm_values(adapter)
    quiescence = repository_drain_counts(adapter, plan_['sourceHome'])
    document = {'version': SNAPSHOT_VERSION, 'planDigest': intent['planDigest'], 'repository': plan_['target'],
                'policyJSON': live['policyJSON'], 'values': values, 'homeWork': quiescence}
    path = snapshot_path(adapter.state, intent)
    rotation.write_state(path, document)
    return {'path': str(path), 'sha256': rotation.digest(document), 'valuesSHA256': rotation.digest(values),
            'migrations': connection.migration_identity(adapter),
            'homeBusy': any(count for name, count in quiescence.items() if name != 'awaitingMerge')}


def snapshot_document(intent):
    snapshot = (intent.get('completed') or {}).get('snapshot')
    document = rotation.read_state(snapshot['path']) if snapshot else None
    if not isinstance(document, dict) or rotation.digest(document) != snapshot['sha256'] \
            or document.get('planDigest') != intent['planDigest']:
        raise Refused('The set-home\'s snapshot is missing or changed since phase 1; see ' + MANUAL)
    return document


def phase_mark(adapter, intent, context):
    plan_ = intent['plan']
    answer = home_chain.migrate(adapter, 'register-home-plan', {'planDigest': intent['planDigest'], 'target': plan_['target'],
                                                                'actor': plan_['actor']}, home_chain.UNVERIFIED)
    record = answer.get('plan') if isinstance(answer, dict) else None
    if (not isinstance(answer, dict) or answer.get('version') != home_chain.PLAN_RECORD_VERSION
            or not home_chain.valid_plan(record) or record['state'] != 'active'):
        raise Refused('The set-home plan was not registered')
    # V1, after the register committed and before the marker.
    require_token(adapter, intent)
    mark_cluster(adapter, intent, context)
    return {'registered': record['connectionID'], 'marked': True}


def phase_end_home_work(adapter, intent, context):
    """With --end-home-work and work left for the old home (the snapshot's
    counts): its work ends (disconnect-repository, as maintenance, with its
    recorded home binding). C1: from here only --rollback exits."""
    plan_ = intent['plan']
    if not plan_['endHomeWork'] or not intent['completed']['snapshot']['homeBusy']:
        return {'skipped': True}
    _, binding, _ = rotation.home_binding(adapter, plan_['sourceHome'], plan_['clusterUID'])
    with adapter.database() as url:
        report = rotation.migrator(adapter, 'disconnect-repository', {
            'databaseURL': url, 'policyJSON': binding['authority']['policyJSON'],
            'intakeConfigJSON': binding['intake']['configJSON'], 'actor': ACTOR,
            'reason': reason_of(plan_['target'], intent['planDigest'])})
    counts = ('workItems', 'executions', 'strandings', 'staleIntents')
    if (not isinstance(report, dict) or report.get('version') != rotation.DISCONNECT_VERSION
            or report.get('state') != 'disconnected' or str(report.get('repository', '')).lower() != plan_['sourceHome']
            or not all(type(report.get(key)) is int and report[key] >= 0 for key in counts)):
        raise Refused('The old home\'s work was not ended as recorded')
    return {'skipped': False, 'homeWorkEnded': {'repository': plan_['sourceHome'], 'disconnectedAt': rotation.utc_now(),
                                                'counts': {key: report[key] for key in counts}}}


def phase_install(adapter, intent, context):
    """Phases 4 and 5: the installer run (its own barriers and holds
    inside), then the live frozen policy and its unfrozen variant."""
    validated = intent['completed']['validate']
    document = rotation.read_state(validated['variantPath'])
    if rotation.digest(document) != validated['variantSHA256']:
        raise Refused('The set-home variant document changed')
    # The installer reads the files the home-only options name (the intake
    # policy) again; a run resumed after validate must apply the content
    # record will register (optionsDigest), so they are hashed again here.
    if home_chain.home_options_digest(adapter.options) != intent['plan']['optionsDigest']:
        raise Refused('The configuration\'s home-only options (or a file they name) changed since the plan; restore '
                      'them, or roll the set-home back')
    adapter.install(Path(validated['variantPath']), intent['planDigest'])
    current = rotation.read_intent(adapter.state)
    if current is None or current['planDigest'] != intent['planDigest'] or 'identities' not in current['completed']:
        raise Refused('The installer did not configure the identities under this set-home')
    intent['completed']['identities'] = current['completed']['identities']
    intent['held'] = current.get('held', {})
    intent['intakeJournal'] = current.get('intakeJournal', [])
    plan_ = intent['plan']
    live = rotation.live_binding(adapter, plan_['clusterUID'])
    if (str(live['policy'].get('repository', '')).lower() != plan_['target'] or live['policy'].get('freeze') is not True
            or rotation.text_digest(live['policyJSON']) != intent['completed']['identities']['policySHA256']):
        raise Refused('The runtime release does not hold the set-home\'s frozen policy')
    if live['policy'].get('projectSHA256', '') != plan_['source']['projectSHA256']:
        raise Refused('The set-home changed the installed project; nothing was recorded')
    values = rotation.helm_values(adapter)
    if (values.get('merge') or {}).get('externalReviewJSON'):
        raise Refused('The external review policy is not held (rendered during the set-home); nothing was recorded')
    cronjob = intake_get(adapter, 'cronjob', INTAKE_CRONJOB)
    if cronjob is not None and (cronjob.get('spec') or {}).get('suspend') is not True:
        raise Refused('The vulnerability intake CronJob is not held suspended; nothing was recorded')
    return {'frozenPolicyJSON': live['policyJSON'], 'policyJSON': connection.unfrozen_variant(live['policyJSON']),
            'policySHA256': rotation.text_digest(live['policyJSON'])}


def phase_record(adapter, intent, context):
    plan_ = intent['plan']
    upgraded = intent['completed']['upgrade']
    live = rotation.live_binding(adapter, plan_['clusterUID'])
    if live['policyJSON'] != upgraded['frozenPolicyJSON']:
        raise Refused('The live policy is no longer the frozen policy the upgrade installed')
    answer = home_chain.migrate(adapter, 'set-repository-home', {
        'planDigest': intent['planDigest'], 'manifestSHA256': plan_['manifest']['pin'],
        'optionsDigest': plan_['optionsDigest']}, home_chain.UNVERIFIED)
    revision = answer.get('revision') if isinstance(answer, dict) else None
    if (not isinstance(answer, dict) or answer.get('version') != home_chain.REVISION_VERSION
            or not home_chain.valid_revision(revision) or revision['epoch'] != plan_['head']['epoch'] + 1
            or revision['kind'] != 'set-home' or revision['repository'].lower() != plan_['target']
            or revision.get('planDigest') != intent['planDigest'] or revision['previousDigest'] != plan_['head']['digest']
            or revision['optionsDigest'] != plan_['optionsDigest']):
        raise Refused('The new home was not recorded as planned')
    return {key: revision[key] for key in ('epoch', 'digest', 'repository', 'planDigest')}


def require_done(adapter, plan_digest, target, epoch):
    """Verify's and recover's barrier (I2): the token is done and the head
    is this plan's revision."""
    report = home_chain.inspect(adapter, plan_digest)
    record = report['plan']
    if (record is None or record['state'] != 'done' or report['chain'] != home_chain.PRESENT
            or report['head'].get('planDigest') != plan_digest or report['head']['repository'].lower() != target
            or (epoch is not None and report['head']['epoch'] != epoch)):
        raise SetHomeRefused(LAYERS_DISAGREE, 'The database does not record this set-home as the home\'s head')
    return report


def unverified_binding(adapter, home, uid):
    """The path of home's binding file when it exists but home_binding does
    not verify it (written by a rotation abandoned after its snapshot, or
    edited), else None."""
    source = rotation.binding_path(adapter.state, home)
    if not source.exists():
        return None
    try:
        rotation.home_binding(adapter, home, uid)
    except Refused:
        return str(source)
    return None


def closed_on_cluster(adapter, state):
    """Verify from its step 4 with the marker removed: the token is done at
    the epoch it recorded (homeEpoch), and this plan's head is the one the cache recorded at step 4 (epoch and
    target); the database head may since have moved on. A report shaped as
    require_done's for verify's result."""
    record = home_chain.inspect(adapter, state['planDigest'])['plan']
    if record is None or record['state'] != 'done' or (
            state.get('epoch') is not None and record.get('homeEpoch') != state['epoch']):
        raise SetHomeRefused(LAYERS_DISAGREE, 'The database does not record this set-home as done at its epoch')
    cached = home_chain.cache(adapter.state)
    if cached is None or cached['version'] != rotation.HOME_VERSION_V2 \
            or cached['repository'].lower() != state['target'].lower() \
            or (state.get('epoch') is not None and cached['epoch'] != state['epoch']):
        raise SetHomeRefused(LAYERS_DISAGREE, 'The local home cache does not record this set-home\'s head')
    return {'head': {'epoch': cached['epoch'], 'digest': cached['headDigest']}}


def move_bindings(adapter, home, epoch, uid):
    """The old home's binding (a rotation recorded it when it left the
    home) moves to BINDINGS/epoch-<e>/ (copy, verify, unlink; idempotent):
    the old home is never restored as the home again (H9). Only a binding
    home_binding verifies (a finished rotation recorded it) moves: one a
    rotation abandoned after its snapshot left is not trusted, so it stays
    where it is (unverified_binding names it), and the collision inventory
    never meets it under BINDINGS/epoch-<e>/."""
    state = adapter.state
    source = rotation.binding_path(state, home)
    target = Path(state) / rotation.BINDINGS / ('epoch-%d' % epoch) / source.name
    if not source.exists() or unverified_binding(adapter, home, uid) is not None:
        return None
    document = rotation.read_state(source)
    rotation.write_state(target, document)
    if rotation.digest(rotation.read_state(target)) != rotation.digest(document):
        raise Refused('The old home\'s binding could not be moved aside')
    os.unlink(source)
    return str(target)


def verify_steps(adapter, state, context, save=None, heartbeat=None):
    """Verify's steps, each idempotent and re-checked; no hold is released
    before the token is done (I2) and the marker is removed last."""
    step = state.get('step', 0)
    if step >= 4 and rotation.home_marker(authority(adapter)) is None:
        # Finished on the cluster (the cache written at step 4, the marker
        # removed): only the local close is left, so a later connect and
        # set-home from another workstation (the head moved on) must not
        # strand the intent. The token done is enough.
        report = closed_on_cluster(adapter, state)
    else:
        report = require_done(adapter, state['planDigest'], state['target'], state.get('epoch'))
    if step < 1:
        values = rotation.helm_values(adapter)
        current = (values.get('authority') or {}).get('policyJSON')
        if current != state['policyJSON']:
            import install_repository_disconnect as disconnection
            if not isinstance(current, str) or not disconnection.same_but_freeze(json.loads(current),
                                                                                 json.loads(state['policyJSON'])):
                raise Refused('The release policy differs from the set-home\'s beyond freeze')
            values['authority']['policyJSON'] = state['policyJSON']
            rotation.apply_values(adapter, values)
        connection.wait_rolled_out(adapter, context)
        if rotation.live_binding(adapter, state['clusterUID'])['policyJSON'] != state['policyJSON']:
            raise Refused('The runtime does not hold the unfrozen policy')
        step = 1
        save and save(step)
    if step < 2:
        held = state.get('externalReviewJSON')
        values = rotation.helm_values(adapter)
        if held is not None and (values.get('merge') or {}).get('externalReviewJSON') != held:
            values.setdefault('merge', {})['externalReviewJSON'] = held
            rotation.apply_values(adapter, values)
        step = 2
        save and save(step)
    if step < 3:
        values = rotation.helm_values(adapter)
        if values['runtime'].get('intakePaused') is not False:
            values['runtime']['intakePaused'] = False
            rotation.apply_values(adapter, values)
        step = 3
        save and save(step)
    if step < 4:
        report = require_done(adapter, state['planDigest'], state['target'], state.get('epoch'))
        home_chain.write_cache(adapter.state, report)
        move_bindings(adapter, state['sourceHome'], report['head']['epoch'] - 1, state['clusterUID'])
        step = 4
        save and save(step)
    if step < 5:
        if heartbeat is not None:
            heartbeat.stop()
        remove_marker(adapter, state['planDigest'])
        step = 5
        save and save(step)
    if rotation.home_marker(authority(adapter)) is not None:
        raise Refused('The authority ConfigMap still carries the set-home marker')
    return {'home': state['target'], 'epoch': report['head']['epoch'], 'headDigest': report['head']['digest'],
            'intakeResumed': True, 'step': step}


def phase_verify(adapter, intent, context, heartbeat=None):
    plan_ = intent['plan']

    def save(step):
        intent['verifyStep'] = step
        rotation.save(adapter, intent)
    state = {'planDigest': intent['planDigest'], 'clusterUID': plan_['clusterUID'], 'target': plan_['target'],
             'sourceHome': plan_['sourceHome'], 'policyJSON': intent['completed']['upgrade']['policyJSON'],
             'epoch': intent['completed']['record']['epoch'], 'step': intent.get('verifyStep', 0),
             'externalReviewJSON': (intent.get('held') or {}).get('externalReviewJSON')}
    return verify_steps(adapter, state, context, save, heartbeat)


PHASE_FUNCTIONS = {'validate': phase_validate, 'snapshot': phase_snapshot, 'mark': phase_mark,
                   'end-home-work': phase_end_home_work, 'identities': phase_install, 'upgrade': phase_install,
                   'record': phase_record, 'verify': phase_verify}

# For each phase, what the layers must hold when the set-home's own resume
# reaches it: marker (absent, or this plan's) and token (the states
# admitted). Only tightens: every value is tied to this plan.
EXPECTATIONS = {
    'validate': {'marker': ('absent', 'plan'), 'token': ('none', 'active')},
    'snapshot': {'marker': ('absent', 'plan'), 'token': ('none', 'active')},
    'mark': {'marker': ('absent', 'plan'), 'token': ('none', 'active')},
    'end-home-work': {'marker': ('plan',), 'token': ('active',)},
    'identities': {'marker': ('plan',), 'token': ('active',)},
    'upgrade': {'marker': ('plan',), 'token': ('active',)},
    'record': {'marker': ('plan',), 'token': ('active', 'done')},
    'verify': {'marker': ('plan', 'absent'), 'token': ('done',)},
    rotation.DONE: {'marker': ('absent',), 'token': ('done',)},
}


def expect_layers(adapter, intent, phase, closing=False):
    """The resume check: bound (no binding-state, no connect marker), the
    marker and the token as the phase expects (verify admits the marker
    absent only from its step 4 on). closing (the done intent's local
    close only) admits a later disconnect's or connect's annotations: the
    set-home finished, and the close leaves their served record alone
    (still_served). So does verify from its step 4 once the marker is gone
    (a crash between its removal and the save of step 5): what is left
    changes nothing a later operation owns."""
    expected = EXPECTATIONS[phase]
    resource = authority(adapter)
    marker = rotation.home_marker(resource)
    # Finished on the cluster: the done intent's close, or verify from its
    # step 4 with the marker already removed (only the local close is left).
    finished = (closing and phase == rotation.DONE) or (
        phase == 'verify' and intent.get('verifyStep', 0) >= 4 and marker is None)
    if not finished and (
            rotation.binding_state_annotation(resource) is not None or rotation.connect_marker(resource) is not None):
        raise SetHomeRefused(LAYERS_DISAGREE, 'The authority ConfigMap records an unbound installation or a connect')
    seen = 'absent' if marker is None else 'plan' if marker == (intent['planDigest'], intent['plan']['target']) else 'other'
    admitted = expected['marker']
    if phase == 'verify' and intent.get('verifyStep', 0) < 4:
        # The marker goes only in verify's last step (after step 4 saved):
        # from there a crash between its removal and the save of step 5
        # leaves it absent, which the token (done) admits.
        admitted = ('plan',)
    if seen not in admitted:
        raise SetHomeRefused(MARKER_CHANGED if seen == 'other' else LAYERS_DISAGREE, 'The set-home marker is ' + seen
                             + ' (phase ' + phase + ' expects ' + ' or '.join(admitted) + ')')
    report = home_chain.inspect(adapter, intent['planDigest'])
    token = 'none' if report['plan'] is None else report['plan']['state']
    if token not in expected['token']:
        if token in ('aborted', 'done'):
            raise token_refusal(token, intent['planDigest'])
        raise SetHomeRefused(LAYERS_DISAGREE, 'The set-home token is ' + token + ' (phase ' + phase + ' expects '
                             + ' or '.join(expected['token']) + ')')
    if token == 'none' and report['active'] is not None:
        raise SetHomeRefused(rotation.HOME_PLAN_ACTIVE, 'Another set-home plan is active in the database')
    return report


def barrier(adapter, intent, phase, heartbeat=None):
    """Before an effectful phase (V1): the heartbeat still holds the marker,
    the marker is this plan's, the token is active (record also admits
    done: a retry), the credentials are still B's (N4), and the pin holds."""
    if heartbeat is not None and heartbeat.lost:
        raise SetHomeRefused(MARKER_CHANGED, 'The set-home marker was taken over while the set-home ran; refusing')
    require_marker(adapter, intent)
    require_token(adapter, intent, ('active', 'done') if phase == 'record' else ('active',))
    require_credentials(adapter, intent)
    if phase != 'record':
        recheck_pin(adapter, intent)


def installer_barrier(reader, intent, phase):
    """Rotation.barrier for a set-home: the same marker, token and
    credential checks from inside the installer run."""
    import types
    adapter = types.SimpleNamespace(state=reader.state, run=reader.run, kubectl=reader.kubectl, helm=reader.helm,
                                    provider=reader.provider, database=reader.database)
    require_marker(adapter, intent)
    require_token(adapter, intent)
    require_credentials(adapter, intent)


def execute(adapter, intent, context=None):
    """Run the intent's remaining phases, saving after each; every pass
    re-reads the cluster identity and the layers, and every effectful phase
    passes its barrier first."""
    context = context or {}
    if tuple(intent['plan'].get('phases', ())) != PHASES or not rotation.setting_home(intent):
        raise Refused('Unsupported repository set-home intent')
    heartbeat = None
    try:
        while intent['phase'] != rotation.DONE:
            phase = intent['phase']
            print('repository set-home: phase %d %s' % (PHASES.index(phase), phase), file=sys.stderr, flush=True)
            if rotation.cluster_uid(adapter) != intent['plan']['clusterUID']:
                raise Refused('Cluster identity changed since the plan')
            expect_layers(adapter, intent, phase)
            if 'mark' in intent['completed'] and heartbeat is None and context.get('heartbeat', True) \
                    and intent.get('verifyStep', 0) < 5:
                heartbeat = Heartbeat(adapter, intent, context).start()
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
    expect_layers(adapter, intent, rotation.DONE, closing=True)
    return finish(adapter, intent, still_served(adapter, intent['plan']['connection']['id']))


def served_since(history, confirm, digest, target, uid):
    """Whether the served record's plan digest is this set-home's, or that
    of a rotation archived done that was planned under the home this
    set-home recorded (its plan's home is target, it ends on target, and
    it ran on this cluster, uid): a later local operation rewrote it (a rotation writes no connection row).
    The order is causal, not by clock: a rotation's plan reads the home
    from the database head, which names target only once this set-home
    recorded, and none runs while its marker is present. finishedAt has
    second resolution and a recover writes its history record later, so it
    is never compared. Residual: a rotation planned under an earlier epoch
    whose home was also target, whose served record nothing replaced since
    (every set-home between them writes its own); it is taken as later."""
    if digest == confirm:
        return True
    if not isinstance(digest, str) or not rotation.DIGEST.fullmatch(digest):
        return False
    later = rotation.read_state(history / (digest + '.json'))
    try:
        kind = rotation.record_kind(later)
    except Refused:
        return False
    plan_ = later['plan']
    return (kind == 'rotation' and later.get('planDigest') == digest and later.get('phase') == rotation.DONE
            and str(plan_.get('home', '')).lower() == target and str(plan_.get('target', '')).lower() == target
            and plan_.get('clusterUID') == uid)


def still_served(adapter, connection_id):
    """Whether the installation is still bound on the set-home's connection:
    no binding-state annotation, no local unbound record, no connect marker,
    and the database's newest connected row is connection_id. A later
    operation (from another workstation) makes it False."""
    resource = authority(adapter)
    if rotation.binding_state_annotation(resource) is not None or rotation.unbound_record(adapter.state) is not None \
            or rotation.connect_marker(resource) is not None:
        return False
    served = home_chain.inspect(adapter).get('served') or {}
    return served.get('state') == 'connected' and served.get('id') == connection_id


def finish(adapter, intent, served=True):
    """The done intent into the history and the served record (only while
    the installation still serves its connection: a later operation's
    served record is never replaced), then the intent removed."""
    intent['finishedAt'] = rotation.utc_now()
    history = rotation.private_dir(Path(adapter.state) / rotation.HISTORY)
    rotation.write_state(history / (intent['planDigest'] + '.json'), intent)
    if served:
        rotation.write_served(adapter.state, intent['plan']['target'], intent['planDigest'], intent['plan']['clusterUID'])
    os.unlink(Path(adapter.state) / rotation.INTENT)
    verified = intent['completed']['verify']
    result = {'version': rotation.VERSION, 'homeSet': True, 'home': intent['plan']['target'],
              'previousHome': intent['plan']['sourceHome'], 'epoch': verified['epoch'], 'headDigest': verified['headDigest'],
              'planDigest': intent['planDigest']}
    if intent['plan'].get('intake'):
        result['intake'] = {'cronJob': 'suspended', 'next': 'create the Secrets ' + ', '.join(
            intent['plan']['intake']['secrets'][name] for name in sorted(intent['plan']['intake']['secrets']))
            + ' in ' + INTAKE_NAMESPACE + ' (the two operator ones are required), then unsuspend the CronJob '
            + INTAKE_CRONJOB}
    ended = (intent['completed'].get('end-home-work') or {}).get('homeWorkEnded')
    if ended:
        result['homeWorkEnded'] = ended
    if not served:
        result['servedUntouched'] = ('a later operation changed the served connection: the local served record is '
                                     'left as it is')
    result.update(binding_not_moved(adapter, intent['plan']['sourceHome'], intent['plan']['clusterUID']))
    return result


def binding_not_moved(adapter, home, uid):
    """{'bindingNotMoved': ...} naming the old home's binding file verify
    left in place (unverified_binding), or {}."""
    stale = unverified_binding(adapter, home, uid)
    if stale is None:
        return {}
    return {'bindingNotMoved': {'path': stale, 'reason': UNVERIFIED_BINDING, 'next': (
        'no finished rotation recorded this binding of the old home (an abandoned rotation leaves it), so it was not '
        'moved aside: check it; delivery is the operator\'s to enable once that production is clear of collisions '
        '(installation-modes.md 6.13)')}}


def attempt_token(adapter, planned):
    """The plan's attempt and its digest (the --confirm token): the first
    attempt whose token the database does not hold closed (aborted or
    done), so a closed token is never replayed."""
    for attempt in range(MAX_ATTEMPTS):
        planned['attempt'] = attempt
        token = rotation.digest(planned)
        record = home_chain.inspect(adapter, token)['plan']
        if record is None or record['state'] not in ('aborted', 'done'):
            return token
    raise Refused('This set-home was closed %d times with the same inputs; see %s' % (MAX_ATTEMPTS, MANUAL))


def set_home(adapter, confirm=None, show_plan=False, resume=False, end_home_work=False, context=None):
    """The command: the plan, or the confirmed (or resumed) set-home."""
    if show_plan and (confirm is not None or resume):
        raise Refused('--plan is read-only; it takes no --confirm or --resume')
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        intent = rotation.read_intent(adapter.state)
        if intent is not None and not rotation.setting_home(intent):
            raise Refused('An interrupted repository ' + rotation.operation_name(intent) + ' (plan ' + intent['planDigest']
                          + ') must be finished first: ' + rotation.resume_command(intent) + ' --resume --confirm '
                          + intent['planDigest'])
        if intent is not None and not resume:
            raise Refused('An interrupted repository set-home (plan ' + intent['planDigest'] + ', phase ' + intent['phase']
                          + ') must be resumed first: --resume --confirm ' + intent['planDigest'] + rotation.abandon_hint(intent))
        if intent is not None:
            plan_ = intent['plan']
            if (end_home_work != plan_['endHomeWork'] or adapter.configuration != plan_['configurationSHA256']
                    or list(adapter.extra) != plan_['variant']['extra']):
                raise Refused('The resumed set-home must use the same inputs as its plan')
            if confirm != intent['planDigest']:
                raise Refused('The plan-digest token does not match the interrupted set-home')
            return execute(adapter, intent, context)
        if resume:
            raise Refused('No interrupted repository set-home to resume')
        planned = plan(adapter, end_home_work)
        token = attempt_token(adapter, planned)
        if show_plan:
            return {'plan': planned, 'confirm': token}
        if confirm != token:
            raise Refused('The plan-digest token does not match the current plan; review it again with --plan')
        intent = {'version': rotation.VERSION, 'planDigest': token, 'plan': planned, 'phase': PHASES[0], 'completed': {},
                  'startedAt': rotation.utc_now()}
        rotation.save(adapter, intent)
        return execute(adapter, intent, context)


# --- closing a set-home that did not finish ----------------------------------------

def archive(adapter, kind, record):
    """A closed set-home's audit record (CLOSED/<digest>-<kind>-<at>.json)."""
    at = rotation.utc_now()
    path = rotation.private_dir(Path(adapter.state) / CLOSED) / (
        record['planDigest'] + '-' + kind + '-' + re.sub(r'[^0-9A-Za-z]', '', at) + '.json')
    rotation.write_state(path, dict(record, closed={'version': CLOSE_VERSION, 'kind': kind, 'at': at, 'actor': ACTOR}))
    return str(path), at


def owned_intent(adapter, confirm, command):
    intent = rotation.read_intent(adapter.state)
    if intent is None or not rotation.setting_home(intent):
        raise Refused('No interrupted repository set-home to ' + command)
    if confirm != intent['planDigest']:
        raise Refused('The plan-digest token does not match the interrupted set-home')
    if rotation.cluster_uid(adapter) != intent['plan']['clusterUID']:
        raise Refused('Cluster identity changed since the plan')
    return intent


def work_ended(intent):
    """C1: whether the old home's work may have ended under this intent:
    its end-home-work phase ended it, or it may have run (reached with
    --end-home-work and old-home work in the snapshot)."""
    done = (intent['completed'].get('end-home-work') or {})
    if done.get('skipped') is False:
        return True
    return (intent['phase'] == 'end-home-work' and intent['plan']['endHomeWork']
            and (intent['completed'].get('snapshot') or {}).get('homeBusy') is True)


def abandon(adapter, confirm, context=None):
    """--abandon: an intent stopped before any runtime effect (validate,
    snapshot, mark, or end-home-work with nothing ended): its token aborted
    when registered, its marker removed, confirmed. After end-home-work
    ended the old home's work, refused: only --rollback exits (C1)."""
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        intent = owned_intent(adapter, confirm, 'abandon')
        if work_ended(intent):
            raise SetHomeRefused(USE_ROLLBACK, 'The set-home ended (or may have ended) the old home\'s work: --abandon '
                                 'is refused; roll it back: --rollback --confirm ' + intent['planDigest'])
        if intent['phase'] not in ABANDONABLE or 'upgrade' in intent['completed']:
            raise SetHomeRefused(USE_ROLLBACK, 'The interrupted set-home reached phase ' + intent['phase'] + ': the runtime '
                                 'may have changed; roll it back: --rollback --confirm ' + intent['planDigest'])
        report = home_chain.inspect(adapter, intent['planDigest'])
        token = 'none' if report['plan'] is None else report['plan']['state']
        if token == 'done':
            raise token_refusal('done', intent['planDigest'])
        if token == 'active':
            home_chain.migrate(adapter, 'abort-home-plan', {'planDigest': intent['planDigest']}, home_chain.UNVERIFIED)
        remove_marker(adapter, intent['planDigest'])
        path, at = archive(adapter, 'abandoned', dict(intent, checked={'token': token}))
        os.unlink(Path(adapter.state) / rotation.INTENT)
    return {'version': rotation.VERSION, 'abandoned': True, 'planDigest': intent['planDigest'], 'phase': intent['phase'],
            'token': token, 'record': path, 'at': at}


def created_namespace_of(journal):
    """Whether this run created the intake namespace: only a journaled
    Namespace with that UID (C5)."""
    created = {entry['uid'] for entry in journal if entry['kind'] == 'Namespace'}
    return lambda entry: entry['uid'] in created


def rollback(adapter, confirm, context=None):
    """--rollback: an intent past mark whose token is not done returns to
    its snapshot's release values, every object its run created outside the
    release is deleted (journal and label, UID preconditions), then the
    token is aborted (unless it already is), then the marker is removed,
    confirmed; then archived (homeWorkEnded when the old home's work ended)."""
    context = context or {}
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        intent = owned_intent(adapter, confirm, 'roll back')
        plan_ = intent['plan']
        if 'mark' not in intent['completed']:
            raise Refused('The interrupted set-home stopped before its effects: abandon it instead (--abandon --confirm '
                          + intent['planDigest'] + ')')
        report = home_chain.inspect(adapter, intent['planDigest'])
        token = 'none' if report['plan'] is None else report['plan']['state']
        if token == 'done':
            raise token_refusal('done', intent['planDigest'])
        if token == 'none':
            raise token_refusal('unknown', intent['planDigest'])
        if token == 'aborted' and rotation.home_marker(authority(adapter)) != (intent['planDigest'], plan_['target']):
            # Closed elsewhere (another workstation's --clear-marker aborted
            # the token, then removed the marker), or by this rollback before
            # a crash: the runtime may serve a later operation now, so the
            # snapshot is never applied over it; only this intent is closed.
            path, at = archive(adapter, 'rolled-back', dict(intent, rolledBack={
                'token': token, 'deleted': [], 'runtimeUntouched': 'the token was aborted and the marker gone'}))
            os.unlink(Path(adapter.state) / rotation.INTENT)
            return {'version': rotation.VERSION, 'rolledBack': True, 'runtimeUntouched': True,
                    'planDigest': intent['planDigest'], 'phase': intent['phase'], 'home': plan_['sourceHome'],
                    'record': path, 'at': at}
        document = snapshot_document(intent)
        recheck_pin(adapter, intent)
        values = rotation.helm_values(adapter)
        if rotation.digest(values) != intent['completed']['snapshot']['valuesSHA256']:
            rotation.apply_values(adapter, copy.deepcopy(document['values']))
        connection.wait_rolled_out(adapter, context)
        if rotation.live_binding(adapter, plan_['clusterUID'])['policyJSON'] != document['policyJSON']:
            raise Refused('The runtime does not hold the snapshot\'s policy again; roll back again')
        journal = intent.get('intakeJournal') or []
        current = rotation.read_intent(adapter.state) or {}
        journal = journal + [entry for entry in current.get('intakeJournal') or [] if entry not in journal]
        deleted, kept = remove_held_objects(adapter, intent['planDigest'], journal, intake_kinds(plan_['target']),
                                            created_namespace_of(journal))
        if token == 'active':
            home_chain.migrate(adapter, 'abort-home-plan', {'planDigest': intent['planDigest']}, home_chain.UNVERIFIED)
        remove_marker(adapter, intent['planDigest'])
        rolled = {'token': token, 'deleted': deleted}
        if kept is not None:
            rolled['namespaceKept'] = kept
        ended = (intent['completed'].get('end-home-work') or {}).get('homeWorkEnded')
        if ended:
            rolled['homeWorkEnded'] = ended
        elif work_ended(intent):
            rolled['homeWorkEnded'] = {'repository': plan_['sourceHome'], 'disconnectedAt': 'unknown (interrupted)',
                                       'counts': None}
        path, at = archive(adapter, 'rolled-back', dict(intent, rolledBack=rolled))
        os.unlink(Path(adapter.state) / rotation.INTENT)
    return {'version': rotation.VERSION, 'rolledBack': True, 'planDigest': intent['planDigest'], 'phase': intent['phase'],
            'home': plan_['sourceHome'], 'record': path, 'at': at,
            **({'namespaceKept': kept} if kept is not None else {})}


def no_intent_for(adapter, plan_digest, command):
    intent = rotation.read_intent(adapter.state)
    if intent is None:
        return
    if intent['planDigest'] == plan_digest:
        raise Refused('The set-home intent ' + plan_digest[:16] + ' is still here: --resume, --rollback or --abandon it '
                      'instead of ' + command)
    raise Refused('An interrupted repository ' + rotation.operation_name(intent) + ' (plan ' + intent['planDigest']
                  + ') must be finished first')


def parked_on_row(adapter, uid, row, target):
    """N1: whether the runtime is back on the token's connection row (B's
    served binding before the set-home): the live policy's Go revision (its
    unfrozen variant) equals the row's, its intake and project digests
    equal the row's, the external review policy is absent and the release
    carries no home-only option a non-home target does not keep. Returns
    the mismatches (empty when parked)."""
    import install_repository_disconnect as disconnection
    found = []
    live = rotation.live_binding(adapter, uid)
    policy_json = live['policyJSON']
    unfrozen = connection.unfrozen_variant(policy_json) if live['policy'].get('freeze') is True else policy_json
    intake = disconnection.intake_config(adapter)
    digests = connection.binding_digests(adapter, unfrozen, intake)
    if digests['revision'] != row.get('authorityRevision'):
        found.append('policy revision')
    if digests['intakeDigest'] != row.get('intakeDigest'):
        found.append('intake digest')
    if live['policy'].get('projectSHA256') != row.get('projectSHA256'):
        found.append('project digest')
    values = rotation.helm_values(adapter)
    if (values.get('merge') or {}).get('externalReviewJSON'):
        found.append('external review policy rendered')
    if (values.get('runtime') or {}).get('intakePaused'):
        # The set-home's intake hold: clearing the marker would leave the
        # intake stopped with nothing left to resume it.
        found.append('intake paused')
    if (values.get('delivery') or {}).get('enabled'):
        entry = rotation.allowlist_entry(rotation.read_allowlist(adapter, uid), target)
        if entry is None or entry.get('delivery') is None:
            found.append('delivery without the allowlist grant')
    return found


def clear_marker(adapter, confirm, context=None):
    """--clear-marker --confirm D (intent lost; design v1.1 C2 order, v1.2
    N1/N2, v1.3 N2a): the token D active or aborted and its connection row
    still the newest served one, the marker D (or absent) unchanged for
    HEARTBEAT_TTL, the runtime verified on that row (parked_on_row); then
    every object labelled for D deleted (UID preconditions, the kinds the
    intake render holds), then the token aborted, then the marker removed
    (confirmed) and a marker-cleared record archived. A mismatch refuses
    runtime-not-parked, deleting and aborting nothing."""
    context = context or {}
    if not rotation.DIGEST.fullmatch(str(confirm)):
        raise Refused('--clear-marker needs --confirm <the marker\'s plan digest>')
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        no_intent_for(adapter, confirm, '--clear-marker')
        uid = rotation.cluster_uid(adapter)
        report = home_chain.inspect(adapter, confirm)
        record = report['plan']
        if record is None or record['state'] == 'done':
            raise token_refusal('unknown' if record is None else 'done', confirm)
        served = report.get('served') or {}
        if served.get('id') != record['connectionID'] or served.get('state') != 'connected':
            raise SetHomeRefused(LAYERS_DISAGREE, 'The database\'s newest connection record is no longer the one the plan '
                                 'named; see ' + MANUAL)
        wait_unchanged(adapter, confirm, context)
        mismatches = parked_on_row(adapter, uid, served, record['target'].lower())
        if mismatches:
            raise SetHomeRefused(RUNTIME_NOT_PARKED, 'The runtime is not verified on ' + record['target'] + '\'s served '
                                 'record (' + '; '.join(mismatches) + '); the marker and the token stay; see ' + MANUAL
                                 + ' (--rollback-candidates, helm rollback to a revision it lists, then clear again)')
        kinds = intake_kinds(record['target'].lower())
        labelled_now = labelled(adapter, confirm, kinds)
        # Without the intent the label is the only journal (N2): the
        # namespace is reported (never deleted) only when it carries this
        # plan's label.
        deleted, kept = remove_held_objects(adapter, confirm, [], kinds, lambda entry: entry in labelled_now)
        if record['state'] == 'active':
            home_chain.migrate(adapter, 'abort-home-plan', {'planDigest': confirm}, home_chain.UNVERIFIED)
        remove_marker(adapter, confirm)
        path, at = archive(adapter, 'marker-cleared', {'planDigest': confirm, 'plan': {
            'operation': OPERATION, 'setHome': True, 'sourceHome': record['sourceHome'], 'target': record['target']},
            'deleted': deleted, 'token': record['state'], **({'namespaceKept': kept} if kept is not None else {})})
    return {'version': rotation.VERSION, 'markerCleared': True, 'planDigest': confirm, 'home': record['sourceHome'],
            'deleted': len(deleted), 'record': path, 'at': at, **({'namespaceKept': kept} if kept is not None else {})}


def recover(adapter, confirm, context=None):
    """--recover --confirm D (intent lost, forward only): the token D done
    and the head D's revision; the credentials still the target's and the
    render pin; then verify's steps (the external review policy rendered
    from the configuration); archived recovered."""
    import install
    context = context or {}
    if not rotation.DIGEST.fullmatch(str(confirm)):
        raise Refused('--recover needs --confirm <the plan digest>')
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        no_intent_for(adapter, confirm, '--recover')
        uid = rotation.cluster_uid(adapter)
        resource = authority(adapter)
        marker = rotation.home_marker(resource)
        if marker is not None and marker[0] != confirm:
            raise SetHomeRefused(MARKER_CHANGED, 'The set-home marker names another plan (' + marker[0][:16] + ')')
        report = home_chain.inspect(adapter, confirm)
        record = report['plan']
        if record is None or record['state'] != 'done':
            raise SetHomeRefused('plan-unknown' if record is None else 'plan-' + record['state'],
                                 'The set-home plan ' + confirm[:16] + ' is ' + ('unknown' if record is None else record['state'])
                                 + ': --recover only finishes a recorded set-home forward; see ' + MANUAL
                                 + ' and --clear-marker')
        target = record['target'].lower()
        report = require_done(adapter, confirm, target, None)
        # Only a bound installation still serving the plan's connection: a
        # later disconnect (unbound, its parked record kept for connect
        # --restore), connect or newer connection record is another
        # operation's state, never re-served by this recover.
        if rotation.binding_state_annotation(resource) is not None or rotation.unbound_record(adapter.state) is not None \
                or rotation.connect_marker(resource) is not None:
            raise SetHomeRefused(NOT_BOUND, 'The installation is unbound or a connect or disconnect holds it: --recover '
                                 'finishes a set-home only while its new home is still served; nothing was changed')
        served = report.get('served') or {}
        if served.get('state') != 'connected' or served.get('id') != record['connectionID']:
            raise SetHomeRefused(NOT_SERVED, 'The database\'s newest connection record is no longer the one this set-home '
                                 'recorded (a later connect or disconnect); nothing was changed')
        # Already finished: the marker gone, the cache at the head, the
        # history and this plan's served record written (or a later local
        # operation's, archived done after it: a rotation away and back
        # writes no connection row). A repeat writes nothing; a recover
        # stopped before its served record completes it.
        cached = home_chain.cache(adapter.state)
        head = report['head']
        history = rotation.private_dir(Path(adapter.state) / rotation.HISTORY)
        verified = marker is None and cached is not None and cached['version'] == rotation.HOME_VERSION_V2 and (
            cached['epoch'], cached['headDigest'], cached['repository'].lower()) == (head['epoch'], head['digest'], target)
        local = rotation.served_record(adapter.state)
        if verified and (history / (confirm + '.json')).exists() and local is not None and local['state'] == 'bound' \
                and local['repository'].lower() == target and local['clusterUID'] == uid \
                and served_since(history, confirm, local['planDigest'], target, uid):
            return {'version': rotation.VERSION, 'recovered': False, 'already': True, 'planDigest': confirm,
                    'home': target, 'epoch': head['epoch']}
        # The home-only options the head recorded (the external review
        # policy is rendered from them below).
        if home_chain.home_options_digest(adapter.options) != head['optionsDigest']:
            raise SetHomeRefused(CONFIGURATION, 'The configuration\'s home-only options differ from the ones this set-home '
                                 'recorded; recover with the same configuration')
        if str(adapter.options.get('--repository', '')).lower() != target:
            raise SetHomeRefused(CONFIGURATION, 'Recover with the new home\'s configuration (its --repository is ' + target
                                 + ')')
        found, _ = rotation.stored_credentials(adapter, uid, target)
        if any(item['repository'].lower() != target for item in found.values()):
            raise SetHomeRefused(CREDENTIALS_MOVED, 'The GitHub credentials are not scoped to ' + target + ' only')
        connection.render_pin(adapter, {'restore': False})
        live = rotation.live_binding(adapter, uid)
        if str(live['policy'].get('repository', '')).lower() != target:
            raise SetHomeRefused(LAYERS_DISAGREE, 'The live policy does not serve ' + target)
        unfrozen = connection.unfrozen_variant(live['policyJSON']) if live['policy'].get('freeze') is True \
            else live['policyJSON']
        held = None
        if adapter.options.get('--external-review-repair'):
            held = json.dumps(install.external_review_policy(adapter.options.get('--external-review-actor'),
                                                             adapter.options.get('--external-review-resolve-not-applicable')),
                              sort_keys=True)
        state = {'planDigest': confirm, 'clusterUID': uid, 'target': target, 'sourceHome': record['sourceHome'].lower(),
                 'policyJSON': unfrozen, 'epoch': None, 'step': 0, 'externalReviewJSON': held}
        if verified:
            # verify ran to its end (marker removed last, the cache at the
            # head) but the local close did not: complete it without
            # repeating any runtime change.
            result = {'epoch': head['epoch'], 'headDigest': head['digest'], 'runtimeUntouched': True}
        else:
            result = verify_steps(adapter, state, context)
        # The history records the move too, as finish does: its readers
        # (current_epoch, the delivery gate) count earlier records only up
        # to the newest set-home.
        # Only when absent: a recover after the set-home finished never
        # replaces its full record (journal, steps, snapshot reference).
        if not (history / (confirm + '.json')).exists():
            rotation.write_state(history / (confirm + '.json'), {
                'version': rotation.VERSION, 'planDigest': confirm, 'phase': rotation.DONE, 'recovered': True,
                'finishedAt': rotation.utc_now(), 'completed': {'verify': result},
                'plan': {'operation': OPERATION, 'setHome': True, 'home': target, 'target': target,
                         'sourceHome': record['sourceHome'].lower(), 'clusterUID': uid}})
        # A later rotation's served record (planned under this home, after
        # this set-home recorded; the intent was lost meanwhile) is kept.
        local = rotation.served_record(adapter.state)
        # Only this cluster's: a recreated cluster's record is stale.
        kept = local is not None and local['state'] == 'bound' and local['repository'].lower() == target \
            and local['clusterUID'] == uid and local['planDigest'] != confirm \
            and served_since(history, confirm, local['planDigest'], target, uid)
        if not kept:
            rotation.write_served(adapter.state, target, confirm, uid)
        path, at = archive(adapter, 'recovered', {'planDigest': confirm, 'plan': {
            'operation': OPERATION, 'setHome': True, 'sourceHome': record['sourceHome'], 'target': target},
            'verify': result})
    result = {'version': rotation.VERSION, 'recovered': True, 'planDigest': confirm, 'home': target, 'record': path,
              'at': at}
    if kept:
        result['servedUntouched'] = 'a later rotation under this home wrote the served record; it is left as it is'
    result.update(binding_not_moved(adapter, record['sourceHome'].lower(), uid))
    return result


def rollback_candidates(adapter):
    """--rollback-candidates (read-only): each Helm revision of the runtime
    release with its verdict against the active (or newest) set-home
    token's connection row, and the kinds the clear-marker deletes by label
    (N2a, for the manual step)."""
    uid = rotation.cluster_uid(adapter)
    marker = rotation.home_marker(authority(adapter))
    report = home_chain.inspect(adapter, marker[0] if marker is not None else '')
    record = report['plan'] if marker is not None else report.get('active')
    if record is None:
        raise SetHomeRefused('plan-unknown', 'No set-home marker or active set-home plan to roll back')
    served = report.get('served') or {}
    if served.get('id') != record['connectionID']:
        raise SetHomeRefused(LAYERS_DISAGREE, 'The database\'s newest connection record is not the plan\'s')
    candidates = []
    for revision, status in connection.release_history(adapter):
        values = connection.revision_values(adapter, revision)
        reasons = []
        policy = (values.get('authority') or {}).get('policyJSON')
        intake = (values.get('intake') or {}).get('configJSON')
        if not isinstance(policy, str) or not isinstance(intake, str):
            reasons.append('no policy or intake')
        else:
            try:
                document = json.loads(policy)
                unfrozen = json.dumps(dict(document, freeze=False), sort_keys=True) if document.get('freeze') is True \
                    else policy
                digests = connection.binding_digests(adapter, unfrozen, intake)
                if digests['revision'] != served.get('authorityRevision'):
                    reasons.append('policy revision')
                if digests['intakeDigest'] != served.get('intakeDigest'):
                    reasons.append('intake digest')
            except (Refused, ValueError, AttributeError):
                reasons.append('unreadable policy or intake')
        if (values.get('merge') or {}).get('externalReviewJSON'):
            reasons.append('external review policy rendered')
        if (values.get('runtime') or {}).get('intakePaused'):
            reasons.append('intake paused')
        candidates.append({'revision': revision, 'status': status, 'binds': not reasons, 'differs': reasons})
    kinds = intake_kinds(record['target'].lower())
    return {'version': CANDIDATES_VERSION, 'planDigest': record['planDigest'], 'label': 'ai-sdlc.io/home-plan='
            + label_of(record['planDigest']), 'labelledKinds': [kind for _, kind in kinds],
            'manual': 'kubectl delete ' + ','.join(resource_name(v, k) for v, k in kinds if k != 'Namespace') + ' -n '
            + INTAKE_NAMESPACE + ' -l ai-sdlc.io/home-plan=' + label_of(record['planDigest']),
            'row': {key: served.get(key) for key in ('id', 'authorityRevision', 'projectSHA256', 'intakeDigest')},
            'candidates': candidates}


# --- the front doors ---------------------------------------------------------------

def add_arguments(parser):
    action = parser.add_mutually_exclusive_group()
    action.add_argument('--abandon', action='store_true', help='Archive an interrupted set-home that changed no runtime '
                        '(with its --confirm)')
    action.add_argument('--rollback', action='store_true', help='Return an interrupted set-home past mark, not recorded, '
                        'to its snapshot (with its --confirm)')
    action.add_argument('--recover', action='store_true', help='Finish forward a recorded set-home whose intent is lost '
                        '(with its --confirm)')
    action.add_argument('--clear-marker', action='store_true', help='Remove a stale set-home marker and abort its plan, '
                        'once the runtime is verified on its served record (with the marker\'s --confirm)')
    action.add_argument('--rollback-candidates', action='store_true', help='List the Helm revisions that bind to the '
                        'served record before the set-home; read-only')
    parser.add_argument('--end-home-work', action='store_true', help='End the old home\'s remaining work (irreversible)')
    parser.add_argument('--plan', action='store_true', help='Print the plan and its --confirm token; read-only')
    parser.add_argument('--confirm', help='The plan digest --plan printed (or the marker\'s)')
    parser.add_argument('--resume', action='store_true', help='Resume an interrupted set-home (with its --confirm)')


def run_from_args(adapter, args, context=None):
    closing = {'abandon': abandon, 'rollback': rollback, 'recover': recover, 'clear_marker': clear_marker}
    for name, command in closing.items():
        if getattr(args, name, False):
            if args.plan or args.resume or args.end_home_work:
                raise Refused('--' + name.replace('_', '-') + ' takes only --confirm')
            if args.confirm is None:
                raise Refused('--' + name.replace('_', '-') + ' needs --confirm')
            return command(adapter, args.confirm, context)
    if args.rollback_candidates:
        if args.plan or args.resume or args.confirm is not None or args.end_home_work:
            raise Refused('--rollback-candidates is read-only and takes no other option')
        return rollback_candidates(adapter)
    return set_home(adapter, args.confirm, args.plan, args.resume, args.end_home_work, context)


def main(argv):
    selected = list(argv)
    extra = []
    if '--' in selected:
        extra = selected[selected.index('--') + 1:]
        selected = selected[:selected.index('--')]
    parser = argparse.ArgumentParser(prog='install.sh repository set-home', description=__doc__.split('\n\n')[0])
    parser.add_argument('--config', type=Path, required=True, help='The new home\'s reviewed LocalInstallation JSON')
    add_arguments(parser)
    args = parser.parse_args(selected)
    extra = rotation.extra_arguments(extra)
    adapter = rotation.local_adapter(args.config, extra)
    runs_installer = not (args.plan or args.abandon or args.rollback or args.recover or args.clear_marker
                          or args.rollback_candidates)
    if runs_installer and (adapter.options.get('--merge') or adapter.options.get('--publication')) and \
            ('--github-auth' not in extra or extra[extra.index('--github-auth') + 1] != 'gh-cli'):
        raise Refused('Publication and merge need the GitHub CLI credential path: add -- --github-auth gh-cli')
    return rotation.report(run_from_args(adapter, args))
