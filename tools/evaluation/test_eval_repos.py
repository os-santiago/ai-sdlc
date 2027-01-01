import contextlib
import io
import json
import shutil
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
COPY = 'e' * 40
COPY_TREE = '9' * 40
REPO = 'os-santiago/ai-sdlc-eval-go-r1'
REPO_ID = 4242
# corpus/v1/corpus.json baselines (#1617).
REAL_PINS = {'go': '4a66ca9da5c4f7d0fce6a13715875aeb95f46640',
             'python': '65b2d78d6c3c3be8a82bfc0132f26d53b2c3aaf9',
             'java': 'd88a3ca1cfc7f86dd9248fc27aac2dddbdd66552'}


def completed(argv, stdout='', returncode=0, stderr=''):
    return subprocess.CompletedProcess(argv, returncode, stdout=stdout, stderr=stderr)


def rule(ruleset_id, name=eval_repos.MERGE_NAME, source=REPO, source_type='Repository'):
    return {'id': ruleset_id, 'name': name, 'source': source, 'source_type': source_type}


def marked(repository=REPO, **changes):
    live = {'id': REPO_ID, 'full_name': repository, 'fork': False, 'topics': [eval_repos.TOPIC],
            'description': eval_repos.DESCRIPTION_MARKER + 'r1 (os-santiago/ai-sdlc-sample at eval-v1); deletable'}
    live.update(changes)
    return live


# The guarded delete's two calls: by id, then the read-back that must be a 404.
DELETED = [['gh', 'api', '-X', 'DELETE', 'repositories/%d' % REPO_ID], ['gh', 'api', 'repositories/%d' % REPO_ID]]


