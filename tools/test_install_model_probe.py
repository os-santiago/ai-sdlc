"""Model upstream availability (#1103): the host probe, the installer's
preflight and plan report, the gateway state in pod status and the rollout
failure report (tools/install_model_probe.py)."""
import contextlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
import re
import socket
import subprocess
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest.mock import patch

import install
import install_model_bridge
import install_model_probe as probe

CREDENTIAL = 'fixture-not-a-real-token-0123456789'
UPSTREAM = {'adapter': 'openai', 'url': 'http://10.89.0.1:18090/v1/chat/completions', 'model': 'claude-sonnet',
            'cidr': '10.89.0.1/32', 'port': 18090, 'seconds': 300, 'directAnswers': False,
            'callSeconds': 330, 'reviewCallSeconds': 170, 'credentialSecret': ''}


class Stub(BaseHTTPRequestHandler):
    """A stub upstream: the path selects the behavior."""
    seen = []
    # Requests per path, for the stateful paths (#1696).
    counts = {}
    # Set when a dripping test ends, so its handler thread stops instead of
    # sleeping on for 40 s into the tests that run after it (#1708).
    drip_done, drip_finished = threading.Event(), threading.Event()
    # Releases the held-back body of /stream-slow-body-206 (#1830).
    slow_release = threading.Event()

    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        Stub.seen.append({'path': self.path, 'body': body, 'authorization': self.headers.get('Authorization')})
        Stub.counts[self.path] = count = Stub.counts.get(self.path, 0) + 1
        if self.path == '/slow/v1/chat/completions':
            time.sleep(3)
        json_202 = re.fullmatch(r'/json-(unfinished|finished|user|length)-202/v1/chat/completions', self.path)
        if json_202 and body.get('stream'):
            # The streamed request answered by a buffered 202 JSON proposing
            # read_file: finish_reason null (a running job), final, final but
            # from the user role, or a truncation.
            kind = json_202.group(1)
            return self.reply(202, json.dumps({'choices': [{'message': {
                'role': 'user' if kind == 'user' else 'assistant', 'content': '',
                'tool_calls': [{'id': 'call_1', 'type': 'function',
                                'function': {'name': 'read_file', 'arguments': '{}'}}]},
                'finish_reason': {'unfinished': None, 'length': 'length'}.get(kind, 'tool_calls')}]}).encode())
        stream_202 = re.fullmatch(r'/stream-(unfinished|length)-(200|202)/v1/chat/completions', self.path)
        if stream_202 and body.get('stream'):
            # A 202 (or 200) stream proposing read_file that ends without a
            # final reason, or with a truncation (#1830).
            event = {'choices': [{'index': 0, 'delta': {'tool_calls': [{'index': 0, 'id': 'call_1',
                     'type': 'function', 'function': {'name': 'read_file', 'arguments': '{}'}}]},
                     'finish_reason': None if stream_202.group(1) == 'unfinished' else 'length'}]}
            data = b'data: ' + json.dumps(event).encode() + b'\n\ndata: [DONE]\n\n'
            try:
                self.send_response(int(stream_202.group(2)))
                self.send_header('Content-Type', 'text/event-stream')
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)
            except OSError:
                pass
            return
        shape = re.fullmatch(r'/stream-(user|index|two)-(200|202)/v1/chat/completions', self.path)
        if shape and body.get('stream'):
            # A stream proposing read_file with a final reason, but whose
            # chunk the gateway refuses: a user delta, a choice of index 1,
            # or two choices in one event, both index 0 (review of #1830).
            def choice(index=0, role='assistant'):
                return {'index': index, 'delta': {'role': role, 'tool_calls': [{'index': 0, 'id': 'call_1',
                        'type': 'function', 'function': {'name': 'read_file', 'arguments': '{}'}}]},
                        'finish_reason': 'tool_calls'}
            choices = {'user': [choice(role='user')], 'index': [choice(index=1)],
                       'two': [choice(), choice()]}[shape.group(1)]
            events = [{'choices': choices}, {'choices': [], 'usage': {'prompt_tokens': 1, 'completion_tokens': 1}}]
            data = b''.join(b'data: ' + json.dumps(e).encode() + b'\n\n' for e in events) + b'data: [DONE]\n\n'
            try:
                self.send_response(int(shape.group(2)))
                self.send_header('Content-Type', 'text/event-stream')
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)
            except OSError:
                pass
            return
        if self.path == '/no-role-202/v1/chat/completions':
            # Both answers buffered 202 JSON whose message names no role,
            # which the gateway reads as an assistant message (#1830).
            message = {'content': ''}
            if body.get('stream'):
                message['tool_calls'] = [{'id': 'call_1', 'type': 'function',
                                          'function': {'name': 'read_file', 'arguments': '{}'}}]
            return self.reply(202, json.dumps({'choices': [{
                'message': message, 'finish_reason': 'tool_calls' if body.get('stream') else 'length'}]}).encode())
        if self.path == '/role-202/v1/chat/completions':
            return self.reply(202, json.dumps({'choices': [{'message': {'role': 'user', 'content': 'O'},
                                                            'finish_reason': 'stop'}]}).encode())
        reason_202 = re.fullmatch(r'/reason-202-(content_filter|list|dict)/v1/chat/completions', self.path)
        if reason_202:
            reason = {'content_filter': 'content_filter', 'list': ['stop'], 'dict': {'a': 1}}[reason_202.group(1)]
            return self.reply(202, json.dumps({'choices': [{'message': {'role': 'assistant', 'content': 'O'},
                                                            'finish_reason': reason}]}).encode())
        if self.path == '/stream-slow-body-206/v1/chat/completions' and body.get('stream'):
            # The streamed request: a 206 status line at once, its body only
            # when the test ends (or after 2 s).
            try:
                self.send_response(206)
                self.send_header('Content-Length', '19')
                self.end_headers()
                self.wfile.flush()
                Stub.slow_release.wait(2)
                self.wfile.write(b'Service Unavailable')
            except OSError:
                pass
            return
        if self.path == '/unfinished-202/v1/chat/completions':
            return self.reply(202, json.dumps({'id': 'job', 'status': 'in_progress', 'choices': [
                {'message': {'role': 'assistant', 'content': 'O'}, 'finish_reason': None}]}).encode())
        bad_202 = re.fullmatch(r'/(empty|partial|ticket)-202/v1/chat/completions', self.path)
        if bad_202:
            # A 202 whose body is not a complete completion (#1829).
            whole = json.dumps({'choices': [{'message': {'role': 'assistant', 'content': 'OK'},
                                             'finish_reason': 'length'}]}).encode()
            return self.reply(202, {'empty': b'', 'partial': whole[:30],
                                    'ticket': b'{"id": "job-1", "status": "queued"}'}[bad_202.group(1)])
        # /hang-once-S: the first request answers after S seconds, later ones at
        # once. /delay-S: every latency (non-streamed) request answers after S
        # seconds. /reset and /reset-once: the connection is closed without an
        # answer (every time, or only the first).
        hang = re.fullmatch(r'/hang-once-([0-9.]+)/v1/chat/completions', self.path)
        if hang and count == 1:
            time.sleep(float(hang.group(1)))
        delay = re.fullmatch(r'/delay-([0-9.]+)/v1/chat/completions', self.path)
        if delay and not body.get('stream'):
            time.sleep(float(delay.group(1)))
        stream = re.fullmatch(r'/(slow|silent)-stream-([0-9.]+)/v1/chat/completions', self.path)
        if stream and body.get('stream'):
            # The latency request answers at once (below); the streamed one
            # sends its 200 headers at once and its events after S seconds
            # (slow), or nothing at all for S seconds (silent).
            if stream.group(1) == 'silent':
                time.sleep(float(stream.group(2)))
                return self.stream_reply()
            try:
                self.send_response(200)
                self.send_header('Content-Type', 'text/event-stream')
                self.end_headers()
                self.wfile.flush()
                time.sleep(float(stream.group(2)))
                event = {'choices': [{'index': 0, 'delta': {'tool_calls': [{'index': 0, 'id': 'call_1',
                         'type': 'function', 'function': {'name': 'read_file', 'arguments': '{}'}}]},
                         'finish_reason': 'tool_calls'}]}
                self.wfile.write(b'data: ' + json.dumps(event).encode() + b'\n\ndata: [DONE]\n\n')
                self.close_connection = True
            except OSError:
                pass
            return
        slow_body = re.fullmatch(r'/slow-body-(\d+)/v1/chat/completions', self.path)
        if slow_body:
            # An error status at once, its body only after 2 s.
            try:
                self.send_response(int(slow_body.group(1)))
                self.send_header('Content-Length', '19')
                self.end_headers()
                self.wfile.flush()
                time.sleep(2)
                self.wfile.write(b'Service Unavailable')
            except OSError:
                pass
            return
        if self.path == '/reset/v1/chat/completions' or (self.path == '/reset-once/v1/chat/completions'
                                                          and count == 1):
            self.close_connection = True
            self.connection.shutdown(socket.SHUT_RDWR)
            return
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
                    if Stub.drip_done.wait(0.4):
                        break
            except OSError:
                pass
            finally:
                Stub.drip_finished.set()
            return
        if self.path == '/retired/v1/chat/completions':
            # A retired backing model; the message echoes a credential.
            payload = {'error': {'message': 'model claude-sonnet-x retired on 2026-11-30 (auth Bearer '
                                 + CREDENTIAL + ')\n\x1b[31m', 'type': 'upstream_error'}}
            self.reply(502, json.dumps(payload).encode())
        elif self.path == '/redirect/v1/chat/completions':
            self.send_response(302)
            self.send_header('Location', '/v1/chat/completions')
            self.send_header('Content-Length', '0')
            self.end_headers()
        elif self.path == '/plain/v1/chat/completions':
            self.reply(503, b'Service Unavailable')
        elif self.path == '/invalid/v1/chat/completions':
            self.reply(200, b'{"object": "list"}')
        elif self.path == '/whole-answer/v1/chat/completions':
            # Ignores stream: one buffered JSON answer instead of SSE.
            self.reply(200, json.dumps({'choices': [{'message': {'role': 'assistant', 'content': 'OK'},
                                                     'finish_reason': 'stop'}]}).encode())
        elif self.path == '/whole-answer-tool/v1/chat/completions':
            # Ignores stream, but the buffered JSON answer proposes the call.
            self.reply(200, json.dumps({'choices': [{'message': {'role': 'assistant', 'content': '',
                                                     'tool_calls': [{'id': 'call_1', 'type': 'function',
                                                                     'function': {'name': 'read_file',
                                                                                  'arguments': '{"path": "README.md"}'}}]},
                                                    'finish_reason': 'tool_calls'}]}).encode())
        elif self.path == '/reject-max-tokens/v1/chat/completions' and 'max_tokens' in body:
            # A model that requires max_completion_tokens refuses the
            # parameter on either request, the bare latency call too.
            self.reply(400, json.dumps({'error': {'message':
                "Unsupported parameter: 'max_tokens' is not supported with this model. "
                "Use 'max_completion_tokens' instead."}}).encode())
        elif self.path == '/no-tool-choice/v1/chat/completions' and body.get('tools'):
            # vLLM started without --enable-auto-tool-choice refuses the
            # request that carries tools; the bare latency call still passes.
            self.reply(400, json.dumps({'error': {'message':
                '"auto" tool choice requires --enable-auto-tool-choice'}}).encode())
        elif body.get('stream'):
            self.stream_reply()
        else:
            self.reply(200, json.dumps({'choices': [{'message': {'role': 'assistant', 'content': 'OK'},
                                                     'finish_reason': 'length'}]}).encode())

    def stream_reply(self):
        """A server-sent-events answer to a stream:true request; the path
        picks the failure the probe should classify."""
        if self.path == '/reject-stream/v1/chat/completions':
            return self.reply(400, json.dumps({'error': {'message':
                "Unsupported parameter: 'stream_options' is not supported."}}).encode())
        if self.path == '/reject-shape/v1/chat/completions':
            return self.reply(400, json.dumps({'error': {'message': 'the model name is unknown'}}).encode())
        if self.path == '/no-tool-call/v1/chat/completions':
            events = [{'choices': [{'index': 0, 'delta': {'role': 'assistant', 'content': 'The file is small.'},
                                    'finish_reason': 'stop'}]}]
        elif self.path == '/other-tool/v1/chat/completions':
            events = [{'choices': [{'index': 0, 'delta': {'tool_calls': [{'index': 0, 'id': 'call_1',
                                    'type': 'function', 'function': {'name': 'list_files', 'arguments': '{}'}}]},
                                    'finish_reason': 'tool_calls'}]}]
        elif self.path == '/wrong-first/v1/chat/completions':
            # read_file is proposed, but the first call is another tool.
            events = [{'choices': [{'index': 0, 'delta': {'tool_calls': [
                                    {'index': 0, 'id': 'call_1', 'type': 'function',
                                     'function': {'name': 'list_files', 'arguments': '{}'}},
                                    {'index': 1, 'id': 'call_2', 'type': 'function',
                                     'function': {'name': 'read_file', 'arguments': '{}'}}]},
                                    'finish_reason': 'tool_calls'}]}]
        elif self.path == '/big-stream/v1/chat/completions':
            # More than BODY_LIMIT of content before the tool call.
            events = [{'choices': [{'index': 0, 'delta': {'role': 'assistant', 'content': 'x' * 9000}}]},
                      {'choices': [{'index': 0, 'delta': {'tool_calls': [{'index': 0, 'id': 'call_1',
                                    'type': 'function', 'function': {'name': 'read_file',
                                                                     'arguments': '{"path": "README.md"}'}}]},
                                    'finish_reason': 'tool_calls'}]}]
        elif self.path == '/split-data/v1/chat/completions':
            # One event whose JSON spans two data: lines of the same event.
            events = [b'{"choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "id": "call_1",'
                      b'\ndata: "type": "function", "function": {"name": "read_file", "arguments": "{}"}}]},'
                      b' "finish_reason": "tool_calls"}]}']
        elif self.path == '/stream-error/v1/chat/completions':
            # A mid-stream error event echoing the presented credential.
            events = [{'choices': [{'index': 0, 'delta': {'role': 'assistant'}}]},
                      {'error': {'message': 'overloaded; credential ' + CREDENTIAL + ' rejected'}}]
        elif self.path == '/bad-chunk/v1/chat/completions':
            events = ['not-json']
        else:
            # The benchmark's answer: a read_file call, its name in two deltas.
            events = [{'choices': [{'index': 0, 'delta': {'role': 'assistant', 'tool_calls': [
                                    {'index': 0, 'id': 'call_1', 'type': 'function',
                                     'function': {'name': 'read_', 'arguments': ''}}]}, 'finish_reason': None}]},
                      {'choices': [{'index': 0, 'delta': {'tool_calls': [{'index': 0,
                                    'function': {'name': 'file', 'arguments': '{"path": "README.md"}'}}]},
                                    'finish_reason': 'tool_calls'}]},
                      {'choices': [], 'usage': {'prompt_tokens': 24, 'completion_tokens': 10, 'total_tokens': 34}}]
        data = b''.join(b'data: ' + (event if isinstance(event, bytes) else json.dumps(event).encode()) + b'\n\n'
                        for event in events) + b'data: [DONE]\n\n'
        try:
            self.send_response(self.success_status(streamed=True))
            self.send_header('Content-Type', 'text/event-stream')
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        except OSError:
            pass  # the client gave up (timeout case)

    def success_status(self, streamed=False):
        """The status of a successful answer: 200, or the NNN of an
        /as-NNN path (every answer) or a /stream-as-NNN path (only the
        streamed second request), #1829."""
        match = re.fullmatch(r'/(stream-)?as-(\d{3})/v1/chat/completions', self.path)
        if match is None or (match.group(1) and not streamed):
            return 200
        return int(match.group(2))

    def reply(self, status, data):
        if status == 200:
            status = self.success_status()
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
        Stub.counts = {}

    def upstream(self, prefix=''):
        return dict(UPSTREAM, url=self.base + prefix + '/v1/chat/completions')

    def test_a_200_answer_is_reachable_with_the_benchmark_request_shape(self):
        result = probe.probe(self.upstream())
        self.assertEqual(result['status'], 'reachable')
        self.assertEqual(result['httpStatus'], 200)
        first, second = Stub.seen
        self.assertEqual(first['body']['model'], 'claude-sonnet')
        self.assertEqual((first['body']['max_tokens'], first['body']['temperature'], first['body']['stream']),
                         (1, 0, False))
        self.assertIn('Reply with the single word OK.', first['body']['messages'][0]['content'])
        self.assertIsNone(first['authorization'])
        # The second request is the benchmark's first call as the gateway sends it.
        self.assertEqual((second['body']['model'], second['body']['temperature']), ('claude-sonnet', 0))
        self.assertEqual((second['body']['stream'], second['body']['stream_options']),
                         (True, {'include_usage': True}))
        self.assertEqual(second['body']['max_tokens'], 128)
        [tool] = second['body']['tools']
        self.assertEqual((tool['type'], tool['function']['name']), ('function', 'read_file'))
        self.assertIn('read_file', second['body']['messages'][1]['content'])
        self.assertNotIn('chat_template_kwargs', second['body'])

    def test_a_202_answer_is_reachable_like_200_and_reports_202(self):
        # #1829: a provider that answers a complete completion with 202.
        result = probe.probe(self.upstream('/as-202'))
        self.assertEqual((result['status'], result.get('errorClass'), result['httpStatus']), ('reachable', None, 202))
        self.assertEqual(len(Stub.seen), 2)

    def test_any_other_2xx_is_http_status_on_either_request(self):
        for status in (201, 203, 204, 205, 206, 207):
            with self.subTest(status=status, request='first'):
                Stub.seen = []
                result = probe.probe(self.upstream('/as-%d' % status))
                self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                                 ('unavailable', 'http-status', status))
                self.assertEqual(len(Stub.seen), 1)
            with self.subTest(status=status, request='second'):
                Stub.seen = []
                result = probe.probe(self.upstream('/stream-as-%d' % status))
                self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                                 ('unavailable', 'http-status', status))
                self.assertEqual(len(Stub.seen), 2)

    def test_a_202_without_a_complete_answer_is_invalid_response(self):
        for name in ('empty', 'partial', 'ticket'):
            with self.subTest(body=name):
                result = probe.probe(self.upstream('/%s-202' % name))
                self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                                 ('unavailable', 'invalid-response', 202))

    def test_a_buffered_202_needs_a_final_finish_reason_on_either_request(self):
        # Audit P1 of #1830: a running job's 202 is not an answer.
        result = probe.probe(self.upstream('/unfinished-202'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'invalid-response', 202))
        self.assertIn('finish_reason', result['message'])
        self.assertEqual(len(Stub.seen), 1)
        Stub.seen = []
        result = probe.probe(self.upstream('/json-unfinished-202'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'invalid-response', 202))
        self.assertIn('finish_reason', result['message'])
        result = probe.probe(self.upstream('/json-finished-202'))
        self.assertEqual((result['status'], result['httpStatus']), ('reachable', 202))

    def test_a_202_reason_outside_the_final_set_is_invalid_response_never_a_timeout(self):
        for name in ('content_filter', 'list', 'dict'):
            with self.subTest(reason=name):
                Stub.seen = []
                result = probe.probe(self.upstream('/reason-202-%s' % name))
                self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                                 ('unavailable', 'invalid-response', 202))
                self.assertNotIn('attempts', result)
                self.assertEqual(len(Stub.seen), 1)

    def test_the_second_request_is_refused_from_its_status_line(self):
        Stub.slow_release.clear()
        self.addCleanup(Stub.slow_release.set)
        started = time.monotonic()
        result = probe.probe(self.upstream('/stream-slow-body-206'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'http-status', 206))
        self.assertLess(time.monotonic() - started, 1.5)

    def test_a_202_must_be_a_finished_assistant_answer_as_the_gateway_reads_it(self):
        # CodeRabbit threads on #1830: role, per-request truncation, streams.
        for path, requests in (('/role-202', 1), ('/json-user-202', 2), ('/json-length-202', 2),
                               ('/stream-unfinished-202', 2), ('/stream-length-202', 2)):
            with self.subTest(path=path):
                Stub.seen = []
                result = probe.probe(self.upstream(path))
                self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                                 ('unavailable', 'invalid-response', 202))
                self.assertIn('finish_reason', result['message'])
                self.assertEqual(len(Stub.seen), requests)

    def test_a_202_whose_message_names_no_role_is_an_assistant_answer(self):
        # Mutation round 3 of #1830: the role defaults to assistant, as the
        # gateway's adapter reads it (model_adapters.OpenAIAdapter.parse).
        result = probe.probe(self.upstream('/no-role-202'))
        self.assertEqual((result['status'], result.get('errorClass'), result['httpStatus']),
                         ('reachable', None, 202))
        self.assertEqual(len(Stub.seen), 2)

    def test_a_200_stream_keeps_its_rule_without_a_final_reason(self):
        # Mutation round 3 of #1830 (the 200 exemption): the final-reason
        # check binds only a 202 stream; a 200 stream whose second answer
        # names no finish_reason is accepted by the probe as before this PR.
        # Residual, out of scope here: the gateway refuses that stream
        # (_Stream.answer), so the probe stays more lenient than it on 200.
        result = probe.probe(self.upstream('/stream-unfinished-200'))
        self.assertEqual((result['status'], result.get('errorClass'), result['httpStatus']),
                         ('reachable', None, 200))
        self.assertEqual(len(Stub.seen), 2)

    def test_a_202_stream_must_be_one_assistant_choice_as_the_gateway_reads_it(self):
        # Review of #1830: the gateway refuses these chunks (_Stream.chunk);
        # the probe refuses them on 202. A usage-only event (no choices)
        # passes, as in every other stream here.
        for kind in ('user', 'index', 'two'):
            with self.subTest(kind=kind, status=202):
                Stub.seen = []
                result = probe.probe(self.upstream('/stream-%s-202' % kind))
                self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                                 ('unavailable', 'invalid-response', 202))
                self.assertEqual(result['message'], probe.SHAPE_202_STREAM)
                self.assertEqual(len(Stub.seen), 2)
            with self.subTest(kind=kind, status=200):
                # Residual: a 200 stream keeps the earlier, lenient reading
                # (two choices whose calls share index 0 assemble one name
                # that is not read_file, as before).
                result = probe.probe(self.upstream('/stream-%s-200' % kind))
                expected = ('unavailable', 'tool-calls-unsupported') if kind == 'two' else ('reachable', None)
                self.assertEqual((result['status'], result.get('errorClass'), result['httpStatus']), expected + (200,))

    def test_a_refused_status_is_decided_before_its_body_is_read(self):
        # LOW-3 of the #1830 audit: the slow body arrives 2 s after the
        # status line; a refusal from the status line never waits for it.
        started = time.monotonic()
        result = probe.probe(self.upstream('/slow-body-206'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'http-status', 206))
        self.assertLess(time.monotonic() - started, 1.5)

    def test_the_probe_accepts_exactly_the_gateways_statuses(self):
        self.assertEqual(probe.upstream_policy.COMPLETION_STATUSES, frozenset((200, 202)))

    def test_direct_answers_sends_the_chat_template_kwargs(self):
        result = probe.probe(dict(self.upstream(), directAnswers=True))
        self.assertEqual(result['status'], 'reachable')
        self.assertEqual(Stub.seen[1]['body']['chat_template_kwargs'], {'enable_thinking': False})

    def test_a_non_sse_answer_is_read_as_buffered_json_like_the_gateway(self):
        # A server that ignored stream still proposes the call in its JSON
        # body; the gateway reads it the same way.
        result = probe.probe(self.upstream('/whole-answer-tool'))
        self.assertEqual((result['status'], result['httpStatus']), ('reachable', 200))
        self.assertTrue(Stub.seen[1]['body']['stream'])
        result = probe.probe(self.upstream('/whole-answer'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'tool-calls-unsupported', 200))
        self.assertIn('no tool call', result['message'])

    def test_a_400_naming_stream_is_streaming_unsupported(self):
        result = probe.probe(self.upstream('/reject-stream'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'streaming-unsupported', 400))
        self.assertIn('stream_options', result['message'])

    def test_a_400_naming_max_tokens_is_parameter_unsupported(self):
        result = probe.probe(self.upstream('/reject-max-tokens'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'parameter-unsupported', 400))
        self.assertIn('max_completion_tokens', result['message'])
        # The model refused the first request's max_tokens already: the class
        # is reported even though the streamed request never ran.
        self.assertEqual(len(Stub.seen), 1)

    def test_a_400_requiring_auto_tool_choice_is_tool_calls_unsupported(self):
        result = probe.probe(self.upstream('/no-tool-choice'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'tool-calls-unsupported', 400))
        self.assertIn('enable-auto-tool-choice', result['message'])
        # The bare latency request carries no tools and passed first.
        self.assertEqual(len(Stub.seen), 2)

    def test_a_400_naming_neither_is_a_plain_http_status(self):
        result = probe.probe(self.upstream('/reject-shape'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'http-status', 400))
        self.assertIn('model name', result['message'])

    def test_a_stream_without_a_read_file_call_is_tool_calls_unsupported(self):
        result = probe.probe(self.upstream('/no-tool-call'))
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'tool-calls-unsupported', 200))
        self.assertIn('no tool call', result['message'])
        result = probe.probe(self.upstream('/other-tool'))
        self.assertEqual(result['errorClass'], 'tool-calls-unsupported')
        self.assertIn('list_files', result['message'])
        self.assertIn('read_file', result['message'])

    def test_read_file_must_be_the_first_call_as_the_benchmark_requires(self):
        result = probe.probe(self.upstream('/wrong-first'))
        self.assertEqual(result['errorClass'], 'tool-calls-unsupported')
        self.assertIn('list_files', result['message'])
        self.assertIn('read_file', result['message'])

    def test_an_event_split_across_data_lines_is_one_event(self):
        self.assertEqual(probe.probe(self.upstream('/split-data'))['status'], 'reachable')

    def test_a_stream_past_the_body_limit_is_still_read(self):
        self.assertEqual(probe.probe(self.upstream('/big-stream'))['status'], 'reachable')

    def test_an_in_stream_error_is_invalid_with_the_sanitized_message(self):
        result = probe.probe(self.upstream('/stream-error'), CREDENTIAL)
        self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'invalid-response'))
        self.assertIn('overloaded', result['message'])
        self.assertNotIn(CREDENTIAL, json.dumps(result))

    def test_a_malformed_stream_event_is_an_invalid_response(self):
        result = probe.probe(self.upstream('/bad-chunk'))
        self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'invalid-response'))
        self.assertIn('chat.completion.chunk', result['message'])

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
        Stub.drip_done.clear()
        Stub.drip_finished.clear()
        self.addCleanup(Stub.drip_done.set)
        started = time.monotonic()
        result = probe.probe(self.upstream('/drip'), seconds=1)
        self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'timeout'))
        self.assertLess(time.monotonic() - started, 3)
        # The handler thread stops with the test (#1708).
        Stub.drip_done.set()
        self.assertTrue(Stub.drip_finished.wait(5))

    def test_a_refused_connection(self):
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            port = listener.getsockname()[1]
        result = probe.probe(dict(UPSTREAM, url='http://127.0.0.1:%d/v1/chat/completions' % port), seconds=5)
        self.assertEqual(result, {'status': 'unavailable', 'errorClass': 'connection-refused',
                                  'seconds': result['seconds']})

    def test_a_redirect_is_refused_and_never_followed(self):
        result = probe.probe(self.upstream('/redirect'), CREDENTIAL)
        self.assertEqual((result['status'], result['errorClass'], result['httpStatus']),
                         ('unavailable', 'http-status', 302))
        self.assertEqual([s['path'] for s in Stub.seen], ['/redirect/v1/chat/completions'])

    def test_proxy_environment_is_ignored(self):
        with socket.socket() as closed:
            closed.bind(('127.0.0.1', 0))
            dead = 'http://127.0.0.1:%d' % closed.getsockname()[1]
        with patch.dict('os.environ', {'HTTP_PROXY': dead, 'http_proxy': dead, 'HTTPS_PROXY': dead,
                                       'https_proxy': dead, 'NO_PROXY': '', 'no_proxy': ''}):
            self.assertEqual(probe.probe(self.upstream())['status'], 'reachable')
        self.assertEqual(len(Stub.seen), 2)

    def test_an_unexpected_error_is_an_invalid_response_not_a_timeout(self):
        class Broken:
            def open(self, *args, **kwargs):
                raise RuntimeError('unexpected')
        started = time.monotonic()
        result = probe.probe(self.upstream(), opener=Broken(), seconds=5)
        self.assertEqual(result['errorClass'], 'invalid-response')
        self.assertLess(time.monotonic() - started, 2)

    def test_safe_target_admits_only_the_reviewed_endpoint_forms(self):
        for url in ('http://10.89.0.1:18090/v1/chat/completions', 'https://models.example.com/v1/chat/completions',
                    'https://models.example.com:443/v1/chat/completions'):
            self.assertTrue(probe.safe_target(url), url)
        for url in ('http://8.8.8.8:80/v1/chat/completions', 'http://models.example.com:80/v1/chat/completions',
                    'http://10.89.0.1/v1/chat/completions', 'https://1.2.3.4/v1/chat/completions',
                    'https://models.example.com:8443/v1/chat/completions', 'https://u:p@models.example.com/v1/chat/completions',
                    'https://models.example.com/v1/chat/completions?x=1', 'http://10.89.0.1:18090/other',
                    'ftp://10.89.0.1:21/v1/chat/completions', None):
            self.assertFalse(probe.safe_target(url), url)

    def test_sanitize_redacts_token_like_words_and_bounds_the_line(self):
        # The header name's value and the scheme's token are both cut.
        self.assertEqual(probe.sanitize('Authorization: Bearer abc.def key-0123456789abcdef'),
                         'Authorization: [redacted] [redacted] [redacted]')
        # Synthetic fixtures built from parts so no secret detector matches
        # this source (.gitleaksignore lists the first commit's literals).
        jwt = '.'.join(('ey' + 'JhbGciOiJIUzI1NiJ9', 'ey' + 'JzdWIiOiIxMjM0NTY3ODkwIn0', 'dozjgNryP4J3jVmNHl0w5N'))
        stripe = 'sk' + '_live_' + '51Habcdefghijklmnop'
        groq = 'gsk' + '_abcdefghijklmnopqrstu'
        google = 'AI' + 'zaSyA1234567890abcdefghijklmnopq'
        cases = {
            'token ' + jwt + ' rejected': 'token [redacted] rejected',
            'GET /v1?api_key=abcd1234efgh&model=x': 'GET /v1?api_key=[redacted]&model=x',
            'bad key ' + stripe: 'bad key [redacted]',
            'groq ' + groq + ' failed': 'groq [redacted] failed',
            'google ' + google + ' invalid': 'google [redacted] invalid',
            'upstream https://user:hunter2@models.example.com/v1 down': 'upstream https://[redacted]@models.example.com/v1 down',
            'password=hunter2 secret: s3cr3t token="abc123"': 'password=[redacted] secret: [redacted] token="[redacted]"',
            'the token expired; key rotation failed': 'the token expired; key rotation failed',
            'authorization=Basic dXNlcjpwYXNz': 'authorization=[redacted] [redacted]',
            'model claude-sonnet retired': 'model claude-sonnet retired',
            # A provider echoing a masked prefix of the presented key.
            'Incorrect API key provided: team-fak***abcd. See the docs.': 'Incorrect API key provided: [redacted]. See the docs.',
            'Incorrect API key provided sk-pr****abcd': 'Incorrect API key provided [redacted]',
            # No echo: the sentence ends after "provided".
            'Invalid API key provided.': 'Invalid API key provided.',
            'Invalid API key provided. Check the key.': 'Invalid API key provided. Check the key.',
        }
        for text, expected in cases.items():
            with self.subTest(text=text):
                self.assertEqual(probe.sanitize(text), expected)
        self.assertEqual(len(probe.sanitize('x' * 500)), probe.MESSAGE_LIMIT)
        self.assertEqual(probe.sanitize(None), '')

    def test_a_partial_echo_of_the_presented_credential_is_redacted(self):
        # Dummy credentials only. A provider that masks the middle of the key
        # still echoes its start or its end: any word holding 4 or more of its
        # first or last characters is redacted, wherever it appears.
        key = 'dummy1234' + 'WXYZ' + '5678abcd'
        cases = {
            'The API key dummy1234abcd is invalid': 'The API key [redacted] is invalid',
            "API key 'dummy12...cd' is not valid": "API key '[redacted]' is not valid",
            'token dummy1234... expired': 'token [redacted] expired',
            'key ending in ...5678abcd.': 'key ending in [redacted].',
            'last four: abcd': 'last four: [redacted]',
            'first four (dumm) only': 'first four ([redacted]) only',
            '{"error": "bad key dummy1***", "hint": "x-key=...abcd"}': '{"error": "bad key [redacted]", "hint": "[redacted]"}',
            'prefixdummy1234WXYZ5678abcdsuffix rejected': '[redacted] rejected',
            # Three characters or a middle fragment: no echo by this rule.
            'dum and bcd and WXYZ stay': 'dum and bcd and WXYZ stay',
        }
        for text, expected in cases.items():
            with self.subTest(text=text):
                self.assertEqual(probe.sanitize(text, key), expected)
        # The issue's shapes, each with its own dummy credential.
        self.assertEqual(probe.sanitize("API key 'tm-ab12...yz' is not valid", 'tm-ab12' + 'dummydummy' + 'yz'),
                         "API key '[redacted]' is not valid")
        self.assertEqual(probe.sanitize('token tm_dummy_ABCD... expired', 'tm_dummy_ABCD' + 'EFGH0000'),
                         'token [redacted] expired')
        # A final period that belongs to the credential is redacted with it.
        self.assertEqual(probe.sanitize('bad key dummy.key.', 'dummy.key.'), 'bad key [redacted]')
        # A credential shorter than the fragment is still redacted whole.
        self.assertEqual(probe.sanitize('bad key abc!', 'abc!'), 'bad key [redacted]')
        self.assertEqual(probe.sanitize('no credential here', ''), 'no credential here')

    def test_a_partial_echo_never_reaches_the_probe_result(self):
        key = 'dummy-echo-0000-' + 'ffffzzzz'
        body = json.dumps({'error': {'message': 'Incorrect API key provided: dumm****zzzz. The key dummy-echo... '
                                                'ending ffffzzzz is invalid.'}})
        message = probe.upstream_message(body.encode(), key)
        self.assertEqual(message, 'Incorrect API key provided: [redacted]. The key [redacted] ending [redacted] is invalid.')
        for fragment in ('dumm', 'zzzz', 'ffff'):
            self.assertNotIn(fragment, message)


