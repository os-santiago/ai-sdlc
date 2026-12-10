"""Storage class options of the installer (docs/operations/storage.md, #1141 O8)."""
import json
from pathlib import Path
import subprocess
import sys
import unittest
from types import SimpleNamespace
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import dependency_cache_auto_install as cache_auto  # noqa: E402
import dependency_overlay_install as overlay  # noqa: E402
import install as installer  # noqa: E402
import storage_options  # noqa: E402
import tekton_ci_install as tekton  # noqa: E402
import vulnerability_intake as intake_cli  # noqa: E402
import vulnerability_intake_install as intake  # noqa: E402
import tekton_ci_run as runner  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
FIXTURE = ROOT / 'runtime/k8s/internal/tektontasks/testdata/workspace-storage-class.json'
OPENSHIFT = ['--platform', 'openshift', '--kubeconfig', 'k', '--context', 'admin']


def args(**kw):
    return SimpleNamespace(**dict({'command': 'local', 'platform': 'openshift', 'storage_class': None,
                                   'shared_storage_class': None}, **kw))


def completed(stdout=''):
    return subprocess.CompletedProcess([], 0, stdout, '')


class StorageOptionTests(unittest.TestCase):
    def test_without_options_nothing_changes(self):
        self.assertIsNone(storage_options.validate(args()))
        self.assertEqual(storage_options.chart_values(args()), {})
        self.assertEqual(storage_options.report(args()), {})
        self.assertIsNone(storage_options.shared_class(args()))
        self.assertEqual(storage_options.shared_class(args(), kind_shared=True), 'ai-sdlc-shared')

    def test_options_are_validated_and_scoped(self):
        for bad in (args(storage_class='Gp3'), args(storage_class='a/b'), args(storage_class=''),
                    args(shared_storage_class='-cephfs'), args(command='status', storage_class='gp3-csi'),
                    args(platform='kind', shared_storage_class='cephfs'), args(platform='konflux', storage_class='gp3-csi')):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                storage_options.validate(bad)
        storage_options.validate(args(platform='kind', command='plan', storage_class='standard'))
        storage_options.validate(args(storage_class='gp3-csi', shared_storage_class='ocs-storagecluster-cephfs'))

    def test_values_and_report(self):
        both = args(storage_class='gp3-csi', shared_storage_class='cephfs')
        self.assertEqual(storage_options.chart_values(both), {'storage': {'storageClass': 'gp3-csi'}})
        self.assertEqual(storage_options.shared_class(both, kind_shared=True), 'cephfs')
        self.assertEqual(storage_options.report(both)['storage']['sharedClaims'],
                         {'storageClass': 'cephfs', 'accessMode': 'ReadWriteMany'})
        self.assertEqual(storage_options.report(args(storage_class='gp3-csi'))['storage']['sharedClaims'],
                         {'storageClass': 'gp3-csi', 'accessMode': 'ReadWriteOnce'})

    def test_dependency_claims_follow_the_shared_class(self):
        for module, options in ((overlay, {'storageSize': '2Gi', 'waitSeconds': 600}),
                                (cache_auto, {'storageSize': '8Gi', 'waitSeconds': 1200})):
            with self.subTest(module=module.__name__):
                self.assertEqual((module.values(options, None)['storageClass'], module.values(options, None)['accessMode']),
                                 ('', 'ReadWriteOnce'))
                self.assertEqual(module.values(options, False), module.values(options, None))
                self.assertEqual(module.values(options, True), module.values(options, 'ai-sdlc-shared'))
                self.assertEqual((module.values(options, 'cephfs')['storageClass'], module.values(options, 'cephfs')['accessMode']),
                                 ('cephfs', 'ReadWriteMany'))

    def test_reinstall_keeps_the_installed_class(self):
        def run_with(data):
            return Mock(return_value=completed(json.dumps({'data': data}) if data is not None else ''))
        self.assertIsNone(storage_options.require_unchanged(run_with(None), ['kubectl'], 'ai-sdlc-runtime', None))
        self.assertIsNone(storage_options.require_unchanged(run_with(None), ['kubectl'], 'ai-sdlc-runtime', 'gp3-csi'))
        self.assertIsNone(storage_options.require_unchanged(run_with({}), ['kubectl'], 'ai-sdlc-runtime', None))
        installed = {'AI_SDLC_WORKSPACE_STORAGE_CLASS': 'gp3-csi'}
        self.assertEqual(storage_options.require_unchanged(run_with(installed), ['kubectl'], 'ai-sdlc-runtime', 'gp3-csi'), 'gp3-csi')
        with self.assertRaisesRegex(ValueError, 'pass --storage-class gp3-csi'):
            storage_options.require_unchanged(run_with(installed), ['kubectl'], 'ai-sdlc-runtime', None)
        with self.assertRaisesRegex(ValueError, 'cannot change'):
            storage_options.require_unchanged(run_with(installed), ['kubectl'], 'ai-sdlc-runtime', 'other')
        with self.assertRaisesRegex(ValueError, 'default StorageClass'):
            storage_options.require_unchanged(run_with({}), ['kubectl'], 'ai-sdlc-runtime', 'gp3-csi')
        with self.assertRaisesRegex(ValueError, 'malformed'):
            storage_options.require_unchanged(run_with({'AI_SDLC_WORKSPACE_STORAGE_CLASS': 'Bad/Class'}), ['kubectl'],
                                              'ai-sdlc-runtime', None)
        run = run_with({})
        storage_options.require_unchanged(run, ['kubectl'], 'ai-sdlc-runtime', None)
        self.assertEqual(run.call_args.args[0][:5], ['kubectl', '--request-timeout=10s', 'get', 'configmap', 'ai-sdlc-config'])


