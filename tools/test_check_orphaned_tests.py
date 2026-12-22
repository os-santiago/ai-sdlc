"""Tests of the orphaned test file guard (issue #1599).

The guard's discovery is compared with unittest's own (the real-tool oracle,
in a subprocess per case), and the whole check runs against a fixture
repository: a set of workflows and test files built in a temporary
directory, with every form of invocation the guard reads.
"""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_orphaned_tests as guard  # noqa: E402

CASE = 'import unittest\n\n\nclass Case(unittest.TestCase):\n    def test_one(self):\n        pass\n'
MAIN = CASE + "\n\nif __name__ == '__main__':\n    unittest.main()\n"

ORACLE = textwrap.dedent('''
    import json, sys, unittest
    start, pattern, root = sys.argv[1:4]
    files = set()
    def walk(suite):
        for test in suite:
            if isinstance(test, unittest.TestSuite):
                walk(test)
            elif type(test).__name__ == '_FailedTest':
                raise SystemExit('import failure: %s' % test.id())
            else:
                files.add(sys.modules[type(test).__module__].__file__)
    walk(unittest.TestLoader().discover(start, pattern))
    import os
    print(json.dumps(sorted(os.path.relpath(f, root) for f in files)))
''')


def write(root, files):
    for name, text in files.items():
        path = Path(root) / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(textwrap.dedent(text))


class DiscoveryMatchesUnittest(unittest.TestCase):
    """discovered() loads exactly the files unittest discover loads."""

    TREE = {
        'start/test_a.py': CASE,
        'start/test_ab.py': CASE,
        'start/test_b_c.py': CASE,
        'start/testx.py': CASE,
        'start/Test_upper.py': CASE,
        'start/test-dash.py': CASE,  # not an importable module name
        'start/other.py': CASE,
        'start/plain/test_not_a_package.py': CASE,
        'start/pkg/__init__.py': '',
        'start/pkg/test_in_package.py': CASE,
        'start/pkg/inner/__init__.py': '',
        'start/pkg/inner/test_deep.py': CASE,
        'start/pkg/plain/test_under_package_plain.py': CASE,
    }
    PATTERNS = ['test*.py', 'test_a*.py', 'test_?b.py', '*.py', 'test_[ab]*.py', 'test_in_package.py',
                'Test_*.py', 'test_*_c.py', 'nothing.py']

    def test_every_pattern_agrees_with_the_real_loader(self):
        with tempfile.TemporaryDirectory() as root:
            write(root, self.TREE)
            for pattern in self.PATTERNS:
                with self.subTest(pattern=pattern):
                    result = subprocess.run(
                        [sys.executable, '-I', '-c', ORACLE, str(Path(root) / 'start'), pattern, root],
                        capture_output=True, text=True, timeout=60, check=True)
                    expected = json.loads(result.stdout)
                    self.assertEqual(guard.discovered(root, 'start', pattern), expected)


FILES = {
    'tools/test_covered.py': CASE,  # discover with the default pattern
    'tools/test_pattern_one.py': CASE,
    'tools/test_orphan.py': CASE,
    'tools/test_filtered.py': CASE,  # runs only where its change triggers nothing
    'tools/test_manual.py': CASE,  # allowlisted
    'tools/test_module.py': CASE,  # PYTHONPATH=tools -m unittest test_module
    'tools/test_dotted.py': CASE,  # -m unittest tools.test_dotted
    'tools/test_isolated.py': CASE,  # -I -m unittest tools.test_isolated: cwd is not on sys.path
    'tools/test_script_comment.py': CASE + '\n# unittest.main()\n',  # only a comment calls it
    'tools/test_script_selected.py': MAIN,  # python3 tools/test_script_selected.py -k one
    'tools/test_after_setup.py': CASE,  # after an assignment with a substitution
    'tools/test_script.py': MAIN,  # python3 tools/test_script.py
    'tools/test_script_no_main.py': CASE,  # a script run that runs no tests
    'tools/test_partial.py': CASE,  # -k only
    'tools/test_named_case.py': CASE,  # tools.test_named_case.Case only
    'tools/test_timeout.py': CASE,  # behind timeout and env assignments
    'deploy/tests/test_job_dir.py': CASE,  # job defaults working-directory
    'deploy/other/test_step_dir.py': CASE,  # step working-directory
    'ignored/test_ignored.py': CASE,  # its workflow's paths-ignore excludes it
    'neg/test_negated.py': CASE,  # its workflow's paths negate it
    'neg/test_kept.py': CASE,
}

