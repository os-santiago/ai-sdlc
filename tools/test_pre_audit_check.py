#!/usr/bin/env python3
"""Tests for tools/pre_audit_check.py (issue #1774).

Every refusal has a positive twin: the same input without the refusing
condition passes. The fixtures build the sleep call text from pieces
(SLEEP below), so this file holds no real-clock wait of its own.
"""
import contextlib
import hashlib
import io
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import pre_audit_check as check  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
SLEEP = 'time' + '.sleep'
ASLEEP = 'asyncio' + '.sleep'
GO_SLEEP = 'time' + '.Sleep'
GIT_ENV = dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM='1',
               GIT_AUTHOR_NAME='t', GIT_AUTHOR_EMAIL='t@example.invalid',
               GIT_COMMITTER_NAME='t', GIT_COMMITTER_EMAIL='t@example.invalid')
PASSING_SUITE = 'import unittest\nclass T(unittest.TestCase):\n    def test_ok(self):\n        pass\n'
FAILING_SUITE = 'import unittest\nclass T(unittest.TestCase):\n    def test_fail(self):\n        self.fail("x")\n'


def git(root, *args):
    return subprocess.run(('git', *args), cwd=root, env=GIT_ENV, check=True,
                          capture_output=True, text=True).stdout.strip()


class Repo:
    """A temporary repository with tools/ and runtime/ and an origin/main ref."""

    def __init__(self, test):
        directory = tempfile.TemporaryDirectory()
        test.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        (self.root / 'tools').mkdir()
        (self.root / 'runtime').mkdir()
        self.write('tools/test_check_ok.py', PASSING_SUITE)
        self.write('tools/pre_audit_check_allowlist.txt', '# empty\n')
        for helper in check.HELPERS:
            self.write(helper, 'package p\n' if helper.endswith('.go') else '')
        git(self.root, 'init', '-q', '-b', 'main')
        self.commit('base')
        git(self.root, 'update-ref', 'refs/remotes/origin/main', 'HEAD')

    def write(self, name, text):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)

    def commit(self, message):
        git(self.root, 'add', '-A')
        git(self.root, 'commit', '-q', '--allow-empty', '-m', message)
        return git(self.root, 'rev-parse', 'HEAD')

    def run(self, **kwargs):
        return check.run(self.root, **kwargs)

    def clock(self):
        return check.check_clock(self.root, self.root / check.ALLOWLIST)


def names(findings):
    return [f.split(':', 1)[0] for f in findings]


class BaseTest(unittest.TestCase):
    def test_head_containing_base_passes(self):
        repo = Repo(self)
        repo.write('tools/x.txt', 'feature\n')
        repo.commit('feature')
        self.assertEqual(check.check_base(repo.root, 'origin/main'), [])

    def test_head_missing_base_commit_is_stale(self):
        repo = Repo(self)
        git(repo.root, 'checkout', '-q', '-b', 'feature')
        git(repo.root, 'checkout', '-q', 'main')
        repo.write('tools/main.txt', 'newer main\n')
        git(repo.root, 'update-ref', 'refs/remotes/origin/main', repo.commit('main moved'))
        git(repo.root, 'checkout', '-q', 'feature')
        findings = check.check_base(repo.root, 'origin/main')
        self.assertEqual(names(findings), ['stale-base'])
        self.assertIn('merge origin/main', findings[0])
        # Twin: after merging the moved main the same branch passes.
        git(repo.root, 'merge', '-q', '--no-edit', 'origin/main')
        self.assertEqual(check.check_base(repo.root, 'origin/main'), [])

    def test_missing_base_ref_is_refused_not_skipped(self):
        repo = Repo(self)
        git(repo.root, 'update-ref', '-d', 'refs/remotes/origin/main')
        findings = check.check_base(repo.root, 'origin/main')
        self.assertEqual(names(findings), ['base-missing'])
        self.assertIn('git fetch origin main', findings[0])

    def test_ancestry_error_is_refused(self):
        # merge-base --is-ancestor exits 128 (not 0 or 1) on an error: never a pass.
        repo = Repo(self)
        real = check.git

        def failing(root, *args):
            if args[:2] == ('merge-base', '--is-ancestor'):
                return subprocess.CompletedProcess(args, 128, '', 'fatal: bad object\n')
            return real(root, *args)

        with mock.patch.object(check, 'git', failing):
            findings = check.check_base(repo.root, 'origin/main')
        self.assertEqual(findings, ['stale-base: cannot compare HEAD with origin/main: fatal: bad object'])
        self.assertEqual(check.check_base(repo.root, 'origin/main'), [])

    def test_outside_a_repository_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            self.assertEqual(names(check.check_base(Path(directory), 'origin/main')), ['base-missing'])


class CleanTreeTest(unittest.TestCase):
    def test_clean_tree_passes(self):
        self.assertEqual(check.check_clean(Repo(self).root), [])

    def test_modified_tracked_file_is_refused(self):
        repo = Repo(self)
        repo.write('tools/test_check_ok.py', PASSING_SUITE + '# edited\n')
        self.assertEqual(names(check.check_clean(repo.root)), ['dirty-tree'])

    def test_untracked_file_is_refused(self):
        repo = Repo(self)
        repo.write('tools/test_new.py', PASSING_SUITE)
        self.assertEqual(names(check.check_clean(repo.root)), ['dirty-tree'])
        # Twin: once committed, the same file passes.
        repo.commit('add')
        self.assertEqual(check.check_clean(repo.root), [])

    def test_status_failure_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            self.assertEqual(names(check.check_clean(Path(directory))), ['dirty-tree'])

    def test_status_does_not_refresh_the_index(self):
        # A stat-only change makes a plain `git status` rewrite .git/index.
        repo = Repo(self)
        target = repo.root / 'tools/test_check_ok.py'
        stat = target.stat()
        os.utime(target, (stat.st_atime + 100, stat.st_mtime + 100))
        index = (repo.root / '.git/index').read_bytes()
        self.assertEqual(check.check_clean(repo.root), [])
        self.assertEqual((repo.root / '.git/index').read_bytes(), index)

    def test_untracked_file_hidden_by_git_config_is_refused(self):
        repo = Repo(self)
        git(repo.root, 'config', 'status.showUntrackedFiles', 'no')
        repo.write('runtime/k8s/x/new_test.go', 'package x\n')
        self.assertEqual(names(check.check_clean(repo.root)), ['dirty-tree'])

    def test_allow_dirty_skips_only_the_clean_check(self):
        repo = Repo(self)
        repo.write('tools/test_new.py', PASSING_SUITE)
        self.assertEqual(names(repo.run(skip_suites=True)), ['dirty-tree'])
        self.assertEqual(repo.run(skip_suites=True, allow_dirty=True), [])


