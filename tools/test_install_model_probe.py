"""Model upstream availability (#1103): the host probe, the installer's
preflight and plan report, the gateway state in pod status and the rollout
failure report (tools/install_model_probe.py)."""
import contextlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import socket
import subprocess
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest.mock import patch

import install
import install_model_probe as probe

CREDENTIAL = 'fixture-not-a-real-token-0123456789'
UPSTREAM = {'adapter': 'openai', 'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'claude-sonnet',
            'cidr': '10.89.0.1/32', 'port': 18090, 'seconds': 300, 'directAnswers': False,
            'callSeconds': 330, 'reviewCallSeconds': 170, 'credentialSecret': ''}


class Stub(BaseHTTPRequestHandler):
    """A stub upstream: the path selects the behavior."""
    seen = []

    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        Stub.seen.append({'path': self.path, 'body': body, 'authorization': self.headers.get('Authorization')})
        if self.path == '/slow/v1/chat/completions':
            time.sleep(3)
        if self.path == '/drip/v1/chat/completions':
            # Headers at once, then one body byte every 0.4 s: each read
            # stays under the socket timeout, the total does not.
            try:
                self.send_response(200)
                self.send_header('Content-Length', '100')
                self.end_headers()
                for _ in range(100):
                    self.wfile.write(b' ')
                    self.wfile.flush()
                    time.sleep(0.4)
            except OSError:
                pass
            return
        if self.path == '/retired/v1/chat/completions':
            # A retired backing model; the message echoes a credential.
            payload = {'error': {'message': 'model claude-sonnet-x retired on 2026-11-30 (auth Bearer '
                                 + CREDENTIAL + ')\n\x1b[31m', 'type': 'upstream_error'}}
            self.reply(502, json.dumps(payload).encode())
        elif self.path == '/plain/v1/chat/completions':
            self.reply(503, b'Service Unavailable')
        elif self.path == '/invalid/v1/chat/completions':
            self.reply(200, b'{"object": "list"}')
        else:
            self.reply(200, json.dumps({'choices': [{'message': {'role': 'assistant', 'content': 'OK'},
                                                     'finish_reason': 'length'}]}).encode())

    def reply(self, status, data):
        try:
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        except OSError:
            pass  # the client gave up (timeout case)


class ProbeTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(('127.0.0.1', 0), Stub)
        cls.server.daemon_threads = True
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()
        cls.base = 'http://127.0.0.1:%d' % cls.server.server_address[1]

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        Stub.seen = []

    def upstream(self, prefix=''):
        return dict(UPSTREAM, url=self.base + prefix + '/v1/chat/completions')

    def test_a_200_answer_is_reachable_with_the_benchmark_request_shape(self):
        result = probe.probe(self.upstream())
        self.assertEqual(result['status'], 'reachable')
        self.assertEqual(result['httpStatus'], 200)
        [seen] = Stub.seen
        self.assertEqual(seen['body']['model'], 'claude-sonnet')
        self.assertEqual((seen['body']['max_tokens'], seen['body']['temperature'], seen['body']['stream']), (1, 0, False))
        self.assertIn('Reply with the single word OK.', seen['body']['messages'][0]['content'])
        self.assertIsNone(seen['authorization'])

    def test_a_502_names_the_status_and_a_sanitized_truncated_upstream_message(self):
        result = probe.probe(self.upstream('/retired'), CREDENTIAL)
        self.assertEqual(result['status'], 'unavailable')
        self.assertEqual((result['errorClass'], result['httpStatus']), ('http-status', 502))
        self.assertIn('retired on 2026-11-30', result['message'])
        self.assertNotIn(CREDENTIAL, json.dumps(result))
        self.assertNotIn('\x1b', result['message'])
        self.assertLessEqual(len(result['message']), probe.MESSAGE_LIMIT)
        # The credential is sent only as the bearer header.
        self.assertEqual(Stub.seen[0]['authorization'], 'Bearer ' + CREDENTIAL)
        self.assertEqual(probe.describe(result).split(': ')[:2], ['http-status', 'HTTP 502'])

    def test_a_plain_text_error_and_an_invalid_answer(self):
        result = probe.probe(self.upstream('/plain'))
        self.assertEqual((result['httpStatus'], result['message']), (503, 'Service Unavailable'))
        self.assertEqual(probe.probe(self.upstream('/invalid'))['errorClass'], 'invalid-response')

    def test_a_timeout_is_bounded(self):
        started = time.monotonic()
        result = probe.probe(self.upstream('/slow'), seconds=1)
        self.assertEqual(result['errorClass'], 'timeout')
        self.assertLess(time.monotonic() - started, 2.9)

    def test_a_dripped_body_is_cut_at_the_total_deadline(self):
        started = time.monotonic()
        result = probe.probe(self.upstream('/drip'), seconds=1)
        self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'timeout'))
        self.assertLess(time.monotonic() - started, 3)

    def test_a_refused_connection(self):
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            port = listener.getsockname()[1]
        result = probe.probe(dict(UPSTREAM, url='http://127.0.0.1:%d/v1/chat/completions' % port), seconds=5)
        self.assertEqual(result, {'status': 'unavailable', 'errorClass': 'connection-refused',
                                  'seconds': result['seconds']})

    def test_sanitize_redacts_token_like_words_and_bounds_the_line(self):
        self.assertEqual(probe.sanitize('Authorization: Bearer abc.def key-0123456789abcdef'),
                         'Authorization: Bearer [redacted] [redacted]')
        self.assertEqual(len(probe.sanitize('x' * 500)), probe.MESSAGE_LIMIT)
        self.assertEqual(probe.sanitize(None), '')