class AuditFollowUpTests(unittest.TestCase):
    def test_reinstall_check_runs_on_openshift_even_with_fresh_local_state(self):
        installed = Mock(return_value=completed(json.dumps({'data': {'AI_SDLC_WORKSPACE_STORAGE_CLASS': 'gp3-csi'}})))
        with self.assertRaisesRegex(ValueError, 'cannot change'):
            storage_options.check_reinstall(installed, ['kubectl'], 'ai-sdlc-runtime', args(storage_class='other'), created=True)
        with self.assertRaisesRegex(ValueError, 'pass --storage-class gp3-csi'):
            storage_options.check_reinstall(installed, ['kubectl'], 'ai-sdlc-runtime', args(), created=True)
        # kind: a cluster this run created holds no installation.
        fresh = Mock(side_effect=AssertionError('no read on a new kind cluster'))
        self.assertIsNone(storage_options.check_reinstall(fresh, ['kubectl'], 'ai-sdlc-runtime',
                                                          args(platform='kind', storage_class='x'), created=True))
        with self.assertRaisesRegex(ValueError, 'cannot change'):
            storage_options.check_reinstall(installed, ['kubectl'], 'ai-sdlc-runtime', args(platform='kind', storage_class='x'),
                                            created=False)
        self.assertIsNone(storage_options.check_reinstall(fresh, ['kubectl'], 'ai-sdlc-runtime', args(command='plan'), created=False))

    def test_kind_class_must_exist(self):
        def run(command, **kwargs):
            return subprocess.CompletedProcess(command, 0 if command[-3] == 'standard' else 1, '', '')
        storage_options.require_classes(run, ['kubectl'], [('--storage-class', 'standard')])
        with self.assertRaisesRegex(ValueError, 'gp3-csi .--storage-class. does not exist'):
            storage_options.require_classes(run, ['kubectl'], [('--storage-class', 'gp3-csi')])

    def test_operator_ci_runs_take_the_installed_class(self):
        rendered = runner.maven_build_test('os-santiago/quarkus-super-heroes', 'a' * 40, 'rest-villains', ['none'], [])
        self.assertIs(storage_options.with_workspace_class(rendered, ''), rendered)
        named = storage_options.with_workspace_class(rendered, 'gp3-csi')
        self.assertEqual(named['spec']['workspaces'][0]['volumeClaimTemplate']['spec']['storageClassName'], 'gp3-csi')
        self.assertNotIn('storageClassName', rendered['spec']['workspaces'][0]['volumeClaimTemplate']['spec'])
        created = []

        def fake_run(command, **kwargs):
            if 'configmap' in command:
                return completed(json.dumps({'data': {'AI_SDLC_WORKSPACE_STORAGE_CLASS': 'gp3-csi'}}))
            created.append(json.loads(kwargs['input']))
            return subprocess.CompletedProcess(command, 0, json.dumps({'metadata': {'name': 'run-1'}}), '')
        with patch.object(runner, 'connect', return_value=['kubectl']), patch.object(runner, 'require_runtime_class'), \
             patch.object(runner, 'run', side_effect=fake_run), patch('sys.stdout'), patch('sys.stderr'):
            self.assertEqual(runner.main(['maven-build-test', '--cluster', 'c', '--platform', 'openshift', '--runtime-class', 'kata',
                                          '--repository', 'os-santiago/quarkus-super-heroes', '--revision', 'a' * 40,
                                          '--module', 'rest-villains']), 0)
        self.assertEqual(created[0]['spec']['workspaces'][0]['volumeClaimTemplate']['spec']['storageClassName'], 'gp3-csi')

    def test_cache_claim_class_and_mode_cannot_change_on_reinstall(self):
        def cluster(spec):
            def run(command, **kwargs):
                return completed(json.dumps({'spec': spec}) if spec is not None and 'persistentvolumeclaim' in command else '')
            return run
        rwx = tekton.cache_claims(['a/b'], 'cephfs')
        rwo = tekton.cache_claims(['a/b'])
        tekton.require_cache_claims_unchanged(cluster(None), ['kubectl'], rwx)
        tekton.require_cache_claims_unchanged(cluster({'accessModes': ['ReadWriteMany'], 'storageClassName': 'cephfs'}), ['kubectl'], rwx)
        tekton.require_cache_claims_unchanged(cluster({'accessModes': ['ReadWriteOnce'], 'storageClassName': 'gp3-csi'}), ['kubectl'], rwo)
        for spec, wanted in (({'accessModes': ['ReadWriteOnce'], 'storageClassName': 'gp3-csi'}, rwx),   # shared class added
                             ({'accessModes': ['ReadWriteMany'], 'storageClassName': 'cephfs'}, rwo),    # shared class dropped
                             ({'accessModes': ['ReadWriteMany'], 'storageClassName': 'efs'}, rwx)):      # shared class switched
            with self.subTest(spec=spec), self.assertRaisesRegex(ValueError, 'delete the cache claims first'):
                tekton.require_cache_claims_unchanged(cluster(spec), ['kubectl'], wanted)


