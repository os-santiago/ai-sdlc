import contextlib
import functools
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


# Callers' kubectl wrappers return text (text=True) or bytes (#1364 audit).
OUTPUTS = (('str', lambda value: value), ('bytes', lambda value: value.encode()))


def slow_namespace(clock, uid='original-uid', gone_after=None, wait_error=None, get_error=None,
                   encode=lambda value: value, wait_spends=True, get_seconds=0):
    """A kubectl call() whose namespace deletion is accepted but takes long:
    each wait slice spends its --timeout and then fails like kubectl or a
    subprocess timeout, while the namespace still reads with its UID."""
    calls = []

    def call(args, value=None):
        calls.append(args)
        if args[0] == 'delete':
            return encode('')
        if args[0] == 'wait':
            seconds = int(args[-1].removeprefix('--timeout=').removesuffix('s'))
            if gone_after is not None and clock.now + seconds >= gone_after:
                clock.now = gone_after
                return encode('')
            if wait_spends:
                clock.now += seconds
            raise wait_error or subprocess.TimeoutExpired(['kubectl', 'wait'], seconds + 10)
        if args[0] == 'get':
            clock.now += get_seconds
            if get_error:
                raise get_error
            return encode(uid + '\n')
        raise AssertionError('Unexpected cleanup command: %r' % args)
    return call, calls


