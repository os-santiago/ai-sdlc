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
POLL = ['get', 'namespace', 'owned-probe', '--ignore-not-found', '-o', 'jsonpath={.metadata.uid}']


def slow_namespace(clock, uid='original-uid', gone_after=None, errors=None, encode=lambda value: value,
                   delete_seconds=0, read_seconds=0):
    """A kubectl call() whose namespace deletion is accepted but takes long:
    each read still shows the UID until gone_after. errors maps a read's
    index to the exception it raises; 'delete' to the DELETE's."""
    calls, errors = [], dict(errors or {})

    def call(args, value=None):
        calls.append(args)
        if args[0] == 'delete':
            clock.now += delete_seconds
            if 'delete' in errors:
                raise errors['delete']
            return encode('')
        if args[:2] == ['get', 'namespace']:
            reads = sum(1 for c in calls if c[:2] == ['get', 'namespace']) - 1
            clock.now += read_seconds
            if reads in errors:
                raise errors[reads]
            gone = gone_after is not None and clock.now >= gone_after
            return encode('' if gone else uid + '\n')
        raise AssertionError('Unexpected cleanup command: %r' % args)
    return call, calls


class PolicyCluster:
    """A kubectl runner for network_probe.verify() that enforces the probe's
    policies, so verification passes, then deletes the namespace slowly.
    read_errors: stderr per namespace read, cycled; None is a successful read."""
    SERVERS = {'server-a': '10.0.0.1', 'server-b': '10.0.0.2'}

    def __init__(self, clock, read_errors=(None,)):
        self.clock, self.read_errors, self.reads = clock, read_errors, 0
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
            name = next(n for n, ip in self.SERVERS.items() if ip == args[-1])
            allowed = (self.egress is None or self.egress == [{}]
                       or (self.egress and name == 'server-a')) and not (name == 'server-b' and self.ingress_deny)
            return SimpleNamespace(returncode=0 if allowed else 3, stdout='probe:allowed' if allowed else 'probe:denied',
                                   stderr='')
        if 'wait' in args:
            return ok()
        if args[:2] == ['get', 'namespace']:
            error = self.read_errors[self.reads % len(self.read_errors)]
            self.reads += 1
            self.clock.now += 1
            return ok(self.uid) if error is None else SimpleNamespace(returncode=1, stdout='', stderr=error)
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

    def setUp(self):
        # Never write a test's leftover namespace into the real CI job summary.
        environment = patch.dict(os.environ)
        environment.start()
        self.addCleanup(environment.stop)
        for name in ('GITHUB_STEP_SUMMARY', 'GITHUB_ACTIONS'):
            os.environ.pop(name, None)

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
                # Only successful reads of the same UID count as slowness.
                self.assertEqual({tuple(c) for c in calls[1:]}, {tuple(POLL)})
                self.assertGreater(clock.now, network_probe.CLEANUP_SECONDS - network_probe.CLEANUP_POLL_SECONDS)
                self.assertLessEqual(clock.now, network_probe.CLEANUP_SECONDS)

    def test_the_bound_is_a_timeout_or_an_absolute_deadline_that_counts_the_delete(self):
        clock = FakeClock()
        call, _ = slow_namespace(clock)
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertIs(cleanup_namespace(call, 'owned-probe', 'original-uid', timeout=45, clock=clock,
                                            sleep=clock.sleep), False)
        self.assertLessEqual(clock.now, 45)
        # A slow but successful DELETE shortens the wait: it never passes the
        # caller's deadline, and the last read ends within one read of it.
        for delete_seconds in (0, 40, 75, 85):
            with self.subTest(delete_seconds=delete_seconds):
                clock = FakeClock()
                call, _ = slow_namespace(clock, delete_seconds=delete_seconds, read_seconds=1)
                with contextlib.redirect_stderr(io.StringIO()):
                    self.assertIs(cleanup_namespace(call, 'owned-probe', 'original-uid', deadline=80, clock=clock,
                                                    sleep=clock.sleep), False)
                self.assertLessEqual(clock.now, max(80, delete_seconds) + 1)

    def test_the_leftover_warning_counts_from_the_start_of_cleanup(self):
        """#1380: a DELETE that itself outlasts the deadline must not yield
        "after 0s"; the report counts the whole cleanup, delete included."""
        clock = FakeClock()
        call, _ = slow_namespace(clock, delete_seconds=85)
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            self.assertIs(cleanup_namespace(call, 'owned-probe', 'original-uid', deadline=80,
                                            clock=clock, sleep=clock.sleep), False)
        self.assertIn('still terminating after 85s', stderr.getvalue())

    def test_a_deletion_that_finishes_within_the_bound_or_is_replaced_is_done(self):
        for output, encode in OUTPUTS:
            for name, kwargs in (('slow but within 180s', {'gone_after': 95}),
                                 ('replacement namespace', {'uid': 'replacement-uid'}),
                                 ('already gone', {'gone_after': 0})):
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
            cases = (
                ('forbidden delete', {'delete': forbidden}),
                ('different namespace UID', {'delete': ValueError('Precondition failed: UID in precondition')}),
                ('forbidden read', {0: forbidden}),
                # Late in the window, as in a final short slice: still an error.
                ('read fails near the bound', {58: forbidden}),
                ('read times out', {3: subprocess.TimeoutExpired(['kubectl'], 45)}),
                ('kubectl exits with check=True', {2: subprocess.CalledProcessError(1, ['kubectl'])}),
            )
            for name, errors in cases:
                clock = FakeClock()
                call, _ = slow_namespace(clock, errors=errors, encode=encode)
                expected = type(next(iter(errors.values())))
                with self.subTest(name, output=output), self.assertRaises(expected):
                    cleanup_namespace(call, 'owned-probe', 'original-uid', clock=clock, sleep=clock.sleep)

    def test_a_definitive_error_after_a_retried_transient_one_fails_the_probe(self):
        """A transient read error is retried; the Forbidden that follows fails
        the job even at the end of the window (review of #1375)."""
        clock = FakeClock()
        reads = 170 // (network_probe.CLEANUP_POLL_SECONDS + 1)
        cluster = PolicyCluster(clock, read_errors=(None,) * reads + (
            'Unable to connect to the server: unexpected EOF', 'Error from server (Forbidden): namespaces'))
        with self.assertRaisesRegex(ValueError, r'kubectl get \(Error from server \(Forbidden\)'):
            verify(['kubectl'], 'pinned-image', runner=cluster, sleep=clock.sleep, clock=clock)
        self.assertGreater(clock.now - cluster.deleted_at, 160)

    def test_an_invalid_namespace_name_is_refused_before_any_call(self):
        call = Mock()
        for name in ('Owned', 'a/b', 'x' * 64, '-x', 'x\n::error::y'):
            with self.subTest(name):
                with self.assertRaises(ValueError):
                    cleanup_namespace(call, name, 'original-uid')
                with self.assertRaises(ValueError):
                    network_probe.await_terminating_predecessor(call, name)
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
errors = {} if sys.argv[1] == 'slow' else {4: ValueError('Error from server (Forbidden)')}
call, _ = slow_namespace(clock, errors=errors, encode=encode)
removed = False
try:
    report = {'verified': True}
