import subprocess
import unittest
from contextlib import redirect_stderr
import io
from unittest import mock

import install

REFUSED = 'The connection to the server api.example:6443 was refused - did you specify the right host or port?\n'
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
        for args, err, kwargs in ((KUBECTL + ['apply', '-f', '-'], 'Unable to connect to the server: i/o timeout\n',
                                   {'capture_output': True, 'input': 'x'}),
                                  (KUBECTL + ['get', 'nodes'], 'Error from server (Forbidden): nodes\n',
                                   {'capture_output': True}),
                                  (KUBECTL + ['get', 'nodes'], DNS, {}),
                                  (KUBECTL + ['get', 'nodes'], DNS, {'capture_output': True, 'retry_reads': False})):
            with self.subTest(args=args, err=err, kwargs=kwargs):
                value, sub, sleeps, _ = self.run_with([result(1, err=err)], args, **kwargs)
                self.assertIsInstance(value, subprocess.CalledProcessError)
                self.assertEqual((sub.call_count, sleeps), (1, []))

    def test_a_change_whose_request_was_not_sent_retries(self):
        openapi = ('error: error validating "STDIN": error validating data: failed to download openapi: Get '
                   '"https://api.example:6443/openapi/v2?timeout=30s": dial tcp: lookup api.example on '
                   '127.0.0.53:53: server misbehaving\n')
        for args, err in ((KUBECTL + ['create', '-f', '-'], openapi), (KUBECTL + ['apply', '--server-side', '-f', '-'], DNS),
                          (KUBECTL + ['-n', 'ns', 'delete', 'pod', 'x'], DNS), (KUBECTL + ['create', 'token', 'sa'], DNS),
                          (KUBECTL + ['auth', 'reconcile', '-f', '-'], DNS)):
            with self.subTest(args):
                value, sub, sleeps, log = self.run_with([result(1, err=err), result(0, 'pod/x created\n')], args,
                                                        capture_output=True, input='{}', retry_reads=False)
                self.assertEqual((value.stdout, sub.call_count, sleeps), ('pod/x created\n', 2, [2]))
                self.assertIn('retrying the unsent request', log)

    def test_a_refused_api_connection_is_retried(self):
        # kubectl prints a refused API connection without "dial tcp" or
        # "connection refused" (#1402).
        value, sub, sleeps, log = self.run_with([result(1, err=REFUSED), result(0, '{}')],
                                                KUBECTL + ['get', 'clusterversion', 'version', '-o', 'json'],
                                                capture_output=True)
        self.assertEqual((value.stdout, sub.call_count, sleeps), ('{}', 2, [2]))
        self.assertIn('retrying the read', log)
        value, sub, sleeps, log = self.run_with([result(1, err=REFUSED), result(0, 'pod/x created\n')],
                                                KUBECTL + ['create', '-f', '-'], capture_output=True, input='{}')
        self.assertEqual((value.stdout, sub.call_count, sleeps), ('pod/x created\n', 2, [2]))
        self.assertIn('retrying the unsent request', log)
        # An object reported before the refusal may have changed: run once.
        value, sub, sleeps, _ = self.run_with([result(1, out='namespace/a created\n', err=REFUSED)],
                                              KUBECTL + ['apply', '-f', '-'], capture_output=True, input='{}')
        self.assertIsInstance(value, subprocess.CalledProcessError)
        self.assertEqual((sub.call_count, sleeps), (1, []))

    def test_a_change_that_may_have_reached_the_server_is_not_retried(self):
        webhook = ('Error from server (InternalError): Internal error occurred: failed calling webhook "w": '
                   'dial tcp 10.0.0.1:443: connect: connection refused\n')
        for args, out, err, kwargs in (
                (KUBECTL + ['create', '-f', '-'], '', webhook, {'capture_output': True}),
                # One object changed before the connection broke.
                (KUBECTL + ['apply', '-f', '-'], 'namespace/a created\n', DNS, {'capture_output': True}),
                # stdout not captured: nothing proves no object changed.
                (KUBECTL + ['apply', '-f', '-'], None, DNS, {'stderr': subprocess.PIPE}),
                (KUBECTL + ['exec', 'pod', '--', 'sh'], '', DNS, {'capture_output': True}),
                (KUBECTL + ['rollout', 'restart', 'deploy/x'], '', DNS, {'capture_output': True}),
                (KUBECTL + ['--cache-dir', 'x', 'create', '-f', '-'], '', DNS, {'capture_output': True}),
                (['helm', 'upgrade', '--install', 'x', 'c'], '', DNS, {'capture_output': True}),
                # An output format defers stdout until every object is done.
                (KUBECTL + ['apply', '-f', '-', '-o', 'json'], '', DNS, {'capture_output': True}),
                (KUBECTL + ['create', '-f', '-', '-ojsonpath={.x}'], '', DNS, {'capture_output': True}),
                # Remote commands and other verbs can print "dial tcp" themselves.
                (['oc', 'rsh', 'pod', 'sh'], '', DNS, {'capture_output': True}),
                (['oc', 'rsync', 'a', 'pod:/b'], '', DNS, {'capture_output': True}),
                (['oc', 'start-build', 'b', '--follow'], '', DNS, {'capture_output': True}),
                (KUBECTL + ['apply', 'edit-last-applied', 'x'], '', DNS, {'capture_output': True}),
                (KUBECTL + ['create', '--edit', '-f', 'x'], '', DNS, {'capture_output': True}),
                (KUBECTL + ['create', '-f', '-'], '', DNS, {'capture_output': True, 'retry_unsent': False})):
            with self.subTest(args=args, out=out, err=err):
                value, sub, sleeps, _ = self.run_with([result(1, out=out, err=err)], args, **kwargs)
                self.assertIsInstance(value, subprocess.CalledProcessError)
                self.assertEqual((sub.call_count, sleeps), (1, []))

    def test_the_retry_log_withholds_detail_of_commands_fed_input(self):
        _, _, _, log = self.run_with([result(1, err=DNS + 'secret-value\n'), result(0, 'ok')], KUBECTL + ['create', '-f', '-'],
                                     capture_output=True, input='secret-value')
        self.assertNotIn('secret-value', log)
        self.assertIn('cannot reach the API server: dial tcp: lookup api.example on 127.0.0.53:53: server misbehaving', log)
        _, _, _, log = self.run_with([result(1, err=DNS), result(0, 'ok')], KUBECTL + ['create', 'secret', 'generic', 'x'],
                                     capture_output=True)
        self.assertIn('retrying the unsent request: cannot reach the API server', log)

    def test_unmatched_transient_stderr_of_private_commands_is_withheld_not_a_crash(self):
        for args, err, kwargs in (
                (KUBECTL + ['get', 'secret', 'x'], 'Unable to connect to the server: net/http: TLS handshake timeout\n', {}),
                (KUBECTL + ['create', '-f', '-'], 'dial tcp 10.0.0.1:6443: connect: some new cause\n', {'input': 'v'})):
            with self.subTest(args):
                value, sub, _, log = self.run_with([result(1, err=err), result(0, 'ok')], args, capture_output=True, **kwargs)
                self.assertEqual((value.stdout, sub.call_count), ('ok', 2))
                self.assertIn('(detail withheld)', log)
        self.assertEqual(install._structural_stderr('dial tcp: lookup a on b:53: Temporary failure in name resolution'),
                         'cannot reach the API server: dial tcp: lookup a on b:53: Temporary failure in name resolution')

    def test_retry_limit_bounds_retries_and_a_timeout_bounds_only_changes(self):
        for args, kwargs, expected in ((KUBECTL + ['get', 'x'], {'retry_limit': 6}, (3, [2, 5])),
                                       (KUBECTL + ['create', '-f', '-'], {'timeout': 6}, (3, [2, 5])),
                                       (KUBECTL + ['get', 'x'], {'timeout': 6}, (6, list(install.READ_BACKOFF_SECONDS)))):
            with self.subTest(args=args, kwargs=kwargs):
                value, sub, sleeps, _ = self.run_with([result(1, err=DNS)] * 6, args, capture_output=True, **kwargs)
                # clock() stays 0: 2 and 5 fit within 6, 10 does not.
                self.assertEqual((sub.call_count, sleeps), expected)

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
        self.assertNotIn('retry_unsent', kwargs)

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


class ClusterUnsentRetryTests(unittest.TestCase):
    def test_cluster_changes_retry_within_the_innermost_deadline_and_bound_rebinds(self):
        import openshift_up
        now, sleeps = [100], []

        def sleep(seconds):
            sleeps.append(seconds)
            now[0] += seconds
        config = {'kubeconfig': '/k', 'context': 'c'}
        cluster = openshift_up.Cluster(config, {'kubectl': 'kubectl'}, sleep=sleep, clock=lambda: now[0])
        cluster.deadlines.append(108)
        with mock.patch.object(install.subprocess, 'run', side_effect=[result(1, err=DNS)] * 6) as sub, \
                redirect_stderr(io.StringIO()), self.assertRaises(subprocess.CalledProcessError):
            cluster.create({'kind': 'Pod'})
        # 100+2 and 102+5 fit before 108; 107+10 does not.
        self.assertEqual((sub.call_count, sleeps), (3, [2, 5]))
        other = cluster.bound({'kubeconfig': '/i', 'context': 'i'})
        self.assertEqual(other.run, other.bounded_run)
        self.assertEqual(other.deadlines, [])
