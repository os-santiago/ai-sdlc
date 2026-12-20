import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import zlib

import execution_shards as shards


class ExecutionShardsTest(unittest.TestCase):
    def test_package_groups_require_complete_unique_layout(self):
        packages = ['m/internal/' + name for name in ('execution', 'store', 'podtransport', 'other')]
        for package in packages:
            with self.assertRaises(ValueError):
                shards.package_groups([p for p in packages if p != package])
            with self.assertRaises(ValueError):
                shards.package_groups(packages + [package])

    def test_partition(self):
        timings = {'TestC': 2, 'TestB': 3, 'TestA': 3, 'TestD': 1}
        self.assertEqual(shards.partition(timings, 2, timings),
                         [['TestA', 'TestC'], ['TestB', 'TestD']])
        extra = ['Example', 'FuzzFoo', 'TestÉchec']
        names = shards.discover([*timings, *extra, 'TestA', 'ok  pkg 1s', 'Test warning'])
        groups = shards.partition(names, 2, timings)
        self.assertCountEqual(sum(groups, []), [*timings, *extra])
        for name in extra:
            self.assertIn(name, groups[zlib.crc32(name.encode()) % 2])
        for missing in timings:
            changed = shards.partition(set(names) - {missing} | {'TestNew'}, 2, timings)
            for before, after in zip(groups, changed):
                self.assertEqual(set(before) - {missing}, set(after) - {'TestNew'})

    def test_partition_preloads_shift_the_balance(self):
        timings = {'TestA': 4, 'TestB': 4, 'TestC': 4, 'TestD': 4}
        # Slot 0 already carries 8 seconds of package work, so the tests fill
        # the other slots first and both sides settle at the same total load.
        groups = shards.partition(timings, 4, timings, preloads=[8, 8, 0, 0])
        loads = [pre + sum(timings[n] for n in group)
                 for pre, group in zip([8, 8, 0, 0], groups)]
        self.assertEqual(loads, [8, 8, 8, 8])
        flat = shards.partition(timings, 4, timings)
        for group in flat:
            self.assertEqual(len(group), 1)
        with self.assertRaises(ValueError):
            shards.partition(timings, 2, timings, preloads=[0])

    def test_zero_timings_balance_by_count(self):
        timings = dict.fromkeys("ABCDEFG", 0)
        self.assertEqual(shards.partition(timings, 3, timings),
                         [list("ADG"), list("BE"), list("CF")])

    def test_slot_index_maps_matrix_labels(self):
        self.assertEqual(shards.slot_index('0'), 0)
        self.assertEqual(shards.slot_index('storage'), 1)
        for index in range(1, shards.EXECUTION_SHARDS + 1):
            self.assertEqual(shards.slot_index(str(index)), index + 1)
        for token in ('6', 'base', '-1', '7'):
            with self.assertRaises(ValueError, msg=token):
                shards.slot_index(token)

    def test_slot_preloads_charge_packages_and_shard_zero_overhead(self):
        groups = {'base': ['m/internal/intake', 'm/internal/merging'],
                  'storage': ['m/internal/store', 'm/internal/podtransport']}
        timings = {'internal/store': 200, 'internal/podtransport': 50,
                   'internal/intake': 40}
        preloads = shards.slot_preloads(groups, 'm/', timings)
        self.assertEqual(len(preloads), len(shards.PARTS))
        # The unknown base package estimates at the median measured package.
        self.assertEqual(preloads[0], 40 + 50 + shards.BASE_OVERHEAD_SECONDS)
        self.assertEqual(preloads[1], 250)
        self.assertEqual(preloads[2:], [0.0] * shards.EXECUTION_SHARDS)

    def test_regex(self):
        pattern = shards.run_regex(['TestA.B', 'Example+'])
        for name in ['TestA.B', 'Example+']:
            self.assertRegex(name, pattern)
        for name in ['TestAxB', 'Example', 'Example+More', 'PreTestA.B']:
            self.assertNotRegex(name, pattern)

    def test_refresh(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'events'
            events = [dict(Package='mod/internal/execution', Action=action, Test=name, Elapsed=1)
                      for action, name in [('pass', 'TestA'), ('fail', 'Example'),
                                           ('pass', 'TestA/sub'), ('run', 'FuzzFoo')]]
            events += [dict(Package='mod/internal/store', Action='pass', Elapsed=12.5),
                       dict(Package='mod/internal/store', Action='pass', Elapsed=9.0),
                       dict(Package='mod/internal/execution', Action='pass', Elapsed=99.0),
                       dict(Package='other-mod/pkg', Action='pass', Elapsed=3.0),
                       dict(Package='mod/internal/execution', Action='pass', Test='TestA/sub2')]
            path.write_text('\n'.join(map(json.dumps, events)))
            with patch.object(shards, 'TABLE', path.with_suffix('.json')):
                shards.refresh([path])
                written = json.loads(shards.TABLE.read_text())
                self.assertEqual(written['tests'], {'TestA': 1, 'Example': 1})
                # Non-execution packages land in the package table relativized
                # to the module prefix; the execution package itself does not.
                self.assertEqual(written['packages'], {'internal/store': 12.5})
            path.write_text(json.dumps(dict(Package='mod/internal/execution',
                                            Action='pass', Test='TestA/sub')))
            with patch.object(shards, 'TABLE', path.with_suffix('.json')):
                with self.assertRaisesRegex(ValueError, 'execution timings'):
                    shards.refresh([path])

    def test_refresh_rejects_invalid_durations_and_keeps_table(self):
        good = [dict(Package='m/internal/execution', Action='pass', Test='TestA', Elapsed=1),
                dict(Package='m/internal/store', Action='pass', Elapsed=1)]
        invalid = [
            dict(Package='m/internal/execution', Action='pass', Test='TestA'),
            dict(Package='m/internal/execution', Action='pass', Test='TestA', Elapsed=None),
            dict(Package='m/internal/execution', Action='pass', Test='TestA', Elapsed='1'),
            dict(Package='m/internal/execution', Action='pass', Test='TestA', Elapsed=True),
            dict(Package='m/internal/execution', Action='pass', Test='TestA', Elapsed=-1),
            dict(Package='m/internal/execution', Action='fail', Test='TestA', Elapsed=float('nan')),
            dict(Package='m/internal/execution', Action='pass', Test='TestA', Elapsed=float('inf')),
            dict(Package='m/internal/store', Action='pass'),
            dict(Package='m/internal/store', Action='fail', Elapsed=-0.5),
            dict(Package='m/internal/store', Action='pass', Elapsed=float('nan')),
        ]
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'events'
            table = path.with_suffix('.json')
            prior = '{"packages": {"internal/store": 3}, "tests": {"TestA": 2}}\n'
            with patch.object(shards, 'TABLE', table):
                for event in invalid:
                    table.write_text(prior)
                    path.write_text('\n'.join(map(json.dumps, good + [event])))
                    with self.subTest(event=event):
                        with self.assertRaisesRegex(ValueError, 'Invalid duration'):
                            shards.refresh([path])
                        self.assertEqual(table.read_text(), prior)
                path.write_text('\n'.join(map(json.dumps, good)))
                shards.refresh([path])
                written = json.loads(table.read_text())
                self.assertEqual(written, {'packages': {'internal/store': 1},
                                           'tests': {'TestA': 1}})
                shards.partition(['TestA'], 2, written['tests'], [0.0, 0.0])

    def test_workflow_matrices(self):
        workflows = Path(__file__).resolve().parents[1] / '.github/workflows'
        indices = range(1, shards.EXECUTION_SHARDS + 1)
        for workflow, key, values in [
            ('quality', 'shard', ['0', 'storage', *map(str, indices)]),
            ('local-validation', 'part', list(shards.PARTS)),
        ]:
            content = (workflows / (workflow + '.yml')).read_text()
            self.assertIn(f"{key}: [{', '.join(values)}]", content)

    def test_local_validation_tracks_shard_inputs(self):
        workflow = Path(__file__).resolve().parents[1] / '.github/workflows/local-validation.yml'
        filters = [line for line in workflow.read_text().splitlines()
                   if line.strip().startswith('paths:')]
        self.assertEqual(len(filters), 2)
        for line in filters:
            for filename in (shards.__file__, shards.TABLE, __file__):
                self.assertIn(f"'tools/{Path(filename).name}'", line)
