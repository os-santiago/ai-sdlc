"""repository disconnect (#1757 S6) on the stubbed cluster of the rotation
tests (fixtures/rotation_fake_tools.py): the happy path, every refusal, a
crash and resume at each phase, the deterministic plan, a Pod stuck
terminating, the live binding-state re-read on resume, the bounded unbind
retry, abandon, the front-door parity and the installer identity's grants."""
import contextlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))

import install_repository_disconnect as disconnection  # noqa: E402
import install_repository_drain as repository_drain  # noqa: E402
import install_repository_rotate as rotation  # noqa: E402
import test_install_repository_rotate as base  # noqa: E402
from test_install_repository_rotate import (HOME, TARGET, UID, Crash, RotationHarness, cluster_document,  # noqa: E402
                                            rotation_fake_strip, text_sha)

KEPT = 'ai-sdlc-flow-console'


def connected_row(repository_):
    return {'repository': repository_, 'state': 'connected', 'authorityRevision': 'a' * 64, 'projectSHA256': 'd' * 64,
            'intakeDigest': 'b' * 64, 'actor': 'install', 'reason': 'installed'}


class DisconnectHarness(RotationHarness):
    """The rotation harness's installation, with Deployments that select
    their Pods, the flow console the unbound release keeps, the release's
    authority values and the database's connection record of the served
    repository."""

    served = TARGET

    def setUp(self):
        super().setUp()
        if self.served != HOME:
            self.write_cluster(cluster_document(live=self.served))
            rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': HOME})

        def prepare(cluster):
            cluster['deployments'][KEPT] = base.deployment('flow-console')
            for name, resource in cluster['deployments'].items():
                resource['spec']['selector'] = {'matchLabels': {'app': name}}
                resource['status']['replicas'] = 1
                cluster['pods'][name + '-0'] = {'metadata': {'name': name + '-0', 'labels': {'app': name}}}
            cluster['release']['authority'] = {'policyJSON': cluster['configmaps']['ai-sdlc-authority']['data']['policy.json']}
            cluster['release']['runtime'].update(paused=False, intakePaused=False)
            cluster['database']['connections'] = [connected_row(self.served)]
        self.update(prepare)
        self.now = [0.0]
        # One fake clock for the waits (monotonic) and the unbind attempt
        # time (wall clock): advance() moves both.
        self.context = {'sleep': self.advance, 'clock': lambda: self.now[0], 'now': lambda: self.now[0],
                        'podSeconds': 30}

    def advance(self, seconds):
        self.now[0] += seconds

    def run_disconnect(self, adapter=None, **kwargs):
        kwargs.setdefault('end_home_work', self.served == HOME)
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            try:
                return disconnection.disconnect(adapter or self.adapter(), context=self.context, **kwargs)
            finally:
                self.outputs = getattr(self, 'outputs', '') + stdout.getvalue() + stderr.getvalue()

    def planned(self, **kwargs):
        return self.run_disconnect(show_plan=True, **kwargs)

    def confirmed(self, **kwargs):
        token = self.planned(**{k: v for k, v in kwargs.items() if k in ('park', 'timeout', 'end_home_work')})['confirm']
        return self.run_disconnect(confirm=token, **kwargs)

    def assert_refused(self, pattern, **kwargs):
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.confirmed(**kwargs)
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refusal changed the cluster')
        self.assertIsNone(rotation.read_intent(self.state), 'a refusal left an intent')

    def unbound_rows(self):
        return [row for row in self.cluster()['database']['connections'] if row['state'] == 'unbound']

    def assert_unbound(self, result, repository_=None):
        repository_ = repository_ or self.served
        cluster = self.cluster()
        authority = cluster['configmaps']['ai-sdlc-authority']
        self.assertEqual(authority['metadata']['annotations'][rotation.BINDING_STATE_ANNOTATION], 'unbound')
        live = json.loads(authority['data']['policy.json'])
        self.assertIs(live['freeze'], True)
        self.assertEqual(live['repository'], repository_)
        runtime = cluster['release']['runtime']
        self.assertEqual((runtime['unbound'], runtime['intakePaused'], runtime['paused']), (True, True, False))
        for name, resource in cluster['deployments'].items():
            self.assertEqual(resource['spec']['replicas'], 1 if name == KEPT else 0, name)
        self.assertEqual(sorted(cluster['pods']), sorted(['ai-sdlc-postgres-0', KEPT + '-0']))
        connections = cluster['database']['connections']
        served = [i for i, row in enumerate(connections) if row['state'] in ('connected', 'unbound')]
        newest = connections[served[-1]]
        self.assertEqual((newest['state'], newest['repository']), ('unbound', repository_))
        # After it, only the disconnect that ends work after a recovered
        # unbind (#1770 L1), by this command.
        self.assertTrue(all((row['state'], row['actor']) == ('disconnected', disconnection.ACTOR)
                            for row in connections[served[-1] + 1:]))
        self.assertEqual(len(self.unbound_rows()), 1, 'the unbind is recorded once')
        self.assertEqual(newest['authorityRevision'], result['revision'])
        served = rotation.served_record(self.state)
        self.assertEqual((served['state'], served['repository'], served['clusterUID']), ('unbound', repository_, UID))
        self.assertIsNone(rotation.read_intent(self.state))
        self.assertTrue((self.state / rotation.HISTORY / (result['planDigest'] + '.json')).is_file())
        self.assertEqual((result['disconnected'], result['unbound'], result['parkedOn']), (True, True, repository_))
        # Both layers of the unbound gate now refuse a plain installer run.
        with self.assertRaisesRegex(rotation.Refused, 'unbound'):
            rotation.refuse_unbound(self.state, 'local')
        with self.assertRaisesRegex(rotation.Refused, 'binding-state=unbound'):
            rotation.refuse_unbound_cluster(authority)


class HappyPathTests(DisconnectHarness):
    def test_a_confirmed_disconnect_leaves_the_installation_unbound(self):
        result = self.confirmed()
        self.assert_unbound(result)
        self.assertEqual(result['drain'], {'quiescent': True, 'parkedAwaitingMerge': 0})
        # A disconnect writes nothing to GitHub and re-scopes no credential.
        self.assertFalse([entry for entry in self.cluster()['log'] if entry[0] == 'gh'])
        self.assertFalse([entry for entry in self.cluster()['log'] if entry[0] == 'kubectl' and 'replace' in entry])
        self.assert_no_sentinel()

    def test_the_snapshot_records_the_departing_binding_for_a_later_restore(self):
        result = self.confirmed()
        intent = rotation.read_state(self.state / rotation.HISTORY / (result['planDigest'] + '.json'))
        binding = rotation.read_state(intent['completed']['snapshot']['path'])
        self.assertEqual(binding['repository'], TARGET)
        self.assertIs(json.loads(binding['authority']['policyJSON']).get('freeze', False), False)

    def test_the_status_reports_unbound_and_the_parked_repository(self):
        self.confirmed()
        summary = rotation.binding_summary(self.state, TARGET)
        self.assertEqual((summary['bound'], summary['parkedOn']), (False, TARGET))


class HomeTests(DisconnectHarness):
    served = HOME

    def test_the_home_repository_needs_end_home_work(self):
        self.assert_refused('home repository .*--end-home-work', end_home_work=False)
        self.assertIsNone(rotation.recorded_home(self.state))
        self.assert_unbound(self.confirmed(end_home_work=True), HOME)
        # Validate recorded the home, as a rotation's does: a later connect
        # (home_of) finds it although a rotation ran.
        self.assertEqual(rotation.recorded_home(self.state), HOME)
        self.assertEqual(rotation.home_of(self.adapter(), HOME), HOME)


class PlanTests(DisconnectHarness):
    def test_the_plan_is_read_only_and_deterministic(self):
        before = self.cluster()
        first, second = self.planned(), self.planned()
        self.assertEqual(first, second)
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before)
        self.assertIsNone(rotation.read_intent(self.state))
        plan_ = first['plan']
        self.assertEqual(first['confirm'], rotation.digest(plan_))
        self.assertEqual((plan_['operation'], plan_['phases'], plan_['target']), ('disconnect', list(disconnection.PHASES), None))
        self.assertNotIn('At', json.dumps(plan_))  # no timestamp
        tokens = {first['confirm'], self.planned(park=True)['confirm'], self.planned(timeout=60)['confirm'],
                  self.planned(end_home_work=True)['confirm']}
        self.assertEqual(len(tokens), 4)

    def test_a_stale_token_is_refused(self):
        token = self.planned()['confirm']
        with self.assertRaisesRegex(rotation.Refused, 'does not match the current plan'):
            self.run_disconnect(confirm=token, park=True)
        self.assertIsNone(rotation.read_intent(self.state))
        with self.assertRaisesRegex(rotation.Refused, 'read-only'):
            self.run_disconnect(show_plan=True, confirm=token)


