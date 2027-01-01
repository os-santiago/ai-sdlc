"""roles/common/files/kubectl-read-retry.sh (#1245): reads retry transient
connectivity errors; changes retry only while their request was not sent;
everything else runs once, unchanged."""
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import unittest

WRAPPER = Path(__file__).resolve().parents[1] / 'roles/common/files/kubectl-read-retry.sh'
FAKE = '''#!/bin/bash
n=$(cat "$COUNT" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$COUNT"
in=$(cat)
if [ "$n" -le "${FAILS:-0}" ]; then [ -n "${PARTIAL:-}" ] && echo "partial-$n"; echo "${ERR:-Unable to connect to the server: dial tcp: lookup api: server misbehaving}" >&2; exit 2; fi
echo "args=$* stdin=$in"; exit ${RC:-0}
'''

# kubectl v0.35.0's printed errors (#1405); tools/test_install_read_retry.py
# cites the source of each part. Several errors print one message per line
# (k8s.io/kubectl/pkg/cmd/util/helpers.go, MultipleErrors). StandardErrorMessage
# (helpers.go) rewrites an unwrapped refused *url.Error as REFUSED and another
# one as "Unable to connect to the server: <cause>"; create and client-side
# apply wrap it (AddSourceToErr, helpers.go; the multi-line "retrieving current
# configuration of:" message, k8s.io/kubectl/pkg/cmd/apply/apply.go).
REFUSED = 'The connection to the server api.example:6443 was refused - did you specify the right host or port?'
RESET = 'read tcp 10.0.0.2:40000->10.0.0.1:6443: read: connection reset by peer'
DIAL_REFUSED = 'dial tcp 10.0.0.1:6443: connect: connection refused'
CONFIGMAPS = 'https://api.example:6443/api/v1/namespaces/ns/configmaps'


def current_configuration(name):
    return ('error when retrieving current configuration of:\n'
            'Resource: "/v1, Resource=configmaps", GroupVersionKind: "/v1, Kind=ConfigMap"\n'
            'Name: "' + name + '", Namespace: "ns"\n'
            'from server for: "STDIN": Get "' + CONFIGMAPS + '/' + name + '": ' + DIAL_REFUSED)


# One client-side apply object whose lookup was refused at dial: as the only
# error, which is not a *url.Error, checkErr prefixes "error: "
# (k8s.io/kubectl/pkg/cmd/util/helpers.go:210-217, v0.35.0). Real kubectl
# 1.35.8 output for a cluster-scoped object, with the address replaced.
APPLY_ONE_UNSENT = ('error: error when retrieving current configuration of:\n'
                    'Resource: "/v1, Resource=namespaces", GroupVersionKind: "/v1, Kind=Namespace"\n'
                    'Name: "a", Namespace: ""\n'
                    'from server for: "ns.yaml": Get "https://api.example:6443/api/v1/namespaces/a": ' + DIAL_REFUSED)