finally:
    removed = network_probe.cleanup_namespace(call, 'ai-sdlc-mailboxcheck-x', 'original-uid', clock=clock, sleep=clock.sleep)
report['temporaryResourcesRemoved'] = removed
print(json.dumps(report))
'''
        tools = str(Path(__file__).resolve().parent)
        for output in ('str', 'bytes'):
            with self.subTest(output=output):
                slow = subprocess.run([sys.executable, '-c', script, 'slow', tools, output], capture_output=True,
                                      text=True, timeout=60, env=dict(os.environ))
                self.assertEqual(slow.returncode, 0, slow.stderr)
                self.assertEqual(json.loads(slow.stdout), {'verified': True, 'temporaryResourcesRemoved': False})
                self.assertIn('ai-sdlc-mailboxcheck-x is still terminating', slow.stderr)
                forbidden = subprocess.run([sys.executable, '-c', script, 'forbidden', tools, output],
                                           capture_output=True, text=True, timeout=60, env=dict(os.environ))
                self.assertNotEqual(forbidden.returncode, 0)
                self.assertIn('Forbidden', forbidden.stderr)
                self.assertEqual(forbidden.stdout, '')

    def test_a_pending_namespace_reaches_the_probe_report_within_its_bound(self):
        """The network probe passes and reports the namespace as not removed;
        its own retries of transient read errors stay within the bound."""
        for read_errors in ((None,), (None, 'Unable to connect to the server: unexpected EOF')):
            with self.subTest(read_errors=read_errors):
                clock = FakeClock()
                cluster = PolicyCluster(clock, read_errors)
                with contextlib.redirect_stderr(io.StringIO()) as stderr:
                    report = verify(['kubectl'], 'pinned-image', runner=cluster, sleep=clock.sleep, clock=clock)
                self.assertEqual(report, {'egressDeny': True, 'selectiveEgress': True, 'ingressDeny': True,
                                          'positiveControls': True, 'temporaryResourcesRemoved': False})
                self.assertIn('still terminating', stderr.getvalue())
                # The bound, plus at most one retried read in flight when it passed.
                self.assertLessEqual(clock.now - cluster.deleted_at,
                                     network_probe.CLEANUP_SECONDS + max(network_probe.BACKOFF_SECONDS) + 2)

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
                                                             report, lambda: saved.append(dict(report)), deadline=80)
        self.assertIs(report['cleanupComplete'], False)
        self.assertIs(saved[-1]['cleanupComplete'], False)
        self.assertLessEqual(clock.now, 80)

    def test_a_terminating_predecessor_with_a_fixed_name_is_awaited_within_the_bound(self):
        terminating = json.dumps({'metadata': {'name': 'owned-probe', 'uid': 'previous-uid',
                                               'deletionTimestamp': '2026-12-17T00:00:00Z'}})
        live = json.dumps({'metadata': {'name': 'owned-probe', 'uid': 'live-uid'}})
        for output, encode in OUTPUTS:
            for name, first, gone_after, outcome in (
                    ('absent', '', None, None),
                    ('live namespace: left to the CREATE, never adopted', live, None, None),
                    ('terminating, gone within the bound', terminating, 50, None),
                    ('terminating past the bound', terminating, None,
                     'owned-probe from a previous scenario is still terminating')):
                with self.subTest(name, output=output):
                    clock = FakeClock()
                    polls, _ = slow_namespace(clock, uid='previous-uid', gone_after=gone_after, encode=encode)
                    calls = []

                    def call(args, value=None):
                        calls.append(args)
                        if args[-1] == 'json':
                            return encode(first)
                        return polls(args, value)
                    if outcome:
                        with self.assertRaisesRegex(ValueError, outcome):
                            network_probe.await_terminating_predecessor(call, 'owned-probe', clock=clock,
                                                                        sleep=clock.sleep)
                        self.assertLessEqual(clock.now, network_probe.CLEANUP_SECONDS)
                    else:
                        network_probe.await_terminating_predecessor(call, 'owned-probe', clock=clock,
                                                                    sleep=clock.sleep)
                    self.assertEqual(calls[0], ['get', 'namespace', 'owned-probe', '--ignore-not-found', '-o', 'json'])
                    self.assertEqual(len(calls) > 1, first == terminating)
        clock = FakeClock()
        failing = Mock(side_effect=ValueError('Error from server (Forbidden)'))
        with self.assertRaisesRegex(ValueError, 'Forbidden'):
            network_probe.await_terminating_predecessor(failing, 'owned-probe', clock=clock, sleep=clock.sleep)

    def test_fixed_name_verifiers_await_the_predecessor_before_create(self):
        """A previous scenario's terminating namespace delays the CREATE
        instead of failing it with AlreadyExists."""
        import verify_review_repair_composition as composition
        clock = FakeClock()
        commands = []
        state = {'reads': 0}

        def run(command, **kwargs):
            args = command[1:]
            commands.append(args)
            if args[-1] == 'json' and args[:2] == ['get', 'namespace']:
                return SimpleNamespace(returncode=0, stderr=b'', stdout=json.dumps({'metadata': {
                    'uid': 'previous-uid', 'deletionTimestamp': '2026-12-17T00:00:00Z'}}).encode())
            if args[:2] == ['get', 'namespace']:
                state['reads'] += 1
                return SimpleNamespace(returncode=0, stderr=b'', stdout=b'previous-uid' if state['reads'] < 3 else b'')
            if args[:1] == ['create']:
                raise RuntimeError('stop at the create')
            return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')
        with patch.object(composition.subprocess, 'run', side_effect=run), \
                patch.object(network_probe.time, 'sleep', clock.sleep), \
                self.assertRaisesRegex(RuntimeError, 'stop at the create'):
            with composition.controller(['kubectl'], {}, 'verifiers', False):
                pass
        names = [' '.join(c[:2]) for c in commands]
        self.assertEqual(names[:5], ['get namespace'] * 4 + ['create -f'])
        self.assertEqual(clock.now, 2 * network_probe.CLEANUP_POLL_SECONDS)

    def test_every_fixed_name_verifier_awaits_the_predecessor_before_create(self):
        """Drive each fixed-name verifier against a fake API whose namespace is
        still terminating: the kubeconfig read, the predecessor's check and its
        polls all precede the verifier's own Namespace CREATE, which the fake
        stops at; a verifier without the wait would create first (#1380)."""
        import verify_candidate_runtime
        import verify_review_flow
        import verify_verification_flow
        import verify_verification_recipe

        kubeconfig = json.dumps({'clusters': [{'cluster': {'server': 'https://fixture.invalid',
            'certificate-authority-data': 'Y2E='}}], 'users': [{'user': {
            'client-certificate-data': 'Y2VydA==', 'client-key-data': 'a2V5'}}]})
        linger = 2  # polls that still show the predecessor's UID before it is gone

        def predecessor_api(namespace):
            commands, manifests, state = [], [], {'reads': 0}
            terminating = json.dumps({'metadata': {'name': namespace, 'uid': 'previous-uid',
                                                   'deletionTimestamp': '2026-12-17T00:00:00Z'}})

            def run(command, **kwargs):
                args = [str(c) for c in command[1:]]
                commands.append(args)
                if args[:2] == ['config', 'view']:
                    return SimpleNamespace(returncode=0, stdout=kubeconfig, stderr='')
                if args[:2] == ['get', 'namespace'] and args[-1] == 'json':
                    return SimpleNamespace(returncode=0, stdout=terminating, stderr='')
                if args[:2] == ['get', 'namespace']:
                    state['reads'] += 1
                    return SimpleNamespace(returncode=0,
                                           stdout='previous-uid' if state['reads'] <= linger else '',
                                           stderr='')
                if args[:1] == ['create']:
                    manifests.append(json.loads(kwargs['input']).get('kind'))
                    raise RuntimeError('stop at the create')
                return SimpleNamespace(returncode=0, stdout='', stderr='')
            return run, commands, manifests

        with tempfile.TemporaryDirectory() as directory:
            candidate = Path(directory)
            for name in ('quarkus-app/src/main/resources/META-INF/resources/js/utils.js',
                         'tests/js/utils-locale-fallback.test.js'):
                path = candidate / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text('fixture change')
            sha = 'a' * 40
            cases = (
                ('verify_candidate_runtime', 'ai-sdlc-executors',
                 lambda: verify_candidate_runtime.verify(['kubectl'], 'worker', 'mailbox', 'binary', sha)),
                ('verify_verification_flow', 'ai-sdlc-verifiers',
                 lambda: verify_verification_flow.verify(['kubectl'], 'worker', 'mailbox', 'binary',
                                                         'verifier-binary', sha, candidate)),
                ('verify_review_flow', 'ai-sdlc-reviewers',
                 lambda: verify_review_flow.verify(['kubectl'], 'worker', 'mailbox', 'binary',
                                                   'review-binary', sha, candidate, 'approve')),
                ('verify_verification_recipe', 'ai-sdlc-verifiers',
                 lambda: verify_verification_recipe.verify(['kubectl'], Path('verifier-binary'),
                                                           'repository', sha, candidate, 'image')),
            )
            for module_name, namespace, invoke in cases:
                with self.subTest(verifier=module_name):
                    run, commands, manifests = predecessor_api(namespace)
                    patches = [patch.object(subprocess, 'run', side_effect=run),
                               patch.object(network_probe.time, 'sleep', lambda seconds: None),
                               patch.dict(os.environ, {'AI_SDLC_TEST_DATABASE_URL':
                                   'postgres://postgres:local-ci-only@127.0.0.1:5432/ai_sdlc_test?sslmode=disable'})]
                    if module_name == 'verify_verification_recipe':
                        patches.append(patch.object(verify_verification_recipe, 'source_bundle',
                                                    return_value={'files': []}))
                    with contextlib.ExitStack() as stack:
                        for context in patches:
                            stack.enter_context(context)
                        with self.assertRaisesRegex(RuntimeError, 'stop at the create'):
                            invoke()
                    creates = [i for i, args in enumerate(commands) if args[:1] == ['create']]
                    self.assertEqual(len(creates), 1)
                    self.assertEqual(manifests, ['Namespace'])
                    before = commands[:creates[0]]
                    self.assertEqual([tuple(c[:2]) for c in before],
                                     [('config', 'view')] + [('get', 'namespace')] * (linger + 2))
                    self.assertEqual([c[-1] for c in before[1:]],
                                     ['json'] + ['jsonpath={.metadata.uid}'] * (linger + 1))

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