class RefusalTests(DisconnectHarness):
    def test_an_installation_already_unbound(self):
        rotation.write_served(self.state, TARGET, 'a' * 64, UID, 'unbound')
        self.assert_refused('already unbound \\(parked on ' + TARGET)
        (self.state / rotation.SERVED).unlink()
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['metadata']['annotations'].update(
            {rotation.BINDING_STATE_ANNOTATION: 'unbound'}))
        self.assert_refused('already unbound \\(ai-sdlc.io/binding-state=unbound')

    def test_the_vulnerability_intake_of_the_departing_repository(self):
        def install(repository_, raw=None):
            schedule = raw if raw is not None else json.dumps({'repository': repository_})
            self.update(lambda c: c.setdefault('namespaces', {}).update({disconnection.VULN_NAMESPACE: {
                'configmap': {disconnection.VULN_SETTINGS: {'data': {'schedule.json': schedule}}},
                'cronjob': {disconnection.VULN_CRONJOB: {'spec': {'suspend': False}}}}}))
        install(TARGET.upper())
        self.assert_refused('vulnerability intake is installed for ' + TARGET)
        install(TARGET, raw='{not json')
        self.assert_refused('vulnerability intake is installed but its settings are unreadable')
        # Only a CronJob, no settings: unreadable, refused.
        self.update(lambda c: c['namespaces'][disconnection.VULN_NAMESPACE].pop('configmap'))
        self.assert_refused('settings are unreadable')
        # Installed for another repository: no refusal.
        install(HOME)
        self.assert_unbound(self.confirmed())

    def test_a_repository_name_the_database_cannot_record(self):
        # The policy and the console admit it (authority.ValidRepository);
        # the connection records do not (store.laneRepository).
        unsupported = 'os-santiago/.github'

        def rename(cluster):
            policy_ = json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])
            cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'] = json.dumps(dict(policy_, repository=unsupported))
        self.update(rename)
        self.assert_refused('repository-name-unsupported: the installation serves ' + unsupported)

    def test_the_rotation_plan_refusals_that_apply(self):
        self.assert_refused('refused on konflux', adapter=self.adapter(platform='konflux'))
        self.assert_refused('build bundle', adapter=self.adapter(options=dict(self.flags(), **{'--build-bundle': 'b.json'})))
        self.assert_refused('verification profile', adapter=self.adapter(options=dict(self.flags(), **{'--profile': 'maintenance'})))
        for park, timeout in ((False, 0), (False, repository_drain.MAX_TIMEOUT_SECONDS + 1), ('yes', 60)):
            with self.assertRaisesRegex(rotation.Refused, 'Invalid drain bounds'):
                self.run_disconnect(show_plan=True, park=park, timeout=timeout)
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': 'os-santiago/homedir'})
        self.assert_refused('built-in reference installation')

    def test_an_unavailable_quiescence_inspection(self):
        self.update(lambda c: c['database'].update(denied=True))
        self.assert_refused('quiescence inspection of ' + TARGET + ' is unavailable')

    def test_credentials_of_another_repository_or_account(self):
        self.update(lambda c: c['secrets'].update({'ai-sdlc-github-client': base.secret(
            'ai-sdlc-github-client', {'credential.json': base.credential(HOME)})}))
        self.assert_refused('must name the served repository and one account')

    def test_a_foreign_cluster(self):
        self.update(lambda c: c.update(uid='another-uid'))
        self.assert_refused('Cluster identity differs')


class ResumeTests(DisconnectHarness):
    def crash(self, phase, after):
        original = disconnection.PHASE_FUNCTIONS[phase]

        def crashing(adapter, intent, context):
            if not after:
                raise Crash(phase)
            original(adapter, intent, context)
            raise Crash(phase)
        return patch.dict(disconnection.PHASE_FUNCTIONS, {phase: crashing})

    def test_a_crash_at_each_phase_resumes_to_the_same_end(self):
        for phase in disconnection.PHASES:
            for after in (False, True):
                with self.subTest(phase=phase, after=after):
                    self.setUp()
                    token = self.planned()['confirm']
                    with self.crash(phase, after), self.assertRaises(Crash):
                        self.run_disconnect(confirm=token)
                    intent = rotation.read_intent(self.state)
                    self.assertEqual(intent['phase'], phase)
                    # Every command that changes the installation is blocked.
                    with self.assertRaisesRegex(rotation.Refused, 'repository disconnect --resume --confirm ' + token):
                        rotation.refuse_interrupted(self.state)
                    with self.assertRaisesRegex(rotation.Refused, 'must be resumed first'):
                        self.run_disconnect(confirm=token)
                    with self.assertRaisesRegex(rotation.Refused, 'same inputs'):
                        self.run_disconnect(confirm=token, resume=True, park=True)
                    with self.assertRaisesRegex(rotation.Refused, 'token does not match'):
                        self.run_disconnect(confirm='f' * 64, resume=True)
                    self.assert_unbound(self.run_disconnect(confirm=token, resume=True))

    def test_an_unbind_committed_before_its_intent_was_saved_is_recognised(self):
        token = self.planned()['confirm']
        with self.crash('unbind-record', True), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.assertEqual(len(self.unbound_rows()), 1)
        result = self.run_disconnect(confirm=token, resume=True)
        self.assert_unbound(result)
        intent = rotation.read_state(self.state / rotation.HISTORY / (token + '.json'))
        self.assertIs(intent['completed']['unbind-record']['recovered'], True)

    def test_a_resume_past_validate_rereads_the_live_annotation(self):
        token = self.planned()['confirm']
        with self.crash('drain', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['metadata']['annotations'].update(
            {rotation.BINDING_STATE_ANNOTATION: 'unbound'}))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'unbound since the plan'):
            self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(self.cluster()['release'], before['release'], 'nothing was applied')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'drain')

    def test_validate_resumed_rechecks_the_credentials(self):
        token = self.planned()['confirm']
        with self.crash('validate', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.update(lambda c: c['secrets'].update({name: base.secret(name, {'credential.json': base.credential(TARGET, 8, 'other')})
                                                   for name in rotation.CREDENTIALS}))
        with self.assertRaisesRegex(rotation.Refused, 'credentials changed since the plan'):
            self.run_disconnect(confirm=token, resume=True)
        # Refused at validate itself, before the snapshot is taken.
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'validate')

    def test_a_policy_changed_since_the_snapshot_stops_the_release(self):
        token = self.planned()['confirm']
        with self.crash('unbind-release', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)

        def regrant(cluster):
            document = json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])
            cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'] = json.dumps(dict(document, autonomy='L0'))
        self.update(regrant)
        release = self.cluster()['release']
        with self.assertRaisesRegex(rotation.Refused, 'changed since the snapshot'):
            self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(self.cluster()['release'], release, 'nothing was applied')

    def test_verify_confirms_the_revision_the_unbind_reported(self):
        token = self.planned()['confirm']
        with self.crash('verify', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.update(lambda c: c['database']['connections'][-1].update(authorityRevision='c' * 64))
        with self.assertRaisesRegex(rotation.Refused, 'at the revision the unbind reported'):
            self.run_disconnect(confirm=token, resume=True)

    def test_an_annotation_turned_back_to_bound_stops_the_unbind_record(self):
        token = self.planned()['confirm']
        with self.crash('unbind-record', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['metadata']['annotations'].update(
            {rotation.BINDING_STATE_ANNOTATION: 'bound'}))
        with self.assertRaisesRegex(rotation.Refused, 'no longer records the installation unbound'):
            self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(self.unbound_rows(), [])


class ScaleDownTests(DisconnectHarness):
    def test_a_pod_stuck_terminating_refuses_resumably(self):
        self.update(lambda c: c.update(stuckPods=['ai-sdlc-worker-0']))
        token = self.planned()['confirm']
        with self.assertRaisesRegex(rotation.Refused, 'pod ai-sdlc-worker-0 of ai-sdlc-worker is terminating.*resume'):
            self.run_disconnect(confirm=token)
        intent = rotation.read_intent(self.state)
        self.assertEqual(intent['phase'], 'unbind-release')
        # The in-cluster gate was set before the release changed.
        cluster = self.cluster()
        self.assertEqual(cluster['configmaps']['ai-sdlc-authority']['metadata']['annotations'][
            rotation.BINDING_STATE_ANNOTATION], 'unbound')
        self.assertEqual(self.unbound_rows(), [], 'nothing was recorded while a Pod still ran')
        self.update(lambda c: c['pods'].pop('ai-sdlc-worker-0'))
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))

    def test_spec_replicas_alone_are_not_enough(self):
        self.update(lambda c: c.update(lagging=['ai-sdlc-relay']))
        token = self.planned()['confirm']
        with self.assertRaisesRegex(rotation.Refused, 'ai-sdlc-relay reports 1 replica'):
            self.run_disconnect(confirm=token)
        self.update(lambda c: c['deployments']['ai-sdlc-relay']['status'].update(replicas=0))
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))

    def test_a_release_that_keeps_intake_running_is_refused(self):
        self.update(lambda c: c.update(keptDeployments=[KEPT, 'ai-sdlc-worker']))
        token = self.planned()['confirm']
        with self.assertRaisesRegex(rotation.Refused, 'did not scale ai-sdlc-worker to zero'):
            self.run_disconnect(confirm=token)

    def test_waiting_ends_once_the_pods_are_gone(self):
        self.update(lambda c: c.update(stuckPods=['ai-sdlc-orchestrator-0']))
        polls = []
        real = disconnection.scaled_down

        def scaled(adapter):
            polls.append(1)
            if len(polls) == 3:
                self.update(lambda c: c['pods'].pop('ai-sdlc-orchestrator-0'))
            return real(adapter)
        with patch.object(disconnection, 'scaled_down', scaled):
            result = self.confirmed()
        self.assert_unbound(result)
        self.assertGreaterEqual(len(polls), 3)


