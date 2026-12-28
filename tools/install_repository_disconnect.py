"""Audited repository disconnect (#1757 S6): leave the served repository and
serve none, without a reinstall.

./install.sh repository disconnect --config LOCAL.json [--end-home-work]
[--park-awaiting-merge] [--drain-timeout N] (--plan | --confirm TOKEN
[--resume]), or --abandon --confirm TOKEN; ./install.sh openshift repository
disconnect --config FILE ... is the OpenShift overlay. --plan is read-only
and prints the plan and its --confirm token (the plan's digest); --confirm
runs it. Each phase is recorded in the intent file the rotation uses
(install_repository_rotate.INTENT) before the next starts, so a disconnect
and a rotation never overlap, an interrupted disconnect blocks every command
that changes the installation, and --resume --confirm finishes it:

0. validate: the cluster is still the planned one, the installation is still
   bound (the authority ConfigMap's binding-state annotation), and the plan's
   refusals hold again.
1. snapshot: the departing binding (install_repository_rotate.phase_snapshot),
   which a later restore (S7) installs again.
2. drain: install_repository_drain (#1642) pauses intake and waits until the
   repository is quiescent.
3. unbind-release: the authority ConfigMap is annotated
   ai-sdlc.io/binding-state=unbound first (the installer's in-cluster gate),
   then the release is upgraded with the policy frozen, runtime.unbound and
   intake paused, and the phase waits until every Deployment the unbound
   release scales to zero reports status.replicas 0 and no Pod of it is left
   (a Pod stuck terminating refuses, resumably).
4. unbind-record: the migrator's unbind-repository, given the live (frozen)
   installed policy and intake configuration, ends the repository's work and
   records the installation unbound (store.UnbindRepository). A generic
   denial (the maintenance lock held by another operation) is re-checked and
   retried, bounded; a record an interrupted attempt already wrote is
   recognised, never written twice.
5. verify: the annotation, zero Pods, and the database's newest connection
   record (unbound, naming the repository, with the revision phase 4
   reported). The served record becomes ai-sdlc.repository-served/v2 with
   state unbound.

Refused before any effect: an installation already unbound, the
vulnerability intake installed for the departing repository (outside the
chart, it would keep filing issues), the home repository without
--end-home-work, a repository name the database's connection records cannot
hold (repository-name-unsupported), and every refusal of the rotation plan
that applies (platform, build bundle, built-in reference home, profile,
drain bounds, an unavailable quiescence inspection). --abandon archives an
intent interrupted at validate, snapshot or drain (install_repository_rotate
.abandon). --rollback --confirm TOKEN returns an intent interrupted at
unbind-release or unbind-record, while the database still records the
installation bound, to the bound installation of its snapshot: the release
values are applied again, the runtime rolls out, the database binding is
read again, and the binding-state annotation is removed last (rollback). A
rollback waits UNBIND_SETTLE_SECONDS after the newest unbind attempt, whose
migrator container can outlive this command (#1770).
"""
import argparse
import os
from pathlib import Path
import re
import sys
import time

import install_options
import install_repository_drain as repository_drain
import install_repository_rotate as rotation
import project_install
from install_repository_rotate import Refused

PHASES = rotation.DISCONNECT_PHASES
OPERATION = 'disconnect'
ACTOR = 'repository-disconnect'
UNBIND_VERSION = 'ai-sdlc.repository-unbind/v1'
# store.laneRepository: the repositories a connection record can name.
LANE_REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}')
NAME_UNSUPPORTED = 'repository-name-unsupported'
# The vulnerability intake (vulnerability_intake_install), outside the chart.
VULN_NAMESPACE = 'ai-sdlc-vuln-intake'
VULN_SETTINGS = 'vulnerability-intake-settings'
VULN_CRONJOB = 'vulnerability-intake'
# Deployments every unbound release scales to zero (the chart keeps
# PostgreSQL, the flow console and the shared dependency services).
REQUIRED_ZERO = rotation.DEPLOYMENTS
POD_WAIT_SECONDS = 300
POD_POLL_SECONDS = 5
UNBIND_ATTEMPTS = 3
UNBIND_RETRY_SECONDS = 2
# Phases before unbind-release: the installation must still be bound.
BOUND_PHASES = ('validate', 'snapshot', 'drain')
# Phases a rollback accepts: past the drain, before the unbind is recorded.
ROLLBACK_PHASES = ('unbind-release', 'unbind-record')
ROLLBACK_VERSION = 'ai-sdlc.repository-disconnect-rollback/v1'
ROLLED_BACK = 'repository-disconnects-rolled-back'
ROLLBACK_HINT = ('; or return to the bound installation: ./install.sh repository disconnect --rollback --confirm ')
# An unbind-repository container can outlive its killed client. The
# first guard is its identity: each attempt's container is named and
# labelled (install_repository_rotate.migrator container), and a rollback
# is refused while one exists. The second is time: the migrator's own
# database context (runtime/k8s/components/migrator/cmd/repository_unbind.go,
# context.WithTimeout 20 s) plus a margin for pulling and starting the
# container (#1770 R-A, L2).
UNBIND_MIGRATOR_TIMEOUT_SECONDS = 20
UNBIND_START_MARGIN_SECONDS = 40
UNBIND_SETTLE_SECONDS = UNBIND_MIGRATOR_TIMEOUT_SECONDS + UNBIND_START_MARGIN_SECONDS


def disconnecting(intent):
    return rotation.disconnecting(intent)


def binding_state(adapter):
    """The authority ConfigMap's binding-state annotation ('unbound' or
    None); an invalid value refuses (rotation.binding_state_annotation)."""
    return rotation.binding_state_annotation(rotation.read_resource(adapter, 'configmap', rotation.AUTHORITY))


def unbind_reason(intent):
    """The reason this intent's unbind-repository records (and recovery
    requires): the repository and the plan digest's prefix."""
    return 'repository disconnect ' + intent['plan']['source']['repository'] + ' plan ' + intent['planDigest'][:16]


def intake_config(adapter):
    """The installed intake configuration (ai-sdlc-intake config.json): the
    database's binding inspection and the unbind need it."""
    intake = (rotation.read_resource(adapter, 'configmap', rotation.INTAKE) or {}).get('data', {}).get('config.json', '')
    if not isinstance(intake, str) or not intake:
        raise Refused('The intake configuration (ConfigMap ' + rotation.NAMESPACE + '/' + rotation.INTAKE + ', config.json) '
                      'is missing: the database\'s binding cannot be inspected or the unbind recorded')
    return intake


