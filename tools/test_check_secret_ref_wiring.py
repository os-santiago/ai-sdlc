"""The #1827 gates stay wired into CI: unconditional, failing the job, on every pull request.

Neither `codeql (python)` nor `actionlint / lint` is a required check (required-check status is pending an owner
decision), so a workflow edit that deletes a step, adds `continue-on-error`, `|| true` or an `if:` would silently
disarm them. This test pins the two steps exactly and the job and trigger properties they depend on. It runs in the
actionlint lint job (after PyYAML is installed there) and in tools/pre_audit_check.py.
"""
from pathlib import Path
import unittest

import yaml

ROOT = Path(__file__).resolve().parents[1]
WORKFLOWS = ROOT / '.github' / 'workflows'

FIXTURE_STEP = {
    'name': 'SecretRef CodeQL fixture (issue #1827)',
    'env': {'CODEQL_CLI': '${{ steps.init.outputs.codeql-path }}'},
    'run': 'python3 tools/check_codeql_fixture.py --codeql "$CODEQL_CLI"',
}
LINT_STEP = {
    'name': 'Check that a SecretRef holds only a literal Secret name (issue #1827)',
    'run': ('python3 tools/check_secret_ref.py\n'
            'python3 -m unittest discover -s tools -p test_check_secret_ref.py -v\n'
            'python3 -m unittest discover -s tools -p test_secret_ref.py -v\n'
            'python3 -m unittest discover -s tools -p test_check_codeql_fixture.py -v\n'
            'python3 -m unittest discover -s tools -p test_check_secret_ref_wiring.py -v\n'),
}


def workflow(name):
    return yaml.safe_load((WORKFLOWS / name).read_text(encoding='utf-8'))


def triggers(document):
    # PyYAML reads the bare key `on` as the boolean True.
    return document.get('on', document.get(True))


class WiringTests(unittest.TestCase):
    def assert_unfiltered_pull_request(self, document):
        on = triggers(document)
        self.assertIn('pull_request', on)
        self.assertIn(on['pull_request'], (None, {}), 'pull_request must not be filtered')

    def assert_job_always_fails_on_error(self, document, job):
        self.assertNotIn('defaults', document)
        for key in ('if', 'continue-on-error', 'defaults', 'strategy'):
            self.assertNotIn(key, job)

    def test_the_codeql_fixture_step_runs_after_the_python_analysis(self):
        document = workflow('codeql.yml')
        self.assert_unfiltered_pull_request(document)
        job = document['jobs']['python']
        self.assertEqual(job['name'], 'codeql (python)')
        self.assert_job_always_fails_on_error(document, job)
        steps = job['steps']
        self.assertEqual(steps.count(FIXTURE_STEP), 1, 'the fixture step changed or is missing')
        init = [i for i, step in enumerate(steps) if step.get('id') == 'init'
                and str(step.get('uses', '')).startswith('github/codeql-action/init@')]
        analyze = [i for i, step in enumerate(steps) if str(step.get('uses', '')).startswith(
            'github/codeql-action/analyze@')]
        self.assertEqual(len(init), 1)
        self.assertEqual(len(analyze), 1)
        self.assertEqual(steps[init[0]]['with']['languages'], 'python')
        self.assertLess(init[0], analyze[0])
        self.assertLess(analyze[0], steps.index(FIXTURE_STEP))

    def test_the_lint_step_runs_unconditionally_with_pyyaml(self):
        document = workflow('actionlint.yml')
        self.assert_unfiltered_pull_request(document)
        job = document['jobs']['lint']
        self.assert_job_always_fails_on_error(document, job)
        steps = job['steps']
        self.assertEqual(steps.count(LINT_STEP), 1, 'the lint step changed or is missing')
        pyyaml = [i for i, step in enumerate(steps) if 'GITHUB_PATH' in str(step.get('run', ''))
                  and 'chart-test-requirements.txt' in str(step.get('run', ''))]
        self.assertEqual(len(pyyaml), 1)
        self.assertLess(pyyaml[0], steps.index(LINT_STEP))

    def test_the_pinned_steps_have_no_way_to_pass_on_failure(self):
        # The exact dicts above already exclude these; this names the refused shapes for the reader.
        for step in (FIXTURE_STEP, LINT_STEP):
            self.assertEqual(set(step) - {'name', 'env', 'run'}, set())
            for shape in ('|| true', '|| :', 'set +e', 'exit 0', ';'):
                self.assertNotIn(shape, step['run'])


if __name__ == '__main__':
    unittest.main()
