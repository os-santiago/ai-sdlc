"""Failure-path checks for the local validation driver; no daemon required."""
from contextlib import redirect_stderr
from io import StringIO
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import time
import unittest
from unittest.mock import patch

from execution_shards import EXECUTION_SHARDS, PARTS
from validate_bootstrap_inspection import ProvisionedFixture
from validate_runtime import (OWNER_LABEL, REQUIRED_TESTS, Run,
                              TEST_PACKAGE_BUDGET_SECONDS, TEST_PACKAGE_TIMEOUT,
                              ValidationError, budget_warnings, main, test_evidence)


PACKAGES = ''.join(f'example/runtime/k8s/{name}\n'
                   for name in ('internal/execution', 'internal/store', 'internal/podtransport',
                                'internal/intake', 'components/migrator/cmd'))
# Small enough that the fixture's slots all receive an execution slice.
PACKAGE_TIMINGS = {'internal/store': 20, 'internal/podtransport': 10,
                   'internal/intake': 5}


def table_json(tests, weight=10):
    return json.dumps({'tests': dict.fromkeys(tests, weight), 'packages': PACKAGE_TIMINGS})


class ValidationDriverTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = Path(self.temp.name)
        self.run = Run('podman', self.path, self.path, self.path / 'cache', 60, {})

    def write_go_mod(self, module='example/runtime/k8s'):
        target = self.path / 'runtime/k8s'
        target.mkdir(parents=True, exist_ok=True)
        (target / 'go.mod').write_text('module ' + module + '\n\ngo 1.27.0\n')

    def test_skipped_database_tests_cannot_establish_success(self):
        log = self.path / 'test.log'
        events = [{'Action': 'skip', 'Package': 'example/runtime/k8s/' + package, 'Test': name}
                  for package, name in REQUIRED_TESTS]
        log.write_text('\n'.join(json.dumps(event) for event in events))
        self.assertEqual(len(test_evidence(log)['missingDatabaseProof']), len(REQUIRED_TESTS))
        events[0]['Action'] = 'pass'
        log.write_text('\n'.join(json.dumps(event) for event in events))
        self.assertEqual(len(test_evidence(log)['missingDatabaseProof']), len(REQUIRED_TESTS) - 1)

    def test_evidence_merges_shard_logs_and_tracks_package_elapsed(self):
        first, second = self.path / 'test.log', self.path / 'test-execution-1.log'
        package = 'example/runtime/k8s/internal/execution'
        first.write_text(json.dumps(
            {'Action': 'pass', 'Package': 'example/runtime/k8s/internal/store', 'Elapsed': 12.5}))
        second.write_text('\n'.join([
            json.dumps({'Action': 'pass', 'Package': package, 'Test': 'TestAlpha', 'Elapsed': 0.1}),
            json.dumps({'Action': 'pass', 'Package': package, 'Elapsed': 40.0}),
        ]))
        evidence = test_evidence(first, second)
        self.assertEqual(evidence['passedPackages'], 2)
        self.assertEqual(evidence['packageElapsed'],
                         {'internal/execution': 40.0, 'internal/store': 12.5})

    def test_bootstrap_plan_only_runs_provisioned_maintenance(self):
        fixture = ProvisionedFixture('podman', self.path, self.path, self.path / 'cache', 60, {})
        plan = fixture.test_plan('runner')
        self.assertEqual([name for name, _ in plan], ['test'])
        self.assertEqual(plan[0][1], ['exec', 'runner', 'go', 'test', '-json', '-count=1',
                                     './internal/store', '-run',
                                     '^TestBootstrapInspectionProvisionedMaintenance$'])

    def test_budget_summary_identifies_interrupted_shard(self):
        summary = self.path / 'summary.md'
        self.run.report['stages'] = [{'name': 'test', 'status': 'passed'},
                                     {'name': 'test-execution-1', 'status': 'failed'}]
        with patch.dict(os.environ, {'GITHUB_STEP_SUMMARY': str(summary)}, clear=True):
            self.run.budget_summary({'packageElapsed': {'internal/store': 1.0}})
        text = summary.read_text()
        self.assertIn('timing is incomplete for test-execution-1', text)
        self.assertNotIn('All packages finished', text)

    @patch('execution_shards.TABLE')
    def test_test_plan_shards_execution_like_quality_workflow(self, table):
        self.write_go_mod()
        names = sorted(['TestAlpha', 'TestBeta', 'TestDelta', 'TestEpsilon',
                        'TestGamma', 'ExampleFoo', 'FuzzFoo', 'TestÉchec'])
        table.read_text.return_value = table_json(names)
        names = sorted(set(names).union(name for pkg, name in REQUIRED_TESTS
                                        if pkg == 'internal/execution'))
        outputs = iter([
            PACKAGES,
            '\n'.join(names + ['ok  \texample/runtime/k8s/internal/execution\t0.1s']) + '\n',
        ])
        def listed(*args, **kwargs):
            return subprocess.CompletedProcess([], 0, next(outputs))
        with patch.object(self.run, 'call', side_effect=listed):
            plan = self.run.test_plan('runner')
        stages = dict(plan)
        self.assertEqual(sorted(stages), sorted(
            ['test', 'test-storage', 'test-execution-base', 'test-execution-storage']
            + ['test-execution-%d' % shard for shard in range(1, EXECUTION_SHARDS + 1)]))
        self.assertEqual([arg for stage in ('test', 'test-storage') for arg in stages[stage] if '/' in arg],
                         ['example/runtime/k8s/' + p for p in (
                             'components/migrator/cmd', 'internal/intake',
                             'internal/podtransport', 'internal/store')])
        self.assertIn('-timeout=' + TEST_PACKAGE_TIMEOUT, stages['test'])
        self.assertNotIn('example/runtime/k8s/internal/execution', stages['test'])
        sharded = []
        for stage, args in stages.items():
            if not stage.startswith('test-execution-'):
                continue
            self.assertEqual(args[-1], 'example/runtime/k8s/internal/execution')
            regex = args[args.index('-run') + 1]
            for token in filter(None, regex[2:-2].split('|')):
                self.assertIn(token, names)
            sharded.extend(name for name in names if re.search(regex, name))
            self.assertNotRegex('ExampleFooExtra', regex)
            self.assertNotRegex('PrefixFuzzFoo', regex)
            self.assertNotRegex('ok  example/runtime/k8s/internal/execution 0.1s', regex)
        self.assertEqual(sorted(sharded), names)
        self.assertEqual(len(sharded), len(set(sharded)))

    @patch('execution_shards.TABLE')
    def test_parts_partition_full_plan_and_database_proof(self, table):
        self.write_go_mod()
        names = sorted(name for pkg, name in REQUIRED_TESTS if pkg == 'internal/execution')
        table.read_text.return_value = table_json(names)
        def plan(part, tests):
            output = Path(tempfile.mkdtemp(dir=self.path, prefix=part))
            run = Run('docker', self.path, output, self.path / 'cache', 60, {}, part)
            results = [subprocess.CompletedProcess([], 0, data)
                       for data in (PACKAGES, '\n'.join(tests))]
            with patch.object(run, 'call', side_effect=results):
                return run.test_plan('runner'), run.required

        with patch('validate_runtime.partition', return_value=[names] + [[]] * (len(PARTS) - 1)):
            with self.assertRaisesRegex(ValidationError, 'Empty execution shard execution-2'):
                plan('execution-2', names)

        full, _ = plan('all', names)
        slices = {'base': full[0:2], 'storage': full[2:4]}
        slices.update({'execution-%d' % i: [full[3 + i]] for i in range(1, EXECUTION_SHARDS + 1)})
        covered = set()
        for index, part in enumerate(PARTS):
            stages, required = plan(part, names)
            shifted, proof = plan(part, ['TestAAAExtra'] + names)
            self.assertEqual(proof, required)
            self.assertEqual(stages, slices[part])
            # Adding an undiscovered test must not move required tests between
            # slots: compare the execution -run regex before and after.
            regexes = [args[args.index('-run') + 1]
                       for stage, args in stages if stage.startswith('test-execution-')]
            shifted_regexes = [args[args.index('-run') + 1]
                               for stage, args in shifted if stage.startswith('test-execution-')]
            self.assertEqual(len(regexes), len(shifted_regexes))
            for regex, shifted_regex in zip(regexes, shifted_regexes):
                for name in names:
                    self.assertEqual(bool(re.search(regex, name)),
                                     bool(re.search(shifted_regex, name)))
            if regexes:
                _, missing = plan(part, names[1:])
                self.assertIn(('internal/execution', names[0]), missing)
            self.assertFalse(covered & required)
            covered.update(required)
            for package, name in required:
                if package == 'internal/execution':
                    self.assertRegex(name, stages[-1][1][-2])
                else:
                    self.assertEqual(package in ('internal/store', 'internal/podtransport'),
                                     part == 'storage')
        self.assertEqual(covered, REQUIRED_TESTS)

    @patch('execution_shards.TABLE')
    def test_missing_required_package_fails_every_part(self, table):
        # A renamed or removed package carrying database proofs must fail the
        # plan instead of silently dropping its obligations from every slot.
        self.write_go_mod()
        names = sorted(name for pkg, name in REQUIRED_TESTS if pkg == 'internal/execution')
        table.read_text.return_value = table_json(names)
        required = sorted({pkg for pkg, _ in REQUIRED_TESTS if pkg != 'internal/execution'})
        self.assertIn('components/migrator/cmd', required)
        for package in required:
            listed = ''.join(line + '\n' for line in PACKAGES.splitlines()
                             if line != 'example/runtime/k8s/' + package)
            for part in ('all',) + PARTS:
                output = Path(tempfile.mkdtemp(dir=self.path, prefix=part))
                run = Run('docker', self.path, output, self.path / 'cache', 60, {}, part)
                results = [subprocess.CompletedProcess([], 0, data)
                           for data in (listed, '\n'.join(names))]
                with self.subTest(package=package, part=part), \
                        patch.object(run, 'call', side_effect=results):
                    with self.assertRaisesRegex(ValidationError, 'Required test package missing'):
                        run.test_plan('runner')

    def test_invalid_part(self):
        for shard in (0, EXECUTION_SHARDS + 1):
            with redirect_stderr(StringIO()), self.assertRaises(SystemExit) as error:
                main(['--part', f'execution-{shard}'])
            self.assertEqual(error.exception.code, 2)

    @patch('execution_shards.TABLE')
    def test_test_plan_ignores_download_diagnostic_noise(self, table):
        # call() merges stderr into stdout; only tokens that are import paths
        # under the module may reach go test arguments.
        self.write_go_mod()
        noise = ('go: downloading github.com/stretchr/testify v1.8.0\n'
                 'go: finding module for package github.com/other/mod\n'
                 'verifying github.com/x/y@v1.0.0: checksum mismatch\n'
                 + PACKAGES +
                 'example/runtime/k8s-unrelated\n')
        names = sorted(name for pkg, name in REQUIRED_TESTS if pkg == 'internal/execution')
        table.read_text.return_value = table_json(names)
        outputs = iter([noise, '\n'.join(names) + '\n'])
        with patch.object(self.run, 'call',
                          side_effect=lambda *args, **kwargs: subprocess.CompletedProcess([], 0, next(outputs))):
            stages = dict(self.run.test_plan('runner'))
        packages = [token for token in stages['test'] if '/' in token]
        self.assertEqual(packages, ['example/runtime/k8s/components/migrator/cmd',
                                    'example/runtime/k8s/internal/intake'])
        for args in stages.values():
            self.assertFalse(any('stretchr' in token or 'checksum' in token for token in args))

    def test_test_plan_requires_a_shardable_execution_suite(self):
        self.write_go_mod()
        outputs = iter([
            PACKAGES,
            'ok  \texample/runtime/k8s/internal/execution\t0.1s\n',
        ])
        with patch.object(self.run, 'call',
                          side_effect=lambda *args, **kwargs: subprocess.CompletedProcess([], 0, next(outputs))):
            with self.assertRaisesRegex(ValidationError, 'shard'):
                self.run.test_plan('runner')

    def test_budget_warnings_start_at_eighty_percent(self):
        elapsed = {'internal/execution': TEST_PACKAGE_BUDGET_SECONDS * 0.9,
                   'internal/store': TEST_PACKAGE_BUDGET_SECONDS * 0.5}
        warnings = budget_warnings(elapsed)
        self.assertEqual(len(warnings), 1)
        self.assertIn('internal/execution', warnings[0])
        self.assertIn('90%', warnings[0])
        self.assertEqual(budget_warnings({'internal/store': 10.0}), [])
        self.assertEqual(len(budget_warnings(
            {'internal/execution': TEST_PACKAGE_BUDGET_SECONDS * 0.8})), 1)

    def test_timeout_accepts_the_workflow_budget_inside_the_job_limit(self):
        with patch('validate_runtime.shutil.which', return_value=None):
            with self.assertRaises(SystemExit), redirect_stderr(StringIO()) as err:
                main(['--timeout', '3900'])
            self.assertIn('Install Docker or Podman', err.getvalue())
            for value in ('59', '4201'):
                with self.assertRaises(SystemExit), redirect_stderr(StringIO()) as err:
                    main(['--timeout', value])
                self.assertIn('between 60 and 4200 seconds', err.getvalue())

    def test_budget_summary_writes_job_summary_table(self):
        summary = self.path / 'summary.md'
        evidence = {'packageElapsed': {'internal/execution': TEST_PACKAGE_BUDGET_SECONDS * 0.9}}
        # Clear the CI environment: an inherited GITHUB_ACTIONS would make this
        # test emit a real workflow warning annotation on every run.
        with patch.dict(os.environ, {'GITHUB_STEP_SUMMARY': str(summary)}, clear=True):
            self.run.budget_summary(evidence)
        text = summary.read_text()
        self.assertIn('| `internal/execution` |', text)
        self.assertIn('go test budget', text)
        self.assertEqual(len(evidence['budget']['warnings']), 1)

    def test_budget_summary_without_ci_environment(self):
        evidence = {'packageElapsed': {'internal/store': 1.0}}
        with patch.dict(os.environ, {}, clear=True):
            self.run.budget_summary(evidence)
        self.assertEqual(evidence['budget']['warnings'], [])

    def test_cleanup_refuses_unowned_or_malformed_objects(self):
        for data in ([{'Id': 'a' * 64, 'Config': {'Labels': {OWNER_LABEL: 'other'}}}],
                     [{'Id': 'a' * 64, 'Config': {'Labels': None}}], {}):
            with self.subTest(data=data), patch('validate_runtime.subprocess.run') as call:
                call.return_value = subprocess.CompletedProcess([], 0, json.dumps(data))
                self.run.report['cleanup'] = []
                self.run.cleanup()
                self.assertTrue(all(item['status'] == 'refused-unowned' for item in self.run.report['cleanup']))
                self.assertFalse(any('rm' in item.args[0] for item in call.call_args_list))

    def test_cleanup_deletes_by_observed_id_not_reusable_name(self):
        identity = 'a' * 64
        inspected = json.dumps([{'Id': identity, 'Config': {'Labels': {OWNER_LABEL: self.run.identity}}}])
        with patch('validate_runtime.subprocess.run') as call:
            call.return_value = subprocess.CompletedProcess([], 0, inspected)
            self.run.cleanup()
            removals = [item.args[0] for item in call.call_args_list if 'rm' in item.args[0]]
            self.assertEqual(removals, [['podman', 'rm', '-f', '-v', identity]] * 2)

    def test_inspection_failure_is_not_assumed_absence(self):
        with patch('validate_runtime.subprocess.run') as call:
            call.side_effect = subprocess.CalledProcessError(1, 'daemon-unavailable')
            self.run.cleanup()
            self.assertTrue(all(item['status'] == 'failed' for item in self.run.report['cleanup']))

    def test_timeout_becomes_bounded_failure(self):
        with patch('validate_runtime.subprocess.run', side_effect=subprocess.TimeoutExpired('fixture', 1)):
            with self.assertRaisesRegex(ValidationError, 'deadline'):
                self.run.call(['version'])

    def test_failed_stage_cleans_resources_without_writing_credentials(self):
        (self.path / '.git/objects').mkdir(parents=True)
        (self.path / '.git/HEAD').write_text('ref: refs/heads/main')
        def command(args, **kwargs):
            if '--git-common-dir' in args:
                return subprocess.CompletedProcess(args, 0, str(self.path / '.git'))
            if args[0] == 'git':
                return subprocess.CompletedProcess(args, 0, 'a' * 40 if 'rev-parse' in args else b'')
            if 'inspect' in args:
                return subprocess.CompletedProcess(args, 1, '')
            if 'ps' in args:
                return subprocess.CompletedProcess(args, 0, '')
            raise AssertionError('Unexpected subprocess')
        self.run.lock = {'platform': 'linux/amd64', 'postgres': 'fixture'}
        def fail_start(args, **kwargs):
            self.assertNotIn('fixture-value-must-not-be-recorded', ' '.join(args))
            self.assertNotIn('--env-file', args)
            self.assertIn('POSTGRES_PASSWORD', args)
            self.assertEqual(self.run.environment['POSTGRES_PASSWORD'], 'fixture-value-must-not-be-recorded')
            self.assertFalse((self.path / 'database.env').exists())
            raise ValidationError('simulated start failure')
        with patch('validate_runtime.subprocess.run', side_effect=command), \
                patch.object(self.run, 'call', side_effect=fail_start), \
                patch('validate_runtime.secrets.token_urlsafe', return_value='fixture-value-must-not-be-recorded'):
            self.assertEqual(self.run.execute(), 1)
        self.assertFalse((self.path / 'database.env').exists())
        result = json.loads((self.path / 'report.json').read_text())
        self.assertEqual(result['status'], 'failed')
        self.assertEqual(result['stages'][0]['status'], 'failed')
        self.assertEqual([row['status'] for row in result['cleanup']], ['absent', 'absent'])
        self.assertNotIn('POSTGRES_PASSWORD', json.dumps(result))
        self.assertNotIn('fixture-value-must-not-be-recorded', json.dumps(result))
        self.assertIsNone(self.run.environment)

    def test_database_container_is_sized_and_tuned_for_disposable_tmpfs(self):
        # Issue #1425: test databases plus WAL filled a 512 MiB tmpfs mid-run.
        (self.path / '.git/objects').mkdir(parents=True)
        (self.path / '.git/HEAD').write_text('ref: refs/heads/main')
        def command(args, **kwargs):
            if '--git-common-dir' in args:
                return subprocess.CompletedProcess(args, 0, str(self.path / '.git'))
            if args[0] == 'git':
                return subprocess.CompletedProcess(args, 0, 'a' * 40 if 'rev-parse' in args else b'')
            if 'inspect' in args:
                return subprocess.CompletedProcess(args, 1, '')
            if 'ps' in args:
                return subprocess.CompletedProcess(args, 0, '')
            raise AssertionError('Unexpected subprocess')
        self.run.lock = {'platform': 'linux/amd64', 'postgres': 'fixture-image'}
        started = []
        def capture_start(args, **kwargs):
            started.append(args)
            raise ValidationError('stop after database start')
        with patch('validate_runtime.subprocess.run', side_effect=command), \
                patch.object(self.run, 'call', side_effect=capture_start):
            self.assertEqual(self.run.execute(), 1)
        self.assertEqual(len(started), 1)
        args = started[0]
        self.assertEqual(args[:2], ['run', '-d'])
        self.assertEqual(args[args.index('--tmpfs') + 1], '/var/lib/postgresql/data:rw,size=2048m')
        self.assertEqual(args.count('--tmpfs'), 1)
        self.assertNotIn('-v', args)
        command_line = args[args.index('fixture-image') + 1:]
        self.assertEqual(command_line[0], 'postgres')
        flags, settings = command_line[1::2], command_line[2::2]
        self.assertEqual(set(flags), {'-c'})
        configured = dict(item.split('=', 1) for item in settings)
        self.assertEqual(configured, {
            'listen_addresses': '127.0.0.1',
            'max_wal_size': '128MB', 'min_wal_size': '32MB', 'checkpoint_timeout': '30s',
            'fsync': 'off', 'synchronous_commit': 'off', 'full_page_writes': 'off',
            'wal_compression': 'on', 'wal_level': 'minimal', 'max_wal_senders': '0',
        })
        # max_wal_size is a soft limit; keep it a small fraction of the tmpfs.
        self.assertLessEqual(int(configured['max_wal_size'].removesuffix('MB')) * 8, 2048)

    def test_runner_outlives_the_work_deadline(self):
        # The default --timeout (3900) used to outlast the runner's sleep (#1362).
        self.run.deadline = time.monotonic() + 3900
        self.assertGreaterEqual(self.run.runner_lifetime(), 3900 + 59)
        self.run.deadline = time.monotonic() + 120
        self.assertLessEqual(self.run.runner_lifetime(), 181)


if __name__ == '__main__':
    unittest.main()