def served_row(report):
    """The newest connected-or-unbound connection record of a binding
    inspection (a rotation's disconnected rows come after its connect),
    or None."""
    return next((row for row in report['connections'] if isinstance(row, dict)
                 and row.get('state') in ('connected', 'unbound')), None)


def refuse_unless_bound(adapter, source, intake, effect='nothing was changed'):
    """The database must record the installation bound to source: bound,
    and its newest connected-or-unbound record a connected one naming source
    (store.UnbindRepository's own condition). Else the unbind would be
    refused (not-bound) after the runtime is already stopped."""
    report = rotation.inspect_binding(adapter, source, intake)
    row = served_row(report)
    if (report.get('bound') is not True or row is None or row.get('state') != 'connected'
            or row.get('repository') != source):
        raise Refused('The database does not record the installation bound to ' + source + ' (its newest connection '
                      'record is ' + ('missing' if row is None else str(row.get('state'))[:20] + ' for '
                                      + str(row.get('repository'))[:201]) + '); ' + effect)
    return row


def refuse_vulnerability_intake(adapter, repository_):
    """The vulnerability intake files issues in its repository from a CronJob
    outside the chart, which runtime.unbound does not scale: installed for
    the departing repository, the disconnect is refused. An installation
    whose settings cannot be read is refused too (fail closed)."""
    import json

    def get(kind, name):
        raw = rotation._kubectl(adapter, 'get', kind, name, '-n', VULN_NAMESPACE, '--ignore-not-found', '-o', 'json')
        return json.loads(raw) if raw.strip() else None
    settings, cronjob = get('configmap', VULN_SETTINGS), get('cronjob', VULN_CRONJOB)
    if settings is None and cronjob is None:
        return
    try:
        schedule = json.loads(((settings or {}).get('data') or {}).get('schedule.json', ''))
        installed = schedule['repository']
    except (ValueError, KeyError, TypeError):
        raise Refused('The vulnerability intake is installed but its settings are unreadable; remove it before '
                      'disconnecting') from None
    if not isinstance(installed, str) or installed.lower() == repository_.lower():
        raise Refused('The vulnerability intake is installed for ' + repository_ + ' (CronJob ' + VULN_NAMESPACE + '/'
                      + VULN_CRONJOB + ', outside the chart): it would keep filing issues there; remove it before '
                      'disconnecting')


def account_of(adapter, uid, source):
    """The installed GitHub credentials' references, read from the cluster
    (no GitHub call: a disconnect writes nothing to GitHub). They must name
    the departing repository and one account, as phase_snapshot checks."""
    credentials, _ = rotation.stored_credentials(adapter, uid, source)
    if not credentials:
        return {'credentials': [], 'actorID': None, 'actorLogin': None}
    actors = {(c['actorID'], c['actorLogin']) for c in credentials.values()}
    if len(actors) != 1 or any(c['repository'] != source for c in credentials.values()):
        raise Refused('The installed GitHub credentials must name the served repository and one account')
    (actor_id, login), = actors
    return {'credentials': sorted(credentials), 'actorID': actor_id, 'actorLogin': login}


def plan(adapter, park=False, timeout=repository_drain.DEFAULT_TIMEOUT_SECONDS, end_home_work=False):
    """The disconnect plan, read-only and deterministic: its digest is the
    --confirm token."""
    if adapter.platform in rotation.REFUSED_PLATFORMS:
        raise Refused('Repository disconnect is refused on ' + adapter.platform + ': '
                      + rotation.REFUSED_PLATFORMS[adapter.platform])
    if adapter.options.get('--build-bundle') not in (None, False):
        raise Refused('Repository disconnect is refused with a build bundle: '
                      + rotation.install_rotation.RULES[3].reason)
    if type(park) is not bool or type(timeout) is not int or not 1 <= timeout <= repository_drain.MAX_TIMEOUT_SECONDS:
        raise Refused('Invalid drain bounds')
    if type(end_home_work) is not bool:
        raise Refused('Invalid --end-home-work')
    parked = rotation.unbound_record(adapter.state)
    if parked is not None:
        raise Refused('The installation is already unbound (parked on ' + str(parked.get('repository')) + '); nothing '
                      'to disconnect')
    uid = rotation.cluster_uid(adapter)
    live = rotation.live_binding(adapter, uid)
    if rotation.binding_state_annotation({'metadata': {'annotations': live['annotations']}}) == 'unbound':
        raise Refused('The installation is already unbound (' + rotation.BINDING_STATE_ANNOTATION + '=unbound on its '
                      'authority ConfigMap); nothing to disconnect')
    served = live['policy']['repository']
    if not LANE_REPOSITORY.fullmatch(served):
        raise Refused(NAME_UNSUPPORTED + ': the installation serves ' + served[:201] + ', which the database\'s '
                      'connection records cannot name (an alphanumeric first character and at most 100 characters per '
                      'part), so its unbind could not be recorded')
    source = rotation.repository(served)
    home = rotation.home_of(adapter, source)
    # Not while a set-home holds the installation (#1757 S8b, N4).
    import install_repository_home
    install_repository_home.refuse_home_plan(adapter, resource={'metadata': {'annotations': live['annotations']}})
    if source == home and not end_home_work:
        raise Refused('The installation serves its home repository ' + home + ': disconnecting it ends the home '
                      'repository\'s work; confirm that with --end-home-work')
    if home.lower() in project_install.REFERENCES:
        raise Refused('Repository disconnect is refused for a built-in reference installation (' + home + '): it has no '
                      'project manifest to connect back to')
    if adapter.options.get('--profile', install_options.BY_FLAG['--profile'].value) != 'verification':
        raise Refused('Repository disconnect needs the verification profile: a later connect installs a project '
                      'manifest, which only it accepts')
    refuse_vulnerability_intake(adapter, source)
    account = account_of(adapter, uid, source)
    refuse_unless_bound(adapter, source, intake_config(adapter))
    # Last, as for a rotation (#1686): the drain's inspection must work.
    rotation.probe_quiescence(adapter, source)
    return {'version': rotation.VERSION, 'operation': OPERATION, 'platform': adapter.platform, 'cluster': adapter.cluster,
            'clusterUID': uid, 'configurationSHA256': adapter.configuration, 'home': home, 'target': None,
            'source': {'repository': source, 'policySHA256': rotation.text_digest(live['policyJSON']),
                       'projectSHA256': live['policy'].get('projectSHA256', '')},
            'account': account, 'endHomeWork': end_home_work,
            'drain': {'parkAwaitingMerge': park, 'timeoutSeconds': timeout},
            'phases': list(PHASES)}