class UnbindRecordTests(DisconnectHarness):
    def test_lock_collisions_are_retried_bounded(self):
        self.update(lambda c: c['database'].update(lockCollisions=2))
        result = self.confirmed()
        self.assert_unbound(result)
        intent = rotation.read_state(self.state / rotation.HISTORY / (result['planDigest'] + '.json'))
        self.assertEqual(intent['completed']['unbind-record']['attempts'], 3)

    def test_persistent_denials_stop_resumably(self):
        self.update(lambda c: c['database'].update(lockCollisions=disconnection.UNBIND_ATTEMPTS + 1))
        token = self.planned()['confirm']
        with self.assertRaisesRegex(rotation.Refused, 'denied 3 times .*resume to retry'):
            self.run_disconnect(confirm=token)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')
        self.update(lambda c: c['database'].update(lockCollisions=0))
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))

    def test_work_in_flight_again_refuses(self):
        token = self.planned()['confirm']
        real = disconnection.phase_unbind_record

        def busy_then(adapter, intent, context):
            self.update(lambda c: c['database']['busy'].update({TARGET: {'executions': 1}}))
            return real(adapter, intent, context)
        with patch.dict(disconnection.PHASE_FUNCTIONS, {'unbind-record': busy_then}), \
                self.assertRaisesRegex(rotation.Refused, 'work in flight again'):
            self.run_disconnect(confirm=token)

    def test_a_database_bound_to_another_repository_refuses(self):
        token = self.planned()['confirm']
        real = disconnection.phase_unbind_record

        def rebound(adapter, intent, context):
            self.update(lambda c: c['database']['connections'].append(connected_row(HOME)))
            return real(adapter, intent, context)
        with patch.dict(disconnection.PHASE_FUNCTIONS, {'unbind-record': rebound}), \
                self.assertRaisesRegex(rotation.Refused, 'does not record the installation bound to ' + TARGET):
            self.run_disconnect(confirm=token)
        self.assertEqual(self.unbound_rows(), [])

    def test_the_live_frozen_policy_is_the_one_unbound(self):
        result = self.confirmed()
        requests = [entry for entry in self.cluster()['log'] if entry[0] == 'podman' and entry[-1] == 'unbind-repository']
        self.assertEqual(len(requests), 1)
        live = self.cluster()['configmaps']['ai-sdlc-authority']['data']['policy.json']
        # The fake's revision stands in for authority.Policy.Revision of the
        # document it was given: the live, frozen policy.
        expected = __import__('hashlib').sha256(json.dumps(json.loads(live), sort_keys=True).encode()).hexdigest()
        self.assertEqual((result['revision'], self.unbound_rows()[0]['authorityRevision']), (expected, expected))
        self.assertIs(json.loads(live)['freeze'], True)


class AbandonTests(DisconnectHarness):
    def args(self, **values):
        defaults = dict(abandon=False, rollback=False, plan=False, confirm=None, resume=False, park_awaiting_merge=False,
                        end_home_work=False, drain_timeout=repository_drain.DEFAULT_TIMEOUT_SECONDS)
        defaults.update(values)
        return SimpleNamespace(**defaults)

    def test_a_drain_timeout_is_abandoned(self):
        self.update(lambda c: c['database']['busy'].update({TARGET: {'executions': 1}}))
        token = self.planned(timeout=1)['confirm']
        with self.assertRaises(repository_drain.DrainTimeout):
            self.run_disconnect(confirm=token, timeout=1)
        with contextlib.redirect_stderr(io.StringIO()):
            result = disconnection.run_from_args(self.adapter(), self.args(abandon=True, confirm=token))
        self.assertTrue(result['abandoned'])
        self.assertIsNone(rotation.read_intent(self.state))
        self.assertEqual(self.cluster()['release']['runtime']['intakePaused'], False)

    def test_past_the_drain_it_cannot_be_abandoned(self):
        token = self.planned()['confirm']
        with ResumeTests.crash(self, 'unbind-record', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        with self.assertRaisesRegex(rotation.Refused, 'cannot be abandoned; resume it'):
            disconnection.run_from_args(self.adapter(), self.args(abandon=True, confirm=token))
        with self.assertRaisesRegex(rotation.Refused, 'only --confirm'):
            disconnection.run_from_args(self.adapter(), self.args(abandon=True, confirm=token, end_home_work=True))


class InterplayTests(DisconnectHarness):
    def test_rotate_and_disconnect_never_resume_each_other(self):
        token = self.planned()['confirm']
        with ResumeTests.crash(self, 'snapshot', True), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        with self.assertRaisesRegex(rotation.Refused, 'resumed with ./install.sh repository disconnect --resume'):
            self.run_rotation(confirm=token, resume=True)
        # The installer's --rotation-intent never accepts a disconnect intent.
        args = SimpleNamespace(command='local', rotation_intent=token, repository=TARGET, project_manifest=self.manifest)
        with patch.object(rotation, 'lock_held', return_value=True), \
                self.assertRaisesRegex(rotation.Refused, '--rotation-intent never applies to a repository disconnect'):
            rotation.local_gate(self.state, args)
        # A plain rotate (no --resume) names the disconnect too.
        with self.assertRaisesRegex(rotation.Refused, 'resumed with ./install.sh repository disconnect --resume'):
            self.run_rotation(confirm=token)
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))

    def test_a_disconnect_does_not_resume_an_interrupted_rotation(self):
        rotation.save(self.adapter(), {'version': rotation.VERSION, 'planDigest': rotation.digest({'p': 1}), 'plan': {'p': 1},
                                       'phase': 'credentials', 'completed': {}})
        with self.assertRaisesRegex(rotation.Refused, 'repository rotate --resume'):
            self.planned()
        args = AbandonTests.args(self, abandon=True, confirm=rotation.digest({'p': 1}))
        with self.assertRaisesRegex(rotation.Refused, 'repository rotate --abandon'):
            disconnection.run_from_args(self.adapter(), args)


class FrontDoorParityTests(unittest.TestCase):
    """Both front doors parse the same disconnect options and drive the same
    base with the same values; only the adapter differs."""

    FLAGS = ['--plan', '--end-home-work', '--park-awaiting-merge', '--drain-timeout', '120']

    def captured(self):
        seen = []

        def fake(adapter, confirm=None, show_plan=False, resume=False, park=False, timeout=None, end_home_work=False,
                 context=None):
            seen.append({'adapter': adapter, 'values': (confirm, show_plan, resume, park, timeout, end_home_work)})
            return {'planned': True}
        return seen, patch.object(disconnection, 'disconnect', fake)

    def test_local_and_openshift_parse_and_drive_alike(self):
        import openshift_install
        import openshift_up
        import test_install_rotation
        seen, fake = self.captured()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            kubeconfig = root / 'kubeconfig'
            kubeconfig.write_text('{}')
            config = test_install_rotation.openshift_home()
            config['kubeconfig'] = str(kubeconfig)
            upstream = root / 'upstream.json'
            upstream.write_text('{}')
            config['install']['modelUpstream'] = str(upstream)
            path = root / 'openshift.json'
            path.write_text(json.dumps(config))
            with patch.dict(os.environ, {'XDG_STATE_HOME': str(root / 'state')}), fake, \
                    patch.object(openshift_up, 'activate_operator_credential', lambda c, *a: c), \
                    patch.object(rotation, 'local_adapter', lambda path_: SimpleNamespace(platform='kind')), \
                    contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(openshift_up.main(['repository', 'disconnect', '--config', str(path)] + self.FLAGS,
                                                   binaries={'kubectl': 'kubectl', 'helm': 'helm'}), 0)
                self.assertEqual(rotation.main(['disconnect', '--config', str(root / 'local.json')] + self.FLAGS), 0)
        openshift, local = seen
        self.assertEqual(openshift['values'], local['values'])
        self.assertEqual(openshift['values'], (None, True, False, True, 120, True))
        self.assertEqual((openshift['adapter'].platform, openshift['adapter'].marker), ('openshift', openshift_install.MARKER))
        self.assertEqual(local['adapter'].platform, 'kind')

    def test_both_front_doors_offer_the_same_options(self):
        import argparse
        parser = argparse.ArgumentParser()
        disconnection.add_arguments(parser)
        options = sorted(o for action in parser._actions for o in action.option_strings)
        self.assertEqual(options, sorted(['-h', '--help', '--end-home-work', '--plan', '--confirm', '--resume', '--abandon',
                                          '--rollback', '--park-awaiting-merge', '--drain-timeout']))


