"""sample-target and first-issue (epic #1113 Q7): dry runs by default, GitHub writes only with --yes."""
import contextlib
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import install
import install_sample_target as sample

PY = sample.SAMPLES['python']


class FakeRunner:
    """Records every command; answers the reads a successful run needs."""

    def __init__(self, exists=False, head=PY['commit'], remote=PY['commit'], actions='true', auth=0,
                 labels='[]', issue_url='https://github.com/me/ai-sdlc-sample-python/issues/7', fail_label=False):
        self.calls = []
        self.exists, self.head, self.remote, self.actions, self.auth = exists, head, remote, actions, auth
        self.labels, self.issue_url, self.fail_label = labels, issue_url, fail_label
        self.bodies = []

    def __call__(self, argv, **kwargs):
        self.calls.append(argv)
        out, code = '', 0
        if argv[:3] == ['gh', 'auth', 'status']:
            code = self.auth
        elif argv[:3] == ['gh', 'repo', 'view']:
            code = 0 if self.exists else 1
        elif argv[0] == 'git' and 'rev-parse' in argv:
            out = self.head + '\n'
        elif argv[:2] == ['gh', 'api'] and argv[2].endswith('/commits/main'):
            out = self.remote + '\n'
        elif argv[:2] == ['gh', 'api'] and argv[2].endswith('/actions/permissions'):
            out = self.actions + '\n'
        elif argv[:3] == ['gh', 'label', 'list']:
            out = self.labels
        elif argv[:3] == ['gh', 'label', 'create'] and self.fail_label:
            raise subprocess.CalledProcessError(1, argv, stderr='HTTP 403')
        elif argv[:3] == ['gh', 'issue', 'create']:
            self.bodies.append(Path(argv[argv.index('--body-file') + 1]).read_text())
            out = 'Creating issue\n' + self.issue_url + '\n'
        if kwargs.get('check', True) and code:
            raise subprocess.CalledProcessError(code, argv)
        return subprocess.CompletedProcess(argv, code, out, '')

    def writes(self):
        return [c for c in self.calls if c[:3] in (['gh', 'repo', 'create'], ['gh', 'label', 'create'],
                                                   ['gh', 'issue', 'create'], ['gh', 'issue', 'edit'])]


def quiet(function, *args):
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        status = function(*args)
    return status, out.getvalue()


class SampleTargetTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.manifest = Path(self.tmp.name) / 'sample.project.json'

    def tearDown(self):
        self.tmp.cleanup()

    def test_sample_commits_are_the_corpus_baselines(self):
        # One pin, two readers: the corpus baselines (#1617) and this tool.
        corpus = json.loads((sample.CORPUS / 'corpus.json').read_text())
        for role, spec in sample.SAMPLES.items():
            with self.subTest(role=role):
                self.assertEqual(corpus['repositories'][role], spec['source'])
                self.assertEqual(corpus['baselines'][role], {'tag': sample.BASELINE, 'commit': spec['commit']})

    def test_dry_run_prints_the_plan_and_changes_nothing(self):
        runner = FakeRunner()
        status, out = quiet(sample.main_sample, ['--owner', 'me', '--manifest-out', str(self.manifest)], runner)
        self.assertEqual(status, 0)
        self.assertEqual(runner.calls, [])
        self.assertFalse(self.manifest.exists())
        self.assertIn('gh repo create me/ai-sdlc-sample-python --public', out)
        self.assertIn(PY['commit'], out)
        self.assertIn('Dry run: nothing was changed', out)

    def test_yes_copies_the_pinned_baseline_labels_and_writes_the_manifest(self):
        runner = FakeRunner()
        status, out = quiet(sample.main_sample, ['--owner', 'me', '--manifest-out', str(self.manifest), '--yes'], runner)
        self.assertEqual(status, 0)
        fetch = next(c for c in runner.calls if c[0] == 'git' and 'fetch' in c)
        self.assertIn('refs/tags/eval-v1', fetch)
        self.assertIn('https://github.com/os-santiago/ai-sdlc-sample-python.git', fetch)
        self.assertFalse([c for c in runner.calls if c[0] == 'git' and 'clone' in c])
        rev_parse = next(c for c in runner.calls if c[0] == 'git' and 'rev-parse' in c)
        self.assertIn('FETCH_HEAD^{commit}', rev_parse)
        checkout = next(c for c in runner.calls if c[0] == 'git' and 'checkout' in c)
        self.assertEqual(checkout[-3:], ['-B', 'main', PY['commit']])
        create = next(c for c in runner.calls if c[:3] == ['gh', 'repo', 'create'])
        self.assertEqual(create[3:5], ['me/ai-sdlc-sample-python', '--public'])
        self.assertIn('--push', create)
        self.assertEqual([c[:4] for c in runner.writes()],
                         [['gh', 'repo', 'create', 'me/ai-sdlc-sample-python'], ['gh', 'label', 'create', 'ai-sdlc:shadow']])
        manifest = json.loads(self.manifest.read_text())
        self.assertEqual(manifest['repository'], 'me/ai-sdlc-sample-python')
        self.assertEqual(manifest['merge']['rulesetID'], 1)
        self.assertEqual(manifest['version'], 'ai-sdlc.project/v1')
        self.assertIn('./install.sh quickstart --repository me/ai-sdlc-sample-python --project-manifest', out)
        self.assertNotIn('WARNING', out)

    def test_go_sample_and_private_visibility(self):
        runner = FakeRunner(head=sample.SAMPLES['go']['commit'], remote=sample.SAMPLES['go']['commit'])
        status, _ = quiet(sample.main_sample, ['--owner', 'org', '--language', 'go', '--private', '--manifest-out',
                                               str(self.manifest), '--yes'], runner)
        self.assertEqual(status, 0)
        create = next(c for c in runner.calls if c[:3] == ['gh', 'repo', 'create'])
        self.assertEqual(create[3:5], ['org/ai-sdlc-sample-go', '--private'])
        self.assertEqual(json.loads(self.manifest.read_text())['verification']['command'][0], 'go')

    def test_refusals_before_any_github_write(self):
        cases = [(FakeRunner(auth=1), 'gh auth login'), (FakeRunner(exists=True), 'already exists'),
                 (FakeRunner(head='b' * 40), 'not the pinned')]
        for runner, message in cases:
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                quiet(sample.main_sample, ['--owner', 'me', '--manifest-out', str(self.manifest), '--yes'], runner)
            self.assertEqual(runner.writes(), [])
            self.assertFalse(self.manifest.exists())
        for argv in (['--owner=-bad'], ['--owner', 'me', '--name', '..'], ['--owner', 'a/b']):
            with self.subTest(argv=argv), self.assertRaises(ValueError):
                quiet(sample.main_sample, argv + ['--yes'], FakeRunner())
        self.manifest.write_text('{}')
        with self.assertRaisesRegex(ValueError, 'already exists'):
            quiet(sample.main_sample, ['--owner', 'me', '--manifest-out', str(self.manifest)], FakeRunner())

    def test_a_failure_after_create_never_deletes_and_says_so(self):
        for runner in (FakeRunner(remote='c' * 40), FakeRunner(fail_label=True)):
            with self.subTest(), self.assertRaisesRegex(ValueError, 'was not deleted'):
                quiet(sample.main_sample, ['--owner', 'me', '--manifest-out', str(self.manifest), '--yes'], runner)
            self.assertFalse(any('delete' in ' '.join(c) for c in runner.calls if c[0] == 'gh'))
            self.assertFalse(self.manifest.exists())

    def test_disabled_actions_are_a_visible_warning(self):
        status, out = quiet(sample.main_sample, ['--owner', 'me', '--manifest-out', str(self.manifest), '--yes'],
                            FakeRunner(actions='false'))
        self.assertEqual(status, 0)
        self.assertIn('WARNING: GitHub Actions are disabled', out)

    def test_the_annotated_baseline_tag_is_copied_without_a_git_warning(self):
        # Real git against a local source whose eval-v1 is an annotated tag
        # (#1126): the copy is the tagged commit on main, and git prints no
        # "refs/tags/eval-v1 ... is not a commit!" warning.
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / 'source'
            # The developer's own signing settings must not apply.
            identity = ['-c', 'user.name=t', '-c', 'user.email=t@example.com', '-c', 'commit.gpgsign=false',
                        '-c', 'tag.gpgsign=false']
            subprocess.run(['git', 'init', '--quiet', str(source)], check=True)
            subprocess.run(['git', '-C', str(source), *identity, 'commit', '--quiet', '--allow-empty', '-m', 'x'],
                           check=True)
            subprocess.run(['git', '-C', str(source), *identity, 'tag', '-a', 'eval-v1', '-m', 'baseline'], check=True)
            commit = subprocess.run(['git', '-C', str(source), 'rev-parse', 'HEAD'], check=True, capture_output=True,
                                    text=True).stdout.strip()
            errors, pushed = [], []

            def runner(argv, **kwargs):
                if argv[0] == 'git':
                    argv = [('file://' + str(source)) if a.startswith('https://github.com/') else a for a in argv]
                    result = subprocess.run(argv, capture_output=True, text=True, check=kwargs.get('check', True))
                    errors.append(result.stderr)
                    return result
                if argv[:3] == ['gh', 'repo', 'create']:
                    checkout = argv[argv.index('--source') + 1]
                    pushed.append(subprocess.run(['git', '-C', checkout, 'rev-parse', 'main'], capture_output=True,
                                                 text=True, check=True).stdout.strip())
                return FakeRunner(head=commit, remote=commit)(argv, **kwargs)
            with patch.dict(sample.SAMPLES['python'], commit=commit):
                status, _ = quiet(sample.main_sample, ['--owner', 'me', '--manifest-out', str(self.manifest), '--yes'],
                                  runner)
        self.assertEqual(status, 0)
        self.assertEqual(pushed, [commit])
        self.assertFalse([e for e in errors if 'not a commit' in e or 'warning' in e.lower()], errors)

    def test_sample_issues_exist_and_pass_the_admission_basics(self):
        for language, entry in sample.SAMPLES.items():
            template = sample.sample_manifest(language, 'me/x')
            self.assertEqual(template['repository'], 'me/x')
            for issue_id in entry['issues']:
                with self.subTest(issue=issue_id):
                    title, body = sample.corpus_issue(issue_id)
                    self.assertTrue(title)
                    sample.check_body(body)