WORKFLOWS = {
    'always.yml': '''
        name: always
        on:
          pull_request:
          push:
            branches: [main]
        jobs:
          unit:
            runs-on: ubuntu-latest
            steps:
              - uses: actions/checkout@v4
              - name: Run
                run: |
                  python3 -m unittest discover -s tools -p 'test_cov*.py' -v
                  python3 -m unittest discover tools "test_pattern_*.py"
                  PYTHONPATH=tools python3 -m unittest test_module
                  python3 -m unittest -v tools.test_dotted
                  python3 -I -m unittest tools.test_isolated
                  python3 tools/test_script_comment.py
                  python3 tools/test_script_selected.py -k one
                  IMAGE="$(echo image)"
                  export IMAGE
                  python3 -m unittest discover -s tools -p test_after_setup.py
                  python3 tools/test_script.py
                  python3 tools/test_script_no_main.py
                  python3 -m unittest discover -s tools -p test_partial.py -k one
                  python3 -m unittest tools.test_named_case.Case
                  FOO=1 timeout -s INT 300 python3 -m unittest discover -s tools -p test_timeout.py
              - run: |
                  echo "not a test run: python3 -m unittest is mentioned only in echo text"
              # A plain scalar holding ': ' is outside the decoder's subset: it
              # mentions a test run, so it is reported (fail closed).
              - run: echo "python3 -m unittest: undecodable"
          scoped:
            runs-on: ubuntu-latest
            defaults:
              run:
                working-directory: deploy/tests
            steps:
              - run: python3 -m unittest discover -s . -v
              - working-directory: deploy/other
                run: python3 -m unittest discover
    ''',
    'filtered.yml': '''
        name: filtered
        on:
          pull_request:
            paths: ['docs/**', '.github/workflows/filtered.yml']
        jobs:
          unit:
            runs-on: ubuntu-latest
            steps:
              - run: python3 -m unittest discover -s tools -p test_filtered.py -v
    ''',
    'ignore.yml': '''
        name: ignore
        on:
          pull_request:
            paths-ignore:
              - 'ignored/**'
        jobs:
          unit:
            runs-on: ubuntu-latest
            steps:
              - run: python3 -m unittest discover -s ignored -v
    ''',
    'negated.yml': '''
        name: negated
        on:
          pull_request:
            paths:
              - 'neg/**'
              - '!neg/test_negated.py'
        jobs:
          unit:
            runs-on: ubuntu-latest
            steps:
              - run: python3 -m unittest discover -s neg -v
    ''',
    'push-only.yml': '''
        name: push-only
        on: push
        jobs:
          unit:
            runs-on: ubuntu-latest
            steps:
              - run: python3 -m unittest discover -s tools -p test_orphan.py
    ''',
}


def fixture(root, files=FILES, workflows=WORKFLOWS):
    write(root, files)
    write(root, {'.github/workflows/' + name: text for name, text in workflows.items()})


def summary(findings):
    return sorted((finding.path, finding.message.split(' (')[0].split(':')[0]) for finding in findings)


