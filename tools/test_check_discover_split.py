"""Tests of the split-suite guard (issue #1708).

The guard runs against the real installer workflow and against mutants of
it, each written to a fixture repository whose tools directory is the real
one: a dropped or narrowed pattern, a part behind an if: condition, a part
discovered twice and a stale repeat entry must each be reported.
"""
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_discover_split as guard  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = '.github/workflows/installer.yml'
CASE = 'import unittest\n\n\nclass Case(unittest.TestCase):\n    def test_one(self):\n        pass\n'


class RealWorkflowTests(unittest.TestCase):
    def setUp(self):
        self.text = (ROOT / WORKFLOW).read_text()

    def findings(self, text):
        with tempfile.TemporaryDirectory() as root:
            (Path(root) / 'tools').symlink_to(ROOT / 'tools', target_is_directory=True)
            (Path(root) / '.github/workflows').mkdir(parents=True)
            (Path(root) / WORKFLOW).write_text(text)
            return [(finding.path, finding.message) for finding in guard.check(root)]

    def mutate(self, old, new, count=1):
        self.assertEqual(self.text.count(old), count, old)
        return self.text.replace(old, new)

    def test_the_repository_split_is_exact(self):
        self.assertEqual(guard.check(ROOT), [])
        self.assertEqual(self.findings(self.text), [])

    def test_a_dropped_pattern_loses_its_files(self):
        text = self.mutate("          python3 -m unittest discover -s tools -p 'test_in[!s]*install*.py' -v\n", '')
        self.assertEqual(self.findings(text), [(
            'tools/test_inventory_remediation_install.py',
            'matches tools/test_*install*.py but no part of %s runs it' % WORKFLOW)])

    def test_a_narrowed_pattern_loses_the_files_it_no_longer_matches(self):
        text = self.mutate("-p 'test_[!i]*install*.py'", "-p 'test_[!ik]*install*.py'")
        lost = sorted(path for path, message in self.findings(text) if 'no part' in message)
        self.assertEqual(lost, ['tools/test_kind_nodes_install.py'])

    def test_a_part_under_a_condition_is_reported(self):
        step = "      - name: Run the installer unit tests, shard 1/6\n"
        for condition in ("        if: github.event_name == 'push'\n", "        if: matrix.shard == 'unit'\n"):
            with self.subTest(condition=condition):
                messages = [message for _, message in self.findings(self.mutate(step, step + condition))]
                self.assertEqual(messages, ['a test step of shard job installer-unit-1 runs under an if: condition',
                                            'tools/test_install_repository_rotate.py runs under an if: condition '
                                            'of a step of job installer-unit-1; a split part must always run'])

    def test_a_job_under_a_condition_is_reported(self):
        job = '  installer-static:\n    runs-on: ubuntu-latest\n'
        text = self.mutate(job, job + "    if: github.event_name == 'pull_request'\n")
        messages = [message for _, message in self.findings(text)]
        self.assertIn('tools/test_install.py runs under an if: condition of job installer-static; a split part '
                      'must always run', messages)
        self.assertFalse([message for message in messages if 'installer-unit' in message])

    def test_a_file_discovered_twice_is_reported(self):
        line = "          python3 -m unittest discover -s tools -p test_install.py -v\n"
        found = self.findings(self.mutate(line, line + line.replace('test_install.py', "'test_install_r*.py'")))
        files = ['tools/test_install_read_retry.py', 'tools/test_install_repository_allowlist.py',
                 'tools/test_install_repository_connect.py', 'tools/test_install_repository_disconnect.py',
                 'tools/test_install_repository_drain.py', 'tools/test_install_repository_restore.py',
                 'tools/test_install_repository_rotate.py', 'tools/test_install_repository_set_home.py',
                 'tools/test_install_rotation.py']
        twice = [(path, message) for path, message in found if message.startswith('runs 2 times in %s' % WORKFLOW)]
        self.assertEqual(sorted(path for path, _ in twice), files)
        # These are sharded modules, so the shard guard also names the job outside the shards.
        self.assertEqual(sorted(set(found) - set(twice)),
                         [(path, 'runs outside the shard jobs, in installer-static') for path in files])

    def test_a_repeat_entry_that_no_longer_repeats_is_reported(self):
        text = self.mutate("          python3 -m unittest discover -s tools -p 'test_konflux*.py' -v\n", '')
        self.assertEqual(self.findings(text), [(
            'tools/test_konflux_runtime_install.py',
            'listed in REPEATS but runs 1 time(s) in %s (remove the entry)' % WORKFLOW)])


    def test_a_repeat_entry_that_runs_a_third_time_is_reported(self):
        line = "          python3 -m unittest discover -s tools -p 'test_konflux*.py' -v\n"
        found = self.findings(self.mutate(line, line + line))
        self.assertEqual([path for path, _ in found], ['tools/test_konflux_runtime_install.py'])
        self.assertRegex(found[0][1], r'^listed in REPEATS \(twice\) but runs 3 times in %s \(lines \d+, \d+, \d+\)$'
                         % WORKFLOW)