class ForgetStateTests(unittest.TestCase):
    def test_forgetting_an_unbound_installation_warns(self):
        import openshift_install
        import openshift_up
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {'XDG_STATE_HOME': directory}):
            config = {'cluster': 'ai-sdlc-beta'}
            state = Path(directory) / 'ai-sdlc' / 'ai-sdlc-beta'
            state.mkdir(parents=True, mode=0o700)
            (state / openshift_install.MARKER).write_text(json.dumps({'clusterUID': UID}))
            with patch.object(openshift_up.bridge_egress, 'settings', return_value=None):
                self.assertNotIn('warnings', openshift_up.forget_plan(config))
                rotation.write_served(state, TARGET, 'a' * 64, UID, 'unbound')
                plan_ = openshift_up.forget_plan(config)
        warning, = plan_['warnings']
        self.assertIn('unbound (parked on ' + TARGET + ')', warning)

    def test_forgetting_an_interrupted_disconnect_warns(self):
        import openshift_install
        import openshift_up
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {'XDG_STATE_HOME': directory}):
            config = {'cluster': 'ai-sdlc-beta'}
            state = Path(directory) / 'ai-sdlc' / 'ai-sdlc-beta'
            state.mkdir(parents=True, mode=0o700)
            (state / openshift_install.MARKER).write_text(json.dumps({'clusterUID': UID}))
            plan_ = {'operation': 'disconnect', 'p': 1}
            rotation.save(SimpleNamespace(state=state), {'version': rotation.VERSION, 'planDigest': rotation.digest(plan_),
                                                         'plan': plan_, 'phase': 'unbind-record', 'completed': {}})
            with patch.object(openshift_up.bridge_egress, 'settings', return_value=None):
                plan_ = openshift_up.forget_plan(config)
        warning, = plan_['warnings']
        self.assertIn('repository disconnect is interrupted', warning)
        self.assertIn('--forget-state is refused until it is resumed, rolled back or abandoned', warning)
        self.assertIn('phase unbind-record', warning)


class InstallerIdentityContractTests(DisconnectHarness):
    """On OpenShift a confirmed disconnect runs as the installer identity:
    every cluster call it issues is mapped (fail closed) and must be granted
    in its namespace."""

    KINDS = dict(base.InstallerIdentityContractTests.KINDS, cronjob=('batch', 'cronjobs'))
    LISTS = {'deployments': ('apps', 'deployments'), 'pods': ('', 'pods')}

    def requests(self, entry):
        tool, args = entry[0], rotation_fake_strip(entry[1:])
        if tool == 'kubectl':
            namespace = args[args.index('-n') + 1] if '-n' in args else None
            words = [a for i, a in enumerate(args) if a != '-n' and (i == 0 or args[i - 1] != '-n')
                     and not a.startswith('--') and a not in ('-o', 'json') and (i == 0 or args[i - 1] != '-o')]
            if words[0] == 'get' and len(words) == 2 and words[1] in self.LISTS:
                return [self.LISTS[words[1]] + ('list', namespace, None)]
            if words[0] == 'get' and words[1] in self.KINDS:
                group, resource = self.KINDS[words[1]]
                return [(group, resource, 'get', None if resource == 'namespaces' else namespace, words[2])]
        return base.InstallerIdentityContractTests.requests(self, entry)

    def granted(self, request):
        import openshift_installer_identity as identity
        group, resource, verb, namespace, name = request
        if namespace is None:
            return base.InstallerIdentityContractTests.granted(self, request)
        self.assertIn(namespace, (identity.RUNTIME_NAMESPACE, identity.VULNERABILITY_INTAKE_NAMESPACE))
        return identity.covers(group, resource, verb, name=name, namespace=namespace)

    def test_every_call_of_a_disconnect_an_abandon_and_a_rollback_is_granted_to_the_installer(self):
        # An abandon (after a drain timeout), a rollback (after work in
        # flight again at unbind-record), then a confirmed disconnect.
        self.update(lambda c: c['database']['busy'].update({TARGET: {'executions': 1}}))
        token = self.planned(timeout=1)['confirm']
        with self.assertRaises(repository_drain.DrainTimeout):
            self.run_disconnect(confirm=token, timeout=1)
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertTrue(disconnection.run_from_args(self.adapter(), AbandonTests.args(self, abandon=True,
                                                                                          confirm=token))['abandoned'])
        self.update(lambda c: c['database']['busy'].pop(TARGET))
        token = busy_at_unbind_record(self)
        self.advance(disconnection.UNBIND_SETTLE_SECONDS)
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertTrue(disconnection.run_from_args(self.adapter(), AbandonTests.args(self, rollback=True,
                                                                                          confirm=token),
                                                        context=self.context)['rolledBack'])
        self.update(lambda c: c['database']['busy'].pop(TARGET))
        self.confirmed()
        seen = set()
        for entry in self.cluster()['log']:
            if entry[0] in ('podman', 'gh'):
                continue
            for request in self.requests(entry):
                seen.add(request)
                self.assertTrue(self.granted(request), 'not granted to the installer identity: %r' % (request,))
        for wanted in (('apps', 'deployments', 'list', 'ai-sdlc-runtime', None), ('', 'pods', 'list', 'ai-sdlc-runtime', None),
                       ('', 'configmaps', 'patch', 'ai-sdlc-runtime', 'ai-sdlc-authority'),
                       ('', 'configmaps', 'get', 'ai-sdlc-vuln-intake', disconnection.VULN_SETTINGS),
                       ('batch', 'cronjobs', 'get', 'ai-sdlc-vuln-intake', disconnection.VULN_CRONJOB)):
            self.assertIn(wanted, seen)


def busy_at_unbind_record(harness):
    """A disconnect refused at unbind-record (work in flight again after the
    runtime stopped): annotated unbound, scaled to zero, the database still
    bound. Returns its token."""
    token = harness.planned()['confirm']
    real = disconnection.phase_unbind_record

    def busy_then(adapter, intent, context):
        harness.update(lambda c: c['database']['busy'].update({TARGET: {'executions': 1}}))
        return real(adapter, intent, context)
    with patch.dict(disconnection.PHASE_FUNCTIONS, {'unbind-record': busy_then}), \
            harness.assertRaisesRegex(rotation.Refused, 'work in flight again; nothing was unbound.*--rollback --confirm '
                                      + token):
        harness.run_disconnect(confirm=token)
    return token


def foreign_unbound_row(repository_, **override):
    return dict({'repository': repository_, 'state': 'unbound', 'authorityRevision': 'e' * 64, 'projectSHA256': 'd' * 64,
                 'intakeDigest': 'b' * 64, 'actor': 'someone-else', 'reason': 'an older unbind'}, **override)


class DatabaseBindingTests(DisconnectHarness):
    """The database must record the installation bound to the departing
    repository (store.UnbindRepository's condition) at plan, validate and
    unbind-release; a recovered unbind must be this intent's own record."""

    def test_the_plan_refuses_a_database_not_bound_to_the_repository(self):
        for rows, pattern in (([connected_row(TARGET), foreign_unbound_row(TARGET)], 'newest connection record is unbound'),
                              ([connected_row(HOME)], 'is connected for ' + HOME),
                              ([], 'record is missing')):
            with self.subTest(pattern=pattern):
                self.update(lambda c: c['database'].update(connections=list(rows)))
                self.assert_refused('database does not record the installation bound to ' + TARGET + ' .*' + pattern)

    def test_an_inconsistent_inspection_refuses(self):
        # bound but its newest served record unbound: fail closed, whatever
        # the inspection's own bound says.
        report = {'bound': True, 'connections': [foreign_unbound_row(TARGET)]}
        with patch.object(rotation, 'inspect_binding', return_value=report), \
                self.assertRaisesRegex(rotation.Refused, 'newest connection record is unbound'):
            disconnection.refuse_unless_bound(self.adapter(), TARGET, '{}')
        with patch.object(rotation, 'inspect_binding', return_value=dict(report, connections=[connected_row(TARGET)])):
            self.assertEqual(disconnection.refuse_unless_bound(self.adapter(), TARGET, '{}'), connected_row(TARGET))

    def test_a_rotation_s_disconnected_row_does_not_hide_the_connection(self):
        # After a rotation, the departing repository's disconnected record
        # comes after the target's connected one.
        self.update(lambda c: c['database'].update(connections=[connected_row(TARGET), dict(
            connected_row(HOME), state='disconnected')]))
        self.assert_unbound(self.confirmed())

    def test_validate_resumed_rechecks_the_database(self):
        token = self.planned()['confirm']
        with ResumeTests.crash(self, 'validate', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.update(lambda c: c['database']['connections'].append(connected_row(HOME)))
        with self.assertRaisesRegex(rotation.Refused, 'does not record the installation bound to ' + TARGET):
            self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'validate')

    def test_a_foreign_unbound_record_is_never_taken_for_this_unbind(self):
        for override in ({}, {'actor': disconnection.ACTOR}, {'actor': disconnection.ACTOR,
                                                              'reason': 'repository disconnect ' + TARGET + ' plan 0123456789abcdef'}):
            with self.subTest(override=override):
                self.setUp()
                token = self.planned()['confirm']
                with ResumeTests.crash(self, 'unbind-record', False), self.assertRaises(Crash):
                    self.run_disconnect(confirm=token)
                self.update(lambda c: c['database']['connections'].append(foreign_unbound_row(TARGET, **override)))
                with self.assertRaisesRegex(rotation.Refused, 'does not record the installation bound to ' + TARGET
                                            + '.*writer'):
                    self.run_disconnect(confirm=token, resume=True)
                self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')
                self.assertEqual(len(self.unbound_rows()), 1, 'only the foreign record')

    def test_unbound_row_requires_every_field_of_this_intent(self):
        intake = json.dumps({'repository': TARGET})
        reason = 'repository disconnect ' + TARGET + ' plan ' + 'a' * 16
        own = foreign_unbound_row(TARGET, actor=disconnection.ACTOR, reason=reason)

        def found(row, bound=False):
            report = {'bound': bound, 'connections': [row]}
            with patch.object(rotation, 'inspect_binding', return_value=report):
                return disconnection.unbound_row(self.adapter(), TARGET, intake, 'd' * 64, reason)
        self.assertEqual(found(own), own)
        self.assertIsNone(found(own, bound=True), 'the inspection must report the installation unbound')
        for key, value in (('state', 'connected'), ('repository', HOME), ('projectSHA256', 'c' * 64),
                           ('actor', 'install'), ('reason', reason + 'x'), ('authorityRevision', 'nope')):
            with self.subTest(key=key):
                self.assertIsNone(found(dict(own, **{key: value})))

    def test_the_unbind_report_must_name_the_live_project(self):
        real = rotation.migrator

        def other_project(adapter, operation, payload, **kwargs):
            report = real(adapter, operation, payload, **kwargs)
            if operation == 'unbind-repository':
                report = dict(report, projectSHA256='c' * 64)
            return report
        token = self.planned()['confirm']
        with patch.object(rotation, 'migrator', other_project), \
                self.assertRaisesRegex(rotation.Refused, 'unbind was not recorded'):
            self.run_disconnect(confirm=token)

    def test_a_missing_intake_configuration_is_named(self):
        self.update(lambda c: c['configmaps'].pop('ai-sdlc-intake'))
        self.assert_refused('intake configuration \\(ConfigMap ai-sdlc-runtime/ai-sdlc-intake, config.json\\) is missing')