# --- phases -----------------------------------------------------------------------

def phase_validate(adapter, intent, context):
    plan_ = intent['plan']
    source, uid = plan_['source']['repository'], plan_['clusterUID']
    live = rotation.live_binding(adapter, uid)
    if live['policy'].get('repository') != source or rotation.text_digest(live['policyJSON']) != plan_['source']['policySHA256']:
        raise Refused('The installed authority policy changed since the plan')
    import install_repository_home
    resolved = install_repository_home.resolve(adapter)
    if resolved.repository not in (None, plan_['home'].lower()):
        raise Refused('The recorded home repository changed since the plan')
    refuse_vulnerability_intake(adapter, source)
    if account_of(adapter, uid, source) != plan_['account']:
        raise Refused('The installed GitHub credentials changed since the plan')
    refuse_unless_bound(adapter, source, intake_config(adapter))
    # As a rotation's validate does: from here on a rotation ran, so the
    # home must be recorded (home_of, a later connect --restore): the v1
    # record while the database records no home, else only the v2 cache
    # from its head (#1757 S8b, H5).
    install_repository_home.require_home(adapter, plan_['home'])
    return {'policySHA256': plan_['source']['policySHA256']}


def unbound_policy(policy_json):
    """The policy document with freeze set (the unbound runtime keeps it in
    place, frozen). Idempotent: an already frozen document is unchanged."""
    import json
    document = json.loads(policy_json)
    if not isinstance(document, dict):
        raise Refused('Invalid installed authority policy')
    if document.get('freeze') is True:
        return policy_json, document
    document = dict(document, freeze=True)
    return json.dumps(document), document


def unbound_values(values):
    """The release values of the unbound runtime: the inner policy (and,
    with build, the outer policy) frozen, runtime.unbound and intake paused.
    Nothing else changes."""
    import copy
    import json
    result = copy.deepcopy(values)
    authority = result.get('authority')
    if not isinstance(authority, dict) or not isinstance(authority.get('policyJSON'), str):
        raise Refused('The runtime release names no authority policy')
    authority['policyJSON'], inner = unbound_policy(authority['policyJSON'])
    build = result.get('build')
    if isinstance(build, dict) and build.get('enabled'):
        if not isinstance(build.get('outerPolicyJSON'), str) or not isinstance(build.get('configJSON'), str):
            raise Refused('The runtime release names no outer authority policy')
        build['outerPolicyJSON'], outer = unbound_policy(build['outerPolicyJSON'])
        installed = json.loads(build['configJSON'])
        if not isinstance(installed, dict):
            raise Refused('Invalid build configuration')
        if installed.get('inner') != inner or installed.get('outer') != outer:
            installed.update(inner=inner, outer=outer)
            build['configJSON'] = json.dumps(installed)
    result['runtime'].update(unbound=True, intakePaused=True)
    return result


def same_but_freeze(current, original):
    """current equals original but for freeze, which only this disconnect
    sets (to true)."""
    if not isinstance(current, dict) or not isinstance(original, dict):
        return False
    unfrozen = lambda document: {key: value for key, value in document.items() if key != 'freeze'}  # noqa: E731
    return unfrozen(current) == unfrozen(original) and current.get('freeze', False) in (True, original.get('freeze', False))


def recorded_policy(adapter, intent):
    """The departing policy phase 1 recorded (its snapshot), unchanged."""
    import json
    snapshot = intent['completed']['snapshot']
    binding = rotation.read_state(snapshot['path'])
    if (not isinstance(binding, dict) or rotation.digest(binding) != snapshot['sha256']
            or binding.get('repository') != intent['plan']['source']['repository']):
        raise Refused('The departing repository\'s recorded binding changed since phase 1')
    return json.loads(binding['authority']['policyJSON'])


def items(adapter, kind):
    import json
    raw = rotation._kubectl(adapter, 'get', kind, '-n', rotation.NAMESPACE, '-o', 'json')
    document = json.loads(raw) if raw.strip() else {}
    found = document.get('items') if isinstance(document, dict) else None
    if not isinstance(found, list):
        raise Refused('Unreadable ' + kind + ' of the runtime namespace')
    return found


def scaled_down(adapter):
    """(the Deployments the unbound release scales to zero, what still
    blocks): a Deployment whose status still counts replicas (or has not
    observed its new generation), and any Pod of those Deployments, running
    or terminating. Spec replicas alone are not enough."""
    deployments = {d.get('metadata', {}).get('name'): d for d in items(adapter, 'deployments')}
    for name in REQUIRED_ZERO:
        resource = deployments.get('ai-sdlc-' + name)
        if resource is None:
            raise Refused('The runtime deployment ai-sdlc-' + name + ' is missing')
        if resource.get('spec', {}).get('replicas', 1) != 0:
            raise Refused('The unbound release did not scale ai-sdlc-' + name + ' to zero')
    zero = sorted(name for name, d in deployments.items() if d.get('spec', {}).get('replicas', 1) == 0)
    blocking = []
    selectors = []
    for name in zero:
        resource = deployments[name]
        status = resource.get('status', {})
        if (status.get('observedGeneration', 0) < resource.get('metadata', {}).get('generation', 1)
                or status.get('replicas', 0) != 0):
            blocking.append('%s reports %s replica(s)' % (name, status.get('replicas', '?')))
        labels = (resource.get('spec', {}).get('selector') or {}).get('matchLabels')
        if not isinstance(labels, dict) or not labels:
            raise Refused('The runtime deployment ' + name + ' has no label selector')
        selectors.append((name, labels))
    for pod in items(adapter, 'pods'):
        metadata = pod.get('metadata', {})
        labels = metadata.get('labels') or {}
        for name, wanted in selectors:
            if all(labels.get(key) == value for key, value in wanted.items()):
                blocking.append('pod %s of %s is %s' % (metadata.get('name'), name,
                                                        'terminating' if metadata.get('deletionTimestamp') else 'running'))
                break
    return zero, blocking