class FixtureRepository(unittest.TestCase):

    def check(self, files=FILES, workflows=WORKFLOWS, allowlist=None):
        with tempfile.TemporaryDirectory() as root:
            fixture(root, files, workflows)
            return guard.check(root, {'tools/test_manual.py': 'needs a live cluster'}
                               if allowlist is None else allowlist)

    def test_reports_exactly_the_orphaned_files(self):
        self.assertEqual(summary(self.check()), sorted([
            ('.github/workflows/always.yml', 'job unit'),
            ('ignored/test_ignored.py', 'runs only in .github/workflows/ignore.yml, which no pull request '
                                        'changing this file triggers'),
            ('neg/test_negated.py', 'runs only in .github/workflows/negated.yml, which no pull request '
                                    'changing this file triggers'),
            ('tools/test_filtered.py', 'runs only in .github/workflows/filtered.yml, which no pull request '
                                       'changing this file triggers'),
            # push-only.yml runs it, but no pull request triggers that workflow.
            ('tools/test_orphan.py', 'runs only in .github/workflows/push-only.yml, which no pull request '
                                     'changing this file triggers'),
            ('tools/test_named_case.py', 'runs in no workflow'),
            ('tools/test_isolated.py', 'runs in no workflow'),
            ('tools/test_script_comment.py', 'runs in no workflow'),
            ('tools/test_script_selected.py', 'runs in no workflow'),
            ('tools/test_partial.py', 'runs in no workflow'),
            ('tools/test_script_no_main.py', 'runs in no workflow'),
        ]))

    def test_allowlist_entries_must_be_needed_and_justified(self):
        findings = self.check(allowlist={
            'tools/test_manual.py': 'needs a live cluster',
            'tools/test_covered.py': 'stale: CI already runs it',
            'tools/test_missing.py': 'the file was deleted',
            'tools/test_orphan.py': ' ',
        })
        messages = {(finding.path, finding.message) for finding in findings}
        self.assertIn(('tools/test_covered.py', 'allowlisted test file already runs in '
                       '.github/workflows/always.yml (remove the entry)'), messages)
        self.assertIn(('tools/test_missing.py', 'allowlisted test file does not exist (remove the entry)'), messages)
        self.assertIn(('tools/test_orphan.py', 'allowlist entry has no reason'), messages)
        self.assertNotIn('tools/test_manual.py', {finding.path for finding in findings})

    def test_without_the_allowlist_entry_the_manual_file_is_an_orphan(self):
        self.assertIn(('tools/test_manual.py', 'runs in no workflow'), summary(self.check(allowlist={})))

    def test_workflow_triggers_on_flow_and_scalar_forms(self):
        for on, triggered in (('[push, pull_request]', True), ('pull_request', True), ('push', False),
                              ("['push']", False), ('pull_request_target', True)):
            with self.subTest(on=on):
                lines = ('name: x\non: %s\njobs:\n  a:\n    steps:\n      - run: "true"\n' % on).splitlines()
                self.assertEqual(guard.pull_request_filter(lines)[0], triggered)


class FailsClosed(unittest.TestCase):
    """An invocation the scan cannot read with certainty is a finding."""

    CASES = {
        'pattern expansion': 'python3 -m unittest discover -s tools -p "$PATTERN"',
        'runner expression': "python3 -m unittest discover -s ${{ matrix.dir }} -p 'test_*.py'",
        'cd before the run': 'cd tools\npython3 -m unittest discover',
        'unclosed quote': "python3 -m unittest discover -s tools -p 'test_*.py",
        'unknown option': 'python3 -m unittest discover -s tools --frobnicate',
        'unmodelled runner': 'python3 -m pytest tools/test_orphan.py',
        'outside the repository': 'python3 -m unittest discover -s ../elsewhere',
        'unknown wrapper': 'nice -n 5 python3 -m unittest discover -s tools',
        'script word': 'bash -c "python3 -m unittest discover -s tools"',
        'branch': 'if false; then\n  python3 -m unittest discover -s tools -p test_orphan.py\nfi',
        'after exit': 'exit 0\npython3 -m unittest discover -s tools -p test_orphan.py',
        'after a condition': 'false && python3 -m unittest discover -s tools -p test_orphan.py\necho done',
        'after or': 'true || python3 -m unittest discover -s tools -p test_orphan.py',
        'env changes directory': 'env -C empty python3 -m unittest discover -s tools -p test_orphan.py',
        'other top-level directory': 'python3 -m unittest discover -s tools -t . -p test_orphan.py',
        'unquoted glob': 'python3 -m unittest discover -s tools -p test_*.py',
    }

    def test_each_unreadable_run_is_reported(self):
        for name, script in self.CASES.items():
            with self.subTest(name):
                workflow = ('name: x\non: pull_request\njobs:\n  unit:\n    runs-on: ubuntu-latest\n'
                            '    steps:\n      - run: |\n%s\n' % textwrap.indent(script, ' ' * 10))
                with tempfile.TemporaryDirectory() as root:
                    fixture(root, {'tools/test_orphan.py': CASE}, {})
                    write(root, {'.github/workflows/x.yml': workflow})
                    messages = [finding.message for finding in guard.check(root, {})]
                self.assertTrue(any(message.startswith('job unit: cannot read a test run') for message in messages),
                                messages)

    def test_a_load_tests_hook_is_reported(self):
        workflow = ('name: x\non: pull_request\njobs:\n  unit:\n    runs-on: ubuntu-latest\n'
                    '    steps:\n      - run: python3 -m unittest discover -s tools\n')
        for files in ({'tools/sub/__init__.py': 'def load_tests(loader, tests, pattern):\n'
                                                '    return loader.suiteClass()\n',
                       'tools/sub/test_x.py': CASE},
                      {'tools/test_x.py': CASE + '\n\ndef load_tests(loader, tests, pattern):\n    return tests\n'}):
            with self.subTest(files=sorted(files)), tempfile.TemporaryDirectory() as root:
                fixture(root, files, {'x.yml': workflow})
                messages = [finding.message for finding in guard.check(root, {})]
                self.assertTrue(any('defines load_tests' in message for message in messages), messages)

    def test_an_expression_working_directory_is_reported(self):
        workflow = textwrap.dedent('''
            name: x
            on: pull_request
            jobs:
              unit:
                runs-on: ubuntu-latest
                steps:
                  - working-directory: ${{ runner.temp }}/x
                    run: python3 -m unittest discover
        ''')
        with tempfile.TemporaryDirectory() as root:
            fixture(root, {'tools/test_orphan.py': CASE}, {'x.yml': workflow})
            messages = [finding.message for finding in guard.check(root, {})]
        self.assertTrue(any('working directory is an expression' in message for message in messages), messages)

    def test_an_unreadable_paths_filter_is_reported(self):
        for on in ('  pull_request:\n    paths: [docs/**\n',  # unclosed flow sequence
                   "  pull_request: {paths: ['docs/**']}\n",  # a flow mapping the decoder does not read
                   "  pull_request:\n    paths: 'docs/**'\n",  # a scalar, not a list
                   "  pull_request:\n    paths: ['?docs/**']\n"):  # ? with nothing before it
            with self.subTest(on=on), tempfile.TemporaryDirectory() as root:
                workflow = 'name: x\non:\n%sjobs:\n  a:\n    steps:\n      - run: "true"\n' % on
                fixture(root, {}, {'x.yml': workflow})
                messages = [finding.message for finding in guard.check(root, {})]
                self.assertTrue(any(message.startswith('cannot read the pull_request trigger')
                                    for message in messages), messages)