class VulnerabilityRecheckTests(DisconnectHarness):
    def install_intake(self):
        self.update(lambda c: c.setdefault('namespaces', {}).update({disconnection.VULN_NAMESPACE: {
            'configmap': {disconnection.VULN_SETTINGS: {'data': {'schedule.json': json.dumps({'repository': TARGET})}}},
            'cronjob': {disconnection.VULN_CRONJOB: {'spec': {'suspend': False}}}}}))

    def test_validate_and_verify_recheck_the_vulnerability_intake(self):
        for phase in ('validate', 'verify'):
            with self.subTest(phase=phase):
                self.setUp()
                token = self.planned()['confirm']
                with ResumeTests.crash(self, phase, False), self.assertRaises(Crash):
                    self.run_disconnect(confirm=token)
                self.install_intake()
                with self.assertRaisesRegex(rotation.Refused, 'vulnerability intake is installed for ' + TARGET):
                    self.run_disconnect(confirm=token, resume=True)
                self.assertEqual(rotation.read_intent(self.state)['phase'], phase)


class OrderTests(DisconnectHarness):
    def assert_annotated_before_the_unbound_upgrade(self):
        log = self.cluster()['log']
        annotate = [i for i, entry in enumerate(log) if entry[0] == 'kubectl' and 'annotate' in entry]
        upgrades = [i for i, entry in enumerate(log) if entry[0] == 'helm' and 'upgrade' in entry]
        self.assertTrue(annotate and upgrades)
        # The drain's upgrade (intake paused) comes first; the last one is
        # the unbound release, after the in-cluster gate.
        self.assertLess(annotate[0], upgrades[-1])
        self.assertGreater(annotate[0], upgrades[0])

    def test_the_gate_is_set_before_the_release_changes(self):
        self.confirmed()
        self.assert_annotated_before_the_unbound_upgrade()

    def test_also_on_resume(self):
        token = self.planned()['confirm']
        with ResumeTests.crash(self, 'unbind-release', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.assertNotIn(rotation.BINDING_STATE_ANNOTATION,
                         self.cluster()['configmaps']['ai-sdlc-authority']['metadata'].get('annotations', {}))
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))
        self.assert_annotated_before_the_unbound_upgrade()


class UnbindReleaseGuardTests(DisconnectHarness):
    """Before the in-cluster gate and the scale-down: the repository is
    still quiescent and the database still bound, else nothing changes."""

    def interrupted_before_unbind_release(self, park=False):
        token = self.planned(park=park)['confirm']
        with ResumeTests.crash(self, 'unbind-release', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token, park=park)
        return token

    def assert_unchanged(self, before):
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'the refusal changed the cluster')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-release')

    def test_work_in_flight_again_refuses_before_any_effect(self):
        token = self.interrupted_before_unbind_release()
        self.update(lambda c: c['database']['busy'].update({TARGET: {'executions': 2}}))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'work in flight again since the drain \\(executions=2\\); nothing '
                                    'was changed.*--rollback --confirm ' + token):
            self.run_disconnect(confirm=token, resume=True)
        self.assert_unchanged(before)

    def test_a_merge_after_a_parked_drain_refuses_but_awaiting_merge_does_not(self):
        token = self.interrupted_before_unbind_release(park=True)
        self.update(lambda c: c['database']['busy'].update({TARGET: {'awaitingMerge': 1}}))
        self.update(lambda c: c['database']['busy'][TARGET].update(merges=1))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'work in flight again since the drain'):
            self.run_disconnect(confirm=token, resume=True, park=True)
        self.assert_unchanged(before)
        self.update(lambda c: c['database']['busy'][TARGET].pop('merges'))
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True, park=True))

    def test_a_database_no_longer_bound_refuses_before_any_effect(self):
        token = self.interrupted_before_unbind_release()
        self.update(lambda c: c['database']['connections'].append(connected_row(HOME)))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'does not record the installation bound to ' + TARGET
                                    + '.*nothing was changed.*--rollback'):
            self.run_disconnect(confirm=token, resume=True)
        self.assert_unchanged(before)


