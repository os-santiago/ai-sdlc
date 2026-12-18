"""The planner validation keeps only its focused store case (issue #1425)."""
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

    def test_test_plan_is_a_single_focused_store_stage(self):
        # The shared plan's package/test discovery and internal/execution
        # shards are the full heavy suite: the planner validation proves one
        # focused store case in bounded time, so its plan carries that case
        # directly and never calls the runner for discovery.
        run = PlannerValidation('podman', self.path, self.path, self.path / 'cache', 60, {})
        with patch.object(run, 'call') as call:
            plan = run.test_plan('runner')
        call.assert_not_called()
        self.assertEqual([name for name, _ in plan], ['test'])
        args = plan[0][1]
        self.assertIn('-json', args)
        self.assertIn('-count=1', args)
        self.assertIn('-timeout=' + validate_runtime.TEST_PACKAGE_TIMEOUT, args)
        self.assertEqual(args[args.index('-run') + 1],
                         '^TestUpgradeFenceFeedbackPlannerBlockedHistory$')
        self.assertEqual(args[-1], './internal/store')

    def test_stage_injects_the_planner_fixture_without_rewriting_the_plan(self):
        run = PlannerValidation('podman', self.path, self.path, self.path / 'cache', 60, {})
        captured = []
        args = ['exec', 'runner', 'go', 'test', '-run',
                '^TestUpgradeFenceFeedbackPlannerBlockedHistory$', './internal/store']
        with patch.object(validate_runtime.Run, 'stage',
                          lambda self, name, args, limit=900: captured.append((name, list(args)))):
            run.stage('test', list(args))
        focused = dict(captured)['test']
        self.assertEqual(focused[0], 'exec')
        self.assertEqual(focused[1:3], ['--env', 'AI_SDLC_FEEDBACK_PLANNER_FIXTURE=true'])
        self.assertEqual(focused[3:], args[1:])


if __name__ == '__main__':
    unittest.main()