def wait_scaled_down(adapter, context, hint=''):
    """Wait until scaled_down reports nothing blocking; on timeout refuse
    resumably, with hint (the rollback pointer) appended."""
    sleep = context.get('sleep', time.sleep)
    clock = context.get('clock', time.monotonic)
    deadline = clock() + context.get('podSeconds', POD_WAIT_SECONDS)
    while True:
        zero, blocking = scaled_down(adapter)
        if not blocking:
            return zero
        if clock() >= deadline:
            raise Refused('The unbound release has not stopped every intake and delivery Pod yet (' + '; '.join(blocking[:10])
                          + '); resume to check again once they are gone' + hint)
        sleep(POD_POLL_SECONDS)


def refuse_busy(adapter, intent):
    """One quiescence inspection, judged as the drain judges it (with
    --park-awaiting-merge, publications awaiting merge do not block)."""
    plan_ = intent['plan']
    source = plan_['source']['repository']
    try:
        counts = repository_drain.counts_of(rotation.inspect_quiescence(adapter, source), source)
    except repository_drain.InspectionUnavailable as failure:
        raise Refused('The quiescence inspection of ' + source + ' is unavailable (' + failure.label + '); nothing was '
                      'changed; resume to check again') from None
    except Refused:
        raise
    except ValueError:
        raise Refused('The quiescence inspection of ' + source + ' returned an invalid report; nothing was changed; resume '
                      'to check again') from None
    blocking = repository_drain.blocking(counts, plan_['drain']['parkAwaitingMerge'])
    if blocking:
        raise Refused('The departing repository has work in flight again since the drain ('
                      + repository_drain.summary(counts, blocking) + '); nothing was changed; resume once it is '
                      'quiescent' + ROLLBACK_HINT + intent['planDigest'])


def phase_unbind_release(adapter, intent, context):
    plan_ = intent['plan']
    source, uid = plan_['source']['repository'], plan_['clusterUID']
    original = recorded_policy(adapter, intent)
    live = rotation.live_binding(adapter, uid)
    if live['policy'].get('repository') != source or not same_but_freeze(live['policy'], original):
        raise Refused('The installed authority policy changed since the snapshot')
    # Before any effect: the repository is still quiescent and the database
    # still records it bound, so the unbind that follows is not refused
    # (busy, not-bound) after the runtime is already stopped.
    intake = intake_config(adapter)
    try:
        refuse_unless_bound(adapter, source, intake, 'nothing was changed' + ROLLBACK_HINT + intent['planDigest'])
    except Refused:
        # This intent's own unbind already committed (an attempt whose
        # migrator outlived it, found by a rollback after the rollout,
        # which sent the intent back here): finish it, never unbind twice.
        if unbound_row(adapter, source, intake, plan_['source']['projectSHA256'], unbind_reason(intent)) is None:
            raise
    else:
        refuse_busy(adapter, intent)
    # The in-cluster gate first: from here on a plain installer run is
    # refused (install_repository_rotate.refuse_unbound_cluster), whatever
    # the local state.
    if live['annotations'].get(rotation.BINDING_STATE_ANNOTATION) != 'unbound':
        rotation._kubectl(adapter, 'annotate', '--overwrite', 'configmap', rotation.AUTHORITY, '-n', rotation.NAMESPACE,
                          rotation.BINDING_STATE_ANNOTATION + '=unbound')
    values = rotation.helm_values(adapter)
    target = unbound_values(values)
    if rotation.digest(target) != rotation.digest(values):
        rotation.apply_values(adapter, target)
    zero = wait_scaled_down(adapter, context, ROLLBACK_HINT + intent['planDigest'])
    live = rotation.live_binding(adapter, uid)
    if (live['policy'].get('freeze') is not True or live['policy'].get('repository') != source
            or not same_but_freeze(live['policy'], original)
            or live['annotations'].get(rotation.BINDING_STATE_ANNOTATION) != 'unbound'):
        raise Refused('The runtime does not hold the frozen, unbound authority policy')
    return {'policySHA256': rotation.text_digest(live['policyJSON']), 'scaledDown': zero}


def unbound_row(adapter, source, intake_json, project, reason):
    """The newest connection record when this intent wrote it (an attempt
    that committed before its intent was saved): unbound, naming the
    repository and project, by this command's actor with this intent's
    reason. Else None: an older or foreign unbound record is never taken
    for this disconnect's."""
    report = rotation.inspect_binding(adapter, source, intake_json)
    # The newest connected-or-unbound record: a disconnect that ended work
    # after a recovered unbind (end_after_recovery) adds a disconnected one.
    newest = served_row(report)
    if (report.get('bound') is False and isinstance(newest, dict) and newest.get('state') == 'unbound'
            and newest.get('repository') == source and newest.get('projectSHA256') == project
            and newest.get('actor') == ACTOR and newest.get('reason') == reason
            and rotation.DIGEST.fullmatch(str(newest.get('authorityRevision')))):
        return newest
    return None


def unbind_container(intent):
    """The current attempt's migrator container name."""
    return 'ai-sdlc-unbind-%s-%d' % (intent['planDigest'][:16], intent['unbindAttempts'])


def end_after_recovery(adapter, intent, policy_json, intake):
    """After a recovered unbind (this intent's record, committed by an
    earlier attempt), end whatever work was created since: the bound
    runtime may have run between that commit and now (a rollback that found
    it after the rollout, #1770 L1). store.DisconnectRepository admits it
    once the installation is unbound and refuses while work is in flight."""
    source = intent['plan']['source']['repository']
    counts = ('workItems', 'executions', 'strandings', 'staleIntents')
    with adapter.database() as url:
        report = rotation.migrator(adapter, 'disconnect-repository', {
            'databaseURL': url, 'policyJSON': policy_json, 'intakeConfigJSON': intake, 'actor': ACTOR,
            'reason': unbind_reason(intent) + ' ends work after the recovered unbind'})
    if (not isinstance(report, dict) or report.get('version') != rotation.DISCONNECT_VERSION
            or report.get('state') != 'disconnected' or report.get('repository') != source
            or not all(type(report.get(key)) is int and report[key] >= 0 for key in counts)):
        raise Refused('The work since the recovered unbind was not ended')
    return {key: report[key] for key in counts}


