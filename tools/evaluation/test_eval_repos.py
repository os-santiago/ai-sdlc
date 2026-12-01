import contextlib
import io
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import eval_repos

sys.path.insert(0, str(eval_repos.ROOT / 'tools'))
import project_install  # noqa: E402

COMMIT = 'a' * 40
TREE = 'b' * 40


def completed(argv, stdout='', returncode=0):
    return subprocess.CompletedProcess(argv, returncode, stdout=stdout, stderr='')


class FakeCommands:
    """Records gh and git calls; nothing reaches GitHub or the network."""

    def __init__(self, exists=False, remote_main=COMMIT, tagged=COMMIT, rulesets=None):
        self.calls = []
        self.exists = exists
        self.remote_main = remote_main
        self.tagged = tagged
        self.rulesets = rulesets if rulesets is not None else []

    def __call__(self, argv, check=True, **kwargs):
        self.calls.append(list(argv))
        if argv[:3] == ['gh', 'repo', 'view']:
            return completed(argv, returncode=0 if self.exists else 1)
        if argv[:1] == ['git'] and 'rev-parse' in argv:
            return completed(argv, (TREE if argv[-1] == 'HEAD^{tree}' else COMMIT) + '\n')
        if argv[:1] == ['git'] and 'ls-remote' in argv:
            return completed(argv, self.tagged + '\trefs/tags/eval-v1^{}\n' if self.tagged else '')
        if argv[:2] == ['gh', 'api'] and argv[2].endswith('/commits/main'):
            return completed(argv, self.remote_main + '\n')
        if argv[:2] == ['gh', 'api'] and argv[2].endswith('/rulesets'):
            return completed(argv, json.dumps(self.rulesets))
        return completed(argv)

    def find(self, *prefix):
        return [call for call in self.calls if call[:len(prefix)] == list(prefix)]


class TemplateTests(unittest.TestCase):
    def test_every_role_template_fills_to_a_manifest_derived_from_its_example(self):
        examples = {'go': 'ai-sdlc-sample.project.json', 'python': 'ai-sdlc-sample-python.project.json',
                    'java': 'quarkus-super-heroes-rest-villains.project.json'}
        for role, example in examples.items():
            with self.subTest(role=role):
                repository = eval_repos.repository_name(role, 'r1')
                manifest = eval_repos.fill(eval_repos.load_template(role), repository)
                reference = json.loads((eval_repos.ROOT / 'examples' / example).read_text())
                self.assertEqual(manifest['repository'], repository)
                self.assertEqual(manifest['merge']['rulesetID'], eval_repos.FIRST_PASS_RULESET_ID)
                for section in ('version', 'baseBranch', 'verification', 'publication'):
                    self.assertEqual(manifest[section], reference[section], section)
                reference['merge']['rulesetID'] = manifest['merge']['rulesetID']
                self.assertEqual(manifest['merge'], reference['merge'])

    def test_filled_manifests_pass_the_installer_checks(self):
        self.assertEqual(eval_repos.MERGE_NAME, project_install.MERGE_NAME)
        with tempfile.TemporaryDirectory() as directory:
            for role in eval_repos.SOURCES:
                repository = eval_repos.repository_name(role, 'r1')
                path = Path(directory) / (role + '.json')
                eval_repos.write_json(path, eval_repos.fill(eval_repos.load_template(role), repository))
                self.assertEqual(project_install.load(path, repository)['repository'], repository)

    def test_java_template_declares_the_catalog_module_as_a_generator_tool(self):
        catalog = json.loads(eval_repos.TEKTON_CATALOG.read_text())
        tekton = eval_repos.load_template('java')['tekton']
        self.assertEqual(list(tekton['modules']), ['rest-villains'])
        self.assertEqual(catalog['modules']['rest-villains']['status'], 'supported')
        self.assertEqual(tekton['modules']['rest-villains']['services'], catalog['modules']['rest-villains']['services'])
        self.assertEqual(tekton['tools'], [{'name': 'build_test', 'pipeline': 'maven-build-test'}])
        self.assertNotIn('tekton', eval_repos.load_template('go'))

    def test_fill_refuses_templates_without_both_placeholders_or_with_others(self):
        template = eval_repos.load_template('go')
        repository = eval_repos.repository_name('go', 'r1')
        for mutate in (lambda t: t.update(repository='os-santiago/ai-sdlc-sample'),
                       lambda t: t['merge'].update(rulesetID=1),
                       lambda t: t['verification'].update(image='${IMAGE}')):
            broken = json.loads(json.dumps(template))
            mutate(broken)
            with self.assertRaises(ValueError):
                eval_repos.fill(broken, repository)
        for bad in (0, -1, 2 ** 31, '7', True):
            with self.assertRaises(ValueError):
                eval_repos.fill(template, repository, bad)

    def test_tekton_catalog_is_rebound_to_the_run_repository(self):
        repository = eval_repos.repository_name('java', 'r1')
        catalog = eval_repos.tekton_catalog(repository)
        self.assertEqual(catalog['repository'], repository)
        self.assertEqual(catalog['modules'], json.loads(eval_repos.TEKTON_CATALOG.read_text())['modules'])