def gateway_values(credential_secret=''):
    return {'adapter': 'openai', 'upstream': dict({k: UPSTREAM[k] for k in ('url', 'model', 'cidr', 'port', 'seconds',
                                                                           'directAnswers')},
                                                  credentialSecret=credential_secret)}


class PreflightTests(unittest.TestCase):
    def test_an_unavailable_upstream_is_refused_with_the_named_reason(self):
        result = {'status': 'unavailable', 'errorClass': 'http-status', 'httpStatus': 502, 'message': 'model retired'}
        with self.assertRaisesRegex(ValueError, r'model-upstream-unavailable\): http-status: HTTP 502: model retired.*'
                                    r'--skip-model-probe'):
            probe.preflight(gateway_values(), None, False, None, probe_fn=lambda upstream, credential: result)

    def test_a_reachable_upstream_is_reported(self):
        calls = []
        report = probe.preflight(gateway_values(), None, False, None,
                                 probe_fn=lambda u, c: calls.append((u['url'], c)) or
                                 {'status': 'reachable', 'httpStatus': 200, 'seconds': 0.4})
        self.assertEqual(report, {'url': UPSTREAM['url'], 'model': 'claude-sonnet', 'result': 'reachable',
                                  'httpStatus': 200, 'seconds': 0.4})
        self.assertEqual(calls, [(UPSTREAM['url'], None)])

    def test_skip_and_a_cluster_only_credential_send_nothing(self):
        def never(*args):
            raise AssertionError('no probe expected')
        self.assertEqual(probe.preflight(gateway_values(), None, True, never, probe_fn=never)['reason'],
                         'probe-skipped-by-operator')
        report = probe.preflight(gateway_values('ai-sdlc-model-upstream-credential'), None, False, never, probe_fn=never)
        self.assertEqual((report['result'], report['reason']), ('skipped', probe.CREDENTIAL_UNAVAILABLE))
        self.assertIn('--model-credential-file', probe.credential_warning(report))

    def test_the_operator_credential_file_is_read_and_sent(self):
        sent = []
        probe.preflight(gateway_values('ai-sdlc-model-upstream-credential'), Path('/operator/token'), False,
                        lambda path: CREDENTIAL, probe_fn=lambda u, c: sent.append(c) or {'status': 'reachable'})
        self.assertEqual(sent, [CREDENTIAL])

    def test_the_plan_report_sends_nothing(self):
        self.assertEqual(probe.plan_report(gateway_values(), False),
                         {'url': UPSTREAM['url'], 'model': 'claude-sonnet', 'probe': 'before-chart', 'seconds': 30})
        self.assertEqual(probe.plan_report(gateway_values('ai-sdlc-model-upstream-credential'), False)['credential'],
                         'model-credential-file')
        self.assertEqual(probe.plan_report(gateway_values(), True)['probe'], 'skipped')