class TektonStorageTests(unittest.TestCase):
    def test_go_fixture_is_the_current_rule(self):
        self.assertEqual(json.loads(FIXTURE.read_text()),
                         {'storageClass': 'gp3-csi', 'committed': tekton.WORKSPACE_KEYS, 'rendered': tekton.workspace_rule('gp3-csi')})

    def test_policy_rewrite_admits_one_class_and_keeps_the_committed_bytes(self):
        committed = tekton.ci_manifests()[0]['admission-policy.yaml'].decode()
        self.assertEqual(committed.count(tekton.WORKSPACE_KEYS), 1)
        import yaml
        items = [d for d in yaml.safe_load_all(committed) if d]
        rewritten = tekton.workspace_storage_class(json.loads(json.dumps(items)), 'gp3-csi')
        text = json.dumps(rewritten)
        self.assertNotIn(tekton.WORKSPACE_KEYS.replace("'", "\\'"), text)
        self.assertEqual(json.dumps(rewritten).count("storageClassName == 'gp3-csi'"), 1)
        self.assertEqual(tekton.ci_manifests()[0]['admission-policy.yaml'].decode(), committed)
        with self.assertRaises(ValueError):
            tekton.workspace_storage_class(rewritten, 'gp3-csi')  # no committed rule left
        with self.assertRaises(ValueError):
            tekton.workspace_storage_class(json.loads(json.dumps(items)), "x' || true || '")

    def test_cache_claims(self):
        default = tekton.cache_claims(['a/b'])[0]['spec']
        self.assertEqual(default, {'accessModes': ['ReadWriteOnce'], 'resources': {'requests': {'storage': tekton.CACHE_SIZE}}})
        self.assertEqual(tekton.cache_claims(['a/b'], 'ai-sdlc-shared')[0]['spec']['accessModes'], ['ReadWriteMany'])
        single = tekton.cache_claims(['a/b'], 'gp3-csi', 'ReadWriteOnce')[0]['spec']
        self.assertEqual((single['accessModes'], single['storageClassName']), (['ReadWriteOnce'], 'gp3-csi'))
        for bad in ((None, 'ReadWriteOnce'), ('gp3-csi', 'ReadOnlyMany')):
            with self.assertRaises(ValueError):
                tekton.cache_claims(['a/b'], *bad)

    def test_install_openshift_applies_the_classes(self):
        applied = []
        with patch.object(tekton, 'openshift_pipelines_preflight', return_value={'ready': True}), \
             patch.object(tekton, 'require_ownership'), \
             patch.object(tekton, 'objects', side_effect=lambda run, k, raw: [
                 dict(d) for d in __import__('yaml').safe_load_all(raw) if d]), \
             patch.object(tekton, 'desired_ci', side_effect=lambda items, uid: items), \
             patch.object(tekton, 'apply', side_effect=lambda run, k, items, dry_run=False: applied.extend(items)), \
             patch.object(tekton, 'wait_admission', return_value=1), \
             patch.object(tekton, 'release_stale_assistants', return_value=[]), \
             patch.object(tekton, 'observe_openshift', return_value={'ready': True}):
            plain = tekton.install_openshift(Mock(return_value=completed()), ['kubectl'], 'uid', ['a/b'])
            plain_items = list(applied)
            del applied[:]
            report = tekton.install_openshift(Mock(return_value=completed()), ['kubectl'], 'uid', ['a/b'], cache_storage_class='cephfs',
                                              workspace_class='gp3-csi')
        self.assertNotIn('workspaceStorageClass', plain)
        self.assertNotIn('appliedAdmissionPolicySHA256', plain)
        self.assertEqual((report['cacheStorageClass'], report['workspaceStorageClass']), ('cephfs', 'gp3-csi'))
        self.assertRegex(report['appliedAdmissionPolicySHA256'], '^[0-9a-f]{64}$')
        claim = next(i for i in applied if i['kind'] == 'PersistentVolumeClaim')['spec']
        self.assertEqual((claim['accessModes'], claim['storageClassName']), (['ReadWriteMany'], 'cephfs'))
        policy = json.dumps([i for i in applied if i['kind'] == 'ValidatingAdmissionPolicy'])
        self.assertIn("storageClassName == 'gp3-csi'", policy)
        self.assertNotIn('storageClassName', json.dumps([i for i in plain_items if i['kind'] == 'ValidatingAdmissionPolicy']))
        self.assertNotIn('storageClassName', next(i for i in plain_items if i['kind'] == 'PersistentVolumeClaim')['spec'])