def phase_unbind_record(adapter, intent, context):
    plan_ = intent['plan']
    source, uid = plan_['source']['repository'], plan_['clusterUID']
    released = intent['completed']['unbind-release']
    live = rotation.live_binding(adapter, uid)
    if (rotation.text_digest(live['policyJSON']) != released['policySHA256'] or live['policy'].get('freeze') is not True
            or live['annotations'].get(rotation.BINDING_STATE_ANNOTATION) != 'unbound'):
        raise Refused('The runtime does not hold the frozen, unbound authority policy phase 3 installed')
    # Again on every pass (a resume too): nothing of the scaled Deployments
    # runs when the database records the unbind (store.UnbindRepository's
    # contract); verify checks again after it.
    wait_scaled_down(adapter, context, ROLLBACK_HINT + intent['planDigest'])
    project = live['policy'].get('projectSHA256', '')
    intake = intake_config(adapter)
    reason = unbind_reason(intent)
    sleep = context.get('sleep', time.sleep)
    counts = ('workItems', 'executions', 'strandings', 'staleIntents')
    now = context.get('now', time.time)
    for attempt in range(1, UNBIND_ATTEMPTS + 1):
        # Recorded before the migrator runs: its container can still commit
        # after this command dies, so a rollback waits (UNBIND_SETTLE_SECONDS).
        intent['unbindAttemptAt'] = now()
        intent['unbindAttempts'] = int(intent.get('unbindAttempts', 0)) + 1
        rotation.save(adapter, intent)
        try:
            with adapter.database() as url:
                report = rotation.migrator(adapter, 'unbind-repository', {
                    'databaseURL': url, 'policyJSON': live['policyJSON'], 'intakeConfigJSON': intake, 'actor': ACTOR,
                    'reason': reason}, container=unbind_container(intent))
        except rotation.MigratorRefusal as refusal:
            if refusal.suffix == 'busy':
                raise Refused('The departing repository has work in flight again; nothing was unbound; resume once it is '
                              'quiescent' + ROLLBACK_HINT + intent['planDigest']) from None
            if refusal.suffix == 'not-frozen':
                raise Refused('The migrator found the installed policy not frozen; resume to install it again') from None
            if refusal.suffix == 'not-bound':
                # A record an interrupted (or denied-after-commit) attempt
                # already wrote is the result, never written twice.
                recorded = unbound_row(adapter, source, intake, project, reason)
                if recorded is not None:
                    ended = end_after_recovery(adapter, intent, live['policyJSON'], intake)
                    return {'repository': source, 'authorityRevision': recorded['authorityRevision'], 'recovered': True,
                            'policySHA256': released['policySHA256'], 'attempts': attempt, **ended}
                raise Refused('The database does not record the installation bound to ' + source + ' (its newest '
                              'connection record names another state, repository or writer); nothing was unbound'
                              + ROLLBACK_HINT + intent['planDigest']) from None
            if attempt == UNBIND_ATTEMPTS:
                raise Refused('The repository unbind was denied %d times (the maintenance lock may be held by another '
                              'operation); resume to retry' % UNBIND_ATTEMPTS) from None
            sleep(UNBIND_RETRY_SECONDS)
            continue
        if (not isinstance(report, dict) or report.get('version') != UNBIND_VERSION or report.get('state') != 'unbound'
                or report.get('repository') != source or report.get('projectSHA256') != project
                or not rotation.DIGEST.fullmatch(str(report.get('authorityRevision')))
                or not all(type(report.get(key)) is int and report[key] >= 0 for key in counts)):
            raise Refused('The repository unbind was not recorded')
        return {'repository': source, 'authorityRevision': report['authorityRevision'], 'recovered': False,
                'policySHA256': released['policySHA256'], 'attempts': attempt, **{key: report[key] for key in counts}}
    raise AssertionError('unreachable')


def phase_verify(adapter, intent, context):
    plan_ = intent['plan']
    source, uid = plan_['source']['repository'], plan_['clusterUID']
    recorded = intent['completed']['unbind-record']
    live = rotation.live_binding(adapter, uid)
    if (rotation.text_digest(live['policyJSON']) != recorded['policySHA256'] or live['policy'].get('freeze') is not True
            or live['annotations'].get(rotation.BINDING_STATE_ANNOTATION) != 'unbound'):
        raise Refused('The runtime does not report the unbound installation')
    zero, blocking = scaled_down(adapter)
    if blocking:
        raise Refused('Intake or delivery Pods run again (' + '; '.join(blocking[:10]) + '); resume once they are gone')
    # Installed since the plan, it would file issues in the parked repository.
    refuse_vulnerability_intake(adapter, source)
    row = unbound_row(adapter, source, intake_config(adapter), live['policy'].get('projectSHA256', ''),
                      unbind_reason(intent))
    if row is None or row['authorityRevision'] != recorded['authorityRevision']:
        raise Refused('The database\'s newest connection record does not record ' + source + ' unbound at the revision '
                      'the unbind reported')
    return {'revision': row['authorityRevision'], 'scaledDown': zero}


PHASE_FUNCTIONS = {'validate': phase_validate, 'snapshot': rotation.phase_snapshot, 'drain': rotation.phase_drain,
                   'unbind-release': phase_unbind_release, 'unbind-record': phase_unbind_record, 'verify': phase_verify}


def done_way_out(adapter, intent):
    """The way out of a refusal at done, by what the database records now
    (read again, never assumed)."""
    plan_ = intent['plan']
    source = plan_['source']['repository']
    try:
        own = unbound_row(adapter, source, intake_config(adapter), plan_['source']['projectSHA256'],
                          unbind_reason(intent))
    except (Refused, ValueError):
        return ('The database could not be read to tell the way out; do not annotate anything: check it with '
                './install.sh repository status, then resume')
    if own is not None:
        return ('The database records this disconnect\'s unbind: annotate it again (kubectl annotate --overwrite '
                'configmap ' + rotation.AUTHORITY + ' -n ' + rotation.NAMESPACE + ' ' + rotation.BINDING_STATE_ANNOTATION
                + '=unbound), then resume (--resume --confirm ' + intent['planDigest'] + ')')
    return ('The database does not record this disconnect\'s unbind as its newest record (another connection or '
            'unbind followed): do not annotate it; check ./install.sh repository status (section 6.7)')