def gateway_values(credential_secret=''):
    return {'adapter': 'openai', 'upstream': dict({k: UPSTREAM[k] for k in ('url', 'model', 'cidr', 'port', 'seconds',
                                                                           'directAnswers')},
                                                  credentialSecret=credential_secret)}


# The retry tests' scale (#1696): a 3 s window, attempts ending 1.5 s before
# it while room remains, retries only with 0.5 s left after their wait.
RETRY_SCALE = {'PROBE_ATTEMPT_RESERVE_SECONDS': 1.5, 'PROBE_ATTEMPT_MIN_SECONDS': 0.5,
               'PROBE_BACKOFF_SECONDS': (0.1, 0.2)}
WINDOW = 3
# Thread start and join overhead allowed over the window.
SLACK = 0.6


@contextlib.contextmanager
def retry_scale(**overrides):
    with contextlib.ExitStack() as stack:
        for name, value in dict(RETRY_SCALE, **overrides).items():
            stack.enter_context(patch.object(probe, name, value))
        yield


class ProbeRetryTests(unittest.TestCase):
    """The bounded retry of a probe that times out or loses its connection,
    inside the probe window (#1696), against a local fake upstream."""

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
        Stub.counts = {}

    def timed(self, prefix, window=WINDOW, **overrides):
        upstream = dict(UPSTREAM, url=self.base + prefix + '/v1/chat/completions')
        with retry_scale(**overrides):
            started = time.monotonic()
            result = probe.probe(upstream, seconds=window)
            elapsed = time.monotonic() - started
        self.assertLessEqual(elapsed, window + SLACK, 'the probe outlived its window')
        return result, elapsed

    def outcomes(self, result):
        return [attempt['outcome'] for attempt in result.get('attempts', ())]

    def test_a_timeout_then_a_200_within_the_window_passes(self):
        result, _ = self.timed('/hang-once-2.5')
        self.assertEqual(result['status'], 'reachable')
        self.assertEqual(self.outcomes(result), ['timeout', 'reachable'])
        first, second = result['attempts']
        self.assertAlmostEqual(first['seconds'], 1.5, delta=0.4)
        self.assertEqual(result['seconds'], second['seconds'])
        # The hung latency request, then the full probe again: both requests.
        self.assertEqual([bool(s['body'].get('stream')) for s in Stub.seen], [False, False, True])

    def test_an_abandoned_attempt_sends_no_further_request(self):
        # The first latency request answers at 2.0 s, after its attempt was
        # abandoned at 1.5 s and the retry passed: no streamed request follows.
        result, elapsed = self.timed('/hang-once-2.0')
        self.assertEqual(self.outcomes(result), ['timeout', 'reachable'])
        time.sleep(max(2.6 - elapsed, 0))
        self.assertEqual([bool(s['body'].get('stream')) for s in Stub.seen], [False, False, True])

    def test_a_persistent_timeout_refuses_with_every_attempt_named(self):
        result, elapsed = self.timed('/slow')
        self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'timeout'))
        self.assertEqual(self.outcomes(result), ['timeout', 'timeout'])
        self.assertGreaterEqual(elapsed, WINDOW - SLACK, 'the last attempt ends at the window')
        line = probe.describe(result)
        self.assertRegex(line, r'^timeout \(2 attempts: timeout \d+\.\d s, timeout \d+\.\d s\)$')
        with self.assertRaisesRegex(ValueError, r'model-upstream-unavailable\): timeout \(2 attempts: timeout '):
            with retry_scale():
                probe.preflight({'adapter': 'openai', 'upstream': dict(UPSTREAM, url=self.base + '/slow/v1/chat/completions')},
                                None, False, None,
                                probe_fn=lambda upstream, credential: probe.probe(upstream, credential, WINDOW))

    def test_a_slow_200_just_inside_an_attempt_passes_at_once(self):
        result, _ = self.timed('/delay-0.8')
        self.assertEqual(result['status'], 'reachable')
        self.assertNotIn('attempts', result)
        self.assertEqual(len(Stub.seen), 2)

    def test_an_upstream_silent_past_each_attempt_budget_refuses_within_the_window(self):
        # No status line within an attempt's budget (1.5 s, then the final
        # ~1.4 s): only this silence is cut and attempted again.
        result, _ = self.timed('/delay-2.2')
        self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'timeout'))
        self.assertEqual(self.outcomes(result), ['timeout', 'timeout'])

    def test_a_200_inside_the_budget_finishing_after_it_passes_without_a_retry(self):
        # The streamed 200 starts at once and ends at 2.2 s, past the 1.5 s
        # budget but inside the 3 s window: a slow but healthy model.
        result, _ = self.timed('/slow-stream-2.2')
        self.assertEqual((result['status'], result['httpStatus']), ('reachable', 200))
        self.assertNotIn('attempts', result)
        self.assertEqual(len(Stub.seen), 2)

    def test_a_second_request_slower_than_the_budget_passes_once_the_first_answered(self):
        # The latency request answered: the attempt keeps the window while
        # the streamed request sends nothing for 2.2 s.
        result, _ = self.timed('/silent-stream-2.2')
        self.assertEqual(result['status'], 'reachable')
        self.assertNotIn('attempts', result)
        self.assertEqual(len(Stub.seen), 2)

    def test_an_answering_upstream_past_the_window_refuses_without_a_retry(self):
        result, elapsed = self.timed('/slow-stream-3.5')
        self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'timeout'))
        self.assertNotIn('attempts', result)
        self.assertEqual(len(Stub.seen), 2)
        self.assertGreaterEqual(elapsed, WINDOW - SLACK)

    def test_a_short_window_is_one_attempt_with_the_whole_window(self):
        # Reserving room for a retry would leave under the minimum: one attempt.
        result, _ = self.timed('/delay-1.3', window=2, PROBE_ATTEMPT_RESERVE_SECONDS=10)
        self.assertEqual(result['status'], 'reachable')
        self.assertNotIn('attempts', result)
        result, elapsed = self.timed('/delay-2.5', window=2, PROBE_ATTEMPT_RESERVE_SECONDS=10)
        self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'timeout'))
        self.assertNotIn('attempts', result)
        self.assertGreaterEqual(elapsed, 2 - SLACK)

    def test_a_lost_connection_is_attempted_up_to_the_bound(self):
        result, elapsed = self.timed('/reset')
        self.assertEqual((result['status'], result['errorClass']), ('unavailable', 'connection-failed'))
        self.assertEqual(self.outcomes(result), ['connection-failed'] * probe.PROBE_ATTEMPTS)
        # Fast failures: the elapsed time is the two backoffs (0.1 s, 0.2 s).
        self.assertGreaterEqual(elapsed, 0.29)
        self.assertEqual(len(Stub.seen), probe.PROBE_ATTEMPTS)
        result, _ = self.timed('/reset-once')
        self.assertEqual(result['status'], 'reachable')
        self.assertEqual(self.outcomes(result), ['connection-failed', 'reachable'])

    def test_no_retry_starts_without_the_minimum_left_after_its_wait(self):
        # A 2.8 s backoff after a fast failure leaves under 0.5 s of 3 s.
        result, elapsed = self.timed('/reset', PROBE_BACKOFF_SECONDS=(2.8,))
        self.assertEqual(self.outcomes(result), [])
        self.assertEqual((result['errorClass'], len(Stub.seen)), ('connection-failed', 1))
        self.assertLess(elapsed, 1)

    def test_a_window_of_exactly_the_reserve_and_the_minimum_keeps_its_retry(self):
        # 2 s = 1.5 s reserve + 0.5 s minimum: a first attempt of 0.5 s, then
        # the rest of the window.
        result, _ = self.timed('/slow', window=2)
        self.assertEqual(self.outcomes(result), ['timeout', 'timeout'])
        self.assertAlmostEqual(result['attempts'][0]['seconds'], 0.5, delta=0.4)

    def test_a_backoff_that_overruns_starts_no_attempt_under_the_minimum(self):
        real = time.sleep

        def overrun(seconds):
            real(seconds + 2.6)  # planned 0.1 s, about 0.3 s of the window left after it
        with patch.object(probe.time, 'sleep', side_effect=overrun):
            result, _ = self.timed('/reset')
        self.assertEqual((result['errorClass'], len(Stub.seen)), ('connection-failed', 1))
        self.assertNotIn('attempts', result)

    def test_a_transient_status_whose_body_is_slow_keeps_the_window(self):
        # The 503 arrives at once and its body after the attempt's 1.5 s: the
        # attempt is watched on, and the transient refusal is the result, not
        # a timeout followed by a second attempt.
        result, _ = self.timed('/slow-body-503')
        self.assertEqual((result['errorClass'], result['httpStatus']), ('http-status', 503))
        self.assertNotIn('attempts', result)
        self.assertEqual(len(Stub.seen), 1)

    def test_a_refusal_whose_body_is_slow_is_reported_as_itself(self):
        # A 401 at once, its body after the attempt's 1.5 s: the known refusal
        # is the result, never a timeout followed by a second credentialed
        # request.
        result, _ = self.timed('/slow-body-401')
        self.assertEqual((result['errorClass'], result['httpStatus']), ('http-status', 401))
        self.assertNotIn('attempts', result)
        self.assertEqual(len(Stub.seen), 1)

    def test_every_other_class_refuses_at_once(self):
        result, _ = self.timed('/reject-shape')
        self.assertEqual((result['errorClass'], result['httpStatus']), ('http-status', 400))
        self.assertNotIn('attempts', result)
        self.assertEqual(len(Stub.seen), 2)
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            port = listener.getsockname()[1]
        with retry_scale():
            result = probe.probe(dict(UPSTREAM, url='http://127.0.0.1:%d/v1/chat/completions' % port),
                                 seconds=WINDOW)
        self.assertEqual(result, {'status': 'unavailable', 'errorClass': 'connection-refused',
                                  'seconds': result['seconds']})


