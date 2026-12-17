import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import network_probe
from network_probe import cleanup_namespace, connection_result, pod, verify


class FakeClock:
    def __init__(self):
        self.now = 0.0

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


def slow_namespace(clock, uid='original-uid', gone_after=None, wait_error=None, get_error=None):
    """A kubectl call() whose namespace deletion is accepted but takes long:
    each wait slice spends its --timeout and then fails like kubectl or a
    subprocess timeout, while the namespace still reads with its UID."""
    calls = []

    def call(args, value=None):
        calls.append(args)
        if args[0] == 'delete':
            return ''
        if args[0] == 'wait':
            seconds = int(args[-1].removeprefix('--timeout=').removesuffix('s'))
            if gone_after is not None and clock.now + seconds >= gone_after:
                clock.now = gone_after
                return ''
            clock.now += seconds
            raise wait_error or subprocess.TimeoutExpired(['kubectl', 'wait'], seconds + 10)
        if args[0] == 'get':
            if get_error:
                raise get_error
            return uid + '\n'
        raise AssertionError('Unexpected cleanup command: %r' % args)
    return call, calls


class NetworkConformanceTests(unittest.TestCase):
    def test_cleanup_uses_atomic_uid_precondition_and_never_retries_conflict(self):
        call = Mock(side_effect=ValueError('Conflict: replacement namespace has a different UID'))
        with self.assertRaises(ValueError):
            cleanup_namespace(call, 'owned-probe', 'original-uid')
        call.assert_called_once_with(
            ['delete', '--raw', '/api/v1/namespaces/owned-probe', '-f', '-'],
            {'apiVersion': 'v1', 'kind': 'DeleteOptions', 'preconditions': {'uid': 'original-uid'}})

    def test_a_slow_namespace_deletion_warns_and_reports_without_failing(self):
        """#1364: a deletion that outlasts the bound is still in progress, not a failure."""
        clock = FakeClock()
        call, calls = slow_namespace(clock)
        with tempfile.TemporaryDirectory() as directory:
            summary = Path(directory, 'summary.md')
            stderr = io.StringIO()
            with patch.dict(os.environ, {'GITHUB_ACTIONS': 'true', 'GITHUB_STEP_SUMMARY': str(summary)}), \
                    contextlib.redirect_stderr(stderr):
                self.assertFalse(cleanup_namespace(call, 'owned-probe', 'original-uid', clock=clock, sleep=clock.sleep))
            self.assertIn('::warning title=Slow namespace cleanup::Namespace owned-probe is still terminating',
                          stderr.getvalue())
            self.assertIn('Leftover namespace `owned-probe`', summary.read_text())
        waits = [c for c in calls if c[0] == 'wait']
        # Bounded near CLEANUP_SECONDS in slices every caller's subprocess timeout outlasts.
        self.assertGreater(len(waits), 1)
        self.assertTrue(all(int(c[-1][10:-1]) <= network_probe.CLEANUP_SLICE_SECONDS for c in waits))
        self.assertGreaterEqual(clock.now, network_probe.CLEANUP_SECONDS - network_probe.CLEANUP_SLICE_SECONDS)
        self.assertLessEqual(clock.now, network_probe.CLEANUP_SECONDS)
        # Each failed slice is classified by reading the namespace's current UID.
        self.assertEqual(calls[2], ['get', 'namespace', 'owned-probe', '--ignore-not-found',
                                    '-o', 'jsonpath={.metadata.uid}'])

    def test_a_deletion_that_finishes_within_the_bound_or_is_replaced_is_done(self):
        for name, kwargs in (('slow but within 180s', {'gone_after': 95}),
                             ('replacement namespace', {'uid': 'replacement-uid'}),
                             ('gone between wait and read', {'uid': ''})):
            with self.subTest(name):
                clock = FakeClock()
                call, _ = slow_namespace(clock, **kwargs)
                stderr = io.StringIO()
                with contextlib.redirect_stderr(stderr):
                    self.assertTrue(cleanup_namespace(call, 'owned-probe', 'original-uid', clock=clock,
                                                      sleep=clock.sleep))
                self.assertEqual(stderr.getvalue(), '')

    def test_cleanup_errors_other_than_slowness_still_fail(self):
        forbidden = ValueError('Mailbox fixture command failed: get namespace; stderr=Error from server (Forbidden)')
        cases = (
            ('forbidden delete', Mock(side_effect=forbidden)),
            ('different namespace UID', Mock(side_effect=ValueError('Precondition failed: UID in precondition'))),
            ('forbidden wait and read', slow_namespace(FakeClock(), wait_error=forbidden, get_error=forbidden)[0]),
            ('wait fails early while the namespace remains',
             Mock(side_effect=['', ValueError('Mailbox fixture command failed: wait; stderr=watch is forbidden'),
                               'original-uid'])),
        )
        for name, call in cases:
            with self.subTest(name), self.assertRaises(ValueError):
                cleanup_namespace(call, 'owned-probe', 'original-uid', sleep=lambda s: None)

    def test_a_passed_verification_exits_zero_despite_slow_cleanup_and_nonzero_on_forbidden(self):
        """The job's exit status, through a verifier's try/finally cleanup."""
        script = '''
import json, subprocess, sys
sys.path.insert(0, sys.argv[2])
import network_probe
from test_install_network import FakeClock, slow_namespace
clock = FakeClock()
if sys.argv[1] == 'slow':
    call, _ = slow_namespace(clock)
else:
    call, _ = slow_namespace(clock, wait_error=ValueError('Forbidden'), get_error=ValueError('Error from server (Forbidden)'))
try:
    report = {'verified': True}
finally:
    network_probe.cleanup_namespace(call, 'ai-sdlc-mailboxcheck-x', 'original-uid', clock=clock, sleep=clock.sleep)
print(json.dumps(report))
'''
        tools = str(Path(__file__).resolve().parent)
        environment = {key: value for key, value in os.environ.items() if key != 'GITHUB_STEP_SUMMARY'}
        slow = subprocess.run([sys.executable, '-c', script, 'slow', tools], capture_output=True, text=True,
                              timeout=60, env=environment)
        self.assertEqual(slow.returncode, 0, slow.stderr)
        self.assertEqual(json.loads(slow.stdout), {'verified': True})
        self.assertIn('ai-sdlc-mailboxcheck-x is still terminating', slow.stderr)
        forbidden = subprocess.run([sys.executable, '-c', script, 'forbidden', tools], capture_output=True, text=True,
                                   timeout=60, env=environment)
        self.assertNotEqual(forbidden.returncode, 0)
        self.assertIn('Forbidden', forbidden.stderr)
        self.assertEqual(forbidden.stdout, '')

    def test_transport_or_exec_failure_is_never_a_successful_denial(self):
        for code, output in [(1, ''), (3, ''), (0, ''), (2, 'probe:allowed'), (0, 'probe:denied')]:
            with self.assertRaises(ValueError):
                connection_result(SimpleNamespace(returncode=code, stdout=output))
        self.assertFalse(connection_result(SimpleNamespace(returncode=3, stdout='probe:denied\n')))
        self.assertTrue(connection_result(SimpleNamespace(returncode=0, stdout='probe:allowed\n')))

    def test_injected_deadline_runner_covers_execution_and_cleanup(self):
        calls = []
        def runner(command, **kwargs):
            calls.append((command, kwargs))
            if 'create' in command:
                return SimpleNamespace(returncode=0, stdout=json.dumps({'metadata':{'uid':'original'}}))
            if 'apply' in command:
                raise TimeoutError('overall deadline')
            return SimpleNamespace(returncode=0, stdout='')
        with self.assertRaisesRegex(TimeoutError, 'overall deadline'):
            verify(['kubectl'], 'pinned-image', runner=runner)
        self.assertEqual(len(calls), 4)
        deletion = json.loads(calls[2][1]['input'])
        self.assertEqual(deletion['preconditions'], {'uid':'original'})
        self.assertTrue(all(item[1]['timeout'] == 100 for item in calls))

    def test_transient_api_errors_are_retried_and_failures_name_their_reason(self):
        dns = 'Unable to connect to the server: dial tcp: lookup api on 127.0.0.53:53: server misbehaving'
        script = {'wait': [dns, dns], 'apply': [dns], 'exec': [dns]}
        calls, sleeps = [], []

        def runner(command, **kwargs):
            verb = next(c for c in command[1:] if not c.startswith('-') and c != 'ns')
            calls.append(verb)
            if script.get(verb):
                return SimpleNamespace(returncode=1, stdout='', stderr=script[verb].pop())
            if verb == 'get':
                return SimpleNamespace(returncode=0, stdout='10.0.0.1', stderr='')
            if verb == 'exec':
                raise TimeoutError('stop at the second exec')
            return SimpleNamespace(returncode=0, stdout='', stderr='')
        with self.assertRaisesRegex(TimeoutError, 'stop'):
            verify(['kubectl'], 'image', runner=runner, namespace='ns', sleep=sleeps.append, clock=lambda: 0)
        # apply once, wait twice, exec once: each retried after a backoff.
        self.assertEqual(sleeps, [2, 2, 5, 2])
        self.assertEqual(calls.count('apply'), 4)
        self.assertEqual(calls.count('exec'), 2)

        # A retried delete that meets NotFound succeeded; a create retries
        # only an unsent request; a webhook-quoted dial error is not retried.
        for verb, errors, expected in (
                ('delete', ['Unable to connect to the server: unexpected EOF', 'Error from server (NotFound): x'], 'ok'),
                ('create', ['Unable to connect to the server: net/http: TLS handshake timeout'], 'fail'),
                ('create', [dns], 'ok'),
                ('create', ['Error from server (InternalError): failed calling webhook: dial tcp 10.0.0.1:443: connect: '
                            'connection refused'], 'fail')):
            with self.subTest(verb=verb, errors=errors):
                queue, seen = list(errors), []

                def scripted(command, **kwargs):
                    seen.append(command[1:])
                    if queue:
                        return SimpleNamespace(returncode=1, stdout='', stderr=queue.pop(0))
                    if command[1] == 'create':
                        return SimpleNamespace(returncode=0, stdout=json.dumps({'metadata': {'uid': 'u'}}), stderr='')
                    raise TimeoutError('stop')
                if verb == 'delete':
                    queue_runner = scripted
                    with self.assertRaisesRegex(TimeoutError, 'stop'):
                        verify(['kubectl'], 'image', runner=queue_runner, namespace='ns', sleep=lambda s: None,
                               clock=lambda: 0)
                    # The policy delete counted as done, so the pod delete ran next.
                    self.assertEqual([c[3] for c in seen[:3]], ['networkpolicy', 'networkpolicy', 'pod'])
                    continue
                expectation = (self.assertRaisesRegex(TimeoutError, 'stop') if expected == 'ok'
                               else self.assertRaisesRegex(ValueError, 'kubectl create'))
                with expectation:
                    verify(['kubectl'], 'image', runner=scripted, sleep=lambda s: None, clock=lambda: 0)

        failing = lambda command, **kwargs: SimpleNamespace(returncode=1, stdout='', stderr='Error from server (Forbidden): pods')
        with self.assertRaisesRegex(ValueError, r'command failed: kubectl delete \(Error from server \(Forbidden\): pods\)'):
            verify(['kubectl'], 'image', runner=failing, namespace='ns', sleep=sleeps.append, clock=lambda: 0)

    def test_probe_workloads_have_no_runtime_identity_or_host_access(self):
        for name in ('client', 'server-a', 'server-b'):
            spec = pod('disposable-test', name, 'pinned-image')['spec']
            self.assertFalse(spec['automountServiceAccountToken'])
            self.assertNotIn('volumes', spec)
            self.assertNotIn('hostNetwork', spec)
            self.assertNotIn('hostPID', spec)
            container = spec['containers'][0]
            self.assertNotIn('env', container)
            self.assertTrue(container['securityContext']['readOnlyRootFilesystem'])
            self.assertFalse(container['securityContext']['allowPrivilegeEscalation'])


    def test_a_prepared_namespace_is_used_and_kept_and_the_uid_left_to_the_platform(self):
        """#1205: the OpenShift installer service account may not create
        namespaces; the probe then works in the prepared one, removes only
        its own pods and policies (before and after), and leaves runAsUser
        to the restricted-v2 SCC."""
        calls = []

        def runner(command, **kwargs):
            calls.append([str(c) for c in command])
            if 'apply' in command:
                raise TimeoutError('stop after the first pod')
            return SimpleNamespace(returncode=0, stdout='')
        with self.assertRaisesRegex(TimeoutError, 'stop'):
            verify(['kubectl'], 'pinned-image', runner=runner, namespace='ai-sdlc-netcheck')
        self.assertFalse([c for c in calls if 'Namespace' in ' '.join(c) or '--raw' in c or c[1:3] == ['create', '-f']])
        removals = [c for c in calls if 'delete' in c]
        self.assertEqual(removals, [
            ['kubectl', '-n', 'ai-sdlc-netcheck', 'delete', 'networkpolicy', 'client-egress', 'server-ingress', '--ignore-not-found'],
            ['kubectl', '-n', 'ai-sdlc-netcheck', 'delete', 'pod', 'server-a', 'server-b', 'client', '--ignore-not-found',
             '--wait=true', '--timeout=60s']] * 2)
        self.assertEqual(calls[2][1:], ['apply', '-f', '-'])
        for name in ('client', 'server-a', 'server-b'):
            context = pod('ai-sdlc-netcheck', name, 'pinned-image', assigned_uid=True)['spec']['containers'][0]['securityContext']
            self.assertNotIn('runAsUser', context)
            self.assertEqual((context['runAsNonRoot'], context['allowPrivilegeEscalation'], context['capabilities']),
                             (True, False, {'drop': ['ALL']}))
            self.assertEqual(pod('x', name, 'pinned-image')['spec']['containers'][0]['securityContext']['runAsUser'], 1000)
        self.assertEqual(pod('x', 'client', 'i', assigned_uid=True)['spec']['securityContext'],
                         {'seccompProfile': {'type': 'RuntimeDefault'}})

    def test_the_installer_uses_the_netcheck_namespace_only_when_it_is_this_installations(self):
        import install
        cases = ((json.dumps({'metadata': {'annotations': {'ai-sdlc.io/cluster-uid': 'uid-1'}}}), 'ai-sdlc-netcheck'),
                 (json.dumps({'metadata': {'annotations': {'ai-sdlc.io/cluster-uid': 'other'}}}), None),
                 (json.dumps({'metadata': {}}), None), ('', None))
        for stdout, expected in cases:
            seen = []
            runner = lambda command, **kwargs: seen.append(command) or SimpleNamespace(returncode=0, stdout=stdout)
            self.assertEqual(install.prepared_probe_namespace(['kubectl'], 'uid-1', runner), expected, stdout)
            self.assertEqual(seen[0], ['kubectl', 'get', 'namespace', 'ai-sdlc-netcheck', '--ignore-not-found', '-o', 'json'])


if __name__ == '__main__':
    unittest.main()