def execute(adapter, intent, context=None):
    """Run the intent's remaining phases, saving it after each. Every pass
    (a --resume too) first re-reads the cluster's identity and its live
    binding-state annotation: before unbind-release the installation must
    still be bound, from it on it must stay unbound."""
    context = context or {}
    if tuple(intent['plan'].get('phases', ())) != PHASES or not disconnecting(intent):
        raise Refused('Unsupported repository disconnect intent')
    while intent['phase'] != rotation.DONE:
        phase = intent['phase']
        print('repository disconnect: phase %d %s' % (PHASES.index(phase), phase), file=sys.stderr, flush=True)
        if rotation.cluster_uid(adapter) != intent['plan']['clusterUID']:
            raise Refused('Cluster identity changed since the plan')
        # Every pass: not while a set-home holds the installation (#1757 S8b, N4).
        import install_repository_home
        install_repository_home.refuse_home_plan(adapter)
        state = binding_state(adapter)
        if phase in BOUND_PHASES and state == 'unbound':
            raise Refused('The installation was unbound since the plan (' + rotation.BINDING_STATE_ANNOTATION + '=unbound); '
                          'nothing to disconnect: abandon this intent (--abandon --confirm ' + intent['planDigest'] + ')')
        if phase in ('unbind-record', 'verify') and state != 'unbound':
            raise Refused('The authority ConfigMap no longer records the installation unbound (' + rotation.BINDING_STATE_ANNOTATION
                          + '); something served a repository again; refusing to record the unbind')
        intent['completed'][phase] = PHASE_FUNCTIONS[phase](adapter, intent, context)
        intent['phase'] = PHASES[PHASES.index(phase) + 1] if phase != PHASES[-1] else rotation.DONE
        rotation.save(adapter, intent)
    # Before the result is written, also when a resume starts at done (an
    # interruption after verify was saved): the same cluster, still unbound.
    if rotation.cluster_uid(adapter) != intent['plan']['clusterUID']:
        raise Refused('Cluster identity changed since the plan')
    if binding_state(adapter) != 'unbound':
        raise Refused('The authority ConfigMap no longer records the installation unbound ('
                      + rotation.BINDING_STATE_ANNOTATION + '); refusing to record the disconnect as finished. '
                      + done_way_out(adapter, intent))
    intent['finishedAt'] = rotation.utc_now()
    history = rotation.private_dir(Path(adapter.state) / rotation.HISTORY)
    rotation.write_state(history / (intent['planDigest'] + '.json'), intent)
    source = intent['plan']['source']['repository']
    rotation.write_served(adapter.state, source, intent['planDigest'], intent['plan']['clusterUID'], 'unbound')
    os.unlink(Path(adapter.state) / rotation.INTENT)
    return {'version': rotation.VERSION, 'disconnected': True, 'unbound': True, 'parkedOn': source,
            'planDigest': intent['planDigest'], 'revision': intent['completed']['verify']['revision'],
            'drain': {key: intent['completed']['drain'].get(key) for key in ('quiescent', 'parkedAwaitingMerge')},
            'ended': {key: intent['completed']['unbind-record'].get(key) for key in
                      ('workItems', 'executions', 'strandings', 'staleIntents')}}


# --- rollback: back to the bound installation, before the unbind is recorded ------

def snapshot_binding(intent):
    """The departing binding phase 1 recorded, unchanged."""
    snapshot = intent['completed']['snapshot']
    binding = rotation.read_state(snapshot['path'])
    if (not isinstance(binding, dict) or rotation.digest(binding) != snapshot['sha256']
            or binding.get('repository') != intent['plan']['source']['repository']):
        raise Refused('The departing repository\'s recorded binding is missing or changed since phase 1; roll back by '
                      'hand (docs/architecture/installation-modes.md section 6.7)')
    return binding


def bound_values(values, binding, intake_paused):
    """The release values of the snapshot, from the live ones: the departing
    policy as recorded, runtime.unbound gone (or false, as the snapshot had
    it) and intake as it was before the drain; nothing else changes. None
    when no candidate equals the snapshot's values digest."""
    import copy
    build = values.get('build')
    if isinstance(build, dict) and build.get('enabled'):
        return None
    result = copy.deepcopy(values)
    authority = result.get('authority')
    if not isinstance(authority, dict) or not isinstance(result.get('runtime'), dict):
        return None
    authority['policyJSON'] = binding['authority']['policyJSON']
    result['runtime']['intakePaused'] = intake_paused
    for unbound in (None, False):
        candidate = copy.deepcopy(result)
        if unbound is None:
            candidate['runtime'].pop('unbound', None)
        else:
            candidate['runtime']['unbound'] = unbound
        if rotation.digest(candidate) == binding['release']['valuesSHA256']:
            return candidate
    return None


def rolled_back(adapter, intake_paused):
    """What still keeps the runtime from serving: a Deployment not rolled
    out, or one the bound release runs still at zero replicas (intake when
    the snapshot had it paused excepted)."""
    blocking = []
    for name in REQUIRED_ZERO:
        resource = rotation.read_resource(adapter, 'deployment', 'ai-sdlc-' + name)
        if resource is None:
            raise Refused('The runtime deployment ai-sdlc-' + name + ' is missing')
        spec, status = resource.get('spec', {}), resource.get('status', {})
        wanted = spec.get('replicas', 1)
        if wanted == 0 and not (name == 'intake' and intake_paused):
            blocking.append('ai-sdlc-%s is still scaled to zero' % name)
        elif (status.get('observedGeneration', 0) < resource.get('metadata', {}).get('generation', 1)
                or status.get('updatedReplicas', 0) != wanted or status.get('availableReplicas', 0) < wanted):
            blocking.append('ai-sdlc-%s has not rolled out' % name)
    return blocking


def refuse_running_unbind(adapter, intent):
    """Refused while a container of this intent's unbind attempts exists
    (by its label: running, or exited and not yet removed). An unreadable
    container list refuses too."""
    import subprocess
    if not intent.get('unbindAttempts'):
        return
    label = rotation.UNBIND_LABEL + '=' + intent['planDigest'][:16]
    provider = adapter.provider
    if provider not in ('podman', 'docker'):
        raise Refused('The unbind attempt containers cannot be listed without podman or docker')
    try:
        listed = subprocess.run([provider, 'ps', '-a', '--filter', 'label=' + label, '--format', '{{.Names}}'],
                                capture_output=True, text=True, timeout=30, check=False)
    except (OSError, subprocess.TimeoutExpired):
        listed = None
    if listed is None or listed.returncode:
        raise Refused('The unbind attempt containers (' + label + ') cannot be listed, so an attempt may still '
                      'commit; nothing was changed; roll back again once ' + provider + ' ps works')
    names = sorted(set(listed.stdout.split()))
    if names:
        raise Refused('An unbind attempt container still exists (' + ', '.join(names[:5]) + '): it may still commit, '
                      'so nothing was changed; roll back again once it is gone (' + provider + ' rm it once it has '
                      'exited)')