class PreflightTests(unittest.TestCase):
    def test_an_unavailable_upstream_is_refused_with_the_named_reason(self):
        result = {'status': 'unavailable', 'errorClass': 'http-status', 'httpStatus': 502, 'message': 'model retired'}
        with self.assertRaisesRegex(ValueError, r'model-upstream-unavailable\): http-status: HTTP 502: model retired.*'
                                    r'--skip-model-probe \(OpenShift: install\.skipModelProbe\) when'):
            probe.preflight(gateway_values(), None, False, None, probe_fn=lambda upstream, credential: result)

    def test_a_refusal_names_the_likely_cause_for_a_team_endpoint(self):
        cases = (({'errorClass': 'http-status', 'httpStatus': 401},
                  '--model-credential-file (OpenShift: install.modelCredentialFile) with one bearer token'),
                 ({'errorClass': 'http-status', 'httpStatus': 403}, 'not allowed this model'),
                 ({'errorClass': 'http-status', 'httpStatus': 404}, 'model name or the endpoint path'),
                 ({'errorClass': 'http-status', 'httpStatus': 400}, 'refused the request shape'),
                 ({'errorClass': 'http-status', 'httpStatus': 413}, 'maxRequestBytes'),
                 ({'errorClass': 'http-status', 'httpStatus': 429}, 'rate limiting or out of quota'),
                 ({'errorClass': 'http-status', 'httpStatus': 503}, 'failed or is unavailable'),
                 ({'errorClass': 'tls'}, 'public CA'),
                 ({'errorClass': 'name-resolution'}, '--skip-model-probe (OpenShift: install.skipModelProbe)'),
                 ({'errorClass': 'timeout'}, 'probe window'),
                 ({'errorClass': 'connection-refused'}, 'nothing listens'),
                 ({'errorClass': 'invalid-response'}, 'choices list'),
                 ({'errorClass': 'streaming-unsupported'}, 'stream_options.include_usage'),
                 ({'errorClass': 'tool-calls-unsupported'}, 'enable tool calling'),
                 ({'errorClass': 'parameter-unsupported'}, 'accepts max_tokens'))
        for result, cause in cases:
            with self.subTest(result=result):
                with self.assertRaises(ValueError) as refused:
                    probe.preflight(gateway_values(), None, False, None,
                                    probe_fn=lambda u, c: dict(result, status='unavailable'))
                self.assertRegex(str(refused.exception), r'; likely cause: [^;]*' + re.escape(cause))
                self.assertIn(probe.GUIDE, str(refused.exception))
        self.assertIsNone(probe.hint({'errorClass': 'http-status', 'httpStatus': 418}))
        self.assertIsNone(probe.hint({'errorClass': 'connection-failed'}))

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
        self.assertIn('--model-credential-file (OpenShift: install.modelCredentialFile)', probe.credential_warning(report))

    def test_the_operator_credential_file_is_read_and_sent(self):
        sent = []
        probe.preflight(gateway_values('ai-sdlc-model-upstream-credential'), Path('/operator/token'), False,
                        lambda path: CREDENTIAL, probe_fn=lambda u, c: sent.append(c) or {'status': 'reachable'})
        self.assertEqual(sent, [CREDENTIAL])

    def test_the_plan_report_sends_nothing(self):
        self.assertEqual(probe.plan_report(gateway_values(), False),
                         {'url': UPSTREAM['url'], 'model': 'claude-sonnet', 'probe': 'before-chart', 'seconds': 30,
                          'attempts': 3})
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

    def run_main(self, command, *extra, probe_result=None, bridge_up=True, network=''):
        def run(args, **kwargs):
            self.calls.append([str(a) for a in args])
            return subprocess.CompletedProcess(args, 0, network if 'network' in args else '', '')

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
                patch.object(install_model_bridge, 'address_present', return_value=bridge_up), \
                patch.object(install.shutil, 'which', side_effect=lambda name: '/usr/bin/' + name), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            result = install.main([command, '--profile', 'candidate', '--model-upstream', str(self.upstream), *extra])
        return result, stdout.getvalue(), stderr.getvalue()

    def test_plan_reports_the_probe_without_any_request(self):
        result, stdout, _ = self.run_main('plan')
        self.assertEqual(result, 0)
        self.assertEqual(json.loads(stdout)['modelUpstream'],
                         {'url': UPSTREAM['url'], 'model': 'claude-sonnet', 'probe': 'before-chart', 'seconds': 30,
                          'attempts': 3})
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

    def test_a_down_kind_bridge_is_named_before_the_probe_and_any_cluster_effect(self):
        network = json.dumps([{'name': 'kind', 'subnets': [{'subnet': '10.89.0.0/24', 'gateway': '10.89.0.1'}]}])
        with self.assertRaisesRegex(ValueError, r'model-bridge-network-down\).*ai-sdlc-bridge-keeper'):
            self.run_main('local', '--provider', 'podman', probe_result={'status': 'reachable'}, bridge_up=False,
                          network=network)
        self.assertIn(['podman', 'network', 'inspect', 'kind'], self.calls)
        self.assertFalse([c for c in self.calls if c[0] in ('kind', 'kubectl') or c[1:2] in (['info'], ['run'])])
        # --skip-model-probe skips this host-side check too.
        self.calls.clear()
        with self.assertRaisesRegex(ValueError, 'stop after the checks'), \
                patch.object(install_model_bridge, 'require_bridge', side_effect=AssertionError('checked')), \
                patch.object(install, 'host_prerequisites', side_effect=ValueError('stop after the checks')):
            self.run_main('local', '--provider', 'podman', '--skip-model-probe', bridge_up=False, network=network)

    def test_bridge_config_needs_local_with_a_model_upstream(self):
        with patch.object(install, 'tools') as tools:
            for argv in (['local', '--profile', 'candidate', '--bridge-config', '/x.json'],
                         ['plan', '--profile', 'candidate', '--model-upstream', str(self.upstream),
                          '--bridge-config', '/x.json']):
                with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, '--bridge-config requires'):
                    install.main(argv)
            tools.assert_not_called()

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


