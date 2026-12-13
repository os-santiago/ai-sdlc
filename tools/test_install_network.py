import json
from types import SimpleNamespace
import unittest
from unittest.mock import Mock

from network_probe import cleanup_namespace, connection_result, pod, verify


class NetworkConformanceTests(unittest.TestCase):
    def test_cleanup_uses_atomic_uid_precondition_and_never_retries_conflict(self):
        call = Mock(side_effect=ValueError('Conflict: replacement namespace has a different UID'))
        with self.assertRaises(ValueError):
            cleanup_namespace(call, 'owned-probe', 'original-uid')
        call.assert_called_once_with(
            ['delete', '--raw', '/api/v1/namespaces/owned-probe', '-f', '-'],
            {'apiVersion': 'v1', 'kind': 'DeleteOptions', 'preconditions': {'uid': 'original-uid'}})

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