def rollback(adapter, confirm, context=None):
    """repository disconnect --rollback --confirm <intent digest>: an intent
    interrupted at unbind-release or unbind-record (a refusal there: work in
    flight again, the database no longer bound, Pods that would not stop),
    while the database still records the installation bound to the departing
    repository, returns to the bound installation of its snapshot. The
    release values of the snapshot are applied again (intake as before the
    drain), the runtime must roll out, and only then is the binding-state
    annotation removed: until the last step the in-cluster gate holds. The
    archived intent is the audit record
    (<state>/repository-disconnects-rolled-back/<digest>-<attempt start>.json)."""
    context = context or {}
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        intent = rotation.read_intent(adapter.state)
        if intent is None:
            raise Refused('No interrupted repository disconnect to roll back')
        if not disconnecting(intent):
            raise Refused('The interrupted operation is a repository rotation; it is not rolled back: '
                          './install.sh repository rotate --resume --confirm ' + intent['planDigest'])
        if confirm != intent['planDigest']:
            raise Refused('The plan-digest token does not match the interrupted disconnect')
        if intent['phase'] not in ROLLBACK_PHASES:
            if intent['phase'] in BOUND_PHASES:
                raise Refused('The interrupted disconnect stopped at ' + intent['phase'] + ', before the runtime was '
                              'unbound: abandon it instead (--abandon --confirm ' + intent['planDigest'] + ')')
            raise Refused('The interrupted disconnect recorded its unbind (phase ' + intent['phase'] + '); it is not '
                          'rolled back: resume it (--resume --confirm ' + intent['planDigest'] + ')')
        plan_ = intent['plan']
        source = plan_['source']['repository']
        refuse_running_unbind(adapter, intent)
        attempted = intent.get('unbindAttemptAt')
        if attempted is not None:
            if type(attempted) not in (int, float):
                raise Refused('Invalid unbind attempt time in the interrupted disconnect')
            elapsed = context.get('now', time.time)() - attempted
            # A clock that went back counts as no time elapsed (fail closed).
            if not elapsed >= UNBIND_SETTLE_SECONDS:
                raise Refused('An unbind attempt started %ds ago: its migrator may still commit, so nothing was changed; '
                              'roll back again once %ds have passed since it started'
                              % (max(0, int(elapsed)), UNBIND_SETTLE_SECONDS))
        if rotation.cluster_uid(adapter) != plan_['clusterUID']:
            raise Refused('Cluster identity changed since the plan')
        binding = snapshot_binding(intent)
        snapshot = intent['completed']['snapshot']
        # The database decides: once the unbind committed, only a resume
        # finishes (verify) and a connect serves again.
        refuse_unless_bound(adapter, source, intake_config(adapter),
                            'the unbind may have been recorded, so it is not rolled back: resume it (--resume '
                            '--confirm ' + intent['planDigest'] + ')')
        values = rotation.helm_values(adapter)
        target = bound_values(values, binding, snapshot['intakePaused'])
        if target is None:
            raise Refused('The runtime release values differ from the snapshot beyond what the disconnect changes; roll '
                          'back by hand (docs/architecture/installation-modes.md section 6.7)')
        if rotation.digest(target) != rotation.digest(values):
            rotation.apply_values(adapter, target)
        sleep = context.get('sleep', time.sleep)
        clock = context.get('clock', time.monotonic)
        deadline = clock() + context.get('podSeconds', POD_WAIT_SECONDS)
        while True:
            blocking = rolled_back(adapter, snapshot['intakePaused'])
            if not blocking:
                break
            if clock() >= deadline:
                raise Refused('The bound release has not rolled out yet (' + '; '.join(blocking[:10]) + '); the '
                              'installation stays annotated unbound; roll back again to check')
            sleep(POD_POLL_SECONDS)
        live = rotation.live_binding(adapter, plan_['clusterUID'])
        if rotation.text_digest(live['policyJSON']) != binding['authority']['policySHA256']:
            raise Refused('The runtime does not hold the departing policy of the snapshot; the installation stays '
                          'annotated unbound')
        # The database again, right before the gate opens (#1770 R-A): an
        # unbind that committed during the rollout keeps the gate closed and
        # sends the intent back to unbind-release, whose resume finishes the
        # disconnect on this intent's own record.
        try:
            refuse_unless_bound(adapter, source, intake_config(adapter),
                                'the gate stays closed')
        except Refused as refusal:
            intent['phase'] = 'unbind-release'
            intent['completed'].pop('unbind-release', None)
            intent['completed'].pop('unbind-record', None)
            rotation.save(adapter, intent)
            # The bound runtime must not keep running against an unbound
            # database (#1770 L1): the frozen, scaled-down release again.
            resume = '; finish the disconnect (--resume --confirm ' + intent['planDigest'] + ')'
            current = rotation.helm_values(adapter)
            frozen = unbound_values(current)
            if rotation.digest(frozen) != rotation.digest(current):
                rotation.apply_values(adapter, frozen)
            wait_scaled_down(adapter, context, resume)
            if rotation.live_binding(adapter, plan_['clusterUID'])['policy'].get('freeze') is not True:
                raise Refused('The runtime does not hold the frozen policy again' + resume)
            raise Refused(str(refusal) + ' after the rollout (an unbind committed meanwhile); the runtime is frozen '
                          'and scaled down again and stays annotated unbound' + resume + ', which accepts only this '
                          'disconnect\'s own unbind record') from None
        # Last: the in-cluster gate opens only on a rolled-out bound runtime.
        if rotation.BINDING_STATE_ANNOTATION in live['annotations']:
            rotation._kubectl(adapter, 'annotate', 'configmap', rotation.AUTHORITY, '-n', rotation.NAMESPACE,
                              rotation.BINDING_STATE_ANNOTATION + '-')
        if binding_state(adapter) is not None:
            raise Refused('The authority ConfigMap still records the installation unbound; roll back again')
        started = str(intent.get('startedAt', 'unknown'))
        at = rotation.utc_now()
        path = rotation.private_dir(Path(adapter.state) / ROLLED_BACK) / (
            intent['planDigest'] + '-' + re.sub(r'[^0-9A-Za-z-]', '', started) + '.json')
        rotation.write_state(path, dict(intent, rolledBack={'version': ROLLBACK_VERSION, 'at': at, 'actor': ACTOR,
                                                            'phase': intent['phase'], 'completed': sorted(intent['completed']),
                                                            'valuesSHA256': binding['release']['valuesSHA256']}))
        os.unlink(Path(adapter.state) / rotation.INTENT)
    print('repository disconnect: rolled back plan %s at phase %s; %s is served again'
          % (intent['planDigest'], intent['phase'], source), file=sys.stderr, flush=True)
    return {'version': rotation.VERSION, 'rolledBack': True, 'planDigest': intent['planDigest'], 'phase': intent['phase'],
            'served': source, 'record': str(path), 'at': at}


