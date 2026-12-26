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
        step = "      - name: Run the installer unit tests, shard 1/3\n"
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
        files = ['tools/test_install_read_retry.py', 'tools/test_install_repository_disconnect.py',
                 'tools/test_install_repository_drain.py', 'tools/test_install_repository_rotate.py',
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
             'to one of installer-unit-1, installer-unit-2, installer-unit-3)' % WORKFLOW),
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
                       'it (add it to one of installer-unit-1, installer-unit-2, installer-unit-3)' % WORKFLOW), found)

    def test_a_shard_without_modules_is_reported(self):
        text = self.mutate('          python3 -m unittest test_install_repository_rotate -v\n', '          true\n')
        messages = [message for _, message in self.findings(text)]
        self.assertIn('shard job installer-unit-1 runs no module of tools/test_install_*.py', messages)

    def test_the_aggregate_must_need_every_shard(self):
        for needs in ('[installer-unit-1, installer-unit-2]', '[installer-unit-1, installer-unit-2, installer-unit-3, '
                      'installer-static]'):
            with self.subTest(needs=needs):
                text = self.mutate('needs: [installer-unit-1, installer-unit-2, installer-unit-3]', 'needs: ' + needs)
                self.assertTrue([m for _, m in self.findings(text) if m.startswith('aggregate job installer-unit '
                                                                                  'must need exactly')])

    def test_the_aggregate_must_run_always(self):
        for condition in ('', "    if: success()\n", "    if: ${{ always() && github.event_name == 'push' }}\n"):
            with self.subTest(condition=condition):
                needs = '    needs: [installer-unit-1, installer-unit-2, installer-unit-3]\n'
                text = self.mutate(needs + '    if: always()\n', needs + condition)
                self.assertTrue([m for _, m in self.findings(text) if 'must run if: always()' in m])

    def test_the_aggregate_script_and_env_are_pinned(self):
        for old, new in (("          SHARDS: '3'\n", "          SHARDS: '2'\n"),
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
        step = '      - name: Run the installer unit tests, shard 1/3\n'
        line = '          python3 -m unittest test_install_repository_rotate -v\n'
        job = '    name: installer-unit (shard 1/3)\n'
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