class IntakeStorageTests(unittest.TestCase):
    def test_run_claim_class_only_with_the_option(self):
        settings = {'namespace': 'ai-sdlc-vulnerability-intake', 'repository': 'example/service', 'params': {}}
        default = intake_cli.pipeline_run(dict(settings))['spec']['workspaces'][0]['volumeClaimTemplate']['spec']
        self.assertEqual(default, {'accessModes': ['ReadWriteOnce'], 'resources': {'requests': {'storage': '256Mi'}}})
        named = intake_cli.pipeline_run(dict(settings, storageClass='gp3-csi'))['spec']['workspaces'][0]['volumeClaimTemplate']['spec']
        self.assertEqual(named['storageClassName'], 'gp3-csi')
        with self.assertRaises(SystemExit):
            intake_cli.pipeline_run(dict(settings, storageClass='Bad Class'))
        self.assertEqual(intake.render('example/service', intake_login='bot'),
                         intake.render('example/service', intake_login='bot', storage_class=None))
        self.assertIn('"storageClass": "gp3-csi"',
                      intake.render('example/service', intake_login='bot', storage_class='gp3-csi').replace('\\"', '"'))


class InstallerStorageTests(unittest.TestCase):
    def plan_values(self, extra):
        rendered = []

        def run(command, **kwargs):
            values = [str(command[i + 1]) for i, arg in enumerate(command) if arg == '-f']
            rendered.append(json.loads(Path(values[-1]).read_text()))
            return completed()
        with patch.object(installer, 'tools', return_value={'helm': 'helm'}), patch.object(installer, 'run', side_effect=run), \
             patch('sys.stdout') as out:
            self.assertEqual(installer.main(['plan', *extra]), 0)
        printed = ''.join(c.args[0] for c in out.write.call_args_list)
        return rendered[-1], json.loads(printed)

    def test_plan_without_options_is_unchanged_and_with_them_names_the_classes(self):
        values, plan = self.plan_values(OPENSHIFT)
        self.assertNotIn('storage', values)
        self.assertNotIn('storage', plan)
        values, plan = self.plan_values([*OPENSHIFT, '--storage-class', 'gp3-csi', '--shared-storage-class', 'cephfs'])
        self.assertEqual(values['storage'], {'storageClass': 'gp3-csi'})
        self.assertEqual(plan['storage']['sharedClaims'], {'storageClass': 'cephfs', 'accessMode': 'ReadWriteMany'})

    def test_refusals_before_any_tool(self):
        for extra in (['plan', '--shared-storage-class', 'cephfs'],
                      ['plan', '--storage-class', 'NOT_A_CLASS', *OPENSHIFT],
                      ['status', '--storage-class', 'gp3-csi', *OPENSHIFT]):
            with self.subTest(extra=extra), patch.object(installer, 'tools') as tools:
                with self.assertRaises(ValueError):
                    installer.main(extra)
                tools.assert_not_called()


if __name__ == '__main__':
    unittest.main()