class RollbackTests(DisconnectHarness):
    def rollback(self, token, settled=True):
        if settled:
            # Past the settle time of the newest unbind attempt (#1770 R-A).
            self.advance(disconnection.UNBIND_SETTLE_SECONDS)
        with contextlib.redirect_stderr(io.StringIO()):
            # The harness clock: a rollout that never finishes ends the wait
            # at once, not after POD_WAIT_SECONDS of real time.
            return disconnection.run_from_args(self.adapter(), AbandonTests.args(self, rollback=True, confirm=token),
                                               context=self.context)

    def assert_bound_again(self, result, token, annotated=True):
        cluster = self.cluster()
        self.assertTrue(result['rolledBack'])
        self.assertEqual(result['served'], TARGET)
        authority = cluster['configmaps']['ai-sdlc-authority']
        self.assertNotIn(rotation.BINDING_STATE_ANNOTATION, authority['metadata'].get('annotations', {}))
        rotation.refuse_unbound_cluster(authority)  # the in-cluster gate is open again
        intent = rotation.read_state(Path(result['record']))
        snapshot = rotation.read_state(intent['completed']['snapshot']['path'])
        self.assertEqual(rotation.digest(rotation.helm_values(self.adapter())), snapshot['release']['valuesSHA256'])
        self.assertEqual(authority['data']['policy.json'], snapshot['authority']['policyJSON'])
        self.assertNotIn('unbound', cluster['release']['runtime'])
        self.assertIs(cluster['release']['runtime']['intakePaused'], False)
        for name in rotation.DEPLOYMENTS:
            self.assertEqual(cluster['deployments']['ai-sdlc-' + name]['spec']['replicas'], 1, name)
        self.assertIsNone(rotation.read_intent(self.state))
        self.assertIsNone(rotation.unbound_record(self.state))
        self.assertEqual((intent['planDigest'], intent['rolledBack']['phase']), (token, intent['phase']))
        self.assertEqual(self.unbound_rows(), [])
        # The annotation goes last: after the bound release's upgrade.
        log = cluster['log']
        removal = [i for i, entry in enumerate(log) if entry[0] == 'kubectl' and 'annotate' in entry
                   and rotation.BINDING_STATE_ANNOTATION + '-' in entry]
        upgrades = [i for i, entry in enumerate(log) if entry[0] == 'helm' and 'upgrade' in entry]
        if not annotated:
            self.assertEqual(removal, [], 'nothing to remove: the refusal came before the gate')
            return
        self.assertEqual(len(removal), 1)
        self.assertGreater(removal[0], upgrades[-1])

    def test_a_busy_unbind_record_rolls_back_to_the_bound_installation(self):
        token = busy_at_unbind_record(self)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')
        with self.assertRaisesRegex(rotation.Refused, 'cannot be abandoned'):
            disconnection.run_from_args(self.adapter(), AbandonTests.args(self, abandon=True, confirm=token))
        self.assert_bound_again(self.rollback(token), token)
        # Bound again: once the work ends, a new disconnect plans and runs.
        self.update(lambda c: c['database']['busy'].pop(TARGET))
        self.assert_unbound(self.confirmed())

    def test_a_refused_unbind_release_rolls_back(self):
        token = UnbindReleaseGuardTests.interrupted_before_unbind_release(self)
        self.update(lambda c: c['database']['busy'].update({TARGET: {'executions': 1}}))
        with self.assertRaisesRegex(rotation.Refused, 'work in flight again since the drain'):
            self.run_disconnect(confirm=token, resume=True)
        self.assert_bound_again(self.rollback(token), token, annotated=False)

    def test_pods_that_would_not_stop_roll_back(self):
        self.update(lambda c: c.update(stuckPods=['ai-sdlc-worker-0']))
        token = self.planned()['confirm']
        with self.assertRaisesRegex(rotation.Refused, 'is terminating'):
            self.run_disconnect(confirm=token)
        self.assert_bound_again(self.rollback(token), token)

    def test_a_rollout_that_lags_keeps_the_gate_and_rolls_back_again(self):
        token = busy_at_unbind_record(self)
        self.update(lambda c: c.update(stuckRollout=['ai-sdlc-worker']))
        with self.assertRaisesRegex(rotation.Refused, 'ai-sdlc-worker has not rolled out.*stays annotated unbound; '
                                    'roll back again'):
            self.rollback(token)
        annotations = self.cluster()['configmaps']['ai-sdlc-authority']['metadata']['annotations']
        self.assertEqual(annotations[rotation.BINDING_STATE_ANNOTATION], 'unbound')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')

        def rolled(cluster):
            worker = cluster['deployments']['ai-sdlc-worker']
            worker['status'].update(observedGeneration=worker['metadata']['generation'], updatedReplicas=1,
                                    availableReplicas=1)
        self.update(rolled)
        self.assert_bound_again(self.rollback(token), token)

    def test_a_deployment_left_at_zero_keeps_the_gate(self):
        token = busy_at_unbind_record(self)
        self.update(lambda c: c.update(keptAtZero=['ai-sdlc-relay']))
        with self.assertRaisesRegex(rotation.Refused, 'ai-sdlc-relay is still scaled to zero.*stays annotated unbound'):
            self.rollback(token)
        self.assertEqual(self.cluster()['configmaps']['ai-sdlc-authority']['metadata']['annotations'][
            rotation.BINDING_STATE_ANNOTATION], 'unbound')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')

    def test_a_recorded_unbind_is_not_rolled_back(self):
        token = self.planned()['confirm']
        with ResumeTests.crash(self, 'unbind-record', True), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'the unbind may have been recorded.*resume it'):
            self.rollback(token)
        self.assertEqual(self.cluster()['release'], before['release'])
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))

    def test_only_past_the_drain_and_before_verify(self):
        for phase, pattern in (('drain', 'abandon it instead'), ('verify', 'recorded its unbind .*resume it')):
            with self.subTest(phase=phase):
                self.setUp()
                token = self.planned()['confirm']
                with ResumeTests.crash(self, phase, False), self.assertRaises(Crash):
                    self.run_disconnect(confirm=token)
                with self.assertRaisesRegex(rotation.Refused, pattern):
                    self.rollback(token)
                self.assertEqual(rotation.read_intent(self.state)['phase'], phase)

    def test_release_values_changed_otherwise_are_rolled_back_by_hand(self):
        token = busy_at_unbind_record(self)
        self.update(lambda c: c['release'].update(extra={'changed': True}))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'beyond what the disconnect changes; roll back by hand '
                                    '\\(docs/architecture/installation-modes.md section 6.7\\)'):
            self.rollback(token)
        self.assertEqual(self.cluster()['release'], before['release'])
        self.assertEqual(self.cluster()['configmaps']['ai-sdlc-authority']['metadata']['annotations'][
            rotation.BINDING_STATE_ANNOTATION], 'unbound')

    def test_the_inputs_are_checked(self):
        with self.assertRaisesRegex(rotation.Refused, 'No interrupted repository disconnect to roll back'):
            self.rollback('a' * 64)
        token = busy_at_unbind_record(self)
        with self.assertRaisesRegex(rotation.Refused, 'token does not match'):
            self.rollback('f' * 64)
        with self.assertRaisesRegex(rotation.Refused, '--rollback takes only --confirm'):
            disconnection.run_from_args(self.adapter(), AbandonTests.args(self, rollback=True, confirm=token, resume=True))
        with self.assertRaisesRegex(rotation.Refused, '--rollback needs --confirm'):
            disconnection.run_from_args(self.adapter(), AbandonTests.args(self, rollback=True))
        self.update(lambda c: c.update(uid='another-uid'))
        with self.assertRaisesRegex(rotation.Refused, 'Cluster identity'):
            self.rollback(token)


class IntentPhaseTests(DisconnectHarness):
    def test_a_phase_of_the_other_operation_is_refused(self):
        token = self.planned()['confirm']
        with ResumeTests.crash(self, 'snapshot', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        intent = rotation.read_intent(self.state)
        rotation.save(self.adapter(), dict(intent, phase='credentials'))
        with self.assertRaisesRegex(rotation.Refused, 'Invalid repository disconnect intent: phase credentials is not one '
                                    'of its phases'):
            rotation.read_intent(self.state)
        rotation.save(self.adapter(), {'version': rotation.VERSION, 'planDigest': rotation.digest({'p': 1}),
                                       'plan': {'p': 1}, 'phase': 'unbind-release', 'completed': {}})
        with self.assertRaisesRegex(rotation.Refused, 'Invalid repository rotation intent: phase unbind-release'):
            rotation.read_intent(self.state)
        rotation.save(self.adapter(), {'version': rotation.VERSION, 'planDigest': rotation.digest([1]), 'plan': [1],
                                       'phase': 'validate', 'completed': {}})
        with self.assertRaisesRegex(rotation.Refused, 'Invalid repository rotation intent'):
            rotation.read_intent(self.state)


class StatusTests(DisconnectHarness):
    def test_the_finished_disconnect_names_the_repository_it_left(self):
        result = self.confirmed()
        summary = rotation.binding_summary(self.state, TARGET)
        newest = summary['rotations'][-1]
        self.assertEqual((newest['planDigest'], newest['disconnected']), (result['planDigest'], TARGET))


class ReviewThreadTests(DisconnectHarness):
    def test_pods_running_again_stop_the_unbind_record_on_resume(self):
        token = self.planned()['confirm']
        with ResumeTests.crash(self, 'unbind-record', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.update(lambda c: c['pods'].update({'ai-sdlc-worker-0': {'metadata': {
            'name': 'ai-sdlc-worker-0', 'labels': {'app': 'ai-sdlc-worker'}}}}))
        with self.assertRaisesRegex(rotation.Refused, 'pod ai-sdlc-worker-0 of ai-sdlc-worker is running'):
            self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(self.unbound_rows(), [], 'nothing is recorded while a Pod runs')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')
        self.update(lambda c: c['pods'].pop('ai-sdlc-worker-0'))
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))

    def test_a_resume_at_done_rechecks_the_cluster_and_the_annotation(self):
        for change, pattern in (
                (lambda c: c['configmaps']['ai-sdlc-authority']['metadata']['annotations'].update(
                    {rotation.BINDING_STATE_ANNOTATION: 'bound'}), 'no longer records the installation unbound'),
                (lambda c: c.update(uid='another-uid'), 'Cluster identity')):
            with self.subTest(pattern=pattern):
                self.setUp()
                token = self.planned()['confirm']
                with patch.object(rotation, 'write_served', side_effect=Crash('done')), self.assertRaises(Crash):
                    self.run_disconnect(confirm=token)
                self.assertEqual(rotation.read_intent(self.state)['phase'], rotation.DONE)
                self.update(change)
                with self.assertRaisesRegex(rotation.Refused, pattern):
                    self.run_disconnect(confirm=token, resume=True)
                self.assertIsNone(rotation.unbound_record(self.state), 'no unbound record was written')
                self.assertIsNotNone(rotation.read_intent(self.state))

    def test_a_resume_at_done_finishes_when_nothing_changed(self):
        token = self.planned()['confirm']
        with patch.object(rotation, 'write_served', side_effect=Crash('done')), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))