class SuitesTest(unittest.TestCase):
    def test_passing_suites_pass(self):
        self.assertEqual(check.check_suites(Repo(self).root, 120), [])

    def test_failing_suite_is_refused(self):
        repo = Repo(self)
        repo.write('tools/test_check_broken.py', FAILING_SUITE)
        with contextlib.redirect_stderr(io.StringIO()):
            findings = check.check_suites(repo.root, 120)
        self.assertEqual(names(findings), ['suites-failed'])
        self.assertIn("discover -s tools -p test_check_*.py", findings[0])

    def test_only_test_check_files_are_run(self):
        repo = Repo(self)
        repo.write('tools/test_other.py', FAILING_SUITE)
        self.assertEqual(check.check_suites(repo.root, 120), [])

    def test_empty_discovery_is_refused(self):
        repo = Repo(self)
        (repo.root / 'tools/test_check_ok.py').unlink()
        self.assertEqual(names(check.check_suites(repo.root, 120)), ['suites-empty'])
        repo.write('tools/test_check_empty.py', 'import unittest\n')
        self.assertEqual(names(check.check_suites(repo.root, 120)), ['suites-empty'])
        # Python before 3.12 exits 0 and prints "Ran 0 tests".
        old = subprocess.CompletedProcess((), 0, '', '\n---\nRan 0 tests in 0.000s\n\nOK\n')
        with mock.patch.object(check.subprocess, 'run', return_value=old):
            self.assertEqual(names(check.check_suites(repo.root, 120)), ['suites-empty'])
        ok = subprocess.CompletedProcess((), 0, '', '.\n---\nRan 1 test in 0.001s\n\nOK\n')
        with mock.patch.object(check.subprocess, 'run', return_value=ok):
            self.assertEqual(check.check_suites(repo.root, 120), [])
        # Twin: one test is enough.
        repo.write('tools/test_check_one.py', PASSING_SUITE)
        self.assertEqual(check.check_suites(repo.root, 120), [])

    def test_suite_timeout_is_refused(self):
        findings = check.check_suites(Repo(self).root, 0.001)
        self.assertEqual(names(findings), ['suites-timeout'])