def stamped_pod(name, message, finished, ready=False, started=None, key='lastState', began='auto'):
    pod = gateway_pod(name, ready=ready, message=None, waiting=None if ready else 'CrashLoopBackOff')
    status = pod['status']['containerStatuses'][1]
    status[key] = {'terminated': {'reason': 'Error', 'exitCode': 1, 'message': message, 'finishedAt': finished,
                                  'startedAt': finished if began == 'auto' else began}}
    if ready:
        status['state'] = {'running': {'startedAt': started}}
    return pod


class CliRetryTests(unittest.TestCase):
    """The bounded probe retry (#1696) at the installer's entry point:
    install.main(['local', ...]) with the real probe, every host command
    stubbed, and the reviewed upstream's requests sent to a local fake
    upstream."""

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
        Stub.counts = {}
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.upstream = self.root / 'upstream.json'
        self.upstream.write_text(json.dumps(UPSTREAM))
        self.trace = []

    def run_local(self, prefix):
        real = probe._opener()
        base, trace = self.base, self.trace

        class FakeUpstream:
            """The reviewed URL's requests, sent to the fake upstream."""
            def open(self, request, timeout):
                trace.append(('request', request.full_url))
                request.full_url = base + prefix + '/v1/chat/completions'
                return real.open(request, timeout=timeout)

        def run(args, **kwargs):
            trace.append(('run', [str(a) for a in args]))
            return subprocess.CompletedProcess(args, 0, '', '')

        def gate(*args, **kwargs):
            trace.append(('rotation-gate',))
            raise ValueError('stop after the probe')
        stdout, stderr = io.StringIO(), io.StringIO()
        with retry_scale(PROBE_SECONDS=WINDOW), \
                patch.dict('os.environ', {'XDG_STATE_HOME': str(self.root / 'state')}), \
                patch.object(install, 'tools', return_value={'helm': 'helm', 'kind': 'kind', 'kubectl': 'kubectl'}), \
                patch.object(install, 'run', side_effect=run), \
                patch.object(install.host_resources, 'observe', return_value={'cpus': 16, 'memTotalMiB': 65536,
                                                                              'memAvailableMiB': 60000, 'disk': {}}), \
                patch.object(probe, '_opener', return_value=FakeUpstream()), \
                patch.object(install_model_bridge, 'address_present', return_value=True), \
                patch.object(install.shutil, 'which', side_effect=lambda name: '/usr/bin/' + name), \
                patch('install_repository_rotate.local_gate', side_effect=gate), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            started = time.monotonic()
            try:
                install.main(['local', '--profile', 'candidate', '--model-upstream', str(self.upstream)])
                error = None
            except ValueError as raised:
                error = str(raised)
            elapsed = time.monotonic() - started
        return error, stderr.getvalue(), elapsed

    def effects(self):
        """The trace with the offline chart renders (helm template) left out."""
        return [e for e in self.trace if not (e[0] == 'run' and e[1][:2] == ['helm', 'template'])]

    def probes(self, stderr):
        return [json.loads(line)['modelUpstreamProbe'] for line in stderr.splitlines()
                if line.startswith('{"modelUpstreamProbe"')]

    def test_a_persistent_timeout_refuses_before_any_effect_with_every_attempt(self):
        error, stderr, elapsed = self.run_local('/slow')
        self.assertRegex(error, r'^Model upstream unavailable \(model-upstream-unavailable\): timeout '
                                r'\(2 attempts: timeout \d+\.\d s, timeout \d+\.\d s\);')
        # The complete ordered trace: the two hung latency requests to the
        # reviewed URL, and nothing after them: no container runtime, kind,
        # kubectl or Helm effect, no rotation gate, no state directory.
        self.assertEqual(self.effects(), [('request', UPSTREAM['url'])] * 2)
        self.assertTrue(any(e[0] == 'run' for e in self.trace), 'the chart render ran before the probe')
        self.assertFalse((self.root / 'state').exists())
        self.assertEqual(self.probes(stderr), [])
        self.assertLess(elapsed, WINDOW + 2)

    def test_a_timeout_then_a_200_passes_and_records_each_attempt(self):
        error, stderr, _ = self.run_local('/hang-once-2.5')
        self.assertEqual(error, 'stop after the probe')
        self.assertEqual(self.effects(), [('request', UPSTREAM['url'])] * 3 + [('rotation-gate',)])
        [report] = self.probes(stderr)
        self.assertEqual(report['result'], 'reachable')
        self.assertEqual([a['outcome'] for a in report['attempts']], ['timeout', 'reachable'])
        self.assertEqual(report['seconds'], report['attempts'][-1]['seconds'])

    def test_a_200_at_once_records_no_attempt_list(self):
        error, stderr, _ = self.run_local('')
        self.assertEqual(error, 'stop after the probe')
        self.assertEqual(self.effects(), [('request', UPSTREAM['url'])] * 2 + [('rotation-gate',)])
        [report] = self.probes(stderr)
        self.assertEqual((report['result'], report['httpStatus']), ('reachable', 200))
        self.assertNotIn('attempts', report)