class FakeCommands:
    """Records gh and git calls; nothing reaches GitHub or the network."""

    def __init__(self, exists=False, remote_main=None, tagged=COMMIT, rulesets=None, live=None, actions='true',
                 fail=None, files=(), parent=COMMIT, survives_delete=False, readback_error=None):
        self.calls = []
        # What reading a repository back by id answers after its delete.
        self.survives_delete, self.readback_error = survives_delete, readback_error
        self.deleted = set()
        self.exists = exists
        self.remote_main = remote_main
        self.tagged = tagged
        self.rulesets = rulesets if rulesets is not None else []
        self.live = live
        self.actions = actions
        self.fail = fail
        self.files = files
        self.head = COMMIT
        self.parent = parent

    def __call__(self, argv, check=True, **kwargs):
        self.calls.append(list(argv))
        if self.fail and list(argv[:len(self.fail)]) == list(self.fail):
            raise subprocess.CalledProcessError(1, argv)
        if argv[:3] == ['gh', 'repo', 'view']:
            return completed(argv, returncode=0 if self.exists else 1)
        if argv[:2] == ['git', 'clone']:
            for name in self.files:
                path = Path(argv[-1]) / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text('x')
        if argv[:1] == ['git'] and 'commit' in argv:
            self.head = COPY
        if argv[:1] == ['git'] and 'rev-parse' in argv:
            tree = COPY_TREE if self.head == COPY else TREE
            return completed(argv, {'HEAD^{tree}': tree, 'HEAD^': self.parent}.get(argv[-1], self.head) + '\n')
        if argv[:1] == ['git'] and 'ls-remote' in argv:
            return completed(argv, self.tagged + '\trefs/tags/eval-v1^{}\n' if self.tagged else '')
        if argv[:2] == ['gh', 'api'] and any(arg.startswith('repositories/') for arg in argv):
            repository_id = next(arg for arg in argv if arg.startswith('repositories/')).split('/', 1)[1]
            if '-X' in argv:
                if not self.survives_delete:
                    self.deleted.add(repository_id)
                return completed(argv)
            if self.readback_error:
                code, stderr = self.readback_error if isinstance(self.readback_error, tuple) else (1, self.readback_error)
                return completed(argv, json.dumps(marked()) if code == 0 else '', returncode=code, stderr=stderr)
            if repository_id in self.deleted:
                return completed(argv, '{"message":"Not Found"}', returncode=1, stderr='gh: Not Found (HTTP 404)\n')
            return completed(argv, json.dumps(marked()))
        if argv[:2] == ['gh', 'api']:
            path = next(arg for arg in argv[2:] if arg.startswith('repos/'))
            if path.endswith('/commits/main'):
                return completed(argv, (self.remote_main or self.head) + '\n')
            if path.endswith('/rulesets'):
                return completed(argv, ''.join(json.dumps(r) + '\n' for r in self.rulesets))
            if path.endswith('/actions/permissions'):
                return completed(argv, self.actions + '\n')
            return completed(argv, json.dumps(self.live if self.live is not None else marked(path[len('repos/'):])))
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
        # The fake clones COMMIT; the pinned-commit tests below use the real pins.
        pin = mock.patch.object(eval_repos.evalcorpus, 'pinned_commit',
                                lambda corpus, role, tag: COMMIT if tag == eval_repos.BASELINE else None)
        pin.start()
        self.addCleanup(pin.stop)

    def create(self, fake, role='go', **kwargs):
        with mock.patch.object(eval_repos, 'run', fake):
            return eval_repos.create(role, 'r1', self.work, **kwargs)

    def test_creates_the_repository_from_the_baseline_tag_and_fills_the_manifest(self):
        fake = FakeCommands()
        report = self.create(fake)
        repository = REPO
        checkout = str(self.work / 'ai-sdlc-eval-go-r1')
        git = ['git', '-C', checkout]
        self.assertEqual(fake.find('git', 'clone'), [[
            'git', 'clone', '--quiet', '--branch', 'eval-v1', '--single-branch', '--no-tags',
            'https://github.com/os-santiago/ai-sdlc-sample.git', checkout]])
        created = fake.find('gh', 'repo', 'create')
        self.assertEqual(created, [['gh', 'repo', 'create', repository, '--public', '--description',
                                    eval_repos.DESCRIPTION_MARKER + 'r1 (os-santiago/ai-sdlc-sample at eval-v1); deletable']])
        tail = fake.calls[fake.calls.index(created[0]):]
        self.assertEqual([call[:5] for call in tail[:4]], [
            ['gh', 'repo', 'create', repository, '--public'],
            ['gh', 'repo', 'edit', repository, '--add-topic'],
            git + ['remote', 'add'],
            git + ['push', '--quiet']])
        self.assertEqual(tail[1][-1], eval_repos.TOPIC)
        self.assertEqual(tail[3], git + ['push', '--quiet', 'origin', 'main'])
        self.assertIn(['gh', 'api', 'repos/%s/actions/permissions' % repository, '--jq', '.enabled'], fake.calls)
        label = fake.find('gh', 'label', 'create')
        self.assertEqual(label[0][:6], ['gh', 'label', 'create', 'ai-sdlc:shadow', '--repo', repository])
        self.assertEqual([call for call in fake.calls if 'commit' in call or 'rm' in call], [])
        # The existence check and the clone precede every remote write.
        names = [' '.join(call[:3]) for call in fake.calls]
        self.assertLess(names.index('gh repo view'), names.index('git clone --quiet'))
        self.assertLess(names.index('git clone --quiet'), names.index('gh repo create'))
        manifest = json.loads(Path(report['manifest']).read_text())
        self.assertEqual(manifest['repository'], repository)
        self.assertEqual(manifest['merge']['rulesetID'], 1)
        self.assertEqual((report['commit'], report['tree'], report['head'], report['headTree'], report['seed']),
                         (COMMIT, TREE, COMMIT, TREE, '--repository go=' + repository))
        self.assertNotIn('tektonProject', report)
        self.assertNotIn('removed', report)

    def test_java_copy_removes_dependabot_and_secret_inheriting_workflows_in_one_commit(self):
        files = eval_repos.JAVA_COPY_REMOVALS + ('.github/workflows/ai-sdlc-ci.yml',)
        fake = FakeCommands(files=files)
        report = self.create(fake, role='java')
        checkout = str(self.work / 'ai-sdlc-eval-java-r1')
        git = ['git', '-C', checkout]
        self.assertEqual(fake.find(*git, 'rm'), [git + ['rm', '--quiet', '--'] + list(eval_repos.JAVA_COPY_REMOVALS)])
        commits = [call for call in fake.calls if 'commit' in call]
        self.assertEqual(len(commits), 1)
        names = [' '.join(call[:3]) for call in fake.calls]
        self.assertLess(fake.calls.index(commits[0]), names.index('gh repo create'))
        self.assertEqual((report['commit'], report['head'], report['removed']),
                         (COMMIT, COPY, list(eval_repos.JAVA_COPY_REMOVALS)))
        # The copy's own tree, read after its commit, next to the baseline tree.
        self.assertEqual((report['tree'], report['headTree']), (TREE, COPY_TREE))
        tree_reads = [i for i, call in enumerate(fake.calls) if call[-1:] == ['HEAD^{tree}']]
        self.assertEqual(len(tree_reads), 2)
        self.assertLess(fake.calls.index(commits[0]), tree_reads[1])
        catalog = json.loads(Path(report['tektonProject']).read_text())
        self.assertEqual(catalog['repository'], 'os-santiago/ai-sdlc-eval-java-r1')
        self.assertEqual(report['source'], 'os-santiago/quarkus-super-heroes')

    def test_java_copy_commit_must_sit_directly_on_the_baseline(self):
        fake = FakeCommands(files=eval_repos.JAVA_COPY_REMOVALS, parent='f' * 40)
        with self.assertRaisesRegex(ValueError, 'not directly on the baseline'):
            self.create(fake, role='java')
        self.assertEqual(fake.find('gh', 'repo', 'create'), [])

    def test_java_copy_without_those_files_makes_no_commit(self):
        fake = FakeCommands()
        with mock.patch('sys.stderr', new_callable=io.StringIO) as err:
            report = self.create(fake, role='java')
        self.assertEqual([call for call in fake.calls if 'commit' in call], [])
        self.assertEqual((report['head'], report['headTree']), (COMMIT, TREE))
        self.assertIn('the Java copy removes nothing', err.getvalue())
        for name in eval_repos.JAVA_COPY_REMOVALS:
            self.assertIn(name, err.getvalue())
        # A copy that removes files logs nothing about it.
        shutil.rmtree(self.work / 'ai-sdlc-eval-java-r1', ignore_errors=True)
        for path in self.work.glob('*.json'):
            path.unlink()
        with mock.patch('sys.stderr', new_callable=io.StringIO) as err:
            self.create(FakeCommands(files=eval_repos.JAVA_COPY_REMOVALS), role='java')
        self.assertEqual(err.getvalue(), '')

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

    def test_a_baseline_tag_on_the_pinned_commit_is_created(self):
        mock.patch.stopall()
        for role, pinned in REAL_PINS.items():
            with self.subTest(role=role):
                fake = FakeCommands(tagged=pinned)
                fake.head = pinned
                report = self.create(fake, role=role)
                self.assertEqual(report['commit'], pinned)
                self.assertEqual(len(fake.find('gh', 'repo', 'create')), 1)

    def test_refuses_a_moved_baseline_tag_before_any_remote_write(self):
        mock.patch.stopall()
        # The annotated tag sits on the cloned commit, but not on the pinned one.
        fake = FakeCommands()
        with self.assertRaisesRegex(ValueError, 'corpus pins %s: the tag moved' % REAL_PINS['go']):
            self.create(fake)
        self.assertEqual([call[:3] for call in fake.calls if call[:1] == ['gh']], [['gh', 'repo', 'view']])
        self.assertEqual(list(self.work.glob('*.json')), [])

    def test_an_unpinned_baseline_needs_an_explicit_commit(self):
        mock.patch.stopall()
        with self.assertRaisesRegex(ValueError, 'pins no commit for go at eval-v2; pass --commit'):
            self.create(FakeCommands(), baseline='eval-v2')
        report = self.create(FakeCommands(), baseline='eval-v2', commit=COMMIT)
        self.assertEqual(report['commit'], COMMIT)
        shutil.rmtree(self.work / 'ai-sdlc-eval-go-r1', ignore_errors=True)
        for path in self.work.glob('*.json'):
            path.unlink()
        with self.assertRaisesRegex(ValueError, 'the tag moved'):
            self.create(FakeCommands(), baseline='eval-v2', commit='c' * 40)
        for commit, message in ((COMMIT, 'contradicts the corpus pin'), ('abc', 'full 40-character')):
            fake = FakeCommands()
            with self.subTest(commit=commit), self.assertRaisesRegex(ValueError, message):
                self.create(fake, commit=commit)
            self.assertEqual(fake.calls, [])

    def test_a_failure_after_creation_deletes_the_repository_through_the_guard(self):
        for fake, message in ((FakeCommands(remote_main='d' * 40), 'expected ' + COMMIT),
                              (FakeCommands(actions='false'), 'Actions are not enabled'),
                              (FakeCommands(fail=['git', '-C', str(self.work / 'ai-sdlc-eval-go-r1'), 'push']), 'push')):
            with self.subTest(message=message):
                with self.assertRaisesRegex(ValueError, 'was deleted'):
                    self.create(fake)
                self.assertEqual(fake.find('gh', 'label', 'create'), [])
                self.assertIn(['gh', 'api', 'repos/' + REPO], fake.calls)
                self.assertEqual(fake.calls[-2:], DELETED)
                self.assertEqual(list(self.work.glob('*.json')), [])
                shutil.rmtree(self.work / 'ai-sdlc-eval-go-r1', ignore_errors=True)

    def test_an_unmarked_half_created_repository_is_left_with_the_delete_command(self):
        # The topic could not be set, so the guard refuses to delete it.
        fake = FakeCommands(fail=['gh', 'repo', 'edit'], live=marked(topics=[]))
        with self.assertRaisesRegex(ValueError, 'NOT deleted.*gh repo delete %s --yes' % REPO):
            self.create(fake)
        self.assertEqual(fake.find('gh', 'api', '-X'), [])

    def test_a_failed_create_deletes_nothing(self):
        # The name was taken between the check and the create: the cleanup
        # must not run against a repository this run did not create.
        fake = FakeCommands(fail=['gh', 'repo', 'create'])
        with self.assertRaises(subprocess.CalledProcessError):
            self.create(fake)
        self.assertEqual(fake.calls[-1][:3], ['gh', 'repo', 'create'])
        self.assertEqual(fake.find('gh', 'api'), [])
        self.assertEqual(list(self.work.glob('*.json')), [])

    def test_origin_is_repointed_to_the_new_repository_before_the_push(self):
        fake = FakeCommands()
        self.create(fake)
        git = ['git', '-C', str(self.work / 'ai-sdlc-eval-go-r1')]
        remotes = [call[len(git):] for call in fake.calls if call[:len(git)] == git and call[len(git):len(git) + 1] in (['remote'], ['push'])]
        self.assertEqual(remotes, [['remote', 'remove', 'origin'],
                                   ['remote', 'add', 'origin', 'https://github.com/%s.git' % REPO],
                                   ['push', '--quiet', 'origin', 'main']])
        # The clone's origin (the baseline repository) is gone before any remote write.
        names = [' '.join(call[:3]) for call in fake.calls]
        self.assertLess(fake.calls.index(git + ['remote', 'remove', 'origin']), names.index('gh repo create'))

    def test_refuses_an_existing_manifest_before_any_command(self):
        (self.work / 'ai-sdlc-eval-go-r1.project.json').write_text('{}')
        fake = FakeCommands()
        with self.assertRaisesRegex(ValueError, 'Manifest already exists'):
            self.create(fake)
        self.assertEqual(fake.calls, [])

    def test_refuses_an_existing_checkout_before_any_command(self):
        (self.work / 'ai-sdlc-eval-go-r1').mkdir()
        fake = FakeCommands()
        with self.assertRaisesRegex(ValueError, 'Checkout directory already exists'):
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
        fake = FakeCommands(rulesets=[rule(7, 'reviewed-main')] + [rule(n) for n in range(100, 140)] + [rule(4242)])
        report = self.install(runner, fake)
        self.assertEqual(report, {'repository': self.REPOSITORY, 'passes': 2, 'rulesetID': 4242})
        expected = ['./install.sh', 'local', '--cluster', 'eval-r1', '--repository', self.REPOSITORY,
                    '--project-manifest', str(self.manifest)]
        self.assertEqual(calls, [(expected, 1), (expected, 4242)])
        self.assertEqual(json.loads(self.manifest.read_text())['merge']['rulesetID'], 4242)
        self.assertEqual(fake.find('gh', 'api'), [['gh', 'api', '--paginate', 'repos/%s/rulesets' % self.REPOSITORY,
                                                   '--jq', '.[]']])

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
        for rulesets in ([], [rule(4242, 'reviewed-main')], [rule(99)], [rule(4242, source='os-santiago/other')],
                         [rule(4242, source_type='Organization')]):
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
            fake = FakeCommands(rulesets=[rule(n) for n in (1, 5, 6)])
            with self.subTest(stderr=stderr), self.assertRaises(ValueError):
                self.install(runner, fake)
            self.assertEqual(len(calls), 1)

    def test_second_pass_failure_is_reported(self):
        runner, _ = self.installer((1, 'Set merge.rulesetID to 8 in the project manifest\n'), (1, 'boom\n'))
        with self.assertRaisesRegex(ValueError, 'second pass failed'):
            self.install(runner, FakeCommands(rulesets=[rule(8)]))

    def test_refuses_installer_arguments_owned_by_the_manifest(self):
        for args in (['--repository', 'x/y'], ['--project-manifest=/tmp/m.json'], ['--repo', 'x/y'],
                     ['--project-man=/tmp/m.json']):
            runner, calls = self.installer((0, ''))
            with self.subTest(args=args), self.assertRaisesRegex(ValueError, 'comes from the manifest'):
                self.install(runner, args=args)
            self.assertEqual(calls, [])

    def test_java_refuses_external_review_repair(self):
        java = self.manifest.with_name('java.json')
        eval_repos.write_json(java, eval_repos.fill(eval_repos.load_template('java'), 'os-santiago/ai-sdlc-eval-java-r1'))
        for args in (['--external-review-repair'], ['--external-review-actor=coderabbitai'], ['--external-review-rep'],
                     ['--external-review-a=coderabbitai'], ['--external']):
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
    def delete(self, fake, repository=REPO, yes=True, **kwargs):
        with mock.patch.object(eval_repos, 'run', fake):
            return eval_repos.delete(repository, yes, **kwargs)

    def test_deletes_a_marked_evaluation_repository_with_yes(self):
        fake = FakeCommands()
        self.delete(fake)
        self.assertEqual(self.delete(FakeCommands()), {'deleted': REPO, 'id': REPO_ID})
        self.assertEqual(fake.calls, [['gh', 'api', 'repos/' + REPO]] + DELETED)

    def test_a_delete_is_confirmed_by_reading_the_id_back(self):
        for fake in (FakeCommands(survives_delete=True), FakeCommands(readback_error='gh: Bad credentials (HTTP 401)\n'),
                     FakeCommands(readback_error='connection reset\n'),
                     # An answer is an answer, whatever its warnings say.
                     FakeCommands(readback_error=(0, 'warning: HTTP 404 from a mirror\n'))):
            with self.subTest(fake.readback_error), self.assertRaisesRegex(ValueError, 'not confirmed deleted'):
                self.delete(fake)
            self.assertEqual(fake.calls[-2:], DELETED)

    def test_a_delete_by_id_that_fails_is_reported(self):
        fake = FakeCommands(fail=['gh', 'api', '-X', 'DELETE'])
        with self.assertRaises(subprocess.CalledProcessError):
            self.delete(fake)
        self.assertEqual(fake.find('gh', 'repo', 'delete'), [])

    def test_refuses_a_repository_without_a_valid_id(self):
        for repository_id in (None, 0, -1, '4242', True, 4.0):
            live = {k: v for k, v in marked().items() if k != 'id'} if repository_id is None else marked(id=repository_id)
            fake = FakeCommands(live=live)
            with self.subTest(repository_id), self.assertRaisesRegex(ValueError, 'Refusing.*no repository id'):
                self.delete(fake)
            self.assertEqual(fake.find('gh', 'api', '-X'), [])

    def test_refuses_names_owner_and_missing_yes_before_any_command(self):
        fake = FakeCommands()
        with self.assertRaisesRegex(ValueError, 'needs --yes'):
            self.delete(fake, yes=False)
        for name in ('os-santiago/ai-sdlc-sample', 'os-santiago/quarkus-super-heroes', 'os-santiago/ai-sdlc',
                     'os-santiago/ai-sdlc-eval-go-' + 'x' * 33, 'someone/ai-sdlc-eval-go-r1'):
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, 'Refusing'):
                self.delete(fake, name)
        self.assertEqual(fake.calls, [])
        self.delete(fake, 'someone/ai-sdlc-eval-go-r1', owner='someone')
        self.assertEqual(fake.calls[-2:], DELETED)

    def test_refuses_a_live_repository_that_is_not_the_kits(self):
        cases = {
            'renamed or redirected': marked(full_name='os-santiago/renamed-elsewhere'),
            'case': marked(full_name='os-santiago/AI-SDLC-eval-go-r1'),
            'fork': marked(fork=True),
            'unknown fork': {k: v for k, v in marked().items() if k != 'fork'},
            'description': marked(description='hand-made repository'),
            'no description': marked(description=None),
            'topic': marked(topics=['other']),
        }
        for name, live in cases.items():
            fake = FakeCommands(live=live)
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, 'Refusing'):
                self.delete(fake)
            self.assertEqual(fake.find('gh', 'api', '-X'), [])

    def test_cli_delete_without_yes_fails(self):
        fake = FakeCommands()
        with mock.patch.object(eval_repos, 'run', fake), self.assertRaises(ValueError):
            eval_repos.main(['delete', '--repository', REPO])
        self.assertEqual(fake.calls, [])


