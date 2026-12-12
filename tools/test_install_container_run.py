"""The installer's throwaway container runs retry once on a runtime start
failure (exit 125) and on nothing else (tools/install_container_run.py, #1118)."""
import contextlib
import io
import json
import subprocess
import unittest
from unittest.mock import patch

import install
import install_container_run
import project_install

ARGS = ['podman', 'run', '--rm', '--network=none', '--log-driver=none', 'image@sha256:x', 'validate-bootstrap']
DAEMON_ERROR = 'Error: crun: creating cgroup directory: Device or resource busy: OCI runtime error'


class Runner:
    """Fails with the given exit statuses in order, then succeeds."""
    def __init__(self, *failures, stderr=DAEMON_ERROR):
        self.failures, self.stderr, self.calls = list(failures), stderr, []

    def __call__(self, args, **kwargs):
        self.calls.append((list(args), kwargs))
        if self.failures:
            raise subprocess.CalledProcessError(self.failures.pop(0), args, '', self.stderr)
        return subprocess.CompletedProcess(args, 0, '{"ok": true}', '')


def attempt(runner, args=ARGS, **kwargs):
    sleeps, err = [], io.StringIO()
    with contextlib.redirect_stderr(err):
        try:
            result = install_container_run.run(runner, args, sleep=sleeps.append, **kwargs)
        except Exception as error:  # returned for the assertion
            result = error
    return result, sleeps, err.getvalue()


class ContainerRunTests(unittest.TestCase):
    def test_a_start_failure_is_retried_once_with_the_named_reason_and_error_line(self):
        runner = Runner(125)
        result, sleeps, err = attempt(runner, input='private', capture_output=True)
        self.assertEqual(result.returncode, 0)
        self.assertEqual(len(runner.calls), 2)
        self.assertEqual(runner.calls[0], runner.calls[1], 'the same command and input')
        self.assertEqual(sleeps, [install_container_run.RETRY_DELAY_SECONDS])
        self.assertIn('container-runtime-start-failed', err)
        self.assertIn(DAEMON_ERROR, err)
        self.assertIn('retrying once', err)

    def test_a_second_start_failure_stops_with_the_named_reason(self):
        runner = Runner(125, 125, 125)
        result, sleeps, _ = attempt(runner)
        self.assertIsInstance(result, ValueError)
        self.assertIn('container-runtime-start-failed', str(result))
        self.assertIn(DAEMON_ERROR, str(result))
        self.assertEqual(len(runner.calls), 2, 'bounded: one retry only')
        self.assertEqual(len(sleeps), 1)

    def test_other_exit_statuses_are_never_retried(self):
        for code in (1, 2, 126, 127, 137):
            with self.subTest(code=code):
                runner = Runner(code)
                result, sleeps, err = attempt(runner)
                self.assertIsInstance(result, subprocess.CalledProcessError)
                self.assertEqual(result.returncode, code)
                self.assertEqual((len(runner.calls), sleeps, err), (1, [], ''))
        # After a retried 125, the migrator's own failure is raised as is.
        runner = Runner(125, 1)
        result, _, _ = attempt(runner)
        self.assertIsInstance(result, subprocess.CalledProcessError)
        self.assertEqual(result.returncode, 1)

    def test_only_the_runtime_error_line_is_logged(self):
        self.assertEqual(install_container_run.error_line('docker', 'container output: token=abc\n'
                                                          'docker: Error response from daemon: no space left.\n'
                                                          "See 'docker run --help'.\n"),
                         'docker: Error response from daemon: no space left.')
        self.assertEqual(install_container_run.error_line('podman', b'private key material\n'),
                         'no runtime error line captured')
        self.assertEqual(install_container_run.error_line('podman', None), 'no runtime error line captured')
        self.assertEqual(install_container_run.error_line('podman', 'Error: \x1b[31mx' + 'y' * 400),
                         ('Error:  [31mx' + 'y' * 400)[:install_container_run.ERROR_LINE_LIMIT])

    def test_only_throwaway_runtime_runs_are_wrapped(self):
        for args in (['podman', 'run', '-d', 'image'], ['kubectl', 'run', '--rm', 'x'], ['podman', 'exec', '--rm']):
            with self.subTest(args=args):
                runner = Runner()
                result, _, _ = attempt(runner, args)
                self.assertIsInstance(result, ValueError)
                self.assertEqual(runner.calls, [])

    def test_the_installer_call_sites_retry(self):
        material = {'identities': {}, 'policy': {}}
        runner_result = subprocess.CompletedProcess([], 0, json.dumps(material), '')
        calls = []

        def run(args, **kwargs):
            calls.append(args)
            if len(calls) == 1:
                raise subprocess.CalledProcessError(125, args, '', DAEMON_ERROR)
            return runner_result
        with patch.object(install, 'run', side_effect=run), patch.object(install_container_run.time, 'sleep') as sleep, \
                contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(install.identity_material('podman', 'image', 'o/r', 'env'), material)
        self.assertEqual(len(calls), 2)
        sleep.assert_called_once_with(install_container_run.RETRY_DELAY_SECONDS)
        compiled = Runner(125)
        with patch.object(install_container_run.time, 'sleep'), contextlib.redirect_stderr(io.StringIO()), \
                self.assertRaisesRegex(ValueError, 'Unexpected project installation output'):
            project_install.compile_installation(compiled, 'podman', 'image', {}, {})
        self.assertEqual(len(compiled.calls), 2, 'the compile run was retried before its output was checked')


if __name__ == '__main__':
    unittest.main()