class PythonWaitTest(unittest.TestCase):
    def waits(self, source):
        return check.python_waits(textwrap.dedent(source))

    def test_non_zero_literal_is_a_wait_and_zero_is_not(self):
        self.assertEqual(len(self.waits(f'import time\n{SLEEP}(0.5)\n')), 1)
        self.assertEqual(self.waits(f'import time\n{SLEEP}(0)\n{SLEEP}(0.0)\n{SLEEP}(secs=0)\n'), [])

    def test_variable_and_expression_arguments_are_waits(self):
        waits = self.waits(f'import time\n{SLEEP}(delay)\n{SLEEP}(max(1 - x, 0))\n{SLEEP}(secs=d)\n')
        self.assertEqual([line for line, _ in waits], [2, 3, 4])

    def test_aliases_are_resolved(self):
        self.assertEqual(len(self.waits('import time as clock\nclock.sleep(0.01)\n')), 1)
        self.assertEqual(len(self.waits('from time import sleep as nap\nnap(1)\n')), 1)
        self.assertEqual(len(self.waits('from time import sleep\nsleep(1)\n')), 1)

    def test_unrelated_sleep_names_are_not_waits(self):
        self.assertEqual(self.waits('def sleep(s):\n    pass\nsleep(1)\n'), [])
        self.assertEqual(self.waits('class C:\n    def sleep(self, s): pass\nC().sleep(1)\n'), [])
        self.assertEqual(self.waits(f'import time as clock\n{SLEEP}(1)\n'), [])

    def test_reference_passed_as_a_value_is_a_wait(self):
        waits = self.waits('import time\nrun(side_effect=time.sleep)\n')
        self.assertEqual(len(waits), 1)
        self.assertIn('reference', waits[0][1])
        self.assertEqual(self.waits("from unittest import mock\nmock.patch('time.sleep')\n"), [])

    def test_child_script_string_is_a_wait_unless_zero(self):
        waits = self.waits(f"run(['python', '-c', 'import time;{SLEEP}(60)'])\n")
        self.assertEqual(len(waits), 1)
        self.assertIn('child script', waits[0][1])
        self.assertEqual(self.waits(f"run(['python', '-c', 'import time;{SLEEP}(0)'])\n"), [])

    def test_patched_sleep_is_the_fake_clock(self):
        source = (f'import time\nfrom unittest import mock\n'
                  f'with mock.patch("time.sleep") as fake:\n    {SLEEP}(5)\n    run(time.sleep)\n'
                  f'with mock.patch.object(time, "sleep"):\n    {SLEEP}(5)\n'
                  f'@mock.patch("time.sleep")\ndef test(fake):\n    {SLEEP}(5)\n')
        self.assertEqual(self.waits(source), [])

    def test_sleep_outside_the_patched_body_is_a_wait(self):
        source = (f'import time\nfrom unittest import mock\n'
                  f'with mock.patch("time.sleep"):\n    pass\n{SLEEP}(5)\n'
                  f'with mock.patch("os.getpid"):\n    {SLEEP}(5)\n'
                  f'with mock.patch.object(os, "sleep"):\n    {SLEEP}(5)\n'
                  f'@mock.patch("time.sleep")\ndef test(fake):\n    pass\n{SLEEP}(5)\n')
        self.assertEqual([line for line, _ in self.waits(source)], [5, 7, 9, 13])

    def test_child_script_in_a_patched_body_is_still_a_wait(self):
        source = (f'from unittest import mock\nwith mock.patch("time.sleep"):\n'
                  f'    run(["python", "-c", "import time;{SLEEP}(9)"])\n')
        self.assertEqual([line for line, _ in self.waits(source)], [3])

    def test_unverifiable_patch_replacements_are_not_the_fake(self):
        for patch in ('mock.patch("time.sleep", wraps=time.sleep)', 'mock.patch("time.sleep", new=fake)',
                      'mock.patch("time.sleep", side_effect=hook)', 'mock.patch("time.sleep", fake)',
                      'mock.patch("time.sleep", **options)', 'mock.patch.object(time, "sleep", fake)',
                      'mock.patch.object(time, "sleep", new_callable=Fake)'):
            with self.subTest(patch=patch):
                source = f'import time\nfrom unittest import mock\nwith {patch}:\n    {SLEEP}(1)\n'
                self.assertIn(4, [line for line, _ in self.waits(source)])
        # Twin: return_value only shapes the mock's answer.
        source = f'import time\nfrom unittest import mock\nwith mock.patch("time.sleep", return_value=None):\n    {SLEEP}(1)\n'
        self.assertEqual(self.waits(source), [])

    def test_name_imported_before_the_patch_keeps_the_real_sleep(self):
        source = (f'import time\nfrom time import sleep\nfrom unittest import mock\n'
                  f'with mock.patch("time.sleep"):\n    sleep(1)\n    run(sleep)\n    {SLEEP}(2)\n')
        self.assertEqual([line for line, _ in self.waits(source)], [5, 6])

    def test_closure_defined_in_a_patched_body_is_not_patched(self):
        source = (f'import time\nfrom unittest import mock\n'
                  f'with mock.patch("time.sleep"):\n'
                  f'    later = lambda: {SLEEP}(1)\n'
                  f'    def poll():\n        {SLEEP}(2)\n'
                  f'    {SLEEP}(3)\n'
                  f'@mock.patch("time.sleep")\ndef test(fake):\n'
                  f'    def inner():\n        {SLEEP}(4)\n    {SLEEP}(5)\n    return inner\n')
        self.assertEqual([line for line, _ in self.waits(source)], [4, 6, 11])

    def test_every_lazy_scope_in_a_patched_body_is_a_wait(self):
        scopes = {
            'lambda': f'    later = lambda: {SLEEP}(1)\n',
            'nested def': f'    def poll():\n        {SLEEP}(1)\n',
            'nested async def': f'    async def poll():\n        {SLEEP}(1)\n',
            'method in a class body': f'    class C:\n        def m(self):\n            {SLEEP}(1)\n',
            'generator expression': f'    pending = ({SLEEP}(1) for _ in range(3))\n',
            'generator condition': f'    pending = (x for x in xs if {SLEEP}(1))\n',
            'later generator iterable': f'    pending = (y for x in xs for y in [{SLEEP}(1)])\n',
            'async generator expression': f'    pending = ({SLEEP}(1) async for _ in source())\n',
            'thread target lambda': f'    threading.Thread(target=lambda: {SLEEP}(1)).start()\n',
            'thread target def': f'    def work():\n        {SLEEP}(1)\n    threading.Thread(target=work).start()\n',
        }
        for scope, body in scopes.items():
            for patch in ('with mock.patch("time.sleep"):\n', '@mock.patch("time.sleep")\ndef test(fake):\n'):
                with self.subTest(scope=scope, patch=patch):
                    source = f'import threading, time\nfrom unittest import mock\n{patch}{body}'
                    self.assertEqual(len(self.waits(source)), 1)

    def test_eager_scopes_in_a_patched_body_are_the_fake(self):
        scopes = {
            'class body': f'    class C:\n        X = {SLEEP}(1)\n',
            'list comprehension': f'    [{SLEEP}(1) for _ in range(3)]\n',
            'set comprehension': f'    {{{SLEEP}(1) for _ in range(3)}}\n',
            'dict comprehension': f'    {{k: {SLEEP}(1) for k in range(3)}}\n',
            'first generator iterable': f'    pending = (x for x in [{SLEEP}(1)])\n',
            'thread target looked up in the body': '    threading.Thread(target=time.sleep, args=(1,)).start()\n',
            'lambda default': f'    later = lambda d={SLEEP}(1): d\n',
        }
        for scope, body in scopes.items():
            with self.subTest(scope=scope):
                source = f'import threading, time\nfrom unittest import mock\nwith mock.patch("time.sleep"):\n{body}'
                self.assertEqual(self.waits(source), [])

    def dotted(self, files, target='helper.time.sleep', test='tools/test_x.py'):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        for name, text in files.items():
            (root / name).parent.mkdir(parents=True, exist_ok=True)
            (root / name).write_text(text)
        source = f'import time\nfrom unittest import mock\nwith mock.patch("{target}"):\n    {SLEEP}(5)\n'
        (root / test).parent.mkdir(parents=True, exist_ok=True)
        return check.python_waits(source, root / test, root)

    def test_dotted_patch_target_resolving_to_the_standard_module_is_the_fake(self):
        self.assertEqual(self.dotted({'tools/helper.py': 'import os\nimport time\n'}), [])
        self.assertEqual(self.dotted({'tools/helper.py': 'import time\n'}, target='tools.helper.time.sleep'), [])
        self.assertEqual(self.dotted({'pkg/mod/__init__.py': 'import time\n'}, target='pkg.mod.time.sleep'), [])
        self.assertEqual(self.dotted({'tools/helper.py': 'import time as time\n'}), [])
        # Local bindings of the name leave the module's time alone.
        local = ('import time\ndef f(time):\n    return time\n'
                 'def g():\n    time = 1\n    import os as time\n'
                 'lambda time: time\nclass C:\n    time = 2\n[time for time in range(2)]\n')
        self.assertEqual(self.dotted({'tools/helper.py': local}), [])
        # A bare annotation binds nothing.
        self.assertEqual(self.dotted({'tools/helper.py': 'import time\ntime: object\n'}), [])

    def test_dotted_patch_target_not_resolving_to_the_standard_module_is_a_wait(self):
        cases = {
            'from import': {'tools/helper.py': 'from fakes import time\n'},
            'aliased other module': {'tools/helper.py': 'import fakes as time\n'},
            'rebound': {'tools/helper.py': 'import time\ntime = Fake()\n'},
            'deleted': {'tools/helper.py': 'import time\ndel time\n'},
            'conditional import': {'tools/helper.py': 'if FAST:\n    import time\n'},
            'function named time': {'tools/helper.py': 'import time\ndef time():\n    pass\n'},
            'global rebinding': {'tools/helper.py': 'import time\ndef f():\n    global time\n'},
            'global rebinding in a method': {'tools/helper.py': 'import time\nclass C:\n    def m(self):\n'
                                                                '        global time\n        time = 1\n'},
            'annotated assignment': {'tools/helper.py': 'import time\ntime: object = None\n'},
            'rebound in a module-level block': {'tools/helper.py': 'import time\nif X:\n    time = None\n'},
            'walrus in a comprehension': {'tools/helper.py': 'import time\n[(time := x) for x in xs]\n'},
            'decorator rebinding': {'tools/helper.py': 'import time\n@d(time := 1)\ndef f():\n    pass\n'},
            'class named time': {'tools/helper.py': 'import time\nclass time:\n    pass\n'},
            'star import': {'tools/helper.py': 'import time\nfrom fakes import *\n'},
            'submodule import': {'tools/helper.py': 'import time.fake\n'},
            'no import': {'tools/helper.py': 'x = 1\n'},
            'syntax error': {'tools/helper.py': 'import time\ndef broken(:\n'},
            'module missing': {},
            'package with a time submodule': {'tools/helper/__init__.py': 'import time\n',
                                              'tools/helper/time.py': 'def sleep(s):\n    pass\n'},
            'two candidate modules': {'tools/helper.py': 'import time\n', 'helper.py': 'import time\n'},
        }
        for case, files in cases.items():
            with self.subTest(case=case):
                self.assertEqual(len(self.dotted(files)), 1)
        # Not an identifier path, and no file to resolve from.
        self.assertEqual(len(self.dotted({'tools/helper.py': 'import time\n'}, target='tools/helper.time.sleep')), 1)
        source = f'import time\nfrom unittest import mock\nwith mock.patch("helper.time.sleep"):\n    {SLEEP}(5)\n'
        self.assertEqual(len(check.python_waits(source)), 1)

    def test_dotted_patch_target_is_looked_up_only_up_to_the_root(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        outside = Path(directory.name)
        (outside / 'helper.py').write_text('import time\n')
        (outside / 'repo/tools').mkdir(parents=True)
        source = f'import time\nfrom unittest import mock\nwith mock.patch("helper.time.sleep"):\n    {SLEEP}(5)\n'
        self.assertEqual(len(check.python_waits(source, outside / 'repo/tools/test_x.py', outside / 'repo')), 1)

    def test_asyncio_sleep_is_a_wait(self):
        self.assertEqual(len(self.waits(f'import asyncio\n{ASLEEP}(1)\n')), 1)
        self.assertEqual(len(self.waits('from asyncio import sleep as nap\nnap(0.5)\n')), 1)
        self.assertEqual(len(self.waits(f'import asyncio\nrun(side_effect={ASLEEP})\n')), 1)
        self.assertEqual(len(self.waits(f"run(['python', '-c', 'import asyncio;{ASLEEP}(3)'])\n")), 1)
        with self.assertRaises(ValueError):
            self.waits('from asyncio import *\n')
        # Twins: asyncio.sleep(0) only yields; a patched asyncio.sleep is the fake.
        self.assertEqual(self.waits(f'import asyncio\n{ASLEEP}(0)\n{ASLEEP}(delay=0)\n'), [])
        self.assertEqual(self.waits(f'import asyncio\nfrom unittest import mock\n'
                                    f'with mock.patch("asyncio.sleep"):\n    {ASLEEP}(1)\n'), [])
        # Patching one module's sleep does not fake the other's.
        self.assertEqual(len(self.waits(f'import asyncio, time\nfrom unittest import mock\n'
                                        f'with mock.patch("time.sleep"):\n    {ASLEEP}(1)\n')), 1)

    def test_child_script_line_is_reported(self):
        source = 'X = """\nimport time\n' + SLEEP + '(5)\n"""\n'
        self.assertEqual([line for line, _ in check.python_waits(source)], [3])

    def test_star_import_and_syntax_errors_are_unreadable(self):
        with self.assertRaises(ValueError):
            self.waits('from time import *\n')
        with self.assertRaises(SyntaxError):
            self.waits('def broken(:\n')


SYNCTEST = '"testing"\n\t"testing/synctest"\n\t"time"'


class GoWaitTest(unittest.TestCase):
    def go(self, body, imports='"testing"\n\t"time"'):
        return check.go_waits(f'package p\n\nimport (\n\t{imports}\n)\n\n{body}\n')

    def test_sleep_in_code_is_a_wait_and_zero_is_not(self):
        waits = self.go(f'func TestX(t *testing.T) {{\n\t{GO_SLEEP}(10 * time.Millisecond)\n}}')
        self.assertEqual(waits, [(9, GO_SLEEP + '(10 * time.Millisecond)')])
        self.assertEqual(self.go(f'func TestX(t *testing.T) {{ {GO_SLEEP}(0) }}'), [])

    def test_comments_and_strings_are_not_waits(self):
        body = (f'// {GO_SLEEP}(1)\n/* {GO_SLEEP}(2) */\n'
                f'var a = "{GO_SLEEP}(3)"\nvar b = `{GO_SLEEP}(4)`\nvar c = \'"\'\n')
        self.assertEqual(self.go(body), [])

    def test_synctest_bubble_is_a_fake_clock(self):
        body = (f'func TestX(t *testing.T) {{\n\tsynctest.Test(t, func(t *testing.T) {{\n'
                f'\t\t{GO_SLEEP}(time.Minute) // fake clock (")\n\t}})\n'
                f'\t{GO_SLEEP}(time.Second)\n}}')
        waits = self.go(body, imports=SYNCTEST)
        self.assertEqual([line for line, _ in waits], [13])
        # Without the testing/synctest import, synctest is some other package.
        self.assertEqual([line for line, _ in self.go(body)], [10, 12])
        self.assertEqual(len(self.go(body, imports='"testing"\n\tsynctest "example.com/fake"\n\t"time"')), 2)

    def test_space_and_comments_around_the_selector(self):
        for call in ('time . Sleep (1)', 'time.Sleep /* why */ (1)', 'time.\n\tSleep(1)'):
            with self.subTest(call=call):
                self.assertEqual(len(self.go(f'func f() {{ {call} }}')), 1)
        body = (f'func TestX(t *testing.T) {{\n\tsynctest.Test /* why */ (t, func(t *testing.T) {{\n'
                f'\t\t{GO_SLEEP}(time.Minute)\n\t}})\n}}')
        self.assertEqual(self.go(body, imports=SYNCTEST), [])
        self.assertEqual(self.go('func f() { notime.Sleep(1); x.time.Sleep(1) }'), [])

    def test_only_the_bubble_callback_body_is_exempt(self):
        early = (f'func TestX(t *testing.T) {{\n\tsynctest.Test(\n\t\tfunc() *testing.T {{\n'
                 f'\t\t\t{GO_SLEEP}(time.Second)\n\t\t\treturn t\n\t\t}}(),\n'
                 f'\t\tfunc(t *testing.T) {{ {GO_SLEEP}(time.Minute) }},\n\t)\n}}')
        self.assertEqual([line for line, _ in self.go(early, imports=SYNCTEST)], [12])
        named = f'func run(t *testing.T) {{ {GO_SLEEP}(1) }}\nfunc TestX(t *testing.T) {{ synctest.Test(t, run) }}'
        self.assertEqual(len(self.go(named, imports=SYNCTEST)), 1)
        trailing = f'func TestX(t *testing.T) {{ synctest.Run(func() {{ {GO_SLEEP}(1) }},\n) }}'
        self.assertEqual(self.go(trailing, imports=SYNCTEST), [])
        invoked = (f'func TestX(t *testing.T) {{ synctest.Test(t, func() func(*testing.T) {{\n'
                   f'\t{GO_SLEEP}(time.Second)\n\treturn func(*testing.T) {{}}\n}}()) }}')
        self.assertEqual(len(self.go(invoked, imports=SYNCTEST)), 1)

    def test_select_case_split_across_lines_is_not_a_wait(self):
        body = ('func f() {\n\tselect {\n\tcase // failure bound\n\t\t<-time.After(time.Second):\n'
                '\tcase v, ok :=\n\t\t<-time.Tick(time.Second):\n\t\t_, _ = v, ok\n'
                '\t\t<-time.After(time.Second)\n\t}\n\tvar casement = 1\n\t_ = casement\n'
                '\t<-time.After(time.Second)\n}')
        self.assertEqual([line for line, _ in self.go(body)], [15, 19])

    def test_synctest_alias_is_resolved_from_its_import(self):
        def bubble(name):
            return f'func TestX(t *testing.T) {{ {name}.Test(t, func(t *testing.T) {{ {GO_SLEEP}(1) }}) }}'
        self.assertEqual(self.go(bubble('st'), imports='"testing"\n\tst "testing/synctest"\n\t"time"'), [])
        self.assertEqual(self.go(bubble('synctest'), imports='"testing"\n\tsynctest "testing/synctest"\n\t"time"'), [])
        refused = {
            'name not bound to the package': (bubble('synctest'), '"testing"\n\tst "testing/synctest"\n\t"time"'),
            'blank import and a fake package': (bubble('synctest'),
                                                '"testing"\n\t_ "testing/synctest"\n\tsynctest "example.com/fake"\n\t"time"'),
            'blank import only': (bubble('synctest'), '"testing"\n\t_ "testing/synctest"\n\t"time"'),
            'dot import': (bubble('synctest'), '"testing"\n\t. "testing/synctest"\n\t"time"'),
            'dot import unqualified': (f'func TestX(t *testing.T) {{ Test(t, func(t *testing.T) {{ {GO_SLEEP}(1) }}) }}',
                                       '"testing"\n\t. "testing/synctest"\n\t"time"'),
            'another import by the same name': (bubble('synctest'),
                                                SYNCTEST + '\n\t"example.com/x/synctest"'),
            'another import aliased to the name': (bubble('st'),
                                                   '"testing"\n\tst "testing/synctest"\n\tst "example.com/fake"\n\t"time"'),
        }
        for case, (body, imports) in refused.items():
            with self.subTest(case=case):
                self.assertEqual(len(self.go(body, imports=imports)), 1)

    def test_only_import_declarations_hold_import_paths(self):
        bubble = f'synctest.Test(t, func(t *testing.T) {{ {GO_SLEEP}(1) }})'
        indented = (f'package p\n\nimport (\n\t{SYNCTEST}\n)\n\n'
                    f'  func helper() string {{ return "testing/synctest" }}\n'
                    f'func TestX(t *testing.T) {{ {bubble} }}\n')
        self.assertEqual(check.go_waits(indented), [])
        single = (f'package p; import "testing"; import "testing/synctest"; import "time"\n'
                  f'func TestX(t *testing.T) {{ {bubble} }}\n')
        self.assertEqual(check.go_waits(single), [])
        aliased = (f'package p\nimport "testing"\nimport st "testing/synctest"\nimport "time"\n'
                   f'func TestX(t *testing.T) {{ {bubble.replace("synctest.", "st.")} }}\n')
        self.assertEqual(check.go_waits(aliased), [])
        # Twin: a second real import binding the name still makes no bubble.
        twice = indented.replace('"time"', '"time"\n\t"example.com/x/synctest"')
        self.assertEqual(len(check.go_waits(twice)), 1)
        with self.assertRaises(ValueError):
            check.go_waits('func f() {}\n')
        with self.assertRaises(ValueError):
            check.go_waits('package p\nimport x\n')

    def test_shadowed_synctest_name_makes_no_bubble(self):
        call = f'synctest.Test(t, func(t *testing.T) {{ {GO_SLEEP}(1) }})'
        bodies = {
            'short declaration': f'func TestX(t *testing.T) {{\n\tsynctest := fake{{}}\n\t{call}\n}}',
            'short declaration in a list': f'func TestX(t *testing.T) {{\n\tok, synctest := 1, fake{{}}\n\t{call}\n}}',
            'short declaration first in a list': f'func TestX(t *testing.T) {{\n\tif synctest, ok := x.(fake); ok {{ {call} }}\n}}',
            'range variable': f'func TestX(t *testing.T) {{\n\tfor _, synctest := range fakes {{ {call} }}\n}}',
            'var': f'var synctest fake\nfunc TestX(t *testing.T) {{ {call} }}',
            'var list': f'var a, synctest = 1, fake{{}}\nfunc TestX(t *testing.T) {{ {call} }}',
            'var block': f'var (\n\tsynctest = fake{{}}\n)\nfunc TestX(t *testing.T) {{ {call} }}',
            'typed var block': f'var (\n\ta = 1\n\tsynctest fake\n)\nfunc TestX(t *testing.T) {{ {call} }}',
            'var block list': f'func TestX(t *testing.T) {{\n\tvar (\n\t\t_, synctest = 0, fake{{}}\n\t)\n\t{call}\n}}',
            'typed var block list': f'var (\n\ta, synctest fake\n)\nfunc TestX(t *testing.T) {{ {call} }}',
            'one-line var block': f'func TestX(t *testing.T) {{\n\tvar (_, synctest = 0, fake{{}})\n\t{call}\n}}',
            'var block after a semicolon': f'func TestX(t *testing.T) {{\n\tvar (a = 1; synctest = fake{{}})\n\t{call}\n}}',
            'const': f'const synctest = 1\nfunc TestX(t *testing.T) {{ {call} }}',
            'type': f'type synctest struct{{}}\nfunc TestX(t *testing.T) {{ {call} }}',
            'parameter': f'func helper(t *testing.T, synctest fake) {{ {call} }}',
            'first parameter': f'func helper(synctest fake, t *testing.T) {{ {call} }}',
            'grouped parameter': f'func helper(synctest, other fake) {{ {call} }}',
        }
        for case, body in bodies.items():
            with self.subTest(case=case):
                self.assertEqual(len(self.go(body, imports=SYNCTEST)), 1)
        # Twin: uses of the name that declare nothing keep the bubble.
        uses = f'func TestX(t *testing.T) {{\n\tx := synctest.Wait\n\t_ = x\n\t{call}\n\tif a == b {{}}\n}}'
        self.assertEqual(self.go(uses, imports=SYNCTEST), [])

    def test_receive_in_a_switch_case_is_a_wait(self):
        body = ('func f(x int) {\n'
                '\tswitch {\n\tcase <-time.After(time.Second) == zero:\n\t}\n'
                '\tselect {\n\tcase <-time.After(time.Second):\n\t}\n'
                '\tswitch x {\n\tcase 1:\n\t\tselect {\n\t\tcase <-time.After(time.Second):\n\t\t}\n\t}\n'
                '\tselect {\n\tcase v := <-ch:\n\t\tswitch {\n\t\tcase <-time.Tick(time.Second) == v:\n\t\t}\n\t}\n'
                '\tselect {\n\tcase <-ch:\n\t\tif x > 0 {\n\t\t\t_ = 1\n\t\t}\n'
                '\tcase <-time.After(time.Second):\n\t}\n}')
        self.assertEqual([line for line, _ in self.go(body)], [10, 24])

    def test_backtick_import_paths_are_read(self):
        with self.assertRaises(ValueError):
            self.go('', imports='clock `time`')
        self.assertEqual(self.go('', imports='`time`'), [])
        bubble = f'func TestX(t *testing.T) {{ synctest.Test(t, func(t *testing.T) {{ {GO_SLEEP}(1) }}) }}'
        self.assertEqual(self.go(bubble, imports='"testing"\n\t`testing/synctest`\n\t"time"'), [])

    def test_sleep_used_as_a_value_is_a_wait(self):
        self.assertEqual(len(self.go('var pause = time.Sleep')), 1)
        self.assertEqual(len(self.go('func f() { run(time.Sleep) }')), 1)
        self.assertEqual(self.go('type s struct{ time.Duration }\nvar x = time.Second'), [])
        self.assertEqual(self.go('var s = mypkg.time.Sleep; var t = Sleeper; var u = time.Sleeper'), [])

    def test_standalone_receive_from_a_timer_is_a_wait(self):
        body = ('func f() {\n\t<-time.After(time.Second)\n\tv := <- time . Tick (time.Second)\n'
                '\t_ = v\n\tselect {\n\tcase <-time.After(time.Second):\n'
                '\tcase t := <-time.Tick(time.Second):\n\t\t_ = t\n\t}\n\t<-time.After(0)\n}')
        self.assertEqual([line for line, _ in self.go(body)], [9, 10])
        bubble = f'func TestX(t *testing.T) {{ synctest.Test(t, func(t *testing.T) {{ <-time.After(time.Hour) }}) }}'
        self.assertEqual(self.go(bubble, imports=SYNCTEST), [])

    def test_aliased_time_import_with_comments_is_unreadable(self):
        for imports in ('clock /* real */ "time"', 'clock "time" /* real */', 'clock // why\n\t"time"'):
            with self.subTest(imports=imports), self.assertRaises(ValueError):
                self.go('', imports=imports)
        with self.assertRaises(ValueError):
            check.go_waits('package p\n\nimport (clock "time")\n')
        self.assertEqual(self.go('', imports='/* clock */ "time"'), [])
        self.assertEqual(self.go('var s = fmt.Sprint(x, "time")\nfunc f() string { return "time" }'), [])

    def test_aliased_time_import_is_unreadable(self):
        with self.assertRaises(ValueError):
            self.go('', imports='clock "time"')
        with self.assertRaises(ValueError):
            check.go_waits('package p\n\nimport . "time"\n')
        self.assertEqual(check.go_waits('package p\n\nimport "time"\n'), [])

    def test_unclosed_literals_are_unreadable(self):
        for body in ('var a = `open', 'var a = "open\n', '/* open'):
            with self.subTest(body=body), self.assertRaises(ValueError):
                self.go(body)


class ClockAndAllowlistTest(unittest.TestCase):
    def test_unlisted_python_and_go_waits_are_refused(self):
        repo = Repo(self)
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n')
        repo.write('runtime/k8s/x/slow_test.go', f'package x\n\nimport "time"\n\nfunc f() {{ {GO_SLEEP}(1) }}\n')
        self.assertEqual(repo.clock(), [
            f'real-clock-wait: runtime/k8s/x/slow_test.go:5: {GO_SLEEP}(1) }}',
            f'real-clock-wait: tools/test_slow.py:2: {SLEEP}(1)',
        ])

    def test_test_files_anywhere_in_the_repository_are_scanned(self):
        repo = Repo(self)
        repo.write('deploy/x/tests/test_retry.py', f'import time\n{SLEEP}(1)\n')
        repo.write('runtime/k8s/tools/test_gateway.py', f'import time\n{SLEEP}(1)\n')
        repo.write('examples/y/z_test.go', f'package z\n\nimport "time"\n\nfunc f() {{ {GO_SLEEP}(1) }}\n')
        self.assertEqual(sorted(f.split(':')[1].strip() for f in repo.clock()),
                         ['deploy/x/tests/test_retry.py', 'examples/y/z_test.go', 'runtime/k8s/tools/test_gateway.py'])

    def test_listed_helpers_are_scanned(self):
        repo = Repo(self)
        helper = check.HELPERS[0]
        repo.write(helper, f'import time\n{SLEEP}(1)\n')
        self.assertEqual(repo.clock(), [f'real-clock-wait: {helper}:2: {SLEEP}(1)'])
        repo.write('tools/pre_audit_check_allowlist.txt', f'{helper}:1:stub stays up\n')
        self.assertEqual(repo.clock(), [])
        go = check.HELPERS[1]
        repo.write(go, f'package p\n\nimport "time"\n\nfunc f() {{ {GO_SLEEP}(1) }}\n')
        self.assertEqual(names(repo.clock()), ['real-clock-wait'])
        # Twin: the same file outside HELPERS and the test pattern is not scanned.
        self.assertEqual(check.check_clock(repo.root, repo.root / check.ALLOWLIST, helpers=(helper,)), [])

    def test_missing_helper_is_refused_not_skipped(self):
        repo = Repo(self)
        (repo.root / check.HELPERS[0]).unlink()
        self.assertEqual(repo.clock(), [f'unreadable-test: {check.HELPERS[0]}: listed helper is missing'])
        (repo.root / check.HELPERS[0]).mkdir()
        self.assertEqual(repo.clock(), [f'unreadable-test: {check.HELPERS[0]}: listed helper is missing'])

    def test_helper_matching_the_test_pattern_is_scanned_once(self):
        repo = Repo(self)
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n')
        self.assertEqual(check.check_clock(repo.root, repo.root / check.ALLOWLIST, helpers=('tools/test_slow.py',)),
                         [f'real-clock-wait: tools/test_slow.py:2: {SLEEP}(1)'])

    def test_helpers_that_sleep_today_are_listed(self):
        # Issue #1784: these helpers wait on the real clock and are run by tests.
        self.assertEqual(set(check.HELPERS), {
            'runtime/k8s/internal/repositorytests/runner.go',
            'tools/fixtures/rotation_fake_tools.py',
            'deploy/ansible/local-evaluation/tests/stub_tool.py',
            'tools/browser_fixture_client.py',
        })

    def test_more_waits_than_the_count_are_refused(self):
        repo = Repo(self)
        repo.write('runtime/k8s/x/slow_test.go',
                   f'package x\n\nimport "time"\n\nfunc f() {{ {GO_SLEEP}(1) }}\nfunc g() {{ {GO_SLEEP}(2) }}\n')
        repo.write(check.ALLOWLIST, 'runtime/k8s/x/slow_test.go:1:polls a fake server\n')
        self.assertEqual(repo.clock(), [
            'real-clock-wait: runtime/k8s/x/slow_test.go: 2 waits, the allowlist accepts 1',
            f'real-clock-wait: runtime/k8s/x/slow_test.go:5: {GO_SLEEP}(1) }}',
            f'real-clock-wait: runtime/k8s/x/slow_test.go:6: {GO_SLEEP}(2) }}',
        ])
        # Twin: the exact count passes.
        repo.write(check.ALLOWLIST, 'runtime/k8s/x/slow_test.go:2:polls a fake server\n')
        self.assertEqual(repo.clock(), [])

    def test_fewer_waits_than_the_count_are_stale(self):
        repo = Repo(self)
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n')
        repo.write(check.ALLOWLIST, 'tools/test_slow.py:2:child hangs\n')
        self.assertEqual(repo.clock(), [
            'allowlist-stale: tools/test_slow.py: 1 waits, the allowlist accepts 2; lower the count to 1'])

    def test_listed_waits_pass(self):
        repo = Repo(self)
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n')
        repo.write('runtime/k8s/x/slow_test.go', f'package x\n\nimport "time"\n\nfunc f() {{ {GO_SLEEP}(1) }}\n')
        repo.write(check.ALLOWLIST, '# reviewed\n\ntools/test_slow.py: 1 : child hangs\n'
                                    'runtime/k8s/x/slow_test.go:1:polls a fake server: with a colon\n')
        self.assertEqual(repo.clock(), [])

    def test_files_outside_the_scanned_set_are_ignored(self):
        repo = Repo(self)
        repo.write('tools/helper.py', f'import time\n{SLEEP}(1)\n')
        repo.write('runtime/k8s/x/main.go', f'package x\n\nimport "time"\n\nfunc f() {{ {GO_SLEEP}(1) }}\n')
        for skipped in sorted(check.SKIP_DIRS - {'.git'}):
            repo.write(f'{skipped}/m/a_test.go', f'package m\nfunc f() {{ {GO_SLEEP}(1) }}\n')
            repo.write(f'deploy/{skipped}/test_x.py', f'import time\n{SLEEP}(1)\n')
        self.assertEqual(repo.clock(), [])

    def test_stale_entry_is_refused(self):
        repo = Repo(self)
        repo.write('tools/test_fixed.py', f'import time\n{SLEEP}(0)\n')
        repo.write(check.ALLOWLIST, 'tools/test_fixed.py:1:used to hang\ntools/test_gone.py:3:deleted file\n')
        self.assertEqual(repo.clock(), [
            'allowlist-stale: tools/test_fixed.py: no real-clock wait found; remove the entry',
            'allowlist-stale: tools/test_gone.py: no real-clock wait found; remove the entry',
        ])

    def test_malformed_entries_are_refused(self):
        repo = Repo(self)
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n')
        cases = ['tools/test_slow.py', 'tools/test_slow.py:', 'tools/test_slow.py:1:',
                 'tools/test_slow.py:1:   ', 'tools/test_slow.py:reason', 'tools/test_slow.py:0:reason',
                 'tools/test_slow.py:-1:reason', 'tools/test_slow.py:01:reason', 'tools/test_slow.py:1.0:reason',
                 '/abs/test_slow.py:1:reason', '../tools/test_slow.py:1:reason', ':1:reason',
                 'tools\\test_slow.py:1:reason']
        for line in cases:
            with self.subTest(line=line):
                repo.write(check.ALLOWLIST, line + '\n')
                self.assertIn('allowlist-malformed', names(repo.clock()))
        repo.write(check.ALLOWLIST, 'tools/test_slow.py:1:reason\n')
        self.assertEqual(repo.clock(), [])

    def test_duplicate_entry_is_refused(self):
        repo = Repo(self)
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n')
        repo.write(check.ALLOWLIST, 'tools/test_slow.py:1:one\ntools/test_slow.py:1:two\n')
        self.assertEqual(names(repo.clock()), ['allowlist-malformed'])
        self.assertIn('listed twice', repo.clock()[0])

    def test_missing_allowlist_is_refused(self):
        repo = Repo(self)
        (repo.root / check.ALLOWLIST).unlink()
        self.assertEqual(names(repo.clock()), ['allowlist-malformed'])

    def test_broken_link_is_refused_not_skipped(self):
        repo = Repo(self)
        (repo.root / 'tools/test_link.py').symlink_to('missing_target.py')
        self.assertEqual(names(repo.clock()), ['unreadable-test'])
        # Twin: a link to a readable file is scanned like the file.
        repo.write('tools/missing_target.py', f'import time\n{SLEEP}(0)\n')
        self.assertEqual(repo.clock(), [])

    def test_unlistable_directory_is_refused(self):
        repo = Repo(self)
        repo.write('runtime/k8s/x/a_test.go', 'package x\n')
        real_walk = os.walk

        def walk(top, onerror=None):
            for entry in real_walk(top, onerror=onerror):
                yield entry
            onerror(PermissionError(13, 'Permission denied', str(repo.root / 'runtime/k8s/locked')))

        self.assertEqual(repo.clock(), [])
        with mock.patch.object(check.os, 'walk', walk):
            self.assertEqual(repo.clock(), ['unreadable-test: runtime/k8s/locked: cannot list: Permission denied'])

    def test_unreadable_test_is_refused_not_skipped(self):
        repo = Repo(self)
        repo.write('tools/test_broken.py', 'def broken(:\n')
        repo.write('runtime/a_test.go', 'package a\nvar s = `open\n')
        repo.write(check.ALLOWLIST, 'tools/test_broken.py:1:listing does not excuse a parse error\n')
        self.assertEqual(names(repo.clock()), ['unreadable-test', 'unreadable-test', 'allowlist-stale'])


class RunTest(unittest.TestCase):
    def test_every_check_runs_and_reports_in_order(self):
        repo = Repo(self)
        repo.write('tools/test_check_broken.py', FAILING_SUITE)
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n')
        repo.commit('broken')
        git(repo.root, 'update-ref', '-d', 'refs/remotes/origin/main')
        with contextlib.redirect_stderr(io.StringIO()):
            findings = repo.run()
        self.assertEqual(names(findings), ['base-missing', 'suites-failed', 'real-clock-wait'])

    def test_skip_suites_skips_only_the_suites(self):
        repo = Repo(self)
        repo.write('tools/test_check_broken.py', FAILING_SUITE)
        self.assertEqual(repo.run(skip_suites=True, allow_dirty=True), [])
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n')
        self.assertEqual(names(repo.run(skip_suites=True, allow_dirty=True)), ['real-clock-wait'])

    def test_check_never_modifies_the_tree(self):
        repo = Repo(self)
        repo.write('tools/test_check_ok2.py', PASSING_SUITE)
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n')

        def snapshot():
            files = sorted(p for p in repo.root.rglob('*') if '.git' not in p.parts)
            return ([str(p.relative_to(repo.root)) for p in files],
                    [hashlib.sha256(p.read_bytes()).hexdigest() for p in files if p.is_file()],
                    hashlib.sha256((repo.root / '.git/index').read_bytes()).hexdigest())

        before = snapshot()
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(names(repo.run()), ['dirty-tree', 'real-clock-wait'])
        self.assertEqual(snapshot(), before)

    def test_full_run_leaves_files_refs_and_fetch_head_alone(self):
        repo = Repo(self)
        repo.write('tools/test_check_ok2.py', PASSING_SUITE)
        repo.commit('suites')
        git(repo.root, 'update-ref', 'refs/remotes/origin/main', 'HEAD')
        git(repo.root, 'pack-refs', '--all')
        (repo.root / '.git/FETCH_HEAD').write_text(git(repo.root, 'rev-parse', 'HEAD') + "\t\tbranch 'main'\n")

        def snapshot():
            files = sorted(p for p in repo.root.rglob('*') if p.is_file())
            return {str(p.relative_to(repo.root)): hashlib.sha256(p.read_bytes()).hexdigest() for p in files
                    if 'objects' not in p.relative_to(repo.root).parts}, git(repo.root, 'for-each-ref')

        before = snapshot()
        self.assertIn('.git/FETCH_HEAD', before[0])
        self.assertIn('.git/packed-refs', before[0])
        self.assertEqual(repo.run(), [])
        self.assertEqual(snapshot(), before)

    def test_suites_that_dirty_the_tree_are_refused(self):
        repo = Repo(self)
        repo.write('tools/test_check_writer.py', 'import pathlib, unittest\nclass T(unittest.TestCase):\n'
                   '    def test_w(self):\n        pathlib.Path("tools/leftover.txt").write_text("x")\n')
        repo.commit('writer')
        self.assertEqual(repo.run(), [
            'dirty-tree: after the suites: 1 uncommitted or untracked path(s); the result would not '
            'describe HEAD; commit or stash them (or pass --allow-dirty)'])
        # Twin: a suite that writes only to a temporary directory passes.
        (repo.root / 'tools/leftover.txt').unlink()
        repo.write('tools/test_check_writer.py', 'import tempfile, pathlib, unittest\nclass T(unittest.TestCase):\n'
                   '    def test_w(self):\n        with tempfile.TemporaryDirectory() as d:\n'
                   '            pathlib.Path(d, "x").write_text("x")\n')
        repo.commit('writer in a temporary directory')
        self.assertEqual(repo.run(), [])

    def test_cli_exit_status_and_output(self):
        repo = Repo(self)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(check.main(['--root', str(repo.root), '--skip-suites']), 0)
        self.assertEqual(out.getvalue(), 'note: suites skipped: --skip-suites\npre-audit check passed\n')
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(check.main(['--root', str(repo.root)]), 0)
        self.assertEqual(out.getvalue(), 'pre-audit check passed\n')
        repo.write('tools/test_slow.py', f'import time\n{SLEEP}(1)\n{SLEEP}(2)\n')
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(check.main(['--root', str(repo.root), '--skip-suites', '--allow-dirty']), 1)
        # The skips are named on failure too, after the reasons.
        self.assertEqual(out.getvalue().splitlines(), [
            f'real-clock-wait: tools/test_slow.py:2: {SLEEP}(1)',
            f'real-clock-wait: tools/test_slow.py:3: {SLEEP}(2)',
            'note: suites skipped: --skip-suites',
            'note: working tree not checked: --allow-dirty',
        ])

    def test_help_says_fetching_is_the_callers_job(self):
        out = io.StringIO()
        with contextlib.redirect_stdout(out), self.assertRaises(SystemExit):
            check.main(['--help'])
        self.assertIn('git fetch origin main', out.getvalue())
        self.assertIn('--skip-suites', out.getvalue())
        self.assertIn('checkout you trust', out.getvalue())


class RealRepositoryOracleTest(unittest.TestCase):
    """Runs the checker, unchanged, against this repository's own tree."""

    def test_real_tree_passes(self):
        # --base HEAD: CI checkouts are shallow and have no origin/main; the
        # containment check itself is covered by BaseTest on real git repos.
        # --allow-dirty: this test also runs before a change is committed; the
        # clean-tree check is covered by CleanTreeTest.
        result = subprocess.run(
            (sys.executable, str(ROOT / 'tools/pre_audit_check.py'), '--base', 'HEAD', '--allow-dirty'),
            cwd=ROOT, capture_output=True, text=True, timeout=900, check=False)
        self.assertEqual((result.returncode, result.stdout),
                         (0, 'note: working tree not checked: --allow-dirty\npre-audit check passed\n'),
                         result.stderr[-4000:])

    def test_real_allowlist_has_no_stale_entry_and_covers_every_wait(self):
        findings = check.check_clock(ROOT, ROOT / check.ALLOWLIST)
        self.assertEqual(findings, [])
        entries, _ = check.read_allowlist(ROOT / check.ALLOWLIST)
        self.assertGreater(len(entries), 0)


if __name__ == '__main__':
    unittest.main()
