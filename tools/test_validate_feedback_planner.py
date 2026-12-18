"""The planner validation keeps only its focused store case (issue #1425)."""
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import validate_runtime
from validate_feedback_planner import PlannerValidation


class PlannerValidationTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = Path(self.temp.name)

    def write_go_mod(self):
        target = self.path / 'runtime/k8s'
        target.mkdir(parents=True, exist_ok=True)
        (target / 'go.mod').write_text('module example/runtime/k8s\n\ngo 1.27.0\n')

    def test_test_plan_excludes_the_execution_shards(self):
        # The shared plan's internal/execution shards are the full heavy suite:
        # the planner validation proves one focused store case in bounded time,
        # so its plan keeps only the stage its stage() override narrows.
        self.write_go_mod()
        names = ['TestAlpha', 'TestBeta', 'TestDelta', 'TestEpsilon', 'TestGamma']
        outputs = iter([
            'example/runtime/k8s/internal/execution\nexample/runtime/k8s/internal/store\n',
            '\n'.join(names) + '\n',
        ])
        run = PlannerValidation('podman', self.path, self.path, self.path / 'cache', 60, {})
        with patch.object(run, 'call',
                          side_effect=lambda *args, **kwargs: subprocess.CompletedProcess([], 0, next(outputs))):
            plan = run.test_plan('runner')
        self.assertEqual([name for name, _ in plan], ['test'])

    def test_stage_narrows_the_test_stage_to_the_planner_case(self):
        run = PlannerValidation('podman', self.path, self.path, self.path / 'cache', 60, {})
        captured = []
        args = ['exec', 'runner', 'go', 'test', './...']
        with patch.object(validate_runtime.Run, 'stage',
                          lambda self, name, args, limit=900: captured.append((name, list(args)))):
            run.stage('test', list(args))
        focused = dict(captured)['test']
        self.assertIn('^TestUpgradeFenceFeedbackPlannerBlockedHistory$', focused)
        self.assertEqual(focused[-1], './internal/store')
        self.assertIn('AI_SDLC_FEEDBACK_PLANNER_FIXTURE=true',
                      focused[focused.index('--env') + 1])


if __name__ == '__main__':
    unittest.main()