class FailFastTests(unittest.TestCase):
    SINCE = 1765292400.0   # 2025-12-09T15:00:00Z

    def test_an_instance_started_before_the_wait_never_stops_it(self):
        # The rerun after the fix: an old pod started its benchmark against the
        # pre-fix upstream before Helm ran and fails after the wait started.
        old = stamped_pod('a', NEW_MESSAGE, '2025-12-09T15:00:40Z', began='2025-12-09T14:59:50Z')
        self.assertEqual(probe.fresh_unavailable([old], self.SINCE), [])
        no_start = stamped_pod('a', NEW_MESSAGE, '2025-12-09T15:00:40Z', began=None)
        self.assertEqual(probe.fresh_unavailable([no_start], self.SINCE), [])
        new = stamped_pod('a', NEW_MESSAGE, '2025-12-09T15:00:40Z', began='2025-12-09T15:00:02Z')
        self.assertEqual(probe.fresh_unavailable([new], self.SINCE), ['a'])

    def test_the_wait_start_is_compared_with_full_precision(self):
        # A termination in the same second before the wait started never counts.
        self.assertEqual(probe.fresh_unavailable([stamped_pod('a', NEW_MESSAGE, '2025-12-09T15:00:00Z')],
                                                 self.SINCE + 0.9), [])
        self.assertEqual(probe.fresh_unavailable([stamped_pod('a', NEW_MESSAGE, '2025-12-09T15:00:01Z')],
                                                 self.SINCE + 0.9), ['a'])

    def test_only_a_fresh_unavailable_termination_of_an_unready_gateway_counts(self):
        fresh, stale = '2025-12-09T15:00:05Z', '2025-12-09T14:59:00Z'
        self.assertEqual(probe.fresh_unavailable([stamped_pod('a', NEW_MESSAGE, fresh)], self.SINCE), ['a'])
        self.assertEqual(probe.fresh_unavailable([stamped_pod('a', NEW_MESSAGE, fresh, key='state')], self.SINCE),
                         ['a'])
        for pod in (stamped_pod('a', NEW_MESSAGE, stale),                       # an earlier rollout's pod
                    stamped_pod('a', 'model-benchmark-failed: too slow', fresh),  # another reason
                    stamped_pod('a', NEW_MESSAGE, fresh, ready=True, started='2025-12-09T15:00:09Z'),
                    stamped_pod('a', NEW_MESSAGE, None),
                    gateway_pod('a', message=NEW_MESSAGE)):                     # no timestamp
            with self.subTest(pod=pod['status']['containerStatuses'][1]):
                self.assertEqual(probe.fresh_unavailable([pod], self.SINCE), [])

    def test_a_ready_gateway_started_after_its_exit_is_recovered(self):
        [state] = probe.gateway_states([stamped_pod('a', NEW_MESSAGE, '2025-12-09T15:00:05Z', ready=True,
                                                    started='2025-12-09T15:00:09Z')])
        self.assertTrue(state['startedAfterExit'])
        [state] = probe.gateway_states([gateway_pod('a', ready=True, waiting=None, restarts=1, message=NEW_MESSAGE)])
        self.assertNotIn('startedAfterExit', state)

    def test_a_fresh_gateway_failure_interrupts_helm_and_reports_at_once(self):
        pods = [stamped_pod('ai-sdlc-worker-1', NEW_MESSAGE.replace('HTTP 502', 'HTTP 401'), '2025-12-09T15:00:30Z')]
        stopped, polls = [], []
        events = threading.Event()

        def run(args, **kwargs):
            polls.append(args)
            return subprocess.CompletedProcess(args, 0, json.dumps({'items': pods}), '')

        def stop(binary):
            stopped.append(binary)
            events.set()
        output = io.StringIO()
        with contextlib.redirect_stderr(output), \
                self.assertRaisesRegex(ValueError, r'Rollout failed \(model-upstream-unavailable\).*stopped waiting'):
            with install.gateway_fail_fast(['kubectl'], '/cache/helm', runner=run, interval=0.01,
                                           clock=lambda: self.SINCE, stop=stop):
                events.wait(5)
                raise subprocess.CalledProcessError(130, ['helm', 'upgrade'])
        self.assertEqual(stopped, ['/cache/helm'])
        self.assertTrue(all(p[:4] == ['kubectl', 'get', 'pods', '-n'] for p in polls))
        self.assertIn('Rollout stopped early: model gateway ai-sdlc-worker-1', output.getvalue())
        self.assertIn('upstream HTTP 401', output.getvalue())

    def test_without_a_fresh_failure_helm_errors_and_successes_pass_through(self):
        stale = [stamped_pod('w', NEW_MESSAGE, '2025-12-09T14:00:00Z')]
        with self.assertRaises(subprocess.CalledProcessError):
            with install.gateway_fail_fast(['kubectl'], 'helm', runner=lambda a, **k: subprocess.CompletedProcess(
                    a, 0, json.dumps({'items': stale}), ''), interval=0.01, clock=lambda: self.SINCE,
                    stop=lambda b: self.fail('stopped')):
                time.sleep(0.05)
                raise subprocess.CalledProcessError(1, ['helm'])
        # A quick success never polls.
        with install.gateway_fail_fast(['kubectl'], 'helm', runner=lambda a, **k: self.fail('polled'),
                                       stop=lambda b: self.fail('stopped')):
            pass

    def test_stop_helm_interrupts_only_its_own_child_then_kills_after_the_grace(self):
        signals = []
        alive = {4242}

        def children(binary):
            self.assertEqual(binary, '/cache/helm')
            return sorted(alive)

        def kill(pid, number):
            signals.append((pid, number))
            if number == install.signal.SIGINT:
                alive.discard(pid)
        self.assertEqual(install.stop_helm('/cache/helm', children=children, kill=kill, sleep=lambda s: None), [4242])
        self.assertEqual(signals, [(4242, install.signal.SIGINT)])
        signals.clear()
        alive.add(4243)
        stubborn = lambda pid, number: signals.append((pid, number))
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            install.stop_helm('/cache/helm', children=lambda b: [4243], kill=stubborn, sleep=lambda s: None, grace=3)
        self.assertEqual(signals, [(4243, install.signal.SIGINT), (4243, install.signal.SIGKILL)])
        self.assertIn('killed: the release may stay pending-upgrade', stderr.getvalue())
        self.assertIn(install.HELM_RECOVERY_DOCS, stderr.getvalue())

    def test_children_reads_this_process_children_from_proc(self):
        with tempfile.TemporaryDirectory() as directory:
            proc = Path(directory)
            for pid, parent, argv0 in ((10, os.getpid(), '/cache/helm'), (11, os.getpid() + 1, '/cache/helm'),
                                       (12, os.getpid(), '/usr/bin/kubectl')):
                (proc / str(pid)).mkdir()
                (proc / str(pid) / 'stat').write_text('%d (he lm) S %d 1 1' % (pid, parent))
                (proc / str(pid) / 'cmdline').write_bytes(argv0.encode() + b'\0upgrade\0')
            (proc / 'self').mkdir()
            self.assertEqual(install._children('/cache/helm', proc=proc), [10])


if __name__ == '__main__':
    unittest.main()