class NameTests(unittest.TestCase):
    def test_names(self):
        self.assertEqual(eval_repos.repository_name('python', '20261201-a'), 'os-santiago/ai-sdlc-eval-python-20261201-a')
        for role, run_id in (('rust', 'r1'), ('go', ''), ('go', 'R1'), ('go', '-r1'), ('go', 'r1-'),
                             ('go', 'r/1'), ('go', 'x' * 33), ('go', 'r_1')):
            with self.subTest(role=role, run_id=run_id), self.assertRaises(ValueError):
                eval_repos.repository_name(role, run_id)

    def test_evaluation_repository_guard(self):
        self.assertEqual(eval_repos.evaluation_repository('os-santiago/ai-sdlc-eval-java-r1'), 'java')
        for name in ('os-santiago/ai-sdlc-sample', 'os-santiago/quarkus-super-heroes', 'os-santiago/ai-sdlc',
                     'os-santiago/ai-sdlc-eval-', 'os-santiago/ai-sdlc-eval-go-', 'os-santiago/ai-sdlc-eval-rust-r1',
                     'os-santiago/x-ai-sdlc-eval-go-r1', 'OS-Santiago/ai-sdlc-eval-go-r1', 'ai-sdlc-eval-go-r1',
                     'os-santiago/ai-sdlc-eval-go-r1/extra', 'os-santiago/ai-sdlc-eval-go-r1 ', None):
            with self.subTest(name=name), self.assertRaises(ValueError):
                eval_repos.evaluation_repository(name)


class CreateTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.work = Path(self.directory.name)

    def create(self, fake, role='go'):
        with mock.patch.object(eval_repos, 'run', fake):
            return eval_repos.create(role, 'r1', self.work)

    def test_creates_the_repository_from_the_baseline_tag_and_fills_the_manifest(self):
        fake = FakeCommands()
        report = self.create(fake)
        repository = 'os-santiago/ai-sdlc-eval-go-r1'
        checkout = str(self.work / 'ai-sdlc-eval-go-r1')
        self.assertEqual(fake.find('git', 'clone'), [[
            'git', 'clone', '--quiet', '--branch', 'eval-v1', '--single-branch', '--no-tags',
            'https://github.com/os-santiago/ai-sdlc-sample.git', checkout]])
        self.assertIn(['git', '-C', checkout, 'checkout', '--quiet', '-B', 'main'], fake.calls)
        created = fake.find('gh', 'repo', 'create')
        self.assertEqual(len(created), 1)
        self.assertEqual(created[0][:10], ['gh', 'repo', 'create', repository, '--public', '--source', checkout,
                                           '--remote', 'origin', '--push'])
        label = fake.find('gh', 'label', 'create')
        self.assertEqual(label[0][:6], ['gh', 'label', 'create', 'ai-sdlc:shadow', '--repo', repository])
        # The existence check and the clone precede every remote write.
        names = [' '.join(call[:3]) for call in fake.calls]
        self.assertLess(names.index('gh repo view'), names.index('git clone --quiet'))
        self.assertLess(names.index('git clone --quiet'), names.index('gh repo create'))
        manifest = json.loads(Path(report['manifest']).read_text())
        self.assertEqual(manifest['repository'], repository)
        self.assertEqual(manifest['merge']['rulesetID'], 1)
        self.assertEqual((report['commit'], report['tree'], report['seed']),
                         (COMMIT, TREE, '--repository go=' + repository))
        self.assertNotIn('tektonProject', report)

    def test_java_also_writes_its_tekton_catalog(self):
        report = self.create(FakeCommands(), role='java')
        catalog = json.loads(Path(report['tektonProject']).read_text())
        self.assertEqual(catalog['repository'], 'os-santiago/ai-sdlc-eval-java-r1')
        self.assertEqual(report['source'], 'os-santiago/quarkus-super-heroes')

    def test_refuses_an_existing_repository_before_any_write(self):
        fake = FakeCommands(exists=True)
        with self.assertRaisesRegex(ValueError, 'already exists'):
            self.create(fake)
        self.assertEqual([call[:3] for call in fake.calls], [['gh', 'repo', 'view']])

    def test_refuses_a_baseline_that_is_not_the_cloned_annotated_tag(self):
        for tagged in ('', 'c' * 40):
            fake = FakeCommands(tagged=tagged)
            with self.subTest(tagged=tagged), self.assertRaisesRegex(ValueError, 'annotated tag'):
                self.create(fake)
            self.assertEqual(fake.find('gh', 'repo', 'create'), [])

    def test_refuses_when_the_new_main_differs_from_the_baseline(self):
        fake = FakeCommands(remote_main='d' * 40)
        with self.assertRaisesRegex(ValueError, 'expected the baseline commit'):
            self.create(fake)
        self.assertEqual(fake.find('gh', 'label', 'create'), [])
        self.assertEqual(list(self.work.glob('*.json')), [])

    def test_refuses_an_existing_manifest_before_any_command(self):
        (self.work / 'ai-sdlc-eval-go-r1.project.json').write_text('{}')
        fake = FakeCommands()
        with self.assertRaisesRegex(ValueError, 'Manifest already exists'):
            self.create(fake)
        self.assertEqual(fake.calls, [])