class FirstIssueTests(unittest.TestCase):
    def test_dry_run_prints_body_and_label_steps_without_calls(self):
        runner = FakeRunner()
        with tempfile.TemporaryDirectory() as tmp:
            body_out = Path(tmp) / 'issue.md'
            status, out = quiet(sample.main_first_issue, ['--repository', 'me/ai-sdlc-sample-python',
                                                          '--body-out', str(body_out)], runner)
            self.assertIn('## Acceptance criteria', body_out.read_text())
        self.assertEqual(status, 0)
        self.assertEqual(runner.calls, [])
        self.assertIn('Title: Add textutil.is_pangram', out)
        self.assertIn('## Acceptance criteria', out)
        self.assertIn('gh issue edit NUMBER --repo me/ai-sdlc-sample-python --add-label ai-sdlc:shadow', out)
        self.assertNotIn('Note:', out)
        _, other = quiet(sample.main_first_issue, ['--repository', 'me/app'], runner)
        self.assertIn('Note: this sample issue', other)

    def test_yes_creates_the_missing_label_files_and_labels(self):
        runner = FakeRunner()
        status, out = quiet(sample.main_first_issue, ['--repository', 'me/ai-sdlc-sample-python', '--yes'], runner)
        self.assertEqual(status, 0)
        self.assertEqual([c[:3] for c in runner.writes()],
                         [['gh', 'label', 'create'], ['gh', 'issue', 'create'], ['gh', 'issue', 'edit']])
        self.assertEqual(runner.writes()[-1], ['gh', 'issue', 'edit', '7', '--repo', 'me/ai-sdlc-sample-python',
                                               '--add-label', 'ai-sdlc:shadow'])
        self.assertIn('is_pangram', runner.bodies[0])
        self.assertIn('Filed and labelled', out)

    def test_existing_label_is_kept_and_no_label_files_only(self):
        runner = FakeRunner(labels=json.dumps([{'name': 'ai-sdlc:shadow'}]))
        status, out = quiet(sample.main_first_issue, ['--repository', 'me/r', '--language', 'go', '--issue',
                                                      'go-trim-values', '--yes', '--no-label'], runner)
        self.assertEqual(status, 0)
        self.assertEqual([c[:3] for c in runner.writes()], [['gh', 'issue', 'create']])
        self.assertIn('TrimValues', runner.bodies[0])
        self.assertIn('not labelled', out)

    def test_readiness_refusals_are_checked_before_filing(self):
        # #1340: the same refusing readiness rules as admission.
        long = 'Change the `mathutil` package so callers stop reimplementing the check; tests sit beside it. ' * 2
        with self.assertRaisesRegex(ValueError, 'criteria-not-observable'):
            sample.check_body(long + '\n## Acceptance criteria\n\n- It works correctly.\n- Search is faster.\n')
        with self.assertRaisesRegex(ValueError, 'criteria-contradictory'):
            sample.check_body(long + '\n## Acceptance criteria\n\n- `Midpoint(2, 8)` returns 5.\n- `Midpoint(2, 8)` returns 6.\n')
        sample.check_body(long + '\n## Acceptance criteria\n\n- [ ] Heroes are sorted by name.\n- It works correctly.\n')
        # Nested conditions are kept (#1345 re-audit).
        sample.check_body(long + '\n## Acceptance criteria\n\n- For villains:\n  - `GET /api/item/{id}` returns `404`\n'
                          '- For heroes:\n  - `GET /api/item/{id}` returns `200`\n')
        # So are label lines, plain or bold (#1345 third audit).
        sample.check_body(long + '\n## Acceptance criteria\n\n**As an anonymous user**\n- `DELETE /api/heroes/{id}` returns `401`\n'
                          '\n**As an admin**\n- `DELETE /api/heroes/{id}` returns `204`\n')
        sample.check_body(long + '\n## Acceptance criteria\n\nFor villains:\n- `GET /api/item/{id}` returns `404`\n'
                          '\nFor heroes:\n- `GET /api/item/{id}` returns `200`\n')
        with self.assertRaisesRegex(ValueError, 'no list under it'):
            sample.check_body(long + '\n## Acceptance criteria\n\nSee the design document for the details.\n')

    def test_sub_headings_and_plus_bullets_hold_their_criteria(self):
        # #1347: ### groups inside the section keep their bullets and '+' is
        # a bullet marker; a ## heading still ends the section.
        long = 'Change the `mathutil` package so callers stop reimplementing the check; tests sit beside it. ' * 2
        sample.check_body(long + '\n## Acceptance criteria\n\n### Villains\n- `GET /api/villains/{id}` returns `404`\n'
                          '\n### Heroes\n- `GET /api/heroes/{id}` returns `404`\n\n## Notes\n- not a criterion\n')
        sample.check_body(long + '\n## Acceptance criteria\n+ `GET /api/heroes/{id}` returns `404`\n')
        with self.assertRaisesRegex(ValueError, 'no list under it'):
            sample.check_body(long + '\n## Acceptance criteria\n## Notes\n- `GET /x` returns `200`\n')

    def test_own_body_is_checked_before_anything_is_filed(self):
        with tempfile.TemporaryDirectory() as tmp:
            weak = Path(tmp) / 'weak.md'
            weak.write_text('Make it better.\n\n## Acceptance criteria\n\nIt is better.\n')
            runner = FakeRunner()
            with self.assertRaisesRegex(ValueError, 'needs-clarification'):
                quiet(sample.main_first_issue, ['--repository', 'me/r', '--title', 'T', '--body', str(weak), '--yes'],
                      runner)
            self.assertEqual(runner.calls, [])
            good = Path(tmp) / 'good.md'
            good.write_text('Report odd numbers from the `mathutil` package so callers stop writing n % 2 by hand '
                            'in every module that needs it.\n\n## Acceptance criteria\n\n- `is_odd(n)` reports odd n.\n')
            status, _ = quiet(sample.main_first_issue, ['--repository', 'me/r', '--title', 'Odd', '--body', str(good),
                                                        '--yes'], runner)
            self.assertEqual(status, 0)
        for argv in (['--repository', 'bad'], ['--repository', 'me/r', '--issue', 'go-trim-values'],
                     ['--repository', 'me/r', '--body', 'x.md'], ['--repository', 'me/r', '--label', ';rm']):
            with self.subTest(argv=argv), self.assertRaises(ValueError):
                quiet(sample.main_first_issue, argv, FakeRunner())

    def test_unrecognized_issue_url_stops_before_labelling(self):
        runner = FakeRunner(issue_url='something else')
        with self.assertRaisesRegex(ValueError, 'did not print an issue URL'):
            quiet(sample.main_first_issue, ['--repository', 'me/r', '--yes'], runner)
        self.assertNotIn(['gh', 'issue', 'edit'], [c[:3] for c in runner.calls])


class DispatchTests(unittest.TestCase):
    def test_install_dispatches_before_any_installer_step(self):
        for command, entry in (('sample-target', 'main_sample'), ('first-issue', 'main_first_issue')):
            with self.subTest(command=command), patch.object(sample, entry, return_value=0) as main, \
                    patch.object(install.install_config, 'resolve') as resolve, patch.object(install, 'run') as run:
                self.assertEqual(install.main([command, '--x']), 0)
            main.assert_called_once_with(['--x'])
            resolve.assert_not_called()
            run.assert_not_called()


if __name__ == '__main__':
    unittest.main()
