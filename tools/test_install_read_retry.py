import subprocess
import unittest
from contextlib import redirect_stderr
import io
from unittest import mock

import install

DNS = 'Unable to connect to the server: dial tcp: lookup api.example on 127.0.0.53:53: server misbehaving\n'
KUBECTL = ['/cache/kubectl-1.35.8', '--kubeconfig', '/k', '--context', 'c']


def result(code, out='', err=''):
    return subprocess.CompletedProcess([], code, out, err)


class ReadCommandTests(unittest.TestCase):
    def test_reads_are_recognized_past_global_flags(self):
        for args in (KUBECTL + ['get', 'secret', 'x', '-n', 'ns', '-o', 'json'],
                     KUBECTL + ['--request-timeout', '30s', 'get', 'nodes'],
                     KUBECTL + ['auth', 'whoami', '-o', 'json'],
                     KUBECTL + ['auth', 'can-i', 'create', 'pods', '--as', 'system:serviceaccount:a:b'],
                     KUBECTL + ['api-versions'],
                     ['helm', '--kube-context', 'c', 'list', '-n', 'ns', '-o', 'json'],
                     ['/x/helm-4.3.2', 'status', 'ai-sdlc'],
                     KUBECTL + ['--namespace=ns', 'get', 'pods'],
                     ['oc', 'get', 'route', 'x'],
                     ['helm', 'get', 'values', 'ai-sdlc']):
            with self.subTest(args):
                self.assertTrue(install.read_command(args))

    def test_changes_are_never_reads(self):
        for args in (KUBECTL + ['apply', '--server-side', '-f', '-'], KUBECTL + ['create', '-f', '-'],
                     KUBECTL + ['patch', 'namespace', 'get'], KUBECTL + ['delete', 'pod', 'get'],
                     KUBECTL + ['auth', 'reconcile', '-f', '-'], KUBECTL + ['-n', 'get', 'apply', '-f', '-'],
                     ['helm', 'upgrade', '--install', 'ai-sdlc', 'chart'], ['helm', 'uninstall', 'ai-sdlc'],
                     ['podman', 'get'], [],
                     KUBECTL + ['--cache-dir', 'get', 'apply', '-f', '-'],
                     KUBECTL + ['rollout', 'status', 'deployment/x'], KUBECTL + ['wait', '--for=condition=Ready', 'pod/x'],
                     ['/usr/bin/kubectl-foo', 'get'], ['helm-plugin', 'list']):
            with self.subTest(args):
                self.assertFalse(install.read_command(args))


class RunRetryTests(unittest.TestCase):
    def run_with(self, results, args, **kwargs):
        sleeps = []
        with mock.patch.object(install.subprocess, 'run', side_effect=results) as sub, \
                redirect_stderr(io.StringIO()) as err:
            try:
                value = install.run(args, sleep=sleeps.append, clock=lambda: 0, **kwargs)
            except subprocess.CalledProcessError as error:
                value = error
        return value, sub, sleeps, err.getvalue()

    def test_a_captured_read_retries_a_transient_error(self):
        value, sub, sleeps, err = self.run_with([result(1, err=DNS), result(0, '{}')],
                                                KUBECTL + ['get', 'secret', 'x', '-o', 'json'], capture_output=True)
        self.assertEqual(value.stdout, '{}')
        self.assertEqual(sub.call_count, 2)
        self.assertEqual(sleeps, [2])
        self.assertIn('retrying the read', err)

    def test_a_persistent_error_raises_the_last_result_after_the_bound(self):
        value, sub, sleeps, _ = self.run_with([result(1, err=DNS)] * 6, KUBECTL + ['get', 'nodes'], capture_output=True)
        self.assertIsInstance(value, subprocess.CalledProcessError)
        self.assertIn('server misbehaving', value.stderr)
        self.assertEqual(sub.call_count, 6)
        self.assertEqual(sleeps, list(install.READ_BACKOFF_SECONDS))

    def test_changes_forbidden_and_uncaptured_reads_are_not_retried(self):
        for args, err, kwargs in ((KUBECTL + ['apply', '-f', '-'], DNS, {'capture_output': True, 'input': 'x'}),
                                  (KUBECTL + ['get', 'nodes'], 'Error from server (Forbidden): nodes\n',
                                   {'capture_output': True}),
                                  (KUBECTL + ['get', 'nodes'], DNS, {}),
                                  (KUBECTL + ['get', 'nodes'], DNS, {'capture_output': True, 'retry_reads': False})):
            with self.subTest(args=args, err=err, kwargs=kwargs):
                value, sub, sleeps, _ = self.run_with([result(1, err=err)], args, **kwargs)
                self.assertIsInstance(value, subprocess.CalledProcessError)
                self.assertEqual((sub.call_count, sleeps), (1, []))

    def test_stderr_pipe_alone_counts_as_captured(self):
        value, sub, _, _ = self.run_with([result(1, err=DNS), result(0, 'ok')], KUBECTL + ['get', 'x'],
                                         stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.assertEqual((value.stdout, sub.call_count), ('ok', 2))

    def test_helm_client_errors_are_not_transient(self):
        err = 'Error: Kubernetes cluster unreachable: x509: certificate signed by unknown authority\n'
        value, sub, _, _ = self.run_with([result(1, err=err)], ['helm', 'list'], capture_output=True)
        self.assertEqual(sub.call_count, 1)

    def test_check_false_returns_and_the_options_reach_subprocess(self):
        value, sub, _, _ = self.run_with([result(1, err='boom')], KUBECTL + ['get', 'x'], capture_output=True,
                                         check=False, timeout=30, input='y')
        self.assertEqual(value.returncode, 1)
        kwargs = sub.call_args.kwargs
        self.assertEqual((kwargs['timeout'], kwargs['input'], kwargs['text'], kwargs['check']), (30, 'y', True, False))
        self.assertNotIn('retry_reads', kwargs)

    def test_the_time_budget_ends_retries(self):
        now = [0]
        sleeps = []

        def sleep(seconds):
            sleeps.append(seconds)
            now[0] += seconds + 30
        with mock.patch.object(install.subprocess, 'run', side_effect=[result(1, err=DNS)] * 6), \
                redirect_stderr(io.StringIO()), self.assertRaises(subprocess.CalledProcessError):
            install.run(KUBECTL + ['get', 'nodes'], sleep=sleep, clock=lambda: now[0], capture_output=True)
        self.assertLess(len(sleeps), len(install.READ_BACKOFF_SECONDS))

    def test_timeouts_propagate_without_retry(self):
        with mock.patch.object(install.subprocess, 'run', side_effect=subprocess.TimeoutExpired('kubectl', 30)) as sub, \
                self.assertRaises(subprocess.TimeoutExpired):
            install.run(KUBECTL + ['get', 'nodes'], capture_output=True, timeout=30)
        self.assertEqual(sub.call_count, 1)


if __name__ == '__main__':
    unittest.main()
