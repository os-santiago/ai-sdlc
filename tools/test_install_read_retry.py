import subprocess
import unittest
from contextlib import redirect_stderr
import io
from unittest import mock

import install

REFUSED = 'The connection to the server api.example:6443 was refused - did you specify the right host or port?\n'
DNS = 'Unable to connect to the server: dial tcp: lookup api.example on 127.0.0.53:53: server misbehaving\n'
KUBECTL = ['/cache/kubectl-1.35.8', '--kubeconfig', '/k', '--context', 'c']

# kubectl's printed errors for a multi-document change (#1405), built from
# kubectl v0.35.0 sources. Several errors print one message per line
# (k8s.io/kubectl/pkg/cmd/util/helpers.go: checkErr -> MultipleErrors ->
# messageForError -> StandardErrorMessage). client-go returns http.Client.Do's
# *url.Error unwrapped (k8s.io/client-go/rest/request.go, Request.Do), which
# StandardErrorMessage prints as "The connection to the server HOST was
# refused - did you specify the right host or port?" when it holds
# "connection refused", else "Unable to connect to the server: <cause>".
# Server-side apply returns that error unwrapped
# (k8s.io/kubectl/pkg/cmd/apply/apply.go, applyOneObject). Create and
# client-side apply wrap it with AddSourceToErr (helpers.go):
# 'error when creating "STDIN": ' + url.Error ('Post "URL": <cause>', Go
# net/url Error.Error); apply's lookup of the live object wraps it in the
# multi-line "retrieving current configuration of:\n" + resource.Info.String()
# (k8s.io/cli-runtime/pkg/resource/visitor.go) + "\nfrom server for:". The
# causes are Go net.OpError texts: a reset after the request was written
# ("read tcp A->B: read: connection reset by peer") and a refused dial
# ("dial tcp B: connect: connection refused").
RESET = 'read tcp 10.0.0.2:40000->10.0.0.1:6443: read: connection reset by peer'
DIAL_REFUSED = 'dial tcp 10.0.0.1:6443: connect: connection refused'
CONFIGMAPS = 'https://api.example:6443/api/v1/namespaces/ns/configmaps'
# Server-side apply of two objects: object 1's response lost, object 2 refused at dial.
SSA_MIXED = 'Unable to connect to the server: ' + RESET + '\n' + REFUSED
# The same over HTTP/2, kubectl's default over TLS, when the health-check ping
# goes unanswered (golang.org/x/net/http2/transport.go, closeForLostPing).
SSA_MIXED_HTTP2 = 'Unable to connect to the server: http2: client connection lost\n' + REFUSED
SSA_ALL_UNSENT = REFUSED + REFUSED
CREATE_MIXED = ('error when creating "STDIN": Post "' + CONFIGMAPS + '?fieldManager=kubectl-create&fieldValidation=Strict": '
                + RESET + '\nerror when creating "STDIN": Post "' + CONFIGMAPS
                + '?fieldManager=kubectl-create&fieldValidation=Strict": ' + DIAL_REFUSED + '\n')


def current_configuration(name):
    return ('error when retrieving current configuration of:\n'
            'Resource: "/v1, Resource=configmaps", GroupVersionKind: "/v1, Kind=ConfigMap"\n'
            'Name: "' + name + '", Namespace: "ns"\n'
            'from server for: "STDIN": Get "' + CONFIGMAPS + '/' + name + '": ' + DIAL_REFUSED + '\n')


APPLY_ALL_UNSENT = current_configuration('a') + current_configuration('b')
# Client-side apply of one object whose lookup was refused at dial: as the only
# error, which is not a *url.Error, checkErr prefixes "error: "
# (k8s.io/kubectl/pkg/cmd/util/helpers.go:210-217, v0.35.0). Real kubectl
# 1.35.8 output for a cluster-scoped object, with the address replaced.
APPLY_ONE_UNSENT = ('error: error when retrieving current configuration of:\n'
                    'Resource: "/v1, Resource=namespaces", GroupVersionKind: "/v1, Kind=Namespace"\n'
                    'Name: "a", Namespace: ""\n'
                    'from server for: "ns.yaml": Get "https://api.example:6443/api/v1/namespaces/a": ' + DIAL_REFUSED + '\n')