def gateway_pod(name, ready=False, restarts=3, message=None, waiting='CrashLoopBackOff', component='worker'):
    status = {'name': 'model-gateway', 'ready': ready, 'restartCount': restarts, 'state': {}}
    if waiting:
        status['state'] = {'waiting': {'reason': waiting, 'message': 'back-off restarting failed container'}}
    elif ready:
        status['state'] = {'running': {}}
    if message is not None:
        status['lastState'] = {'terminated': {'reason': 'Error', 'exitCode': 1, 'message': message}}
    main = {'name': component, 'ready': True, 'restartCount': 0, 'state': {'running': {}}}
    return {'metadata': {'name': name, 'labels': {'app.kubernetes.io/component': component}},
            'status': {'containerStatuses': [main, status]}}


NEW_MESSAGE = ('model-upstream-unavailable: model unavailable (upstream HTTP 502) after 5 startup benchmark attempts')
OLD_LOGS = '\n'.join(json.dumps({'event': 'model-benchmark-failed', 'attempt': n, 'reason': 'model unavailable'})
                     for n in range(1, 6))


class GatewayStateTests(unittest.TestCase):
    def test_the_gateway_line_and_old_image_logs_are_classified(self):
        for message in (NEW_MESSAGE, OLD_LOGS):
            with self.subTest(message=message[:30]):
                [state] = probe.gateway_states([gateway_pod('ai-sdlc-worker-1', message=message)])
                self.assertEqual(state['reason'], probe.REASON)
                self.assertEqual(state['waiting'], 'CrashLoopBackOff')
                self.assertTrue(state['terminated']['message'].startswith('model-upstream-unavailable: model unavailable'))
        [slow] = probe.gateway_states([gateway_pod('p', message='model-benchmark-failed: model too slow for the '
                                                                 'installation ceiling (600s > 300s) after 5 startup '
                                                                 'benchmark attempts')])
        self.assertEqual(slow['reason'], probe.BENCHMARK_REASON)

    def test_ready_gateways_without_restarts_are_not_reported(self):
        self.assertEqual(probe.gateway_states([gateway_pod('p', ready=True, restarts=0, waiting=None)]), [])

    def test_other_containers_never_show_their_message(self):
        pod = gateway_pod('ai-sdlc-intake-1', ready=True, restarts=0, waiting=None)
        pod['status']['containerStatuses'][0] = {'name': 'intake', 'ready': False, 'restartCount': 2,
                                                 'state': {'waiting': {'reason': 'CrashLoopBackOff'}},
                                                 'lastState': {'terminated': {'reason': 'Error', 'exitCode': 2,
                                                                              'message': 'postgresql://user:secret@db'}}}
        states, reason = probe.rollout_failure(lambda *a, **k: subprocess.CompletedProcess(a, 0, json.dumps({'items': [pod]}), ''),
                                               ['kubectl'], install.NAMESPACE)
        self.assertIsNone(reason)
        self.assertNotIn('secret', json.dumps(states))
        self.assertEqual(states[0]['terminated'], {'reason': 'Error', 'exitCode': 2})

    def test_rollout_failure_reads_pods_only_and_names_the_reason(self):
        calls = []

        def run(args, **kwargs):
            calls.append(args)
            return subprocess.CompletedProcess(args, 0, json.dumps({'items': [
                gateway_pod('ai-sdlc-worker-1', message=NEW_MESSAGE),
                gateway_pod('ai-sdlc-verifier-1', message=OLD_LOGS, component='verifier')]}), '')
        states, reason = probe.rollout_failure(run, ['kubectl'], install.NAMESPACE)
        self.assertEqual(calls, [['kubectl', 'get', 'pods', '-n', install.NAMESPACE, '-o', 'json']])
        self.assertEqual(reason, probe.REASON)
        lines = probe.rollout_summary(states, reason)
        self.assertIn('ai-sdlc-worker-1/model-gateway restarts=3 waiting=CrashLoopBackOff', lines[0])
        self.assertIn('model-upstream-unavailable', lines[-1])
        # A gateway that recovered is not the cause of another failure.
        recovered = gateway_pod('ai-sdlc-worker-1', ready=True, waiting=None, restarts=1, message=NEW_MESSAGE)
        states, reason = probe.rollout_failure(
            lambda *a, **k: subprocess.CompletedProcess(a, 0, json.dumps({'items': [recovered]}), ''),
            ['kubectl'], install.NAMESPACE)
        self.assertEqual((len(states), reason), (1, None))
        # An unreadable API reports nothing and never raises.
        self.assertEqual(probe.rollout_failure(lambda *a, **k: subprocess.CompletedProcess(a, 1, '', 'x'),
                                               ['kubectl'], install.NAMESPACE), ([], None))


class InstallerTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.upstream = Path(directory.name) / 'upstream.json'
        self.upstream.write_text(json.dumps(UPSTREAM))
        self.calls = []

    def run_main(self, command, *extra, probe_result=None):
        def run(args, **kwargs):
            self.calls.append([str(a) for a in args])
            return subprocess.CompletedProcess(args, 0, '', '')

        def fake_probe(upstream, credential=None, *args, **kwargs):
            if probe_result is None:
                raise AssertionError('the plan sends no request')
            return probe_result
        stdout, stderr = io.StringIO(), io.StringIO()
        with patch.object(install, 'tools', return_value={'helm': 'helm', 'kind': 'kind', 'kubectl': 'kubectl'}), \
                patch.object(install, 'run', side_effect=run), \
                patch.object(install.host_resources, 'observe', return_value={'cpus': 16, 'memTotalMiB': 65536,
                                                                              'memAvailableMiB': 60000, 'disk': {}}), \
                patch.object(probe, 'probe', side_effect=fake_probe), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            result = install.main([command, '--profile', 'candidate', '--model-upstream', str(self.upstream), *extra])
        return result, stdout.getvalue(), stderr.getvalue()

    def test_plan_reports_the_probe_without_any_request(self):
        result, stdout, _ = self.run_main('plan')
        self.assertEqual(result, 0)
        self.assertEqual(json.loads(stdout)['modelUpstream'],
                         {'url': UPSTREAM['url'], 'model': 'claude-sonnet', 'probe': 'before-chart', 'seconds': 30})
        _, stdout, _ = self.run_main('plan', '--skip-model-probe')
        self.assertEqual(json.loads(stdout)['modelUpstream']['probe'], 'skipped')

    def test_local_refuses_before_any_cluster_effect(self):
        unavailable = {'status': 'unavailable', 'errorClass': 'http-status', 'httpStatus': 502, 'message': 'retired'}
        with self.assertRaisesRegex(ValueError, r'model-upstream-unavailable\): http-status: HTTP 502: retired'):
            self.run_main('local', probe_result=unavailable)
        # Only the offline chart render ran: no container runtime, kind or kubectl.
        self.assertTrue(self.calls)
        self.assertEqual({c[0] for c in self.calls}, {'helm'})
        self.assertTrue(all(c[1] == 'template' for c in self.calls))

    def test_skip_model_probe_needs_a_model_upstream(self):
        with patch.object(install, 'tools') as tools:
            for argv in (['local', '--profile', 'candidate', '--skip-model-probe'],
                         ['status', '--skip-model-probe']):
                with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, '--skip-model-probe requires'):
                    install.main(argv)
            tools.assert_not_called()

    def test_a_failed_rollout_names_the_gateway_reason(self):
        pods = json.dumps({'items': [gateway_pod('ai-sdlc-worker-1', message=NEW_MESSAGE)]})

        def run(args, **kwargs):
            return subprocess.CompletedProcess(args, 0, pods, '')
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr), \
                self.assertRaisesRegex(ValueError, r'Rollout failed \(model-upstream-unavailable\)'):
            with install.explained_rollout(['kubectl'], runner=run):
                raise subprocess.CalledProcessError(1, ['helm', 'upgrade'])
        self.assertIn('ai-sdlc-worker-1/model-gateway', stderr.getvalue())
        self.assertIn('upstream HTTP 502', stderr.getvalue())

    def test_a_failed_rollout_without_a_gateway_cause_reraises(self):
        def run(args, **kwargs):
            return subprocess.CompletedProcess(args, 0, json.dumps({'items': []}), '')
        with self.assertRaises(subprocess.CalledProcessError):
            with install.explained_rollout(['kubectl'], runner=run):
                raise subprocess.CalledProcessError(1, ['helm', 'upgrade'])


if __name__ == '__main__':
    unittest.main()
