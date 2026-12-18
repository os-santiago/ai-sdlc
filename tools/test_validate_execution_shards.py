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

    def test_zero_timings_balance_by_count(self):
        timings = dict.fromkeys("ABCDEFG", 0)
        self.assertEqual(shards.partition(timings, 3, timings),
                         [list("ADG"), list("BE"), list("CF")])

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
            events.append(dict(events[0], Package='mod/other', Test='TestOther'))
            path.write_text('\n'.join(map(json.dumps, events)))
            with patch.object(shards, 'TABLE', path.with_suffix('.json')):
                shards.refresh([path])
                self.assertEqual(json.loads(shards.TABLE.read_text()), {'TestA': 1, 'Example': 1})

    def test_workflow_matrices(self):
        workflows = Path(__file__).resolve().parents[1] / '.github/workflows'
        indices = range(1, shards.EXECUTION_SHARDS + 1)
        for workflow, key, values in [
            ('quality', 'shard', ['0', 'storage', *map(str, indices)]),
            ('local-validation', 'part', ['base', 'storage', *(f'execution-{i}' for i in indices)]),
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