class CliTests(unittest.TestCase):
    def test_install_strips_the_separator_before_installer_arguments(self):
        with mock.patch.object(eval_repos, 'install', return_value={'passes': 1}) as install, \
                contextlib.redirect_stdout(io.StringIO()):
            eval_repos.main(['install', '--manifest', 'm.json', '--', 'local', '--cluster', 'c'])
        self.assertEqual(install.call_args.args[2], ['local', '--cluster', 'c'])


class RunOutputTests(unittest.TestCase):
    """The real run() keeps tool output off stdout, which carries the JSON."""

    def test_uncaptured_command_output_goes_to_stderr(self):
        out, err = io.StringIO(), io.StringIO()
        with mock.patch.object(sys, 'stdout', out), mock.patch.object(sys, 'stderr', err), \
                mock.patch.object(subprocess, 'run') as real:
            eval_repos.run(['gh', 'repo', 'create', 'o/r', '--public'])
        self.assertEqual(2, real.call_args.kwargs['stdout'])
        self.assertEqual('', out.getvalue())

    def test_captured_command_is_left_alone(self):
        with mock.patch.object(subprocess, 'run') as real:
            eval_repos.run(['gh', 'api', 'x'], capture_output=True)
        self.assertNotIn('stdout', real.call_args.kwargs)
        self.assertTrue(real.call_args.kwargs['capture_output'])

    def test_explicit_stdout_is_kept(self):
        sink = io.StringIO()
        with mock.patch.object(subprocess, 'run') as real:
            eval_repos.run(['git', 'status'], stdout=sink)
        self.assertIs(real.call_args.kwargs['stdout'], sink)

    def test_real_child_output_does_not_reach_stdout(self):
        # A real child process, so the redirection is exercised end to end.
        result = subprocess.run(
            [sys.executable, '-c',
             'import sys; sys.path.insert(0, %r); import eval_repos; '
             'eval_repos.run([sys.executable, "-c", "print(\'https://github.com/o/r\')"]); '
             'print("{}")' % str(Path(eval_repos.__file__).parent)],
            capture_output=True, text=True, check=True)
        self.assertEqual('{}\n', result.stdout)
        self.assertIn('https://github.com/o/r', result.stderr)


if __name__ == '__main__':
    unittest.main()

