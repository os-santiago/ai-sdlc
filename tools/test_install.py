import importlib.util
import inspect
import json
from pathlib import Path
import tempfile
import subprocess
import os
import unittest
from unittest.mock import patch

import openshift_install

spec = importlib.util.spec_from_file_location('installer', Path(__file__).with_name('install.py'))
installer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(installer)


class InstallerBoundaryTests(unittest.TestCase):
    def test_host_preflight_is_read_only_and_never_lowers_limits(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(installer, 'run') as command:
            root = Path(tmp)
            (root / 'max_user_instances').write_text('128')
            (root / 'max_user_watches').write_text('1048576')
            with self.assertRaisesRegex(ValueError, 'committed minimum'):
                installer.host_prerequisites(proc_root=root)
            command.assert_not_called()
            (root / 'max_user_instances').write_text('2048')
            self.assertEqual(installer.host_prerequisites(True, root),
                             {'max_user_instances': 2048, 'max_user_watches': 1048576})
            command.assert_not_called()

    def test_host_changes_require_root_and_verified_readback(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(installer, 'run') as command:
            root = Path(tmp)
            (root / 'max_user_instances').write_text('128')
            (root / 'max_user_watches').write_text('1048576')
            with patch.object(installer.os, 'geteuid', return_value=1000):
                with self.assertRaisesRegex(ValueError, 'require root'):
                    installer.host_prerequisites(True, root)
                command.assert_not_called()
            with patch.object(installer.os, 'geteuid', return_value=0):
                with self.assertRaisesRegex(ValueError, 'not applied'):
                    installer.host_prerequisites(True, root)
                command.reset_mock()
                def apply(args, **kwargs):
                    self.assertEqual(args, ['sysctl', '-w', 'fs.inotify.max_user_instances=1024'])
                    (root / 'max_user_instances').write_text('1024')
                command.side_effect = apply
                self.assertEqual(installer.host_prerequisites(True, root),
                                 {'max_user_instances': 1024, 'max_user_watches': 1048576})
                self.assertEqual(command.call_count, 1)

    def test_standalone_bootstrap_ref_mismatch_preserves_cached_checkout(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / 'source'
            source.mkdir()
            def git(*args):
                return subprocess.check_output(['git', '-C', str(source), *args], text=True).strip()
            git('init', '-q')
            git('config', 'user.name', 'Installer test')
            git('config', 'user.email', 'installer@example.invalid')
            git('remote', 'add', 'origin', 'https://github.com/os-santiago/ai-sdlc.git')
            (source / 'tools').mkdir()
            (source / 'tools/install.py').write_text('raise SystemExit("must not execute")\n')
            git('add', '.')
            git('commit', '-qm', 'first')
            requested = git('rev-parse', 'HEAD')
            (source / 'second').write_text('committed\n')
            git('add', '.')
            git('commit', '-qm', 'second')
            current = git('rev-parse', 'HEAD')
            (source / 'second').write_text('local edits\n')
            script = root / 'install.sh'
            script.write_bytes((installer.ROOT / 'install.sh').read_bytes())
            result = subprocess.run(['bash', str(script), 'plan'], text=True, capture_output=True,
                                    env=dict(os.environ, AI_SDLC_SOURCE_DIR=str(source), AI_SDLC_INSTALL_REF=requested))
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('differs from AI_SDLC_INSTALL_REF', result.stderr)
            self.assertEqual(git('rev-parse', 'HEAD'), current)
            self.assertEqual((source / 'second').read_text(), 'local edits\n')

    def test_stale_or_failed_creation_marker_cannot_adopt_a_cluster(self):
        with tempfile.TemporaryDirectory() as tmp:
            marker = Path(tmp) / 'ownership.json'
            for value in (None, {'cluster': 'ai-sdlc', 'provider': 'podman'},
                          {'cluster': 'ai-sdlc', 'provider': 'podman', 'clusterUID': 'old-uid'}):
                if value is not None: marker.write_text(json.dumps(value))
                with self.assertRaisesRegex(ValueError, 'identity'):
                    installer.check_ownership(marker, 'ai-sdlc', 'podman', 'new-uid')
            marker.write_text(json.dumps({'cluster': 'ai-sdlc', 'provider': 'podman', 'clusterUID': 'new-uid'}))
            installer.check_ownership(marker, 'ai-sdlc', 'podman', 'new-uid')

    def lock(self):
        return {'image': {'repository': 'quay.io/os-santiago/ai-sdlc'},
                'components': {key: {'digest': 'sha256:' + 'a' * 64} for key in installer.COMPONENTS},
                'migrator': {'digest': 'sha256:' + 'b' * 64}}

    def test_missing_mutable_or_foreign_images_fail_before_install(self):
        for invalid in ('mutable', 'missing', 'foreign', 'namespace', 'component_name', 'migrator'):
            lock = self.lock()
            if invalid == 'migrator': lock['migrator']['digest'] = 'latest'
            if invalid == 'mutable': lock['components']['worker']['digest'] = 'latest'
            if invalid == 'missing': del lock['components']['worker']
            if invalid == 'foreign': lock['image']['repository'] = 'example.org/untrusted'
            if invalid == 'namespace': lock['namespace'] = {'name': 'unrelated'}
            if invalid == 'component_name': lock['components']['worker']['name'] = 'unrelated'
            with tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp) / 'images.json'
                path.write_text(json.dumps(lock))
                with self.assertRaises(ValueError): installer.image_lock(path)

    def test_plan_never_creates_cluster_or_applies_resources(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'images.json'
            path.write_text(json.dumps(self.lock()))
            with patch.object(installer, 'tools', return_value={'helm': 'helm'}), patch.object(installer, 'run') as command:
                self.assertEqual(installer.main(['plan', '--images', str(path)]), 0)
                self.assertEqual(command.call_count, 1)
                self.assertEqual(command.call_args.args[0][:2], ['helm', 'template'])

    def test_invalid_target_and_timeout_never_run_tools(self):
        for args in (['local', '--cluster', '../existing'], ['local', '--timeout', '0m']):
            with patch.object(installer, 'tools') as tools:
                with self.assertRaises(ValueError): installer.main(args)
                tools.assert_not_called()

    def test_invalid_runtime_class_scope_never_runs_tools(self):
        openshift = ['--platform', 'openshift', '--kubeconfig', 'k', '--context', 'admin']
        for args in (['plan', '--profile', 'candidate', '--runtime-class', 'kata'],
                     ['plan', '--profile', 'maintenance', '--runtime-class', 'ai-sdlc-offline'],
                     ['plan', '--profile', 'candidate', '--runtime-class', 'Kata/../runc', *openshift],
                     ['plan', '--profile', 'shadow', '--runtime-class', 'kata', *openshift],
                     ['status', '--runtime-class', 'kata', *openshift]):
            with self.subTest(args=args), patch.object(installer, 'tools') as tools:
                with self.assertRaises(ValueError): installer.main(args)
                tools.assert_not_called()

    def test_openshift_runtime_class_reaches_rendered_configuration(self):
        rendered = []
        def run(command, **kwargs):
            values = [str(command[i + 1]) for i, arg in enumerate(command) if arg == '-f']
            rendered.append(json.loads(Path(values[-1]).read_text()))
            return subprocess.CompletedProcess(command, 0, '')
        with patch.object(installer, 'tools', return_value={'helm': 'helm'}), patch.object(installer, 'run', side_effect=run):
            self.assertEqual(installer.main(['plan', '--profile', 'verification', '--independent-review', '--runtime-class', 'kata',
                                             '--platform', 'openshift', '--kubeconfig', 'k', '--context', 'admin']), 0)
        values = rendered[-1]
        self.assertEqual(values['sandbox'], {'runtimeClassName': 'kata'})
        self.assertEqual(json.loads(values['candidate']['configJSON'])['placement']['RuntimeClass'], 'kata')
        self.assertEqual(json.loads(values['review']['configJSON'])['runtimeClass'], 'kata')

    def test_verifier_mcs_is_aligned_on_openshift_verification_before_the_warm_fill(self):
        # #1200: the sealed caches filled in ai-sdlc-ci must be readable in
        # ai-sdlc-verifiers before the warm fill and the first verification.
        for openshift, profile, warm, expected in ((True, 'verification', True, ['align', 'warm']),
                                                   (True, 'verification', False, ['align']),
                                                   (False, 'verification', True, ['warm']),
                                                   (True, 'candidate', True, ['warm']),
                                                   (True, 'shadow', False, []),
                                                   (False, 'candidate', False, [])):
            calls = []
            with self.subTest(openshift=openshift, profile=profile, warm=warm):
                result = installer.verifier_mcs_then_warm(
                    openshift, profile, lambda: calls.append('align') or {'changed': True},
                    (lambda: calls.append('warm') or {'sealed': True}) if warm else None)
                self.assertEqual(calls, expected)
                self.assertEqual(result, ({'changed': True} if 'align' in expected else None,
                                          {'sealed': True} if warm else None))

    def test_local_runs_the_mcs_alignment_through_the_ordered_step_only(self):
        source = inspect.getsource(installer._main)
        self.assertEqual(source.count('verifier_mcs_then_warm('), 1)
        self.assertEqual(source.count('align_verifier_mcs('), 1)
        self.assertEqual(source.count('dependency_cache_warm.after_install('), 1)
        step = source.index('verifier_mcs_then_warm(')
        self.assertLess(source.rindex("'upgrade', '--install', 'ai-sdlc'"), step)
        self.assertLess(source.rindex('tekton_ci = install_tekton_ci()'), step)
        self.assertLess(step, source.index('dependency_cache_warm.after_install('))
        self.assertLess(source.index('align_verifier_mcs('), source.index('dependency_cache_warm.after_install('))

    def test_plan_names_the_mcs_alignment_only_for_openshift_verification(self):
        def plan(*args):
            printed = []
            with patch.object(installer, 'tools', return_value={'helm': 'helm'}), \
                    patch.object(installer, 'run', return_value=subprocess.CompletedProcess([], 0, '')), \
                    patch('builtins.print', side_effect=lambda *a, **k: printed.append(a[0] if a else '')):
                self.assertEqual(installer.main(['plan', *args]), 0)
            return json.loads([p for p in printed if isinstance(p, str) and p.lstrip().startswith('{')][-1])
        openshift = ['--platform', 'openshift', '--kubeconfig', 'k', '--context', 'admin', '--runtime-class', 'kata']
        self.assertEqual(plan('--profile', 'verification', '--independent-review', *openshift)['verifierMCS'],
                         openshift_install.VERIFIER_MCS_PLAN)
        self.assertNotIn('verifierMCS', plan('--profile', 'candidate', *openshift))
        self.assertNotIn('verifierMCS', plan('--profile', 'verification', '--independent-review'))

    def test_flow_console_pin_scope_and_default_render(self):
        lock = self.lock()
        lock['image']['tag'] = 'd' * 40
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'images.json'
            path.write_text(json.dumps(lock))
            rendered, printed = [], []
            def run(command, **kwargs):
                values = [str(command[i + 1]) for i, arg in enumerate(command) if arg == '-f']
                rendered.append(json.loads(Path(values[-1]).read_text()))
                return subprocess.CompletedProcess(command, 0, '')
            with patch.object(installer, 'tools', return_value={'helm': 'helm'}), patch.object(installer, 'run', side_effect=run), \
                 patch('builtins.print', side_effect=lambda *a, **k: printed.append(a[0])):
                self.assertEqual(installer.main(['plan', '--images', str(path)]), 0)
                default_values, default_plan = rendered[-1], json.loads(printed[-1])
                # Without a pin a plan still renders the console.
                self.assertEqual(installer.main(['plan', '--images', str(path), '--flow-console']), 0)
                self.assertEqual(rendered[-1], dict(default_values, console={'enabled': True}))
                pin = {'version': 'ai-sdlc.console-images/v1', 'revision': lock['image']['tag'], 'digest': 'sha256:' + 'c' * 64}
                (Path(tmp) / 'console-images.json').write_text(json.dumps(pin))
                self.assertEqual(installer.main(['plan', '--images', str(path), '--flow-console']), 0)
                self.assertEqual(rendered[-1]['console'], {'enabled': True, 'digest': 'sha256:' + 'c' * 64})
                self.assertTrue(json.loads(printed[-1])['flowConsoleEnabled'])
            # Default installs are unchanged: no console values or plan field.
            self.assertNotIn('console', default_values)
            self.assertNotIn('flowConsoleEnabled', default_plan)
            for bad in (dict(pin, revision='f' * 40), dict(pin, digest='latest'), dict(pin, extra=1)):
                (Path(tmp) / 'console-images.json').write_text(json.dumps(bad))
                with self.subTest(bad=bad), self.assertRaises(ValueError):
                    installer.console_images(Path(tmp) / 'console-images.json', lock)
                # A present but invalid pin also fails a plan, unlike an absent one.
                with self.subTest(plan=bad), patch.object(installer, 'tools', return_value={'helm': 'helm'}), \
                     patch.object(installer, 'run', side_effect=run), self.assertRaises(ValueError):
                    installer.main(['plan', '--images', str(path), '--flow-console'])
            with patch.object(installer, 'tools', return_value={'helm': 'helm'}), patch.object(installer, 'run', side_effect=run), \
                 self.assertRaises(ValueError):
                installer.main(['plan', '--images', str(path), '--flow-console', '--console-images', str(Path(tmp) / 'absent.json')])
        for args in (['status', '--flow-console'], ['credentials', '--flow-console'], ['plan', '--console-images', 'x.json'],
                     ['plan', '--flow-console', '--platform', 'konflux']):
            with self.subTest(args=args), patch.object(installer, 'tools') as tools:
                with self.assertRaises((ValueError, SystemExit)): installer.main(args)
                tools.assert_not_called()

    def test_corrupt_download_never_becomes_executable(self):
        with tempfile.TemporaryDirectory() as tmp:
            with patch.object(installer.platform, 'system', return_value='Linux'), patch.object(installer.platform, 'machine', return_value='x86_64'), patch.object(installer.urllib.request, 'urlopen') as request:
                request.return_value.__enter__.return_value.read.return_value = b'corrupt'
                with self.assertRaisesRegex(ValueError, 'integrity'):
                    installer.tools(Path(tmp))
                self.assertEqual(list(Path(tmp).iterdir()), [])


if __name__ == '__main__':
    unittest.main()