class KubectlReadRetryTests(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.fake = self.tmp / 'kubectl'
        self.fake.write_text(FAKE)
        self.fake.chmod(0o755)

    def run_wrapper(self, args, stdin='', **env):
        environment = dict(os.environ, COUNT=str(self.tmp / 'count'), KUBECTL_READ_RETRY_BACKOFFS='0 0 0')
        environment.update(env)
        result = subprocess.run([str(WRAPPER), str(self.fake)] + args, input=stdin, capture_output=True, text=True,
                                env=environment, timeout=120)
        calls = int((self.tmp / 'count').read_text()) if (self.tmp / 'count').exists() else 0
        return result, calls

    def test_a_diff_retries_and_resends_its_manifest(self):
        result, calls = self.run_wrapper(['--kubeconfig', 'k', '--context', 'c', '--request-timeout=30s', 'diff', '-f', '-'],
                                         'manifest', FAILS='2', PARTIAL='1')
        self.assertEqual((result.returncode, calls), (0, 3))
        self.assertIn('stdin=manifest', result.stdout)
        self.assertNotIn('partial-', result.stdout)
        self.assertIn('retrying the read', result.stderr)

    def test_reads_past_value_flags_retry_and_get_no_stdin(self):
        for args in (['-n', 'ns', 'get', 'pods'], ['auth', 'can-i', 'get', 'pods'], ['--namespace=ns', 'get', 'cm']):
            with self.subTest(args):
                (self.tmp / 'count').unlink(missing_ok=True)
                result, calls = self.run_wrapper(args, 'unexpected', FAILS='1')
                self.assertEqual((result.returncode, calls), (0, 2))
                self.assertIn('stdin=\n', result.stdout + '\n')

    def test_read_only_waits_retry_a_lookup_failure(self):
        # The production bootstrap's rollout status failed once on a DNS
        # lookup and stopped the whole run (#1271).
        for args in (['--request-timeout=30s', 'rollout', 'status', 'deployment/heroes-db', '-n', 'p', '--timeout', '300s'],
                     ['rollout', 'history', 'deploy/x'], ['wait', '--for=condition=Ready', 'pod/x', '--timeout=60s'],
                     ['describe', 'pod', 'x']):
            with self.subTest(args):
                (self.tmp / 'count').unlink(missing_ok=True)
                result, calls = self.run_wrapper(args, FAILS='1')
                self.assertEqual((result.returncode, calls), (0, 2))
                self.assertIn('retrying the read', result.stderr)

    def test_a_retry_past_the_budget_is_not_started(self):
        # The same condition that keeps a failure after a long wait from being
        # retried: elapsed time plus the next backoff above 90 s.
        result, calls = self.run_wrapper(['rollout', 'status', 'deploy/x', '--timeout', '300s'], FAILS='1',
                                         KUBECTL_READ_RETRY_BACKOFFS='91')
        self.assertEqual((result.returncode, calls), (2, 1))
        self.assertNotIn('retrying', result.stderr)

    def test_a_lasting_transient_error_stops_after_the_backoffs(self):
        result, calls = self.run_wrapper(['get', 'ns'], FAILS='99', PARTIAL='1')
        self.assertEqual((result.returncode, calls), (2, 4))
        self.assertEqual(result.stdout, 'partial-4\n')
        self.assertTrue(result.stderr.rstrip().endswith('server misbehaving'))

    def test_diff_differences_are_not_failures(self):
        result, calls = self.run_wrapper(['diff', '-f', '-'], 'm', RC='1')
        self.assertEqual((result.returncode, calls), (1, 1))

    def test_changes_unknown_flags_and_lasting_errors(self):
        for args, fails, expected_calls in ((['--cache-dir', 'x', 'get', 'pods'], '9', 1),
                                            (['port-forward', 'svc/x', ':5000'], '9', 1), (['exec', 'p', '--', 'id'], '9', 1),
                                            (['rollout', 'restart', 'deploy/x'], '9', 1), (['logs', '-f', 'p'], '9', 1)):
            with self.subTest(args):
                (self.tmp / 'count').unlink(missing_ok=True)
                result, calls = self.run_wrapper(args, FAILS=fails)
                self.assertEqual((result.returncode, calls), (2, expected_calls))
        (self.tmp / 'count').unlink(missing_ok=True)
        result, calls = self.run_wrapper(['get', 'ns'], FAILS='1', ERR='Error from server (Forbidden): ns')
        self.assertEqual((result.returncode, calls), (2, 1))


    def test_a_change_retries_only_while_its_request_was_not_sent(self):
        for args in (['apply', '--server-side', '-f', '-'], ['create', '-f', '-'], ['auth', 'reconcile', '-f', '-'],
                     ['create', 'token', 'sa']):
            with self.subTest(args):
                (self.tmp / 'count').unlink(missing_ok=True)
                result, calls = self.run_wrapper(args, 'secret-manifest', FAILS='1')
                self.assertEqual((result.returncode, calls), (0, 2))
                self.assertIn('stdin=' + ('secret-manifest' if '-f' in args else ''), result.stdout)
                self.assertIn('retrying the unsent request', result.stderr)
        server = 'Error from server (InternalError): failed calling webhook "w": dial tcp 10.0.0.1:443: connect: connection refused'
        for args, env in ((['apply', '-f', '-'], {'PARTIAL': '1'}), (['apply', '-f', '-'], {'ERR': server}),
                          (['apply', '-f', '-'], {'ERR': 'Unable to connect to the server: net/http: TLS handshake timeout'}),
                          (['apply', '-f', '-', '-o', 'json'], {}), (['create', '-f', '-', '-oname'], {})):
            with self.subTest(args=args, env=env):
                (self.tmp / 'count').unlink(missing_ok=True)
                result, calls = self.run_wrapper(args, 'm', FAILS='9', **env)
                self.assertEqual((result.returncode, calls), (2, 1))

    def test_a_refused_api_connection_is_retried(self):
        # kubectl prints a refused API connection without "dial tcp" or
        # "connection refused"; a read failed at once on it during an
        # OpenShift upgrade (#1402).
        refused = ('The connection to the server api.example:6443 was refused - '
                   'did you specify the right host or port?')
        for args, stdin, what in ((['--request-timeout=30s', 'get', 'clusterversion', 'version', '-o', 'json'], '', 'the read'),
                                  (['apply', '--server-side', '-f', '-'], 'm', 'the unsent request')):
            with self.subTest(args):
                (self.tmp / 'count').unlink(missing_ok=True)
                result, calls = self.run_wrapper(args, stdin, FAILS='1', ERR=refused, KUBECTL_READ_RETRY_BACKOFFS='0 0')
                self.assertEqual((result.returncode, calls), (0, 2))
                self.assertIn('retrying ' + what + ': ' + refused, result.stderr)
        # A change that reported an object may have changed it: run once.
        (self.tmp / 'count').unlink(missing_ok=True)
        result, calls = self.run_wrapper(['apply', '-f', '-'], 'm', FAILS='9', ERR=refused, PARTIAL='1',
                                         KUBECTL_READ_RETRY_BACKOFFS='0 0')
        self.assertEqual((result.returncode, calls), (2, 1))

    def test_a_multi_document_change_retries_only_when_every_error_is_unsent(self):
        # Object 1 stored with its response lost, object 2 refused at dial:
        # one unsent error does not prove the change sent nothing (#1405).
        create = 'error when creating "STDIN": Post "' + CONFIGMAPS + '?fieldManager=kubectl-create&fieldValidation=Strict": '
        for args, err in ((['apply', '--server-side', '-f', '-'], 'Unable to connect to the server: ' + RESET + '\n' + REFUSED),
                          (['create', '-f', '-'], create + RESET + '\n' + create + DIAL_REFUSED),
                          (['apply', '-f', '-'], create + RESET + '\n' + current_configuration('b')),
                          (['apply', '-f', '-'], 'Warning: resource is deprecated\n' + REFUSED),
                          # Frame-like text inside another line is not a frame line.
                          (['apply', '-f', '-'], 'Warning: annotation note: Name: "a", Namespace: "b"\n' + REFUSED),
                          (['apply', '-f', '-'], 'Warning: quoted error when retrieving current configuration of:\n' + REFUSED),
                          (['apply', '-f', '-'], 'Warning: Resource: "/v1, Resource=configmaps", GroupVersionKind: '
                                                 '"/v1, Kind=ConfigMap"\n' + REFUSED)):
            with self.subTest(err=err):
                (self.tmp / 'count').unlink(missing_ok=True)
                result, calls = self.run_wrapper(args, 'm', FAILS='9', ERR=err)
                self.assertEqual((result.returncode, calls), (2, 1))
                self.assertNotIn('retrying', result.stderr)
                self.assertIn(err, result.stderr)
        # Every object refused at dial: nothing was sent, so it is sent again.
        for args, err in ((['apply', '--server-side', '-f', '-'], REFUSED + '\n' + REFUSED),
                          (['apply', '-f', '-'], current_configuration('a') + '\n' + current_configuration('b')),
                          (['apply', '-f', '-'], APPLY_ONE_UNSENT),
                          (['create', '-f', '-'], create + DIAL_REFUSED + '\n\n' + create + DIAL_REFUSED)):
            with self.subTest(err=err):
                (self.tmp / 'count').unlink(missing_ok=True)
                result, calls = self.run_wrapper(args, 'm', FAILS='1', ERR=err)
                self.assertEqual((result.returncode, calls), (0, 2))
                self.assertIn('stdin=m', result.stdout)
                self.assertIn('retrying the unsent request', result.stderr)

    def test_the_refused_pattern_stays_inside_kubectl_message(self):
        # checkErr prints an Invalid status as 'The KIND "NAME" is invalid:
        # FIELD: MESSAGE' without "Error from server" (helpers.go); a value
        # that only resembles the refused message is not an unsent change.
        invalid = ('The ConfigMap "notes" is invalid: data.text: Invalid value: "the connection to the server '
                   'and the backup was refused - did you specify a port": must be short')
        for args in (['create', '-f', '-'], ['get', 'cm', 'notes']):
            with self.subTest(args):
                (self.tmp / 'count').unlink(missing_ok=True)
                result, calls = self.run_wrapper(args, 'm', FAILS='9', ERR=invalid)
                self.assertEqual((result.returncode, calls), (2, 1))

    def test_a_signal_to_the_wrapper_stops_kubectl(self):
        slow = self.tmp / 'slow-kubectl'
        marker = self.tmp / 'finished'
        slow.write_text('#!/bin/bash\nsleep 5\ntouch "%s"\n' % marker)
        slow.chmod(0o755)
        process = subprocess.Popen([str(WRAPPER), str(slow), 'apply', '-f', '-'], stdin=subprocess.PIPE, text=True)
        process.stdin.write('m')
        process.stdin.close()
        time.sleep(1)
        process.send_signal(signal.SIGTERM)
        self.assertEqual(process.wait(timeout=10), 143)
        time.sleep(5)
        self.assertFalse(marker.exists())

    def test_a_signal_during_the_backoff_ends_the_wrapper_at_once(self):
        environment = dict(os.environ, COUNT=str(self.tmp / 'count'), FAILS='9', KUBECTL_READ_RETRY_BACKOFFS='30')
        process = subprocess.Popen([str(WRAPPER), str(self.fake), 'get', 'ns'], stdin=subprocess.DEVNULL, env=environment,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        time.sleep(1)
        started = time.monotonic()
        process.send_signal(signal.SIGINT)
        self.assertEqual(process.wait(timeout=10), 130)
        self.assertLess(time.monotonic() - started, 5)
        process.communicate()


if __name__ == '__main__':
    unittest.main()