class FollowUpTests(DisconnectHarness):
    """#1770: the S6 audits' LOW follow-ups."""

    def rollback(self, token, settled=True):
        return RollbackTests.rollback(self, token, settled)

    def own_unbound_row(self, token):
        intent = rotation.read_intent(self.state)
        return foreign_unbound_row(TARGET, actor=disconnection.ACTOR, reason=disconnection.unbind_reason(intent),
                                   authorityRevision='f' * 64, projectSHA256=intent['plan']['source']['projectSHA256'])

    def annotation(self):
        return self.cluster()['configmaps']['ai-sdlc-authority']['metadata'].get('annotations', {}).get(
            rotation.BINDING_STATE_ANNOTATION)

    def test_a_pod_that_will_not_stop_names_the_rollback(self):
        self.update(lambda c: c.update(stuckPods=['ai-sdlc-worker-0']))
        token = self.planned()['confirm']
        with self.assertRaisesRegex(rotation.Refused, 'is terminating.*resume to check again once they are gone; or '
                                    'return to the bound installation: ./install.sh repository disconnect --rollback '
                                    '--confirm ' + token):
            self.run_disconnect(confirm=token)
        # At unbind-record too (a Pod back on a resume).
        self.update(lambda c: c['pods'].pop('ai-sdlc-worker-0'))
        with ResumeTests.crash(self, 'unbind-record', False), self.assertRaises(Crash):
            self.run_disconnect(confirm=token, resume=True)
        self.update(lambda c: c['pods'].update({'ai-sdlc-relay-0': {'metadata': {
            'name': 'ai-sdlc-relay-0', 'labels': {'app': 'ai-sdlc-relay'}}}}))
        with self.assertRaisesRegex(rotation.Refused, 'pod ai-sdlc-relay-0 of ai-sdlc-relay is running.*--rollback '
                                    '--confirm ' + token):
            self.run_disconnect(confirm=token, resume=True)
        # The positive twin: once the Pod is gone, the resume finishes.
        self.update(lambda c: c['pods'].pop('ai-sdlc-relay-0'))
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))

    def test_the_unbind_attempt_time_is_saved_before_the_migrator_runs(self):
        seen = []
        real = rotation.migrator

        def observed(adapter, operation, payload, **kwargs):
            if operation == 'unbind-repository':
                seen.append((rotation.read_intent(self.state).get('unbindAttemptAt'), self.now[0]))
                self.advance(7)
            return real(adapter, operation, payload, **kwargs)
        self.update(lambda c: c['database'].update(lockCollisions=1))
        self.advance(1000)
        with patch.object(rotation, 'migrator', observed):
            self.assert_unbound(self.confirmed())
        # Each attempt's own time, on disk before its migrator call.
        self.assertEqual(seen, [(1000, 1000), (1000 + 7 + disconnection.UNBIND_RETRY_SECONDS,
                                               1000 + 7 + disconnection.UNBIND_RETRY_SECONDS)])

    def test_a_rollback_waits_until_the_newest_unbind_attempt_settles(self):
        token = busy_at_unbind_record(self)
        attempted = rotation.read_intent(self.state)['unbindAttemptAt']
        before = self.cluster()
        for elapsed in (0, disconnection.UNBIND_SETTLE_SECONDS - 1):
            self.now[0] = attempted + elapsed
            with self.subTest(elapsed=elapsed), self.assertRaisesRegex(
                    rotation.Refused, 'An unbind attempt started %ds ago: its migrator may still commit, so nothing was '
                    'changed' % elapsed):
                self.rollback(token, settled=False)
        # A clock that went back counts as no time elapsed.
        self.now[0] = attempted - 3600
        with self.assertRaisesRegex(rotation.Refused, 'started 0s ago'):
            self.rollback(token, settled=False)
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refused rollback changed the cluster')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')
        # The positive twin: at the settle time it rolls back.
        self.now[0] = attempted + disconnection.UNBIND_SETTLE_SECONDS
        self.assertTrue(self.rollback(token, settled=False)['rolledBack'])

    def test_an_invalid_unbind_attempt_time_refuses(self):
        token = busy_at_unbind_record(self)
        intent = rotation.read_intent(self.state)
        rotation.save(self.adapter(), dict(intent, unbindAttemptAt='soon'))
        with self.assertRaisesRegex(rotation.Refused, 'Invalid unbind attempt time'):
            self.rollback(token)

    def test_the_database_is_read_again_between_the_rollout_and_the_gate(self):
        token = busy_at_unbind_record(self)
        self.assertTrue(self.rollback(token)['rolledBack'])
        log = self.cluster()['log']
        upgrades = [i for i, entry in enumerate(log) if entry[0] == 'helm' and 'upgrade' in entry]
        removal = [i for i, entry in enumerate(log) if entry[0] == 'kubectl' and 'annotate' in entry
                   and rotation.BINDING_STATE_ANNOTATION + '-' in entry]
        inspections = [i for i, entry in enumerate(log) if entry[0] == 'podman' and entry[-1] == 'inspect-repository-binding']
        self.assertTrue([i for i in inspections if upgrades[-1] < i < removal[0]],
                        'no binding inspection between the bound release and the gate')

    def unbound_during_rollout(self, row_of):
        real = rotation.apply_values

        calls = []

        def committed_meanwhile(adapter, values):
            real(adapter, values)
            calls.append(1)
            if len(calls) == 1:  # during the bound rollout only, once
                row = row_of()
                self.update(lambda c: c['database']['connections'].append(row))
        return patch.object(rotation, 'apply_values', committed_meanwhile)

    def test_an_own_unbind_committed_during_the_rollout_keeps_the_gate_and_resumes(self):
        token = busy_at_unbind_record(self)
        row = self.own_unbound_row(token)
        with self.unbound_during_rollout(lambda: row), self.assertRaisesRegex(
                rotation.Refused, 'does not record the installation bound to ' + TARGET + '.* after the rollout .*the '
                'runtime is frozen and scaled down again and stays annotated unbound; finish the disconnect '
                '\\(--resume --confirm ' + token):
            self.rollback(token)
        self.assertEqual(self.annotation(), 'unbound', 'the gate stays closed')
        intent = rotation.read_intent(self.state)
        self.assertEqual(intent['phase'], 'unbind-release')
        self.assertNotIn('unbind-release', intent['completed'])
        # The resume finishes on this disconnect's own record, never a second.
        self.update(lambda c: c['database']['busy'].pop(TARGET))
        result = self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(len(self.unbound_rows()), 1)
        self.assertEqual(result['revision'], 'f' * 64)
        history = rotation.read_state(self.state / rotation.HISTORY / (token + '.json'))
        self.assertIs(history['completed']['unbind-record']['recovered'], True)
        self.assertEqual(self.annotation(), 'unbound')

    def test_a_foreign_unbind_committed_during_the_rollout_is_not_finished(self):
        token = busy_at_unbind_record(self)
        with self.unbound_during_rollout(lambda: foreign_unbound_row(TARGET)), \
                self.assertRaisesRegex(rotation.Refused, 'after the rollout'):
            self.rollback(token)
        self.assertEqual(self.annotation(), 'unbound')
        self.update(lambda c: c['database']['busy'].pop(TARGET))
        with self.assertRaisesRegex(rotation.Refused, 'does not record the installation bound to ' + TARGET):
            self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-release')
        self.assertEqual(self.annotation(), 'unbound')

    def test_a_chart_that_renders_another_policy_keeps_the_gate(self):
        token = busy_at_unbind_record(self)
        real = rotation.apply_values

        def rendered_otherwise(adapter, values):
            real(adapter, values)

            def regrant(cluster):
                document = json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])
                cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'] = json.dumps(dict(document,
                                                                                                    autonomy='L0'))
            self.update(regrant)
        with patch.object(rotation, 'apply_values', rendered_otherwise), \
                self.assertRaisesRegex(rotation.Refused, 'does not hold the departing policy of the snapshot; the '
                                       'installation stays annotated unbound'):
            self.rollback(token)
        self.assertEqual(self.annotation(), 'unbound')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')

    def test_an_annotate_that_does_nothing_is_caught(self):
        token = busy_at_unbind_record(self)
        real = rotation._kubectl

        def silent(adapter, *args, **kwargs):
            if 'annotate' in args and rotation.BINDING_STATE_ANNOTATION + '-' in args:
                return ''
            return real(adapter, *args, **kwargs)
        with patch.object(rotation, '_kubectl', silent), \
                self.assertRaisesRegex(rotation.Refused, 'still records the installation unbound; roll back again'):
            self.rollback(token)
        self.assertIsNotNone(rotation.read_intent(self.state), 'the intent is kept')
        # The positive twin: the same rollback, again, with a working annotate.
        self.assertTrue(self.rollback(token)['rolledBack'])
        self.assertIsNone(self.annotation())

    def test_a_resume_at_done_names_the_way_out_and_it_works(self):
        token = self.planned()['confirm']
        with patch.object(rotation, 'write_served', side_effect=Crash('done')), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['metadata']['annotations'].pop(
            rotation.BINDING_STATE_ANNOTATION))
        with self.assertRaisesRegex(rotation.Refused, 'The database records this disconnect\'s unbind: annotate it again '
                                    '\\(kubectl annotate --overwrite configmap ai-sdlc-authority -n ai-sdlc-runtime '
                                    'ai-sdlc.io/binding-state=unbound\\), then resume \\(--resume --confirm ' + token):
            self.run_disconnect(confirm=token, resume=True)
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['metadata']['annotations'].update(
            {rotation.BINDING_STATE_ANNOTATION: 'unbound'}))
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))


