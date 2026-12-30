import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace

import github_merge_install
import github_merge_policy
import project_install

MANIFEST = {
    'version': 'ai-sdlc.project/v1', 'repository': 'example/service', 'baseBranch': 'main',
    'verification': {'image': 'registry.example/go@sha256:' + 'a' * 64, 'command': ['go', 'test', './...'],
                     'timeoutSeconds': 60, 'cpu': '250m', 'memory': '256Mi', 'ephemeralStorage': '512Mi',
                     'network': 'none', 'result': {'exitCode': True}, 'repeat': 2, 'testGlobs': ['**/*_test.go']},
    'publication': {'allow': ['**/*.go'], 'maxChangedFiles': 5, 'maxChangedBytes': 65536, 'maxFileBytes': 32768},
    'merge': {'rulesetID': 42, 'required': [{'context': 'test', 'appID': 15368}], 'strictChecks': True,
              'resolveThreads': True, 'humanApprovals': 0}}


def write(value):
    file = tempfile.NamedTemporaryFile('w', suffix='.json', delete=False)
    json.dump(value, file) if not isinstance(value, str) else file.write(value)
    file.close()
    return Path(file.name)


class ProjectManifestInstallTests(unittest.TestCase):
    def tearDown(self):
        github_merge_policy._PROJECT.clear()

    def test_a_manifest_without_a_junit_report_disables_verification_repair_by_name(self):
        for verification in (None, {}, {'result': {'exitCode': True}}, {'result': {'exitCode': True, 'junitPath': ''}},
                             {'result': {'exitCode': True, 'junitPath': 7}}, {'result': 'x'}, 'x'):
            with self.subTest(verification=verification):
                warning = project_install.repair_disabled({'verification': verification})
                self.assertEqual(warning, project_install.REPAIR_DISABLED)
                self.assertIn('verification repair is disabled', warning)
                self.assertIn('no-test-report', warning)
        self.assertEqual(project_install.repair_disabled(None), project_install.REPAIR_DISABLED)
        self.assertIsNone(project_install.repair_disabled(
            {'verification': {'result': {'exitCode': True, 'junitPath': 'ai-sdlc-junit.xml'}}}))

    def test_the_context_peer_battery_example_loads_with_a_junit_report(self):
        example = Path(__file__).resolve().parent.parent / 'examples/context-peer.project.json'
        manifest = project_install.load(example, 'os-santiago/context-peer')
        self.assertIsNone(project_install.repair_disabled(manifest))
        self.assertIn('--junitxml=ai-sdlc-junit.xml', manifest['verification']['command'][-1])
        self.assertEqual(manifest['merge']['rulesetID'], 1)

    def test_load_accepts_only_the_installation_repository(self):
        path = write(MANIFEST)
        self.assertEqual(project_install.load(path, 'example/service')['repository'], 'example/service')
        with self.assertRaises(ValueError):
            project_install.load(path, 'example/other')
        reference = dict(MANIFEST, repository='os-santiago/homedir')
        with self.assertRaises(ValueError):
            project_install.load(write(reference), 'os-santiago/homedir')
        with self.assertRaises(ValueError):
            project_install.load(write('{"version":"ai-sdlc.project/v1","version":"x"}'), 'example/service')
        with self.assertRaises(ValueError):
            project_install.load(write(' ' * (project_install.MAX_BYTES + 1)), 'example/service')
        without = {k: v for k, v in MANIFEST.items() if k != 'verification'}
        with self.assertRaises(ValueError):
            project_install.load(write(without), 'example/service')

    def test_unsafe_scope_is_refused_before_any_remote_effect(self):
        cases = {
            'case-folded reference': dict(MANIFEST, repository='OS-Santiago/Saferus'),
            'uppercase': dict(MANIFEST, repository='Example/Service'),
            'other branch': dict(MANIFEST, baseBranch='develop'),
            'missing app': dict(MANIFEST, merge=dict(MANIFEST['merge'], required=[{'context': 'test'}])),
            'null app': dict(MANIFEST, merge=dict(MANIFEST['merge'], required=[{'context': 'test', 'appID': None}])),
            'approvals': dict(MANIFEST, merge=dict(MANIFEST['merge'], humanApprovals=1)),
            'no ruleset': dict(MANIFEST, merge=dict(MANIFEST['merge'], rulesetID='1')),
        }
        for name, manifest in cases.items():
            with self.assertRaises(ValueError, msg=name):
                project_install.load(write(manifest), manifest['repository'])

    def test_bind_keeps_an_existing_installed_manifest(self):
        compiled = {'manifestJSON': '{}', 'manifestSHA256': 'b' * 64, 'verifierQuota': {'requests.cpu': '810m'}}
        policy = {}
        values = project_install.bind(policy, compiled)
        self.assertEqual(policy['projectSHA256'], 'b' * 64)
        self.assertEqual(values, {'manifestJSON': '{}', 'verifierQuota': {'requests.cpu': '810m'}})
        with self.assertRaises(ValueError):
            project_install.bind({'projectSHA256': 'c' * 64}, compiled)

    def test_compile_uses_the_pinned_migrator_without_network(self):
        calls = []
        def run(args, **kwargs):
            calls.append((args, json.loads(kwargs['input'])))
            return SimpleNamespace(stdout=json.dumps({'version': 'ai-sdlc.project-installation/v1', 'manifestJSON': '{}', 'manifestSHA256': digest}))
        import hashlib
        digest = hashlib.sha256(b'{}').hexdigest()
        compiled = project_install.compile_installation(run, 'podman', 'registry.example/migrator@sha256:' + 'e' * 64, {'repository': 'example/service'}, MANIFEST)
        self.assertEqual(compiled['manifestSHA256'], digest)
        digest = 'd' * 64
        with self.assertRaises(ValueError):
            project_install.compile_installation(run, 'podman', 'registry.example/migrator@sha256:' + 'e' * 64, {'repository': 'example/service'}, MANIFEST)
        args, payload = calls[0]
        self.assertIn('--network=none', args)
        self.assertEqual(args[-1], 'compile-project-installation')
        self.assertEqual(payload['manifest']['repository'], 'example/service')

    def _refused(self, stderr, returncode=1):
        def run(args, **kwargs):
            raise subprocess.CalledProcessError(returncode, args, '', stderr)
        return project_install.compile_installation(run, 'podman', 'registry.example/migrator@sha256:' + 'e' * 64,
                                                    {'repository': 'example/service'}, MANIFEST)

    def test_compile_refusal_names_the_migrator_reason(self):
        stderr = ('2026/12/27 10:00:00 invalid project manifest: verification.timeoutSeconds 1200 is outside 30..600\n')
        with self.assertRaises(ValueError) as caught:
            self._refused(stderr)
        self.assertEqual(str(caught.exception), 'The pinned migrator refused the project manifest: '
                         'invalid project manifest: verification.timeoutSeconds 1200 is outside 30..600')
        self.assertIs(caught.exception.__suppress_context__, True)
        self.assertIsNone(caught.exception.__cause__)
        # The fixed refusals of the migrator are shown too.
        with self.assertRaises(ValueError) as caught:
            self._refused('2026/12/27 10:00:00 project manifest does not match the installation repository')
        self.assertIn('does not match the installation repository', str(caught.exception))

    def test_compile_refusal_never_echoes_other_output(self):
        secret = 'ghp_' + 'Q' * 36
        stderr = ('panic: runtime error\n{"manifest": {"verification": {"env": {"TOKEN": "' + secret + '"}}}}\n'
                  'goroutine 1 [running]:\n')
        with self.assertRaises(subprocess.CalledProcessError) as caught:
            self._refused(stderr)
        self.assertIsNone(project_install.refusal_reason(stderr))
        # A refusal line that only embeds the prefix is not a refusal.
        self.assertIsNone(project_install.refusal_reason('echo ' + secret + ' invalid project manifest: x'))
        self.assertIsNone(project_install.refusal_reason(None))
        self.assertEqual(caught.exception.returncode, 1)

    def test_compile_refusal_is_sanitized_and_bounded(self):
        reason = project_install.refusal_reason(b'invalid project manifest: verification.cpu \x1b[31mred\xe2\x80\xae\n')
        self.assertEqual(reason, 'invalid project manifest: verification.cpu  [31mred')
        long_line = 'invalid project manifest: ' + 'x' * 5000
        reason = project_install.refusal_reason('other\n' + long_line + '\ntrailing noise')
        self.assertEqual(len(reason), project_install.REFUSAL_LIMIT)
        self.assertTrue(reason.endswith('...'))
        exact = 'invalid project manifest: ' + 'y' * (project_install.REFUSAL_LIMIT - len('invalid project manifest: '))
        self.assertEqual(project_install.refusal_reason(exact), exact)
        self.assertEqual(project_install.refusal_reason(exact + 'z'), exact[:-3] + '...')
        self.assertEqual(project_install.refusal_reason('2026/12/27 10:00:00 a reference repository uses its built-in manifest'),
                         'a reference repository uses its built-in manifest')
        # The last refusal wins.
        self.assertEqual(project_install.refusal_reason('invalid project manifest: a b\ninvalid project manifest: c d'),
                         'invalid project manifest: c d')

    def test_merge_floor_and_ruleset_come_from_the_manifest(self):
        github_merge_policy.register_project(MANIFEST)
        self.assertTrue(github_merge_policy.registered('example/service'))
        floor = github_merge_policy.manifest_for('example/service')
        self.assertEqual(floor['required'], [{'Context': 'test', 'AppID': 15368}])
        manifest, body, base, _ = github_merge_install.configuration('example/service')
        self.assertEqual(base, 'repos/example/service/rulesets')
        self.assertEqual(body['conditions']['ref_name']['include'], ['refs/heads/main'])
        policy = github_merge_install.validate(dict(body, id=42, source='example/service', source_type='Repository'), 'example/service')
        self.assertEqual(policy['RulesetID'], 42)
        project_install.require_ruleset(MANIFEST, policy)
        with self.assertRaisesRegex(ValueError, 'merge.rulesetID to 43'):
            project_install.require_ruleset(MANIFEST, dict(policy, RulesetID=43))
        with self.assertRaises(ValueError):
            github_merge_policy.manifest_for('example/other')

    def test_a_weakened_merge_floor_is_refused(self):
        weak = json.loads(json.dumps(MANIFEST))
        weak['merge']['humanApprovals'] = 1
        github_merge_policy.register_project(weak)
        with self.assertRaises(ValueError):
            github_merge_policy.manifest_for('example/service')


if __name__ == '__main__':
    unittest.main()