class InstallTests(unittest.TestCase):
    REPOSITORY = 'os-santiago/ai-sdlc-eval-go-r1'

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.manifest = Path(directory.name) / 'm.json'
        eval_repos.write_json(self.manifest, eval_repos.fill(eval_repos.load_template('go'), self.REPOSITORY))

    def installer(self, *results):
        calls = []
        results = list(results)

        def runner(argv):
            calls.append((argv, json.loads(self.manifest.read_text())['merge']['rulesetID']))
            return results.pop(0)
        return runner, calls

    def install(self, runner, fake=None, args=('local', '--cluster', 'eval-r1'), manifest=None):
        with mock.patch.object(eval_repos, 'run', fake or FakeCommands()):
            return eval_repos.install(manifest or self.manifest, './install.sh', list(args), runner)

    def test_two_passes_write_the_confirmed_ruleset_id_between_them(self):
        hint = 'Installation failed: Set merge.rulesetID to 4242 in the project manifest, then rerun the installation\n'
        runner, calls = self.installer((1, hint), (0, ''))
        fake = FakeCommands(rulesets=[{'id': 7, 'name': 'reviewed-main'}, {'id': 4242, 'name': eval_repos.MERGE_NAME}])
        report = self.install(runner, fake)
        self.assertEqual(report, {'repository': self.REPOSITORY, 'passes': 2, 'rulesetID': 4242})
        expected = ['./install.sh', 'local', '--cluster', 'eval-r1', '--repository', self.REPOSITORY,
                    '--project-manifest', str(self.manifest)]
        self.assertEqual(calls, [(expected, 1), (expected, 4242)])
        self.assertEqual(json.loads(self.manifest.read_text())['merge']['rulesetID'], 4242)
        self.assertEqual(fake.find('gh', 'api'), [['gh', 'api', 'repos/%s/rulesets' % self.REPOSITORY]])

    def test_hint_matches_the_installer_message(self):
        manifest = json.loads(self.manifest.read_text())
        with self.assertRaises(ValueError) as raised:
            project_install.require_ruleset(manifest, {'RulesetID': 31337})
        self.assertEqual(eval_repos.RULESET_HINT.findall('Installation failed: ' + str(raised.exception)), ['31337'])

    def test_one_pass_when_the_ruleset_id_is_already_right(self):
        runner, calls = self.installer((0, ''))
        self.assertEqual(self.install(runner)['passes'], 1)
        self.assertEqual(len(calls), 1)

    def test_unconfirmed_ruleset_is_never_written(self):
        hint = 'Set merge.rulesetID to 4242 in the project manifest, then rerun\n'
        for rulesets in ([], [{'id': 4242, 'name': 'reviewed-main'}], [{'id': 99, 'name': eval_repos.MERGE_NAME}]):
            runner, calls = self.installer((1, hint), (0, ''))
            with self.subTest(rulesets=rulesets), self.assertRaisesRegex(ValueError, 'not found'):
                self.install(runner, FakeCommands(rulesets=rulesets))
            self.assertEqual(len(calls), 1)
            self.assertEqual(json.loads(self.manifest.read_text())['merge']['rulesetID'], 1)

    def test_other_failures_stop_without_a_second_pass(self):
        for stderr in ('Installation failed: kind is missing\n',
                       'Set merge.rulesetID to 5 in the project manifest\nSet merge.rulesetID to 6 in the project manifest\n',
                       'Set merge.rulesetID to 1 in the project manifest\n'):
            runner, calls = self.installer((1, stderr), (0, ''))
            # Every named ruleset exists, so only the hint rules can refuse.
            fake = FakeCommands(rulesets=[{'id': n, 'name': eval_repos.MERGE_NAME} for n in (1, 5, 6)])
            with self.subTest(stderr=stderr), self.assertRaises(ValueError):
                self.install(runner, fake)
            self.assertEqual(len(calls), 1)

    def test_second_pass_failure_is_reported(self):
        runner, _ = self.installer((1, 'Set merge.rulesetID to 8 in the project manifest\n'), (1, 'boom\n'))
        with self.assertRaisesRegex(ValueError, 'second pass failed'):
            self.install(runner, FakeCommands(rulesets=[{'id': 8, 'name': eval_repos.MERGE_NAME}]))

    def test_refuses_installer_arguments_owned_by_the_manifest(self):
        for args in (['--repository', 'x/y'], ['--project-manifest=/tmp/m.json']):
            runner, calls = self.installer((0, ''))
            with self.subTest(args=args), self.assertRaisesRegex(ValueError, 'comes from the manifest'):
                self.install(runner, args=args)
            self.assertEqual(calls, [])

    def test_java_refuses_external_review_repair(self):
        java = self.manifest.with_name('java.json')
        eval_repos.write_json(java, eval_repos.fill(eval_repos.load_template('java'), 'os-santiago/ai-sdlc-eval-java-r1'))
        for args in (['--external-review-repair'], ['--external-review-actor=coderabbitai']):
            runner, calls = self.installer((0, ''))
            with self.subTest(args=args), self.assertRaisesRegex(ValueError, 'no external review repair'):
                self.install(runner, args=['local'] + args, manifest=java)
            self.assertEqual(calls, [])
        # Other roles keep the installer's own rules.
        runner, calls = self.installer((0, ''))
        self.install(runner, args=['local', '--external-review-repair'])
        self.assertEqual(len(calls), 1)

    def test_refuses_a_manifest_for_a_non_evaluation_repository(self):
        eval_repos.write_json(self.manifest, dict(json.loads(self.manifest.read_text()), repository='os-santiago/ai-sdlc-sample'))
        runner, calls = self.installer((0, ''))
        with self.assertRaisesRegex(ValueError, 'Refusing'):
            self.install(runner)
        self.assertEqual(calls, [])