class AuditLowTests(DisconnectHarness):
    """#1772 audit LOWs: L1 (the runtime after the second read), L2 (the
    unbind container's identity, the pinned settle time), L3 (the done-phase
    way out read from the database)."""

    rollback = FollowUpTests.rollback
    own_unbound_row = FollowUpTests.own_unbound_row
    annotation = FollowUpTests.annotation
    unbound_during_rollout = FollowUpTests.unbound_during_rollout

    def assert_frozen_and_scaled_down(self):
        cluster = self.cluster()
        self.assertIs(cluster['release']['runtime'].get('unbound'), True)
        self.assertIs(json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])['freeze'], True)
        for name in rotation.DEPLOYMENTS:
            self.assertEqual(cluster['deployments']['ai-sdlc-' + name]['spec']['replicas'], 0, name)
        self.assertEqual(self.annotation(), 'unbound')

    def test_after_the_second_read_refuses_the_runtime_is_frozen_and_scaled_down_again(self):
        for name, row_of in (('own', lambda: self.own_unbound_row(None)), ('foreign', lambda: foreign_unbound_row(TARGET))):
            with self.subTest(row=name):
                self.setUp()
                token = busy_at_unbind_record(self)
                row = row_of()
                start = len(self.cluster()['log'])
                with self.unbound_during_rollout(lambda: row), self.assertRaisesRegex(
                        rotation.Refused, 'the runtime is frozen and scaled down again'):
                    self.rollback(token)
                self.assert_frozen_and_scaled_down()
                log = self.cluster()['log'][start:]
                upgrades = [i for i, entry in enumerate(log) if entry[0] == 'helm' and 'upgrade' in entry]
                inspections = [i for i, entry in enumerate(log)
                               if entry[0] == 'podman' and entry[-1] == 'inspect-repository-binding']
                # The bound release, then the second read, then the frozen,
                # scaled-down release again; the annotation is never removed.
                self.assertEqual(len(upgrades), 2)
                self.assertTrue(upgrades[0] < inspections[-1] < upgrades[1])
                self.assertFalse([entry for entry in log if entry[0] == 'kubectl' and 'annotate' in entry])
                self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-release')

    def test_a_pod_that_will_not_stop_after_the_second_read_refuses_with_the_resume(self):
        token = busy_at_unbind_record(self)
        row = self.own_unbound_row(token)

        def row_and_pod():
            # The bound runtime started a worker Pod, which will not stop.
            self.update(lambda c: (c['pods'].update({'ai-sdlc-worker-0': {'metadata': {
                'name': 'ai-sdlc-worker-0', 'labels': {'app': 'ai-sdlc-worker'}}}}), c.update(stuckPods=['ai-sdlc-worker-0'])))
            return row
        with self.unbound_during_rollout(row_and_pod), self.assertRaisesRegex(
                rotation.Refused, 'pod ai-sdlc-worker-0 of ai-sdlc-worker is terminating.*finish the disconnect '
                '\\(--resume --confirm ' + token):
            self.rollback(token)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-release')
        self.assertEqual(self.annotation(), 'unbound')

    def test_a_frozen_release_that_renders_an_unfrozen_policy_refuses(self):
        token = busy_at_unbind_record(self)
        row = self.own_unbound_row(token)
        real = rotation.apply_values
        calls = []

        def apply(adapter, values):
            real(adapter, values)
            calls.append(1)
            if len(calls) == 1:
                self.update(lambda c: c['database']['connections'].append(row))
            else:
                def unfreeze(cluster):
                    document = json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])
                    cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'] = json.dumps(
                        dict(document, freeze=False))
                self.update(unfreeze)
        with patch.object(rotation, 'apply_values', apply), \
                self.assertRaisesRegex(rotation.Refused, 'does not hold the frozen policy again; finish the disconnect'):
            self.rollback(token)
        self.assertEqual(self.annotation(), 'unbound')

    def test_an_invalid_report_of_the_work_ending_refuses(self):
        token = busy_at_unbind_record(self)
        row = self.own_unbound_row(token)
        with self.unbound_during_rollout(lambda: row), self.assertRaises(rotation.Refused):
            self.rollback(token)
        self.update(lambda c: c['database']['busy'].pop(TARGET))
        real = rotation.migrator

        def other(adapter, operation, payload, **kwargs):
            report = real(adapter, operation, payload, **kwargs)
            if operation == 'disconnect-repository':
                report = dict(report, repository=HOME)
            return report
        with patch.object(rotation, 'migrator', other), \
                self.assertRaisesRegex(rotation.Refused, 'work since the recovered unbind was not ended'):
            self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')

    def test_work_created_after_a_recovered_unbind_is_ended(self):
        token = busy_at_unbind_record(self)
        row = self.own_unbound_row(token)

        def row_and_work():
            self.update(lambda c: c['database'].setdefault('work', {}).update({TARGET: {
                'workItems': 2, 'executions': 1, 'strandings': 0, 'staleIntents': 0}}))
            return row
        with self.unbound_during_rollout(row_and_work), self.assertRaises(rotation.Refused):
            self.rollback(token)
        self.update(lambda c: c['database']['busy'].pop(TARGET))
        result = self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(result['ended'], {'workItems': 2, 'executions': 1, 'strandings': 0, 'staleIntents': 0})
        connections = self.cluster()['database']['connections']
        self.assertEqual((connections[-1]['state'], connections[-1]['actor']), ('disconnected', disconnection.ACTOR))
        self.assertNotIn(TARGET, self.cluster()['database'].get('work', {}))
        self.assert_unbound(result)

    def test_work_in_flight_after_a_recovered_unbind_refuses_resumably(self):
        token = busy_at_unbind_record(self)
        row = self.own_unbound_row(token)
        with self.unbound_during_rollout(lambda: row), self.assertRaises(rotation.Refused):
            self.rollback(token)
        # busy stays: the disconnect that ends the work refuses.
        with self.assertRaisesRegex(rotation.Refused, 'work in flight again'):
            self.run_disconnect(confirm=token, resume=True)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'unbind-record')
        self.update(lambda c: c['database']['busy'].pop(TARGET))
        self.assert_unbound(self.run_disconnect(confirm=token, resume=True))

    def test_each_attempt_runs_in_its_own_named_labelled_container(self):
        self.update(lambda c: c['database'].update(lockCollisions=1))
        token = self.planned()['confirm']
        self.assert_unbound(self.run_disconnect(confirm=token))
        self.assertEqual(self.cluster().get('containerNames'),
                         ['ai-sdlc-unbind-%s-%d' % (token[:16], n) for n in (1, 2)])
        runs = [entry for entry in self.cluster()['log'] if entry[0] == 'podman' and entry[-1] == 'unbind-repository']
        for entry in runs:
            self.assertEqual(entry[entry.index('--label') + 1], rotation.UNBIND_LABEL + '=' + token[:16])

    def test_a_rollback_refuses_while_an_attempt_container_exists(self):
        token = busy_at_unbind_record(self)
        name = 'ai-sdlc-unbind-%s-1' % token[:16]
        self.update(lambda c: c.update(containers=[{'name': name, 'labels': {rotation.UNBIND_LABEL: token[:16]}}]))
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, 'An unbind attempt container still exists \\(' + name + '\\)'):
            self.rollback(token)
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'nothing was changed')
        # Another plan's container does not block; the twin rolls back.
        self.update(lambda c: c.update(containers=[{'name': 'ai-sdlc-unbind-%s-1' % ('0' * 16),
                                                    'labels': {rotation.UNBIND_LABEL: '0' * 16}}]))
        self.assertTrue(self.rollback(token)['rolledBack'])

    def test_an_unreadable_container_list_refuses(self):
        token = busy_at_unbind_record(self)
        self.update(lambda c: c.update(fail={'podman': 'ps -a'}))
        with self.assertRaisesRegex(rotation.Refused, 'cannot be listed'):
            self.rollback(token)
        self.assertEqual(self.annotation(), 'unbound')

    def test_the_settle_time_covers_the_migrator_timeout_and_a_start_margin(self):
        import re
        source = (Path(__file__).resolve().parents[1] / 'runtime/k8s/components/migrator/cmd/repository_unbind.go').read_text()
        timeout, = re.findall(r'context\.WithTimeout\(context\.Background\(\), (\d+)\*time\.Second\)', source)
        self.assertEqual(int(timeout), disconnection.UNBIND_MIGRATOR_TIMEOUT_SECONDS)
        self.assertGreaterEqual(disconnection.UNBIND_START_MARGIN_SECONDS, 30)
        self.assertEqual(disconnection.UNBIND_SETTLE_SECONDS,
                         int(timeout) + disconnection.UNBIND_START_MARGIN_SECONDS)

    def test_the_migrator_names_only_unbind_containers(self):
        adapter = self.adapter()
        for operation, name in (('unbind-repository', 'other-name'), ('unbind-repository', 'ai-sdlc-unbind-xyz-1'),
                                ('disconnect-repository', 'ai-sdlc-unbind-%s-1' % ('a' * 16))):
            with self.subTest(operation=operation, name=name), \
                    self.assertRaisesRegex(rotation.Refused, 'Invalid migrator container name'):
                rotation.migrator(adapter, operation, {'databaseURL': 'postgresql://x@127.0.0.1:1/d'}, container=name)

    def crashed_at_done_unannotated(self):
        token = self.planned()['confirm']
        with patch.object(rotation, 'write_served', side_effect=Crash('done')), self.assertRaises(Crash):
            self.run_disconnect(confirm=token)
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['metadata']['annotations'].pop(
            rotation.BINDING_STATE_ANNOTATION))
        return token

    def test_the_done_refusal_reads_the_database_before_naming_the_way_out(self):
        token = self.crashed_at_done_unannotated()
        self.update(lambda c: c['database']['connections'].append(connected_row(HOME)))
        with self.assertRaisesRegex(rotation.Refused, 'does not record this disconnect\'s unbind as its newest record '
                                    '.*do not annotate it'):
            self.run_disconnect(confirm=token, resume=True)
        with patch.object(rotation, 'inspect_binding', side_effect=rotation.Refused('unreadable')), \
                self.assertRaisesRegex(rotation.Refused, 'could not be read to tell the way out; do not annotate'):
            self.run_disconnect(confirm=token, resume=True)
        self.assertIsNone(rotation.unbound_record(self.state))


if __name__ == '__main__':
    unittest.main()