class ShardTests(unittest.TestCase):
    """The sharded installer unit tests (issue #1783), on mutants of the real workflow."""

    setUp = RealWorkflowTests.setUp
    findings = RealWorkflowTests.findings
    mutate = RealWorkflowTests.mutate

    def test_an_unassigned_module_is_reported(self):
        text = self.mutate('            test_install_config \\\n', '')
        self.assertEqual(self.findings(text), [
            ('tools/test_install_config.py', 'matches tools/test_install_*.py but no shard job of %s runs it (add it '
             'to one of installer-unit-1, installer-unit-2, installer-unit-3, installer-unit-4, installer-unit-5, installer-unit-6)' % WORKFLOW),
            ('tools/test_install_config.py', 'matches tools/test_*install*.py but no part of %s runs it' % WORKFLOW)])

    def test_a_module_in_two_shards_is_reported(self):
        line = '          python3 -m unittest test_install_repository_rotate -v\n'
        found = self.findings(self.mutate(line, line.replace(' -v', ' test_install_config -v')))
        self.assertIn(('tools/test_install_config.py', 'runs in 2 shard jobs (installer-unit-1, installer-unit-2); '
                       'each module belongs to one shard'), found)
        self.assertEqual(len(found), 2, found)  # and the whole-workflow "runs 2 times" finding

    def test_a_module_moved_out_of_the_shards_is_reported(self):
        text = self.mutate('            test_install_config \\\n', '')
        line = "          python3 -m unittest discover -s tools -p test_install.py -v\n"
        text = text.replace(line, line + line.replace('test_install.py', 'test_install_config.py'))
        found = self.findings(text)
        self.assertIn(('tools/test_install_config.py', 'runs outside the shard jobs, in installer-static'), found)
        self.assertIn(('tools/test_install_config.py', 'matches tools/test_install_*.py but no shard job of %s runs '
                       'it (add it to one of installer-unit-1, installer-unit-2, installer-unit-3, installer-unit-4, installer-unit-5, installer-unit-6)' % WORKFLOW), found)

    def test_a_shard_without_modules_is_reported(self):
        text = self.mutate('          python3 -m unittest test_install_repository_rotate -v\n', '          true\n')
        messages = [message for _, message in self.findings(text)]
        self.assertIn('shard job installer-unit-1 runs no module of tools/test_install_*.py', messages)

    def test_the_aggregate_must_need_every_shard(self):
        for needs in ('[installer-unit-1, installer-unit-2]', '[installer-unit-1, installer-unit-2, installer-unit-3, '
                      'installer-static]'):
            with self.subTest(needs=needs):
                text = self.mutate('needs: [installer-unit-1, installer-unit-2, installer-unit-3, installer-unit-4, installer-unit-5, '
                                   'installer-unit-6]', 'needs: ' + needs)
                self.assertTrue([m for _, m in self.findings(text) if m.startswith('aggregate job installer-unit '
                                                                                  'must need exactly')])

    def test_the_aggregate_must_run_always(self):
        for condition in ('', "    if: success()\n", "    if: ${{ always() && github.event_name == 'push' }}\n"):
            with self.subTest(condition=condition):
                needs = ('    needs: [installer-unit-1, installer-unit-2, installer-unit-3, installer-unit-4, installer-unit-5, '
                         'installer-unit-6]\n')
                text = self.mutate(needs + '    if: always()\n', needs + condition)
                self.assertTrue([m for _, m in self.findings(text) if 'must run if: always()' in m])

    def test_the_aggregate_script_and_env_are_pinned(self):
        for old, new in (("          SHARDS: '6'\n", "          SHARDS: '5'\n"),
                         ('            test "$result" = success\n', '            test "$result" = success || true\n'),
                         ("join(needs.*.result, ' ')", 'needs.installer-unit-1.result'),
                         ('          test "$count" -eq "$SHARDS"\n', '')):
            with self.subTest(new=new):
                text = self.mutate(old, new)
                self.assertTrue([m for _, m in self.findings(text) if 'pinned script' in m])

    def test_the_aggregate_script_passes_only_when_every_shard_passed(self):
        def run(results, shards='3'):
            return subprocess.run(['bash', '-c', guard.AGGREGATE_SCRIPT], env={'RESULTS': results, 'SHARDS': shards,
                                  'PATH': os.environ['PATH']}, capture_output=True).returncode
        self.assertEqual(run('success success success'), 0)
        for results in ('success failure success', 'success success cancelled', 'skipped success success',
                        'success success', '', 'success success success success'):
            with self.subTest(results=results):
                self.assertNotEqual(run(results), 0)

    def test_a_shard_test_step_that_can_hide_a_failure_is_reported(self):
        step = '      - name: Run the installer unit tests, shard 1/6\n'
        line = '          python3 -m unittest test_install_repository_rotate -v\n'
        job = '    name: installer-unit (shard 1/6)\n'
        for old, new, expected in (
                (step, step + '        continue-on-error: true\n', 'must not use continue-on-error'),
                (job, job + '    continue-on-error: true\n', 'must not use continue-on-error'),
                (step, step + "        if: github.event_name == 'push'\n", 'runs under an if: condition'),
                (line, line.replace(' -v\n', ' -v || true\n'), 'must be exactly one'),
                (line, line.replace(' -v\n', ' -v; true\n'), 'must be exactly one'),
                # The coverage scanner already cannot read these as certain runs.
                (line, '          set +e\n' + line, 'cannot read a test run'),
                (line, line.replace(' -v\n', ' -v &\n'), 'cannot read a test run')):
            with self.subTest(new=new):
                messages = [m for _, m in self.findings(self.mutate(old, new))]
                self.assertTrue([m for m in messages if expected in m and 'installer-unit-1' in m], messages)

    def test_the_aggregate_step_must_run_and_fail(self):
        step = '      - name: Require every installer unit shard\n'
        job = '  installer-unit:\n    runs-on: ubuntu-latest\n'
        for old, new, expected in (
                (step, step + '        if: false\n', 'must not have an if: condition'),
                (step, step + "        if: ${{ needs.installer-unit-1.result == 'success' }}\n",
                 'must not have an if: condition'),
                (step, step + '        continue-on-error: true\n', 'must not use continue-on-error'),
                (job, job + '    continue-on-error: true\n', 'must not use continue-on-error')):
            with self.subTest(new=new):
                messages = [m for _, m in self.findings(self.mutate(old, new))]
                self.assertTrue([m for m in messages if expected in m and 'aggregate job installer-unit' in m],
                                messages)

    def execution_findings(self, old, new, count=1):
        return [m for _, m in self.findings(self.mutate(old, new, count))]

    SHARD_STEP = '      - name: Run the installer unit tests, shard 1/6\n'
    SHARD_JOB = '    name: installer-unit (shard 1/6)\n'
    AGGREGATE_STEP = '      - name: Require every installer unit shard\n'
    AGGREGATE_JOB = '  installer-unit:\n    runs-on: ubuntu-latest\n'
    PERMISSIONS = 'permissions:\n  contents: read\n'
    BASH_ENV = '      BASH_ENV: "$(echo exit 0 > /tmp/e; echo /tmp/e)"\n'

    def test_m06_shell_override_on_a_shard_test_step_is_reported(self):
        messages = self.execution_findings(self.SHARD_STEP, self.SHARD_STEP + "        shell: true {0}\n")
        self.assertIn("a step of shard job installer-unit-1 must not set 'shell' (allowed: env, name, run, "
                      "timeout-minutes, working-directory)", messages)

    def test_m20_bash_exit_shell_on_a_shard_test_step_is_reported(self):
        messages = self.execution_findings(self.SHARD_STEP, self.SHARD_STEP +
                                           "        shell: bash --noprofile --norc -c 'exit 0' {0}\n")
        self.assertTrue([m for m in messages if "installer-unit-1 must not set 'shell'" in m], messages)

    def test_shell_on_a_shard_setup_step_is_reported(self):
        step = '      - name: Route Docker Hub pulls through mirror.gcr.io (issue #1175)\n'
        messages = self.execution_findings(step, step + '        shell: bash -n {0}\n', count=self.text.count(step))
        self.assertEqual(len([m for m in messages if "must not set 'shell'" in m]), len(guard.SHARDED[WORKFLOW]['shards']), messages)

    def test_m07_job_defaults_on_a_shard_is_reported(self):
        messages = self.execution_findings(self.SHARD_JOB, self.SHARD_JOB +
                                           '    defaults:\n      run:\n        shell: true {0}\n')
        self.assertIn("shard job installer-unit-1 must not set 'defaults' (allowed: name, runs-on, steps, "
                      "timeout-minutes)", messages)

    def test_m21_workflow_defaults_are_reported(self):
        messages = self.execution_findings(self.PERMISSIONS, self.PERMISSIONS +
                                           'defaults:\n  run:\n    shell: true {0}\n')
        self.assertTrue([m for m in messages if m.startswith("workflow key 'defaults' is not allowed")], messages)

    def test_m09_shell_on_the_aggregate_step_is_reported(self):
        for shell in ('true {0}', 'bash -n {0}'):
            with self.subTest(shell=shell):
                messages = self.execution_findings(self.AGGREGATE_STEP, self.AGGREGATE_STEP +
                                                   '        shell: %s\n' % shell)
                self.assertIn("a step of aggregate job installer-unit must not set 'shell' (allowed: env, name, run)",
                              messages)

    def test_m10_job_defaults_on_the_aggregate_are_reported(self):
        messages = self.execution_findings(self.AGGREGATE_JOB, self.AGGREGATE_JOB +
                                           '    defaults:\n      run:\n        shell: true {0}\n')
        self.assertTrue([m for m in messages if m.startswith("aggregate job installer-unit must not set 'defaults'")],
                        messages)

    def test_m22_bash_env_in_a_job_env_is_reported(self):
        for old in (self.SHARD_JOB, self.AGGREGATE_JOB):
            with self.subTest(job=old):
                messages = self.execution_findings(old, old + '    env:\n' + self.BASH_ENV)
                self.assertTrue([m for m in messages if "must not set 'env'" in m], messages)
                self.assertTrue([m for m in messages if 'must not name BASH_ENV' in m], messages)

    def test_m23_bash_env_in_the_workflow_env_is_reported(self):
        messages = self.execution_findings(self.PERMISSIONS, self.PERMISSIONS + 'env:\n' + self.BASH_ENV[4:])
        self.assertTrue([m for m in messages if m.startswith("workflow key 'env' is not allowed")], messages)
        self.assertIn('the workflow names BASH_ENV outside its jobs; it changes how the shard commands run', messages)

    def test_execution_variables_in_step_env_or_exported_by_a_setup_step_are_reported(self):
        render = "          AI_SDLC_INSTALL_MODES_REQUIRE_RENDER: '1'\n"
        for name in ('ENV', 'BASH_ENV', 'SHELLOPTS', 'BASHOPTS', 'PS4', 'PYTHONPATH', 'PYTHONSTARTUP', 'LD_PRELOAD'):
            with self.subTest(name=name):
                messages = self.execution_findings(render, render + '          %s: /tmp/e\n' % name,
                                                   count=self.text.count(render))
                self.assertTrue([m for m in messages if 'must not name %s' % name in m], messages)
                self.assertTrue([m for m in messages if 'must not set env %s' % name in m], messages)
        export = '          echo "$RUNNER_TEMP/installer-venv/bin" >> "$GITHUB_PATH"\n'
        messages = self.execution_findings(export, export + '          echo BASH_ENV=/tmp/e >> "$GITHUB_ENV"\n',
                                           count=self.text.count(export))
        self.assertEqual(len([m for m in messages if 'must not name BASH_ENV' in m]), len(guard.SHARDED[WORKFLOW]['shards']), messages)
        # Twin: GITHUB_ENV itself is not one of the names.
        self.assertEqual(self.findings(self.text), [])

    def test_other_test_step_env_is_reported(self):
        render = "          AI_SDLC_INSTALL_MODES_REQUIRE_RENDER: '1'\n"
        messages = self.execution_findings(render, render + "          PYTHONWARNINGS: ignore\n",
                                           count=self.text.count(render))
        self.assertTrue([m for m in messages if 'must not set env PYTHONWARNINGS' in m], messages)

    def test_a_matrix_on_a_shard_is_reported(self):
        messages = self.execution_findings(self.SHARD_JOB, self.SHARD_JOB +
                                           '    strategy:\n      matrix:\n        copy: [1, 2]\n')
        self.assertTrue([m for m in messages if "shard job installer-unit-1 must not set 'strategy'" in m], messages)

    def test_other_job_keys_are_reported(self):
        for key in ('container: python:3.12\n', 'services:\n      db:\n        image: postgres\n'):
            with self.subTest(key=key):
                messages = self.execution_findings(self.SHARD_JOB, self.SHARD_JOB + '    ' + key)
                self.assertTrue([m for m in messages if "shard job installer-unit-1 must not set '%s'"
                                 % key.split(':')[0] in m], messages)

    def test_a_flow_style_step_is_reported(self):
        messages = self.execution_findings(self.AGGREGATE_STEP, '      - {run: "true", shell: bash}\n'
                                           + self.AGGREGATE_STEP)
        self.assertTrue([m for m in messages if 'a step of aggregate job installer-unit cannot be read' in m], messages)

    def test_test_filters_are_named(self):
        line = '          python3 -m unittest test_install_repository_rotate -v\n'
        for options, expected in ((' -k test_one', '-k test_one'), (' -k test_one -k test_two', '-k test_one -k test_two'),
                                  (' -f', '-f'), (' --locals', '--locals')):
            with self.subTest(options=options):
                messages = self.execution_findings(line, line.replace(' -v\n', options + ' -v\n'))
                self.assertIn('a test step of shard job installer-unit-1 must not pass %s: a filter runs part of a '
                              'module, and only -v (last) is allowed' % expected, messages)
        messages = self.execution_findings(line, line.replace('unittest test_install', 'unittest -k x test_install'))
        self.assertTrue([m for m in messages if 'must not pass -k' in m], messages)

    def test_a_module_that_loads_no_test_is_reported(self):
        for source, problem in (('import unittest\n', 'defines no test method'),
                                ('import unittest\n\n\nclass Case(unittest.TestCase):\n    def helper(self):\n'
                                 '        pass\n', 'defines no test method'),
                                ('def broken(:\n', 'cannot be parsed')):
            with self.subTest(problem=problem, source=source):
                with tempfile.TemporaryDirectory() as root:
                    (Path(root) / 'tools').mkdir()
                    for real in (ROOT / 'tools').iterdir():
                        (Path(root) / 'tools' / real.name).symlink_to(real, target_is_directory=real.is_dir())
                    (Path(root) / 'tools/test_install_config.py').unlink()
                    (Path(root) / 'tools/test_install_config.py').write_text(source)
                    (Path(root) / '.github/workflows').mkdir(parents=True)
                    (Path(root) / WORKFLOW).write_text(self.text)
                    found = [(f.path, f.message) for f in guard.check(root)]
                self.assertTrue([m for path, m in found if path == 'tools/test_install_config.py'
                                 and m.startswith(problem) and 'pass with no test run' in m], found)
        self.assertIsNone(guard.tests_problem(ROOT / 'tools/test_install_config.py'))

    def module_problem(self, source):
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / 'test_x.py'
            path.write_text(source)
            return guard.tests_problem(path)

    NO_CASE = 'defines no test method in a module-level test case class'

    def test_n10_n13_a_helper_class_with_test_methods_loads_no_test(self):
        for source in ('class Helper:\n    def test_one(self):\n        pass\n',
                       'class Helper(object):\n    def test_one(self):\n        pass\n',
                       'class Helper(Mixin):\n    def test_one(self):\n        pass\n'):
            with self.subTest(source=source):
                self.assertEqual(self.module_problem('import unittest\n' + source), self.NO_CASE)

    def test_n14_a_test_case_under_a_condition_loads_no_test(self):
        source = 'import unittest\nif False:\n    class Case(unittest.TestCase):\n        def test_one(self):\n            pass\n'
        self.assertEqual(self.module_problem(source), self.NO_CASE)

    def test_n15_a_test_case_in_a_function_loads_no_test(self):
        source = ('import unittest\ndef make():\n    class Case(unittest.TestCase):\n        def test_one(self):\n'
                  '            pass\n    return Case\n')
        self.assertEqual(self.module_problem(source), self.NO_CASE)

    def test_test_method_nested_in_a_test_case_method_does_not_count(self):
        source = ('import unittest\nclass Case(unittest.TestCase):\n    def helper(self):\n'
                  '        def test_inner():\n            pass\n')
        self.assertEqual(self.module_problem(source), self.NO_CASE)

    def test_module_level_test_cases_load_tests(self):
        for source in (CASE,
                       'from unittest import TestCase\nclass Case(TestCase):\n    async def test_one(self):\n        pass\n',
                       'from support import InstallTestCase\nclass Case(InstallTestCase):\n    def test_one(self):\n'
                       '        pass\n',
                       'import unittest\nclass Base(unittest.TestCase):\n    pass\nclass Case(Base):\n'
                       '    def test_one(self):\n        pass\n',
                       'import unittest\nclass Base(unittest.TestCase):\n    pass\nclass Mid(Base):\n    pass\n'
                       'class Case(Mixin, Mid):\n    def test_one(self):\n        pass\n',
                       'from unittest import TestCase as Base\nclass Case(Base):\n    def test_one(self):\n        pass\n',
                       'import unittest\nclass Checks:\n    def test_one(self):\n        pass\n'
                       'class Case(Checks, unittest.TestCase):\n    pass\n',
                       'import unittest\nclass Checks:\n    def test_one(self):\n        pass\nclass More(Checks):\n'
                       '    pass\nclass Case(More, unittest.TestCase):\n    pass\n'):
            with self.subTest(source=source):
                self.assertIsNone(self.module_problem(source))
        # A local class counts by its lineage, not by a TestCase-like name.
        self.assertEqual(self.module_problem('class FakeTestCase:\n    pass\nclass Case(FakeTestCase):\n'
                                             '    def test_one(self):\n        pass\n'), self.NO_CASE)
        # A mixin with tests and no test case subclass loads nothing.
        self.assertEqual(self.module_problem('import unittest\nclass Checks:\n    def test_one(self):\n        pass\n'
                                             'class Case(unittest.TestCase):\n    pass\n'), self.NO_CASE)
        # An alias of a name that is no test case is not one.
        self.assertEqual(self.module_problem('from unittest import mock as Base\nclass Case(Base):\n'
                                             '    def test_one(self):\n        pass\n'), self.NO_CASE)
        # A subclass of a local class that is no test case is not one either.
        self.assertEqual(self.module_problem('class Base:\n    pass\nclass Case(Base):\n    def test_one(self):\n'
                                             '        pass\n'), self.NO_CASE)
        # An attribute named like a local case (x.Base) is not that class.
        self.assertEqual(self.module_problem('import unittest\nclass Base(unittest.TestCase):\n    pass\n'
                                             'class Case(other.Base):\n    def test_one(self):\n        pass\n'),
                         self.NO_CASE)

    def test_missing_shard_or_aggregate_jobs_are_reported(self):
        text = self.mutate('  installer-unit-3:\n', '  installer-unit-three:\n')
        self.assertIn((WORKFLOW, 'shard or aggregate job installer-unit-3 does not exist'), self.findings(text))