class DeleteTests(unittest.TestCase):
    def test_deletes_only_evaluation_repositories_and_only_with_yes(self):
        fake = FakeCommands()
        with mock.patch.object(eval_repos, 'run', fake):
            with self.assertRaisesRegex(ValueError, 'needs --yes'):
                eval_repos.delete('os-santiago/ai-sdlc-eval-go-r1', False)
            for name in ('os-santiago/ai-sdlc-sample', 'os-santiago/quarkus-super-heroes', 'os-santiago/ai-sdlc'):
                with self.assertRaisesRegex(ValueError, 'Refusing'):
                    eval_repos.delete(name, True)
            self.assertEqual(fake.calls, [])
            eval_repos.delete('os-santiago/ai-sdlc-eval-go-r1', True)
        self.assertEqual(fake.calls, [['gh', 'repo', 'delete', 'os-santiago/ai-sdlc-eval-go-r1', '--yes']])

    def test_cli_delete_without_yes_fails(self):
        fake = FakeCommands()
        with mock.patch.object(eval_repos, 'run', fake), self.assertRaises(ValueError):
            eval_repos.main(['delete', '--repository', 'os-santiago/ai-sdlc-eval-go-r1'])
        self.assertEqual(fake.calls, [])


class CliTests(unittest.TestCase):
    def test_install_strips_the_separator_before_installer_arguments(self):
        with mock.patch.object(eval_repos, 'install', return_value={'passes': 1}) as install, \
                contextlib.redirect_stdout(io.StringIO()):
            eval_repos.main(['install', '--manifest', 'm.json', '--', 'local', '--cluster', 'c'])
        self.assertEqual(install.call_args.args[2], ['local', '--cluster', 'c'])


if __name__ == '__main__':
    unittest.main()