APPLY_MIXED = ('error when creating "STDIN": Post "' + CONFIGMAPS
               + '?fieldManager=kubectl-client-side-apply&fieldValidation=Strict": ' + RESET + '\n'
               + current_configuration('b'))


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

    def test_a_multi_document_change_retries_only_when_every_error_is_unsent(self):
        # Object 1 stored with its response lost, object 2 refused at dial:
        # one unsent error does not prove the change sent nothing (#1405).
        for args, err in ((KUBECTL + ['apply', '--server-side', '-f', '-'], SSA_MIXED),
                          (KUBECTL + ['apply', '--server-side', '-f', '-'], SSA_MIXED_HTTP2),
                          (KUBECTL + ['create', '-f', '-'], CREATE_MIXED),
                          (KUBECTL + ['apply', '-f', '-'], APPLY_MIXED),
                          # An unknown line next to an unsent error runs once too.
                          (KUBECTL + ['apply', '-f', '-'], 'Warning: resource is deprecated\n' + DNS)):
            with self.subTest(err=err):
                self.assertFalse(install.unsent(result(1, err=err)))
                value, sub, sleeps, _ = self.run_with([result(1, err=err), result(0, 'x created\n')], args,
                                                      capture_output=True, input='{}')
                self.assertIsInstance(value, subprocess.CalledProcessError)
                self.assertEqual((sub.call_count, sleeps), (1, []))
        # Every object refused at dial: nothing was sent, so it is sent again.
        for args, err in ((KUBECTL + ['apply', '--server-side', '-f', '-'], SSA_ALL_UNSENT),
                          (KUBECTL + ['apply', '-f', '-'], APPLY_ALL_UNSENT),
                          (KUBECTL + ['apply', '-f', '-'], APPLY_ONE_UNSENT),
                          (KUBECTL + ['apply', '-f', '-'], '\n' + APPLY_ONE_UNSENT + '\n')):
            with self.subTest(err=err):
                self.assertTrue(install.unsent(result(1, err=err)))
                value, sub, sleeps, log = self.run_with([result(1, err=err), result(0, 'x created\n')], args,
                                                        capture_output=True, input='{}')
                self.assertEqual((value.stdout, sub.call_count, sleeps), ('x created\n', 2, [2]))
                self.assertIn('retrying the unsent request', log)
        # A value that only resembles the refused message: checkErr prints an
        # Invalid status without "Error from server" (helpers.go).
        invalid = ('The ConfigMap "notes" is invalid: data.text: Invalid value: "the connection to the server '
                   'and the backup was refused - did you specify a port": must be short\n')
        self.assertFalse(install.unsent(result(1, err=invalid)))
        # A frame line must be the whole line: frame-like text inside another
        # line (a warning) is an unrecognised line.
        for err in ('Warning: annotation note: Name: "a", Namespace: "b"\n' + DNS,
                    'Warning: quoted error when retrieving current configuration of:\n' + DNS,
                    'Warning: Resource: "/v1, Resource=configmaps", GroupVersionKind: "/v1, Kind=ConfigMap"\n' + DNS):
            with self.subTest(err=err):
                self.assertFalse(install.unsent(result(1, err=err)))
        # The refused pattern is the wrapper's: kubectl's whole message, not
        # its tail; a CR-terminated frame line, as grep sees it, is not a frame
        # line; stdout holding only whitespace still counts as output.
        for out, err in (('', 'x was refused - did you specify the right host or port\n'),
                         ('', APPLY_ONE_UNSENT.replace('Name: "a", Namespace: ""\n', 'Name: "a", Namespace: ""\r\n')),
                         ('\n', DNS), (' ', REFUSED)):
            with self.subTest(out=out, err=err):
                self.assertFalse(install.unsent(result(1, out=out, err=err)))
        # Frame lines alone, or blank stderr, prove nothing.
        for err in ('', '\n', 'error when retrieving current configuration of:\nName: "a", Namespace: "ns"\n'):
            with self.subTest(err=err):
                self.assertFalse(install.unsent(result(1, err=err)))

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
        quoted = ('error when creating "STDIN": Post "https://api.example:6443/secret-value": dial tcp: lookup '
                  'api.example on 127.0.0.53:53: server misbehaving\n')
        _, _, _, log = self.run_with([result(1, err=quoted), result(0, 'ok')], KUBECTL + ['create', '-f', '-'],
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
                redirect_stderr(io.StringIO()), self.assertRaisesRegex(ValueError, r'^Cannot create Pod \(kubectl exit 1\): '
                                                                        r'.*server misbehaving'):
            cluster.create({'kind': 'Pod'})
        # 100+2 and 102+5 fit before 108; 107+10 does not.
        self.assertEqual((sub.call_count, sleeps), (3, [2, 5]))
        other = cluster.bound({'kubeconfig': '/i', 'context': 'i'})
        self.assertEqual(other.run, other.bounded_run)
        # The copy shares the deadlines of the waits in progress: an unsent
        # change it makes is bounded by the same 108.
        self.assertIs(other.deadlines, cluster.deadlines)
        now[0], sleeps[:] = 104, []
        with mock.patch.object(install.subprocess, 'run', side_effect=[result(1, err=DNS)] * 6) as sub, \
                redirect_stderr(io.StringIO()), self.assertRaises(ValueError):
            other.create({'kind': 'Pod'})
        self.assertEqual((sub.call_count, sleeps), (2, [2]))
