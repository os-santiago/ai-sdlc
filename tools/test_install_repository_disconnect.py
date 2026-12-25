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
        self.context = {'sleep': self.advance, 'clock': lambda: self.now[0], 'podSeconds': 30}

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
        newest = cluster['database']['connections'][-1]
        self.assertEqual((newest['state'], newest['repository']), ('unbound', repository_))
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
        self.assert_unbound(self.confirmed(end_home_work=True), HOME)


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
        defaults = dict(abandon=False, plan=False, confirm=None, resume=False, park_awaiting_merge=False,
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
                self.assertRaisesRegex(rotation.Refused, 'only for the installer run'):
            rotation.local_gate(self.state, args)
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
                                          '--park-awaiting-merge', '--drain-timeout']))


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

    def test_every_call_of_a_disconnect_and_an_abandon_is_granted_to_the_installer(self):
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


if __name__ == '__main__':
    unittest.main()