class PolicyCluster:
    """A kubectl runner for network_probe.verify() that enforces the probe's
    policies, so verification passes, then deletes the namespace slowly."""
    SERVERS = {'server-a': '10.0.0.1', 'server-b': '10.0.0.2'}

    def __init__(self, clock, wait_stderr='error: timed out waiting for the condition on namespaces/x'):
        self.clock, self.wait_stderr = clock, wait_stderr
        self.egress, self.ingress_deny, self.uid, self.deleted_at = None, False, None, None

    def __call__(self, command, **kwargs):
        args = [str(c) for c in command[1:]]
        ok = lambda out='': SimpleNamespace(returncode=0, stdout=out, stderr='')
        if args[:1] == ['create']:
            self.uid = 'probe-uid'
            return ok(json.dumps({'metadata': {'uid': self.uid}}))
        if 'apply' in args:
            value = json.loads(kwargs['input'])
            if value['kind'] == 'NetworkPolicy':
                if value['metadata']['name'] == 'client-egress':
                    self.egress = value['spec']['egress']
                else:
                    self.ingress_deny = True
            return ok()
        if 'delete' in args and 'networkpolicy' in args:
            self.ingress_deny = False
            return ok()
        if args[:2] == ['delete', '--raw']:
            self.deleted_at = self.clock()
            return ok()
        if 'exec' in args:
            target = args[-1]
            name = next(n for n, ip in self.SERVERS.items() if ip == target)
            allowed = (self.egress is None or self.egress == [{}]
                       or (self.egress and name == 'server-a')) and not (name == 'server-b' and self.ingress_deny)
            return SimpleNamespace(returncode=0 if allowed else 3, stdout='probe:allowed' if allowed else 'probe:denied',
                                   stderr='')
        if 'wait' in args and '--for=delete' in args:
            self.clock.now += int(args[-1][len('--timeout='):-1])
            return SimpleNamespace(returncode=1, stdout='', stderr=self.wait_stderr)
        if 'wait' in args:
            return ok()
        if args[:2] == ['get', 'namespace']:
            return ok(self.uid)
        if 'get' in args and 'pod' in args:
            return ok(self.SERVERS[args[args.index('pod') + 1]])
        raise AssertionError('Unexpected probe command: %r' % args)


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
        for output, encode in OUTPUTS:
            with self.subTest(output=output):
                clock = FakeClock()
                call, calls = slow_namespace(clock, encode=encode)
                with tempfile.TemporaryDirectory() as directory:
                    summary = Path(directory, 'summary.md')
                    stderr = io.StringIO()
                    with patch.dict(os.environ, {'GITHUB_ACTIONS': 'true', 'GITHUB_STEP_SUMMARY': str(summary)}), \
                            contextlib.redirect_stderr(stderr):
                        self.assertIs(cleanup_namespace(call, 'owned-probe', 'original-uid', clock=clock,
                                                        sleep=clock.sleep), False)
                    self.assertIn('::warning title=Slow namespace cleanup::Namespace owned-probe is still terminating',
                                  stderr.getvalue())
                    self.assertIn('Leftover namespace `owned-probe`', summary.read_text())
                waits = [c for c in calls if c[0] == 'wait']
                # Bounded by CLEANUP_SECONDS in slices every caller's subprocess timeout outlasts.
                self.assertGreater(len(waits), 1)
                self.assertTrue(all(int(c[-1][10:-1]) <= network_probe.CLEANUP_SLICE_SECONDS for c in waits))
                self.assertGreaterEqual(clock.now, network_probe.CLEANUP_SECONDS - network_probe.CLEANUP_SLICE_SECONDS)
                self.assertLessEqual(clock.now, network_probe.CLEANUP_SECONDS)
                # Each failed slice is classified by reading the namespace's current UID.
                self.assertEqual(calls[2], ['get', 'namespace', 'owned-probe', '--ignore-not-found',
                                            '-o', 'jsonpath={.metadata.uid}'])

    def test_the_cleanup_bound_is_a_parameter(self):
        clock = FakeClock()
        call, _ = slow_namespace(clock)
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertIs(cleanup_namespace(call, 'owned-probe', 'original-uid', timeout=45, clock=clock,
                                            sleep=clock.sleep), False)
        self.assertLessEqual(clock.now, 45)

    def test_a_deletion_that_finishes_within_the_bound_or_is_replaced_is_done(self):
        for output, encode in OUTPUTS:
            for name, kwargs in (('slow but within 180s', {'gone_after': 95}),
                                 ('replacement namespace', {'uid': 'replacement-uid'}),
                                 ('gone between wait and read', {'uid': ''})):
                with self.subTest(name, output=output):
                    clock = FakeClock()
                    call, _ = slow_namespace(clock, encode=encode, **kwargs)
                    stderr = io.StringIO()
                    with contextlib.redirect_stderr(stderr):
                        self.assertIs(cleanup_namespace(call, 'owned-probe', 'original-uid', clock=clock,
                                                        sleep=clock.sleep), True)
                    self.assertEqual(stderr.getvalue(), '')

    def test_cleanup_errors_other_than_slowness_still_fail(self):
        forbidden = ValueError('Mailbox fixture command failed: get namespace; stderr=Error from server (Forbidden)')
        for output, encode in OUTPUTS:
            def scripted(**kwargs):
                clock = FakeClock()
                return slow_namespace(clock, encode=encode, **kwargs)[0], clock
            cases = (
                ('forbidden delete', Mock(side_effect=forbidden), FakeClock()),
                ('different namespace UID', Mock(side_effect=ValueError('Precondition failed: UID in precondition')),
                 FakeClock()),
                ('forbidden wait and read', *scripted(wait_error=forbidden, get_error=forbidden)),
                ('wait fails early while the namespace remains',
                 *scripted(wait_error=ValueError('watch is forbidden'), wait_spends=False)),
                ('kubectl exits early with check=True',
                 *scripted(wait_error=subprocess.CalledProcessError(1, ['kubectl']), wait_spends=False)),
                # The slice is measured before the read: a slow read after a
                # fast-failing wait is not slowness of the deletion.
                ('wait fails early, then a slow read',
                 *scripted(wait_error=ValueError('watch is forbidden'), wait_spends=False, get_seconds=30)),
            )
            for name, call, clock in cases:
                expected = subprocess.CalledProcessError if 'check=True' in name else ValueError
                with self.subTest(name, output=output), self.assertRaises(expected):
                    cleanup_namespace(call, 'owned-probe', 'original-uid', clock=clock, sleep=clock.sleep)

    def test_an_invalid_namespace_name_is_refused_before_any_call(self):
        call = Mock()
        for name in ('Owned', 'a/b', 'x' * 64, '-x', 'x\n::error::y'):
            with self.subTest(name), self.assertRaises(ValueError):
                cleanup_namespace(call, name, 'original-uid')
        call.assert_not_called()

    def test_a_passed_verification_exits_zero_despite_slow_cleanup_and_nonzero_on_forbidden(self):
        """The job's exit status, through a verifier's try/finally cleanup."""
        script = '''
import json, subprocess, sys
sys.path.insert(0, sys.argv[2])
import network_probe
from test_install_network import FakeClock, slow_namespace
clock = FakeClock()
encode = (lambda value: value.encode()) if sys.argv[3] == 'bytes' else (lambda value: value)
if sys.argv[1] == 'slow':
    call, _ = slow_namespace(clock, encode=encode)
else:
    call, _ = slow_namespace(clock, wait_error=ValueError('Forbidden'), get_error=ValueError('Error from server (Forbidden)'),
                             encode=encode)
removed = False
try:
    report = {'verified': True}
finally:
    removed = network_probe.cleanup_namespace(call, 'ai-sdlc-mailboxcheck-x', 'original-uid', clock=clock, sleep=clock.sleep)
report['temporaryResourcesRemoved'] = removed
print(json.dumps(report))
'''
        tools = str(Path(__file__).resolve().parent)
        environment = {key: value for key, value in os.environ.items() if key != 'GITHUB_STEP_SUMMARY'}
        for output in ('str', 'bytes'):
            with self.subTest(output=output):
                slow = subprocess.run([sys.executable, '-c', script, 'slow', tools, output], capture_output=True,
                                      text=True, timeout=60, env=environment)
                self.assertEqual(slow.returncode, 0, slow.stderr)
                self.assertEqual(json.loads(slow.stdout), {'verified': True, 'temporaryResourcesRemoved': False})
                self.assertIn('ai-sdlc-mailboxcheck-x is still terminating', slow.stderr)
                forbidden = subprocess.run([sys.executable, '-c', script, 'forbidden', tools, output],
                                           capture_output=True, text=True, timeout=60, env=environment)
                self.assertNotEqual(forbidden.returncode, 0)
                self.assertIn('Forbidden', forbidden.stderr)
                self.assertEqual(forbidden.stdout, '')

    def test_a_pending_namespace_reaches_the_probe_report_within_its_bound(self):
        """The network probe passes, reports the namespace as not removed, and
        its own retries of a transient wait error stay within the bound."""
        for wait_stderr in ('error: timed out waiting for the condition on namespaces/x',
                            'Unable to connect to the server: unexpected EOF'):
            with self.subTest(wait_stderr=wait_stderr):
                clock = FakeClock()
                cluster = PolicyCluster(clock, wait_stderr)
                with contextlib.redirect_stderr(io.StringIO()) as stderr:
                    report = verify(['kubectl'], 'pinned-image', runner=cluster, sleep=clock.sleep, clock=clock)
                self.assertEqual(report, {'egressDeny': True, 'selectiveEgress': True, 'ingressDeny': True,
                                          'positiveControls': True, 'temporaryResourcesRemoved': False})
                self.assertIn('still terminating', stderr.getvalue())
                self.assertLessEqual(clock.now - cluster.deleted_at,
                                     network_probe.CLEANUP_SECONDS + network_probe.CLEANUP_SLICE_SECONDS)

    def test_a_pending_namespace_reaches_fixture_reports(self):
        import verify_konflux_runtime
        clock = FakeClock()
        slow, _ = slow_namespace(clock)

        def call(args, value=None, check=True, limit=90):
            return '' if args[0] == 'logs' else slow(args, value)
        report, saved = {}, []
        bounded = functools.partial(network_probe.cleanup_namespace, clock=clock, sleep=clock.sleep)
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stderr(io.StringIO()), \
                patch.object(network_probe, 'cleanup_namespace', bounded):
            verify_konflux_runtime.cleanup_runtime_namespace(call, 'ai-sdlc-runtime-x', 'original-uid', Path(directory),
                                                             report, lambda: saved.append(dict(report)))
        self.assertIs(report['cleanupComplete'], False)
        self.assertIs(saved[-1]['cleanupComplete'], False)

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