class FixtureTests(unittest.TestCase):
    def repository(self, root, run, files=('test_a_install.py', 'test_b_install.py')):
        (Path(root) / 'tools').mkdir()
        for name in files:
            (Path(root) / 'tools' / name).write_text(CASE)
        (Path(root) / '.github/workflows').mkdir(parents=True)
        (Path(root) / '.github/workflows/w.yml').write_text(textwrap.dedent('''\
            name: w
            on:
              pull_request:
            jobs:
              unit:
                runs-on: ubuntu-latest
                steps:
                  - run: |
            ''') + ''.join('          %s\n' % line for line in run))

    def check(self, root, repeats=None):
        return [(finding.path, finding.message) for finding in guard.check(
            root, {'.github/workflows/w.yml': ('tools', 'test_*install*.py')},
            {} if repeats is None else repeats, {})]

    def test_module_and_discover_forms_count_alike(self):
        with tempfile.TemporaryDirectory() as root:
            self.repository(root, ["python3 -m unittest discover -s tools -p 'test_a*.py'",
                                   'PYTHONPATH=tools python3 -m unittest test_b_install'])
            self.assertEqual(self.check(root), [])

    def test_an_unreadable_part_is_a_finding_and_its_files_are_lost(self):
        with tempfile.TemporaryDirectory() as root:
            self.repository(root, ["python3 -m unittest discover -s tools -p 'test_a*.py'",
                                   'python3 -m unittest discover -s tools -p "$PATTERN"'])
            found = self.check(root)
            self.assertIn(('tools/test_b_install.py',
                           'matches tools/test_*install*.py but no part of .github/workflows/w.yml runs it'), found)
            self.assertTrue([message for path, message in found
                             if path == '.github/workflows/w.yml' and 'cannot read a test run' in message], found)

    def test_an_empty_suite_and_a_missing_workflow_are_findings(self):
        with tempfile.TemporaryDirectory() as root:
            self.repository(root, ['true'], files=())
            self.assertEqual(self.check(root), [('.github/workflows/w.yml', 'no file matches tools/test_*install*.py')])
            self.assertEqual([finding.message for finding in guard.check(root, {'missing.yml': ('tools', 'x')}, {}, {})],
                             ['workflow does not exist'])

    def test_a_repeat_entry_needs_a_reason(self):
        with tempfile.TemporaryDirectory() as root:
            line = "python3 -m unittest discover -s tools -p 'test_*install*.py'"
            self.repository(root, [line, "python3 -m unittest discover -s tools -p 'test_a*.py'"])
            self.assertEqual(self.check(root, {'.github/workflows/w.yml': {'tools/test_a_install.py': 'cheap'}}), [])
            self.assertEqual(self.check(root, {'.github/workflows/w.yml': {'tools/test_a_install.py': ' '}}),
                             [('tools/test_a_install.py', 'repeat entry has no reason')])


if __name__ == '__main__':
    unittest.main()