class GlobFilters(unittest.TestCase):
    """GitHub's paths filter syntax."""

    def test_matches(self):
        cases = [
            ('tools/*upgrade*.py', 'tools/test_model_upstream_runtime_upgrade.py', True),
            ('tools/*upgrade*.py', 'tools/sub/x_upgrade.py', False),
            ('tools/**', 'tools/sub/deeper/x.py', True),
            ('runtime/k8s/tools/**', 'runtime/k8s/tools/test_x.py', True),
            ('**/test_*.py', 'test_top.py', True),
            ('**/test_*.py', 'a/b/test_x.py', True),
            # GitHub: ? makes the preceding character optional, + repeats it.
            ('tools/test_?.py', 'tools/test.py', True),
            ('tools/test_?.py', 'tools/test_.py', True),
            ('tools/test_?.py', 'tools/test_a.py', False),
            ('tools/test_[0-9]+.py', 'tools/test_12.py', True),
            ('tools/test_[0-9]+.py', 'tools/test_.py', False),
            ('tools/test_[ab].py', 'tools/test_b.py', True),
            ('tools/install*', 'tools/install_images.py', True),
            ('tools/test.py', 'tools/testxpy', False),
        ]
        for pattern, path, expected in cases:
            with self.subTest(pattern=pattern, path=path):
                self.assertEqual(guard.filter_matches([pattern], path), expected)

    def test_a_later_negation_wins(self):
        self.assertFalse(guard.filter_matches(['tools/**', '!tools/test_x.py'], 'tools/test_x.py'))
        self.assertTrue(guard.filter_matches(['!tools/test_x.py', 'tools/**'], 'tools/test_x.py'))


class RepositoryWorkflows(unittest.TestCase):

    def test_the_known_orphans_from_issue_1599_now_run(self):
        """installer.yml runs both files, and a change to them triggers it."""
        root = guard.ROOT
        trigger, invocations, findings = guard.scan_workflow(root / '.github/workflows/installer.yml', root)
        self.assertEqual(findings, [])
        triggered, paths, ignore = trigger
        ran = {name for invocation in invocations for name in invocation.files}
        for name in ('tools/test_model_upstream_runtime_upgrade.py', 'tools/test_release_refresh_runtime_upgrade.py'):
            with self.subTest(name):
                self.assertIn(name, ran)
                self.assertTrue(triggered and guard.triggers(paths, ignore, name))


if __name__ == '__main__':
    unittest.main()