def disconnect(adapter, confirm=None, show_plan=False, resume=False, park=False,
               timeout=repository_drain.DEFAULT_TIMEOUT_SECONDS, end_home_work=False, context=None):
    """The command: the plan, or the confirmed (or resumed) disconnect."""
    if show_plan and (confirm is not None or resume):
        raise Refused('--plan is read-only; it takes no --confirm or --resume')
    with rotation.rotation_lock(adapter.state), rotation.evaluation_exclusion(adapter.state):
        intent = rotation.read_intent(adapter.state)
        if intent is not None and not disconnecting(intent):
            raise Refused('An interrupted repository rotation (plan ' + intent['planDigest'] + ', phase ' + intent['phase']
                          + ') must be resumed first: ./install.sh repository rotate --resume --confirm '
                          + intent['planDigest'] + rotation.abandon_hint(intent))
        if intent is not None and not resume:
            raise Refused('An interrupted repository disconnect (plan ' + intent['planDigest'] + ', phase '
                          + intent['phase'] + ') must be resumed first: --resume --confirm ' + intent['planDigest']
                          + rotation.abandon_hint(intent))
        if intent is not None:
            plan_ = intent['plan']
            if (adapter.configuration != plan_['configurationSHA256'] or park != plan_['drain']['parkAwaitingMerge']
                    or timeout != plan_['drain']['timeoutSeconds'] or end_home_work != plan_['endHomeWork']):
                raise Refused('The resumed disconnect must use the same inputs as its plan')
            if confirm != intent['planDigest']:
                raise Refused('The plan-digest token does not match the interrupted disconnect')
            return execute(adapter, intent, context)
        if resume:
            raise Refused('No interrupted repository disconnect to resume')
        planned = plan(adapter, park, timeout, end_home_work)
        token = rotation.digest(planned)
        if show_plan:
            return {'plan': planned, 'confirm': token}
        if confirm != token:
            raise Refused('The plan-digest token does not match the current plan; review it again with --plan')
        intent = {'version': rotation.VERSION, 'planDigest': token, 'plan': planned, 'phase': PHASES[0], 'completed': {},
                  'startedAt': rotation.utc_now()}
        rotation.save(adapter, intent)
        return execute(adapter, intent, context)


def add_arguments(parser):
    parser.add_argument('--end-home-work', action='store_true',
                        help='Disconnect the home repository too (its remaining work ends)')
    parser.add_argument('--plan', action='store_true', help='Print the plan and its --confirm token; read-only')
    parser.add_argument('--confirm', help='The plan digest --plan printed')
    parser.add_argument('--resume', action='store_true', help='Resume an interrupted disconnect (with its --confirm)')
    parser.add_argument('--abandon', action='store_true', help='Archive an interrupted disconnect that changed nothing '
                        'durable (stopped at validate, snapshot or drain) and release its write block (with its --confirm)')
    parser.add_argument('--rollback', action='store_true', help='Return an interrupted disconnect stopped at unbind-release '
                        'or unbind-record, while the database still records it bound, to the bound installation of its '
                        'snapshot (with its --confirm)')
    parser.add_argument('--park-awaiting-merge', action='store_true',
                        help='Let publications awaiting merge stay open (they resume when the repository is served again)')
    parser.add_argument('--drain-timeout', type=int, default=repository_drain.DEFAULT_TIMEOUT_SECONDS,
                        help='Seconds the drain waits for quiescence (1 to %d)' % repository_drain.MAX_TIMEOUT_SECONDS)


def run_from_args(adapter, args, context=None):
    """The disconnect command of a front door's parsed arguments (add_arguments)."""
    if args.rollback:
        if (args.abandon or args.plan or args.resume or args.park_awaiting_merge or args.end_home_work
                or args.drain_timeout != repository_drain.DEFAULT_TIMEOUT_SECONDS):
            raise Refused('--rollback takes only --confirm <the interrupted disconnect\'s digest>')
        if args.confirm is None:
            raise Refused('--rollback needs --confirm <the interrupted disconnect\'s digest>')
        return rollback(adapter, args.confirm, context)
    if args.abandon:
        if (args.plan or args.resume or args.park_awaiting_merge or args.end_home_work
                or args.drain_timeout != repository_drain.DEFAULT_TIMEOUT_SECONDS):
            raise Refused('--abandon takes only --confirm <the interrupted disconnect\'s digest>')
        if args.confirm is None:
            raise Refused('--abandon needs --confirm <the interrupted disconnect\'s digest>')
        intent = rotation.read_intent(adapter.state)
        if intent is not None and not disconnecting(intent):
            raise Refused('The interrupted operation is a repository rotation: ./install.sh repository rotate --abandon '
                          '--confirm ' + intent['planDigest'])
        return rotation.abandon(adapter, args.confirm)
    return disconnect(adapter, args.confirm, args.plan, args.resume, args.park_awaiting_merge, args.drain_timeout,
                      args.end_home_work, context=context)


def main(argv):
    parser = argparse.ArgumentParser(prog='install.sh repository disconnect', description=__doc__.split('\n\n')[0])
    parser.add_argument('--config', type=Path, required=True, help='The installation\'s reviewed LocalInstallation JSON')
    add_arguments(parser)
    args = parser.parse_args(argv)
    return rotation.report(run_from_args(rotation.local_adapter(args.config), args))
