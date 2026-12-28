"""The audited repository rotation's restore path (issue #1644, epic #1639):
rotate --restore back to the recorded home, and its refusals. Split from
test_install_repository_rotate.py (#1757 S8b) so the installer unit shards
keep their headroom; it shares that module's stubbed cluster harness."""
import base64
import contextlib
import io
import json
from pathlib import Path
import sys
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import install
import install_repository_rotate as rotation
import project_install

sys.path.insert(0, str(Path(__file__).resolve().parent / 'evaluation'))
import eval_repos  # noqa: E402,F401
# Test classes by module only: a class imported by name would run twice.
import test_install_repository_rotate as rotate_tests  # noqa: E402
from test_install_repository_rotate import (  # noqa: E402
    Crash,
    RestoreHelpers,
    HOME,
    HOME_MANIFEST,
    HOME_MANIFEST_JSON,
    RotationHarness as RotationTestCase,
    SECOND,
    TARGET,
    UID,
    intake_config,
    local_home,
    policy,
    text_sha)


class RestoreTests(RestoreHelpers, RotationTestCase):
    """rotate --restore (issue #1644): A -> B -> A returns to the recorded home
    binding byte for byte, and disconnects the departing repository."""

    def home_binding(self):
        cluster = self.cluster()
        policy_json = cluster['configmaps']['ai-sdlc-authority']['data']['policy.json']
        intake = cluster['configmaps']['ai-sdlc-intake']['data']['config.json']
        project = cluster['release']['project']['manifestJSON']
        return {'policy': text_sha(policy_json), 'intake': text_sha(intake),
                'configMap': rotation.project_config_name(text_sha(project))}

    def assert_restore_refused(self, pattern):
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.restored()
        after = self.cluster()
        for document in (before, after):
            document['log'] = []
        self.assertEqual(after, before, 'a refused restore changed the cluster')
        self.assertIsNone(rotation.read_intent(self.state), 'a refused restore left an intent')

    def assert_home_restored(self, home, result):
        self.assertEqual(self.home_binding(), home, 'policy sha, intake digest and project ConfigMap name are back')
        cluster = self.cluster()
        live = json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])
        self.assertEqual(live['repository'], HOME)
        self.assertEqual(cluster['configmaps']['ai-sdlc-authority']['metadata']['annotations'][rotation.SERVED_ANNOTATION],
                         HOME)
        self.assertIs(cluster['release']['runtime']['intakePaused'], False, 'intake resumed')
        for name in rotation.CREDENTIALS:
            stored = json.loads(base64.b64decode(cluster['secrets'][name]['data']['credential.json']))
            self.assertEqual((stored['repository'], stored['actorID']), (HOME, 7))
        self.assertEqual(result['target'], HOME)
        self.assertEqual(result['restored'], {'policySHA256': home['policy'], 'intakeSHA256': home['intake'],
                                              'projectConfigMap': home['configMap']})
        self.assertEqual(result['home'], {'intakeCursor': 'resumed', 'strandingsCleared': True})
        self.assertEqual(rotation.served_repository(self.state), HOME)
        self.assertIsNone(rotation.read_intent(self.state))

    def test_a_to_b_to_a_restores_the_home_binding_and_ends_b(self):
        home = self.home_binding()
        self.assert_rotated(self.confirmed())
        self.assertEqual(rotation.served_repository(self.state), TARGET)
        self.assertNotEqual(self.home_binding(), home)
        self.update(lambda c: c['database'].setdefault('work', {}).update(
            {TARGET: {'workItems': 2, 'executions': 1, 'strandings': 1, 'staleIntents': 0}}))
        plan = self.restore_plan()['plan']
        self.assertEqual(plan['phases'], list(rotation.PHASES))
        self.assertEqual((plan['source']['repository'], plan['target'], plan['restore']['projectConfigMap']),
                         (TARGET, HOME, home['configMap']))
        result = self.restored()
        self.assert_home_restored(home, result)
        # B's work is terminal and its disconnect recorded after A's connection.
        self.assertEqual(result['disconnected'], {'repository': TARGET, 'workItems': 2, 'executions': 1, 'strandings': 1,
                                                  'staleIntents': 0})
        database = self.cluster()['database']
        self.assertEqual(database['terminal'], [TARGET])
        self.assertEqual([(row['repository'], row['state']) for row in database['connections']],
                         [(TARGET, 'connected'), (HOME, 'connected'), (TARGET, 'disconnected')])
        self.assert_no_sentinel()

    def test_the_home_binding_survives_a_second_round_trip(self):
        home = self.home_binding()
        self.confirmed()
        self.restored()
        self.confirmed()
        self.assert_home_restored(home, self.restored())

    def test_rotating_between_evaluation_repositories_disconnects_the_departing_one(self):
        self.confirmed()
        self.push[SECOND] = True
        second = self.root / 'go-b.project.json'
        second.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), SECOND)))
        result = self.confirmed(target=SECOND, manifest=second)
        self.assertEqual(result['disconnected']['repository'], TARGET)
        home = self.home_binding()
        self.assertNotEqual(home['policy'], text_sha(json.dumps(policy(HOME), sort_keys=True)))
        result = self.restored()
        self.assertEqual(result['disconnected']['repository'], SECOND)
        self.assertEqual(self.cluster()['database']['terminal'], [TARGET, SECOND])

    def test_the_restore_plan_is_deterministic_and_read_only(self):
        self.confirmed()
        before = self.cluster()
        first, second = self.restore_plan(), self.restore_plan()
        self.assertEqual(json.dumps(first, sort_keys=True), json.dumps(second, sort_keys=True))
        after = self.cluster()
        self.assertEqual({k: v for k, v in after.items() if k != 'log'}, {k: v for k, v in before.items() if k != 'log'})
        self.assertFalse(rotation.restore_manifest_path(self.state, HOME).exists(), 'the plan writes no manifest')

    # --- refusals in the plan ----------------------------------------------------

    def test_restore_while_serving_home(self):
        self.assert_restore_refused('already serves ' + HOME)

    def test_restore_without_a_recorded_binding(self):
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['data'].update(
            {'policy.json': json.dumps(policy(TARGET), sort_keys=True)}))
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': HOME})
        self.assert_restore_refused('No recorded binding of the home repository')

    def test_a_tampered_binding(self):
        self.confirmed()
        path = rotation.binding_path(self.state, HOME)
        binding = rotation.read_state(path)
        binding['intake']['configJSON'] = intake_config(HOME).replace('main', 'trunk')
        rotation.write_state(path, binding)
        self.assert_restore_refused('does not match the rotation that recorded it')

    def test_an_incomplete_binding(self):
        self.confirmed()
        path = rotation.binding_path(self.state, HOME)
        binding = rotation.read_state(path)
        binding['project'] = {'manifestSHA256': '', 'manifestJSON': ''}
        rotation.write_state(path, binding)
        # Re-point the archived intent at the edited binding: only the
        # completeness check is left to refuse it.
        for record in (self.state / rotation.HISTORY).glob('*.json'):
            intent = rotation.read_state(record)
            intent['completed']['snapshot']['sha256'] = rotation.digest(binding)
            rotation.write_state(record, intent)
        self.assert_restore_refused('incomplete; it cannot be restored byte for byte')

    def test_another_configuration(self):
        self.confirmed()
        self.config = local_home(autonomy='review-only')
        self.assert_restore_refused('configuration and installer arguments the installation left home with')

    def test_other_installer_arguments(self):
        self.confirmed()
        with self.assertRaisesRegex(rotation.Refused, 'configuration and installer arguments'):
            self.run_rotation(adapter=self.adapter(extra=('--timeout', '5m')), target=None, manifest=None, restore=True,
                              show_plan=True)

    def test_other_keys(self):
        self.confirmed()

        def rekey(cluster):
            live = json.loads(cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'])
            live['keys'] = list(reversed(live['keys'])) if isinstance(live['keys'], list) else dict(live['keys'], extra='x')
            cluster['configmaps']['ai-sdlc-authority']['data']['policy.json'] = json.dumps(live, sort_keys=True)
        self.update(rekey)
        self.assert_restore_refused(r'installed keys differ from the recorded home binding')

    def test_another_intake_prediction(self):
        self.confirmed()
        original = install.intake_config_json
        with patch.object(install, 'intake_config_json', lambda repository_, actor: original(repository_, actor)[:-1] + ' }'):
            self.assert_restore_refused('would not reproduce the home intake configuration')

    def test_restore_takes_no_target_or_manifest(self):
        self.confirmed()
        for kwargs in ({'target': HOME, 'manifest': None}, {'target': None, 'manifest': HOME_MANIFEST},
                       {'target': HOME, 'manifest': HOME_MANIFEST}):
            with self.subTest(**{k: str(v) for k, v in kwargs.items()}):
                with self.assertRaisesRegex(rotation.Refused, '--restore takes no --to and no --project-manifest'):
                    self.run_rotation(restore=True, show_plan=True, **kwargs)

    def test_the_front_door_combinations(self):
        parser = __import__('argparse').ArgumentParser()
        rotation.add_arguments(parser)
        with contextlib.redirect_stderr(io.StringIO()):
            for argv in ([], ['--to', TARGET, '--restore']):
                with self.subTest(argv=argv), self.assertRaises(SystemExit):
                    parser.parse_args(argv)
        with self.assertRaisesRegex(rotation.Refused, '--restore takes no --project-manifest'):
            rotation.run_from_args(self.adapter(), parser.parse_args(['--restore', '--project-manifest', 'x.json']))
        with self.assertRaisesRegex(rotation.Refused, '--to needs --project-manifest'):
            rotation.run_from_args(self.adapter(), parser.parse_args(['--to', TARGET]))

    def test_a_resume_must_keep_the_restore(self):
        self.confirmed()
        token = self.restore_plan()['confirm']
        with rotate_tests.ResumeTests.crash_at(self, 'drain', False):
            with self.assertRaises(Crash):
                self.run_rotation(target=None, manifest=None, restore=True, confirm=token)
        for kwargs in ({}, {'target': HOME, 'manifest': rotation.restore_manifest_path(self.state, HOME)}):
            # A plain --to home naming the restore's own manifest is not the restore.
            with self.subTest(**{k: str(v) for k, v in kwargs.items()}), \
                    self.assertRaisesRegex(rotation.Refused, 'same inputs as its plan'):
                self.run_rotation(resume=True, confirm=token, **kwargs)
        self.assertEqual(self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)['target'],
                         HOME)

    def test_a_binding_changed_during_the_restore_is_refused(self):
        self.confirmed()
        token = self.restore_plan()['confirm']
        with rotate_tests.ResumeTests.crash_at(self, 'drain', False), self.assertRaises(Crash):
            self.run_rotation(target=None, manifest=None, restore=True, confirm=token)
        path = rotation.binding_path(self.state, HOME)
        binding = rotation.read_state(path)
        binding['release']['intakePaused'] = True
        rotation.write_state(path, binding)
        with self.assertRaisesRegex(rotation.Refused, 'recorded home binding changed since the plan'):
            self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertEqual(json.loads(self.cluster()['configmaps']['ai-sdlc-authority']['data']['policy.json'])['repository'],
                         TARGET, 'nothing was upgraded')

    # --- refusals before Helm (phase 4) ------------------------------------------

    def assert_refused_before_helm(self, pattern):
        self.confirmed()
        away = self.cluster()['configmaps']
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.restored()
        self.assertEqual(self.cluster()['configmaps'], away, 'nothing was upgraded')
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'identities' if 'policy' in pattern else 'upgrade')

    def test_a_policy_that_is_not_byte_identical_is_refused_before_helm(self):
        self.policy_json = lambda policy_: json.dumps(policy_, sort_keys=True, indent=1)
        self.assert_refused_before_helm('restored authority policy is not byte-identical')

    def test_an_intake_configuration_that_is_not_byte_identical_is_refused_before_helm(self):
        self.intake_json = lambda repository_: intake_config(repository_) + '\n'
        self.assert_refused_before_helm('restored intake configuration is not byte-identical')

    def test_a_project_manifest_that_is_not_byte_identical_is_refused_before_helm(self):
        # Another compiled manifest changes the policy's projectSHA256 first.
        self.compile = lambda manifest: json.dumps(manifest, sort_keys=True)
        self.assert_refused_before_helm('restored authority policy is not byte-identical')

    def test_release_values_that_differ_from_the_policy_are_refused_before_helm(self):
        # Defence in depth: the policy is the recorded one, the values not.
        def tamper(values):
            values['project']['manifestJSON'] = values['project']['manifestJSON'] + ' '
        self.tamper_values = tamper
        self.assert_refused_before_helm('restored project manifest is not byte-identical')

    def test_the_release_check_rejects_missing_values(self):
        self.confirmed()
        token = self.restore_plan()['confirm']
        seen = {}

        def capture(document_path, digest):
            seen['gate'] = rotation.Rotation(self.state, rotation.read_intent(self.state))
            raise Crash('installer')
        with self.assertRaises(Crash):
            self.run_rotation(adapter=self.adapter(install=capture), target=None, manifest=None, restore=True,
                              confirm=token)
        for values in ({}, {'intake': {'configJSON': None}, 'project': {'manifestJSON': HOME_MANIFEST_JSON}},
                       {'intake': {'configJSON': intake_config(HOME)}}):
            with self.subTest(values=values), self.assertRaisesRegex(rotation.Refused, 'not byte-identical'):
                seen['gate'].release(values)
        values = {'intake': {'configJSON': intake_config(HOME)}, 'project': {'manifestJSON': HOME_MANIFEST_JSON}}
        seen['gate'].release(values)
        self.assertIs(values['runtime']['intakePaused'], True)

    # --- the verify phase ----------------------------------------------------------

    def test_a_runtime_that_does_not_serve_the_binding_is_refused(self):
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['verify']

        def drifted(adapter, intent, context):
            self.update(lambda c: c['configmaps']['ai-sdlc-intake']['data'].update({'config.json': intake_config(SECOND)}))
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'verify': drifted}), \
                self.assertRaisesRegex(rotation.Refused, 'does not serve the recorded home binding byte for byte'):
            self.restored()

    def test_a_missing_project_config_map_is_refused(self):
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['verify']
        name = self.home_binding()['configMap']

        def gone(adapter, intent, context):
            self.update(lambda c: c['configmaps'].pop(intent['plan']['restore']['projectConfigMap']))
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'verify': gone}), \
                self.assertRaisesRegex(rotation.Refused, 'does not serve the recorded home binding'):
            self.restored()
        self.assertTrue(name)

    def test_a_missing_home_cursor_is_refused_in_the_plan(self):
        self.confirmed()
        self.update(lambda c: c['database'].update(cursors={}))
        self.assert_restore_refused('intake cursor for the restored configuration is missing')

    def test_a_cursor_lost_during_the_restore_keeps_intake_paused(self):
        # Checked again before intake resumes: a rescan from the start could
        # admit old issues again.
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['verify']

        def lost(adapter, intent, context):
            self.update(lambda c: c['database'].update(cursors={}))
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'verify': lost}), \
                self.assertRaisesRegex(rotation.Refused, 'intake cursor for the restored configuration is missing'):
            self.restored()
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'verify')
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], True, 'intake stays paused')
        self.assertEqual(json.loads(self.cluster()['configmaps']['ai-sdlc-authority']['data']['policy.json'])['repository'],
                         HOME)

    def test_configuration_strandings_must_clear(self):
        self.confirmed()
        # The cursor checks of the two plans (--plan, --confirm) and before
        # intake resumes read the first three observations; verify then
        # polls the rest.
        self.update(lambda c: c['database'].update(stranded={HOME: [{}, {}, {}, {'authority': 2, 'retried': 1}, {'intake': 1},
                                                                   {'retried': 4}]}))
        sleeps, now = [], [0]
        context = {'sleep': lambda seconds: (sleeps.append(seconds), now.__setitem__(0, now[0] + seconds)),
                   'clock': lambda: now[0]}
        result = self.restored(context=context)
        self.assertEqual(result['home'], {'intakeCursor': 'resumed', 'strandingsCleared': True})
        self.assertEqual(sleeps, [rotation.STRANDING_POLL_SECONDS] * 2, 'a retried stranding is not a configuration one')

    def test_strandings_that_do_not_clear_stop_the_restore_resumably(self):
        self.confirmed()
        self.update(lambda c: c['database'].update(stranded={HOME: [{'authority': 2}]}))
        now = [0]
        context = {'sleep': lambda seconds: now.__setitem__(0, now[0] + seconds), 'clock': lambda: now[0],
                   'strandingSeconds': 30}
        with self.assertRaisesRegex(rotation.Refused, r'still has stranded publications after the restore \(authority 2\)'):
            self.restored(context=context)
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'verify')
        self.update(lambda c: c['database'].update(stranded={HOME: [{}]}))
        token = rotation.read_intent(self.state)['planDigest']
        result = self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertEqual(result['home'], {'intakeCursor': 'resumed', 'strandingsCleared': True})

    # --- the disconnect phase --------------------------------------------------------

    def test_a_departing_repository_still_served_is_not_disconnected(self):
        self.confirmed()
        self.update(lambda c: c['database'].update(dropConnections=True))
        with self.assertRaisesRegex(rotation.Refused, 'still the one the installation serves'):
            self.restored()
        self.assertEqual(rotation.read_intent(self.state)['phase'], 'disconnect')
        self.assertNotIn('terminal', self.cluster()['database'])

    def test_work_in_flight_again_stops_the_disconnect_resumably(self):
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['disconnect']
        busy = {'done': False}

        def busy_again(adapter, intent, context):
            if not busy['done']:
                busy['done'] = True
                self.update(lambda c: c['database']['busy'].update({TARGET: {'executions': 1}}))
            return original(adapter, intent, context)
        token = self.restore_plan()['confirm']
        with patch.dict(rotation.PHASE_FUNCTIONS, {'disconnect': busy_again}):
            with self.assertRaisesRegex(rotation.Refused, 'work in flight again'):
                self.run_rotation(target=None, manifest=None, restore=True, confirm=token)
            self.update(lambda c: c['database']['busy'].pop(TARGET))
            result = self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertEqual(result['disconnected']['repository'], TARGET)

    def test_a_disconnect_report_of_another_repository_is_refused(self):
        self.confirmed()
        original = rotation.migrator

        def lying(adapter, operation, payload):
            report = original(adapter, operation, payload)
            return dict(report, repository=SECOND) if operation == 'disconnect-repository' else report
        with patch.object(rotation, 'migrator', lying), \
                self.assertRaisesRegex(rotation.Refused, 'disconnect was not recorded'):
            self.restored()

    def test_a_departing_binding_changed_since_the_snapshot_is_refused(self):
        self.confirmed()
        original = rotation.PHASE_FUNCTIONS['disconnect']

        def tampered(adapter, intent, context):
            path = Path(intent['completed']['snapshot']['path'])
            binding = rotation.read_state(path)
            binding['intake']['configJSON'] = intake_config(SECOND)
            rotation.write_state(path, binding)
            return original(adapter, intent, context)
        with patch.dict(rotation.PHASE_FUNCTIONS, {'disconnect': tampered}), \
                self.assertRaisesRegex(rotation.Refused, 'recorded binding changed since phase 1'):
            self.restored()

    def test_the_home_repository_is_never_disconnected(self):
        intent = {'plan': {'source': {'repository': HOME}, 'home': HOME}}
        with self.assertRaisesRegex(rotation.Refused, 'home repository is never disconnected'):
            rotation.phase_disconnect(self.adapter(), intent, {})

    def test_resume_after_a_crash_at_each_restore_phase(self):
        for phase in rotation.PHASES:
            if phase == 'upgrade':
                continue
            for after in (False, True):
                with self.subTest(phase=phase, after=after):
                    self.setUp()
                    home = self.home_binding()
                    self.confirmed()
                    token = self.restore_plan()['confirm']
                    with rotate_tests.ResumeTests.crash_at(self, phase, after):
                        with self.assertRaises(Crash):
                            self.run_rotation(target=None, manifest=None, restore=True, confirm=token)
                        result = self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
                    self.assert_home_restored(home, result)
                    # A disconnect re-run on resume ends nothing more (idempotent).
                    self.assertEqual(set(self.cluster()['database']['terminal']), {TARGET})
                    self.assert_no_sentinel()

    # --- status and the early refusal ------------------------------------------------

    def test_status_shows_the_bound_repository_and_its_history(self):
        status = rotation.repository_status(self.adapter())
        self.assertEqual((status['served'], status['home'], status['rotations'], status['interrupted']),
                         (HOME, None, [], None))
        self.assertEqual(status['intakeCursor'], {'present': True, 'hasWatermark': True})
        self.confirmed()
        self.restored()
        status = rotation.repository_status(self.adapter())
        self.assertEqual(status['version'], rotation.STATUS_VERSION)
        self.assertEqual((status['served'], status['home'], status['servedAnnotation']), (HOME, HOME, HOME))
        self.assertEqual([(r['source'], r['target'], r['restore'], r['disconnected']) for r in status['rotations']],
                         [(HOME, TARGET, False, None), (TARGET, HOME, True, TARGET)])
        self.assertTrue(all(r['startedAt'] and r['finishedAt'] for r in status['rotations']))
        self.assertEqual([(c['repository'], c['state']) for c in status['connections']],
                         [(TARGET, 'disconnected'), (HOME, 'connected'), (TARGET, 'connected')])
        self.assertEqual(status['policySHA256'], self.home_binding()['policy'])
        self.assertEqual(rotation.binding_summary(self.state, HOME)['rotations'], status['rotations'])
        self.assert_no_sentinel()

    def test_status_reports_an_interrupted_rotation(self):
        token = self.planned()['confirm']
        with rotate_tests.ResumeTests.crash_at(self, 'drain', False), self.assertRaises(Crash):
            self.run_rotation(confirm=token)
        summary = rotation.binding_summary(self.state)
        self.assertEqual(summary['interrupted'], {'planDigest': token, 'phase': 'drain', 'source': HOME, 'target': TARGET,
                                                  'restore': False})

    def test_an_installer_run_for_another_repository_is_refused_early(self):
        self.confirmed()
        with self.assertRaisesRegex(rotation.Refused, r'serves ' + TARGET + r' .*not ' + HOME
                                    + r'; return home with \./install\.sh repository rotate --restore'):
            rotation.refuse_other_repository(self.state, HOME)
        with self.assertRaisesRegex(rotation.Refused, r'rotate it with \./install\.sh repository rotate'):
            rotation.refuse_other_repository(self.state, SECOND)
        rotation.refuse_other_repository(self.state, TARGET)
        rotation.refuse_other_repository(self.state, None)
        with contextlib.ExitStack() as stack, self.assertRaisesRegex(rotation.Refused, 'return home'):
            rotation.local_gate(self.state, SimpleNamespace(command='local', repository=HOME), stack)
        self.restored()
        rotation.refuse_other_repository(self.state, HOME)

    def test_a_recreated_cluster_ignores_the_served_record(self):
        # The eval kit's recreate deletes the cluster and its ownership
        # record; the served record of the old cluster must not lock the
        # home repository out of the new one.
        self.confirmed()
        self.assertEqual(rotation.served_repository(self.state), TARGET)
        (self.state / 'ownership.json').unlink()
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            rotation.refuse_other_repository(self.state, HOME)
            with contextlib.ExitStack() as stack:
                rotation.local_gate(self.state, SimpleNamespace(command='local', repository=HOME), stack)
        self.assertIn('ignoring the served repository record of a previous cluster (UID ' + UID, stderr.getvalue())
        self.assertIsNone(rotation.served_repository(self.state))
        # The recreated cluster's own ownership record (another UID).
        (self.state / 'ownership.json').write_text(json.dumps({'cluster': 'rot', 'provider': 'podman',
                                                               'clusterUID': 'cluster-uid-2'}))
        with contextlib.redirect_stderr(io.StringIO()):
            rotation.refuse_other_repository(self.state, HOME)
        self.assertIsNone(rotation.served_repository(self.state))
        # The same cluster again: the record applies.
        (self.state / 'ownership.json').write_text(json.dumps({'cluster': 'rot', 'provider': 'podman', 'clusterUID': UID}))
        with self.assertRaisesRegex(rotation.Refused, 'return home'):
            rotation.refuse_other_repository(self.state, HOME)
        record = rotation.read_state(self.state / rotation.SERVED)
        self.assertEqual(record['clusterUID'], UID)

    def test_an_openshift_ownership_record_binds_the_served_record(self):
        import openshift_install
        self.assertEqual(rotation.OWNERSHIP_MARKERS, ('ownership.json', openshift_install.MARKER))
        self.confirmed()
        (self.state / 'ownership.json').unlink()
        (self.state / openshift_install.MARKER).write_text(json.dumps({'clusterUID': UID}))
        self.assertEqual(rotation.served_repository(self.state), TARGET)

    def resume_pre_1644_intent(self, shape):
        # An intent written by #1643 interrupted before verify of an
        # eval -> eval rotation still disconnects.
        self.confirmed()
        self.push[SECOND] = True
        second = self.root / 'go-b.project.json'
        second.write_text(json.dumps(eval_repos.fill(eval_repos.load_template('go'), SECOND)))
        token = self.planned(target=SECOND, manifest=second)['confirm']
        with rotate_tests.ResumeTests.crash_at(self, 'disconnect', False), self.assertRaises(Crash):
            self.run_rotation(target=SECOND, manifest=second, confirm=token)
        intent = rotation.read_intent(self.state)
        shape(intent['plan'])
        intent['phase'] = 'verify'
        old, intent['planDigest'] = intent['planDigest'], rotation.digest(intent['plan'])
        rotation.write_state(self.state / rotation.INTENT, intent)
        # (Re-digesting the edited plan: the annotation phase 5 wrote names it.)
        annotations = self.cluster()['configmaps']['ai-sdlc-authority']['metadata']['annotations']
        self.assertEqual(annotations[rotation.ROTATION_ANNOTATION], old)
        self.update(lambda c: c['configmaps']['ai-sdlc-authority']['metadata']['annotations'].update(
            {rotation.ROTATION_ANNOTATION: intent['planDigest']}))
        result = self.run_rotation(target=SECOND, manifest=second, resume=True, confirm=intent['planDigest'])
        self.assertEqual(result['disconnected']['repository'], TARGET)
        self.assertEqual(result['target'], SECOND)

    def test_a_pre_1644_intent_without_phases_resumes_with_the_disconnect(self):
        self.resume_pre_1644_intent(lambda plan: (plan.pop('phases'), plan.pop('restore')))

    def test_a_1678_intent_naming_its_seven_phases_resumes_with_the_disconnect(self):
        # The exact shape #1678's plan() wrote: 'phases': list(PHASES) with
        # the seven pre-#1644 phases (equal to FROM_HOME_PHASES), no restore.
        def shape(plan):
            plan.pop('restore')
            plan['phases'] = ['validate', 'snapshot', 'drain', 'credentials', 'identities', 'upgrade', 'verify']
        self.resume_pre_1644_intent(shape)

    def test_pre_1644_plans_are_recognized_only_where_they_lack_the_disconnect(self):
        seven = list(rotation.PRE_1644_PHASES)
        self.assertEqual(tuple(seven), rotation.FROM_HOME_PHASES)
        away = {'home': HOME, 'source': {'repository': TARGET}}
        at_home = {'home': HOME, 'source': {'repository': HOME}}
        self.assertTrue(rotation.pre_1644_plan(dict(away, phases=seven)))
        self.assertTrue(rotation.pre_1644_plan(dict(away)))
        self.assertTrue(rotation.pre_1644_plan(dict(at_home)))
        self.assertEqual(rotation.intent_phases({'plan': dict(away, phases=seven)}), rotation.PHASES)
        self.assertEqual(rotation.intent_phases({'plan': dict(at_home, phases=seven)}), rotation.FROM_HOME_PHASES)
        # A current plan from home, a current eval plan and a restore keep their phases.
        self.assertFalse(rotation.pre_1644_plan(dict(at_home, phases=seven, restore=None)))
        self.assertFalse(rotation.pre_1644_plan(dict(away, phases=list(rotation.PHASES), restore=None)))
        self.assertFalse(rotation.pre_1644_plan(dict(away, phases=seven, restore={'home': HOME})))
        self.assertEqual(rotation.intent_phases({'plan': dict(away, phases=seven, restore={'home': HOME})}),
                         rotation.FROM_HOME_PHASES)
        with self.assertRaisesRegex(rotation.Refused, 'Unsupported rotation intent'):
            rotation.intent_phases({'plan': dict(away, restore={'home': HOME})})

    def test_a_rotation_and_an_evaluation_run_exclude_each_other(self):
        import kit
        plan = {'stateRoot': str(self.state.parent), 'config': {'cluster': {'name': self.state.name}}}
        with kit.ClusterLock(plan):
            self.assert_refused(r'An evaluation run \(\./install\.sh eval\) of this cluster is running')
        with rotation.evaluation_exclusion(self.state), self.assertRaisesRegex(kit.KitError, 'another evaluation holds'):
            with kit.ClusterLock(plan):
                pass
        self.assertEqual(rotation.EVALUATION_LOCK, Path(kit.ClusterLock(plan).path).name)
        # The installer run the kit starts (WRITES) does not take it.
        with kit.ClusterLock(plan), contextlib.ExitStack() as stack:
            rotation.local_gate(self.state, SimpleNamespace(command='local', repository=HOME), stack)

    def test_a_cursor_lost_after_intake_resumed_pauses_it_again(self):
        self.confirmed()
        original = rotation.inspect_binding
        calls = {'verify': False, 'n': 0}

        def lossy(adapter, repository_, intake_json):
            if calls['verify']:
                calls['n'] += 1
                if calls['n'] == 2:  # after the pre-resume check, once intake runs
                    self.update(lambda c: c['database'].update(cursors={}))
            return original(adapter, repository_, intake_json)
        verify = rotation.PHASE_FUNCTIONS['verify']

        def flagged(adapter, intent, context):
            calls['verify'] = True
            return verify(adapter, intent, context)
        with patch.object(rotation, 'inspect_binding', lossy), patch.dict(rotation.PHASE_FUNCTIONS, {'verify': flagged}), \
                self.assertRaisesRegex(rotation.Refused, 'intake stays paused'):
            self.restored()
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], True, 'paused again')
        token = rotation.read_intent(self.state)['planDigest']
        # A crash between resuming intake and pausing it again: the resumed
        # verify's first check pauses it.
        self.update(lambda c: c['release']['runtime'].update(intakePaused=False))
        with self.assertRaisesRegex(rotation.Refused, 'intake stays paused'):
            self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], True)
        self.update(lambda c: c['database'].update(cursors={HOME: [rotation.text_digest(intake_config(HOME))]}))
        result = self.run_rotation(target=None, manifest=None, restore=True, resume=True, confirm=token)
        self.assertIs(self.cluster()['release']['runtime']['intakePaused'], False)
        self.assertEqual(result['home'], {'intakeCursor': 'resumed', 'strandingsCleared': True})

    def test_a_manifest_too_large_for_the_state_copy_is_refused_in_the_plan(self):
        compact = len(self.manifest.read_bytes())
        rendered = len(json.dumps(json.loads(self.manifest.read_text()), sort_keys=True, indent=2).encode()) + 1
        self.assertLess(compact + 10, rendered + 64)
        import project_install
        with patch.object(project_install, 'MAX_BYTES', compact + 10):
            self.assert_refused('too large for the installer state copy')

    def test_an_invalid_served_record_is_refused(self):
        for record in ({'version': 'x', 'repository': HOME},
                       # Unbound to a cluster (no clusterUID): refused, never trusted.
                       {'version': rotation.SERVED_VERSION, 'repository': TARGET, 'planDigest': 'a' * 64},
                       {'version': rotation.SERVED_VERSION, 'repository': TARGET, 'planDigest': 'a' * 64,
                        'clusterUID': 7}):
            with self.subTest(record=record):
                rotation.write_state(self.state / rotation.SERVED, record)
                with self.assertRaisesRegex(rotation.Refused, 'Invalid served repository record'):
                    rotation.refuse_other_repository(self.state, HOME)


if __name__ == '__main__':
    unittest.main()
