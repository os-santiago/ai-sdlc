"""Model adapters, startup benchmark and gateway keep one loopback contract."""
import contextlib
import http.client
import io
import json
import os
import socket
import tempfile
import time
import threading
import unittest
import unittest.mock
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer, ThreadingHTTPServer

import codexcli_openai_wrapper as wrapper
import model_adapters as adapters
import model_benchmark
import model_gateway
import upstream_policy

TOOLS = [{"type": "function", "function": {"name": "read_file", "description": "Read a file",
          "parameters": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]}}}]
REQUEST = {"model": "codex-cli", "messages": [{"role": "user", "content": "Read README.md"}], "tools": TOOLS}
TOKEN = "t" * 40


class FakeUpstream(BaseHTTPRequestHandler):
    reply = None
    seen = []

    def log_message(self, *_):
        pass

    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        FakeUpstream.seen.append((self.path, {k.lower(): v for k, v in self.headers.items()}, json.loads(body)))
        status, payload, headers = FakeUpstream.reply(json.loads(body)) if callable(FakeUpstream.reply) else FakeUpstream.reply
        self.send_response(status)
        for key, value in headers.items():
            self.send_header(key, value)
        raw = payload if isinstance(payload, bytes) else json.dumps(payload).encode()
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)


def openai_reply(content="", calls=None, usage=None):
    body = {"choices": [{"index": 0, "message": {"role": "assistant", "content": content, "tool_calls": calls}}]}
    if usage:
        body["usage"] = usage
    return body


READ_CALL = [{"id": "x", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"README.md\"}"}}]


class UpstreamCase(unittest.TestCase):
    def setUp(self):
        self.server = HTTPServer(("127.0.0.1", 0), FakeUpstream)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.base = "http://127.0.0.1:%d" % self.server.server_address[1]
        FakeUpstream.seen = []

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()


class OpenAIAdapterTests(UpstreamCase):
    def adapter(self, credential=""):
        return adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "gemma-4-26b-a4b", 5, credential)

    def test_tool_call_is_normalized_and_upstream_sees_only_validated_input(self):
        FakeUpstream.reply = (200, openai_reply(calls=READ_CALL, usage={"prompt_tokens": 40, "completion_tokens": 9}), {})
        result = self.adapter().complete(REQUEST)
        self.assertEqual(result.message["tool_calls"][0]["function"], {"name": "read_file", "arguments": "{\"path\":\"README.md\"}"})
        self.assertEqual((result.prompt_tokens, result.completion_tokens, result.estimated), (40, 9, False))
        path, headers, sent = FakeUpstream.seen[0]
        self.assertEqual(set(sent), {"model", "messages", "max_tokens", "stream", "stream_options", "tools"})
        self.assertEqual((sent["stream"], sent["stream_options"]), (True, {"include_usage": True}))
        direct = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "gemma-4-26b-a4b", 5, "", True)
        direct.complete(REQUEST)
        self.assertEqual(FakeUpstream.seen[1][2]["chat_template_kwargs"], {"enable_thinking": False})
        self.assertNotIn("authorization", headers)

    def test_credential_is_sent_only_as_bearer_and_think_blocks_are_stripped(self):
        FakeUpstream.reply = (200, openai_reply(content="<think>plan</think>\nDone."), {})
        result = self.adapter("sk-test").complete(REQUEST)
        self.assertEqual(result.message["content"], "Done.")
        self.assertTrue(result.estimated)
        self.assertEqual(FakeUpstream.seen[0][1]["authorization"], "Bearer sk-test")

    def test_unknown_tool_bad_arguments_and_malformed_replies_are_rejected(self):
        for reply in (openai_reply(calls=[{"type": "function", "function": {"name": "run_shell", "arguments": "{}"}}]),
                      openai_reply(calls=[{"type": "function", "function": {"name": "read_file", "arguments": "[]"}}]),
                      {"choices": []}, {"choices": [{"message": {"role": "user", "content": "x"}}]},
                      openai_reply(content="x" * (65 * 1024)),
                      {"choices": [{"finish_reason": "length", "message": {"role": "assistant", "content": "par"}}]}):
            FakeUpstream.reply = (200, reply, {})
            with self.subTest(reply=str(reply)[:60]), self.assertRaises(ValueError):
                self.adapter().complete(REQUEST)

    def test_upstream_errors_redirects_and_oversize_fail_closed(self):
        FakeUpstream.reply = (500, {"error": "x"}, {})
        with self.assertRaises(RuntimeError):
            self.adapter().complete(REQUEST)
        FakeUpstream.reply = (302, b"", {"Location": "http://203.0.113.9/v1/chat/completions"})
        with self.assertRaises(RuntimeError):
            self.adapter().complete(REQUEST)
        self.assertEqual(len(FakeUpstream.seen), 2)
        FakeUpstream.reply = (200, b"x" * (adapters.MAX_RESPONSE_BYTES + 10), {})
        with self.assertRaises(ValueError):
            self.adapter().complete(REQUEST)

    def test_request_contract_and_parameters_are_validated_before_any_call(self):
        FakeUpstream.reply = (200, openai_reply(content="ok"), {})
        for bad in ({"model": "other", "messages": REQUEST["messages"]}, {"messages": []},
                    dict(REQUEST, unexpected=True), dict(REQUEST, temperature="hot"), dict(REQUEST, temperature=3),
                    dict(REQUEST, tool_choice="sometimes"),
                    dict(REQUEST, tool_choice={"type": "function", "function": {"name": "run_shell"}})):
            with self.subTest(bad=str(bad)[:80]), self.assertRaises(ValueError):
                self.adapter().complete(bad)
        self.assertEqual(FakeUpstream.seen, [])
        self.adapter().complete(dict(REQUEST, temperature=0, tool_choice={"type": "function", "function": {"name": "read_file"}}))
        self.assertEqual(FakeUpstream.seen[0][2]["temperature"], 0)


class DripUpstream(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        self.send_response(200)
        self.send_header("Content-Length", "40")
        self.end_headers()
        for _ in range(40):
            try:
                self.wfile.write(b" ")
                self.wfile.flush()
            except OSError:
                return
            time.sleep(0.2)


class HeaderDrip(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        for byte in b"HTTP/1.1 200 OK\r\nX-Slow: " + b"a" * 40:
            try:
                self.wfile.write(bytes([byte]))
                self.wfile.flush()
            except OSError:
                return
            time.sleep(0.2)


class DeadlineTests(unittest.TestCase):
    def test_dripped_headers_cannot_outlive_the_total_deadline(self):
        server = HTTPServer(("127.0.0.1", 0), HeaderDrip)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        adapter = adapters.OpenAIAdapter("http://127.0.0.1:%d/v1/chat/completions" % server.server_address[1], "m", 1)
        started = time.monotonic()
        with self.assertRaises(RuntimeError):
            adapter.complete(REQUEST)
        self.assertLess(time.monotonic() - started, 2.5)

    def test_a_dripped_body_cannot_outlive_the_total_deadline(self):
        server = HTTPServer(("127.0.0.1", 0), DripUpstream)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        adapter = adapters.OpenAIAdapter("http://127.0.0.1:%d/v1/chat/completions" % server.server_address[1], "m", 1)
        started = time.monotonic()
        with self.assertRaises(RuntimeError):
            adapter.complete(REQUEST)
        self.assertLess(time.monotonic() - started, 2.5)


def sse_event(value):
    return b"data: " + (value if isinstance(value, bytes) else json.dumps(value).encode()) + b"\n\n"


def chunk(content=None, calls=None, finish=None, role=None, usage=None, choices=True):
    """One ``chat.completion.chunk`` as llama.cpp streams it."""
    body = {"object": "chat.completion.chunk", "choices": []}
    if choices:
        delta = {}
        if role:
            delta["role"] = role
        if content is not None:
            delta["content"] = content
        if calls is not None:
            delta["tool_calls"] = calls
        body["choices"] = [{"index": 0, "delta": delta, "finish_reason": finish}]
    if usage is not None:
        body["usage"] = usage
    return body


def stream(*chunks, done=True):
    return b"".join(sse_event(c) for c in chunks) + (sse_event(b"[DONE]") if done else b"")


def degenerate_stream(_body):
    """Starts like a real answer, then emits ``?`` until it is disconnected."""
    yield sse_event(chunk(content="I will read the file", role="assistant"))
    for _ in range(20000):
        yield sse_event(chunk(content="??"))
        time.sleep(0.001)


class SSEUpstream(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"
    script = []
    seen = []
    disconnected = []

    def log_message(self, *_):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        SSEUpstream.seen.append(body)
        reply = SSEUpstream.script[min(len(SSEUpstream.seen), len(SSEUpstream.script)) - 1]
        pieces = reply(body) if callable(reply) else [reply]
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        try:
            for piece in pieces:
                self.wfile.write(piece)
                self.wfile.flush()
        except OSError:
            SSEUpstream.disconnected.append(time.monotonic())


TOOLS2 = TOOLS + [{"type": "function", "function": {"name": "list_dir", "description": "List a directory",
                   "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}}]
REQUEST2 = dict(REQUEST, tools=TOOLS2)


class StreamingTests(unittest.TestCase):
    """The openai adapter streams, assembles the non-streaming answer and
    guards it against degenerate output with one bounded retry."""

    def setUp(self):
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), SSEUpstream)
        self.server.daemon_threads = True
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.url = "http://127.0.0.1:%d/v1/chat/completions" % self.server.server_address[1]
        SSEUpstream.seen, SSEUpstream.disconnected = [], []

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()

    def adapter(self, seconds=30):
        return adapters.OpenAIAdapter(self.url, "qwen3-coder", seconds)

    @staticmethod
    def shape(message):
        """The message without the per-call random ids the gateway assigns."""
        calls = [call["function"] for call in message.get("tool_calls", [])]
        return message["content"], calls

    def test_streamed_content_and_tool_calls_assemble_like_the_non_streaming_answer(self):
        content = "<think>plan</think>\nReading both."
        calls = [{"id": "a", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\": \"README.md\"}"}},
                 {"id": "b", "type": "function", "function": {"name": "list_dir", "arguments": "{\"path\": \"docs\"}"}}]
        usage = {"prompt_tokens": 120, "completion_tokens": 31, "total_tokens": 151}
        # Content split per token; each call's id, name and type only in its
        # first delta, its arguments split across deltas and interleaved by
        # index; a keep-alive comment, CRLF line ends and a usage-only chunk.
        events = [chunk(role="assistant", content="")] + [chunk(content=piece) for piece in ("<think>pl", "an</think>\nRe", "ading", " both.")]
        events += [chunk(calls=[{"index": 0, "id": "a", "type": "function", "function": {"name": "read_file", "arguments": ""}}]),
                   chunk(calls=[{"index": 0, "function": {"arguments": "{\"path\": "}}]),
                   chunk(calls=[{"index": 1, "id": "b", "type": "function", "function": {"name": "list_dir", "arguments": "{\"pa"}}]),
                   chunk(calls=[{"index": 0, "function": {"arguments": "\"README.md\"}"}}]),
                   chunk(calls=[{"index": 1, "function": {"arguments": "th\": \"docs\"}"}}]),
                   chunk(finish="tool_calls"), chunk(usage=usage, choices=False)]
        body = stream(*events).replace(b"\n\n", b"\r\n\r\n", 3)
        SSEUpstream.script = [b": ping\n\n" + body]
        streamed = self.adapter().complete(REQUEST2)

        upstream = HTTPServer(("127.0.0.1", 0), FakeUpstream)
        threading.Thread(target=upstream.serve_forever, daemon=True).start()
        self.addCleanup(upstream.server_close)
        self.addCleanup(upstream.shutdown)
        FakeUpstream.seen = []
        FakeUpstream.reply = (200, dict(openai_reply(content, calls, usage), choices=[{"index": 0, "finish_reason": "tool_calls",
                              "message": {"role": "assistant", "content": content, "tool_calls": calls}}]), {})
        plain = adapters.OpenAIAdapter("http://127.0.0.1:%d/v1/chat/completions" % upstream.server_address[1], "qwen3-coder", 30).complete(REQUEST2)

        self.assertEqual(self.shape(streamed.message), self.shape(plain.message))
        self.assertEqual(self.shape(streamed.message), ("Reading both.", [c["function"] for c in calls]))
        self.assertEqual(set(streamed.message), set(plain.message))
        self.assertEqual([c["type"] for c in streamed.message["tool_calls"]], ["function", "function"])
        self.assertEqual((streamed.prompt_tokens, streamed.completion_tokens, streamed.estimated), (120, 31, False))
        self.assertEqual((streamed.degenerate_retries, len(SSEUpstream.seen)), (0, 1))
        self.assertEqual(SSEUpstream.seen[0]["stream_options"], {"include_usage": True})

    def test_usage_is_taken_from_any_chunk_and_estimated_when_absent(self):
        SSEUpstream.script = [stream(chunk(content="Done.", role="assistant"),
                                     chunk(finish="stop", usage={"prompt_tokens": 9, "completion_tokens": 2}))]
        result = self.adapter().complete(REQUEST)
        self.assertEqual((result.message["content"], result.prompt_tokens, result.completion_tokens, result.estimated), ("Done.", 9, 2, False))
        # A server without include_usage: estimates, as without usage before.
        SSEUpstream.script = [stream(chunk(content="Done.", role="assistant"), chunk(finish="stop"))]
        result = self.adapter().complete(REQUEST)
        self.assertTrue(result.estimated)
        self.assertEqual(result.completion_tokens, 1)
        # Malformed counts are not trusted either.
        SSEUpstream.script = [stream(chunk(content="Done."), chunk(finish="stop", usage={"prompt_tokens": -1, "completion_tokens": "2"}))]
        self.assertTrue(self.adapter().complete(REQUEST).estimated)

    def test_degenerate_first_answer_is_disconnected_and_retried_once(self):
        clean = stream(chunk(calls=[{"index": 0, "id": "c", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"README.md\"}"}}]),
                       chunk(finish="tool_calls"))
        SSEUpstream.script = [degenerate_stream, clean]
        started = time.monotonic()
        result = self.adapter().complete(REQUEST)
        self.assertLess(time.monotonic() - started, 5)
        self.assertEqual(result.degenerate_retries, 1)
        self.assertEqual(result.message["tool_calls"][0]["function"]["name"], "read_file")
        self.assertEqual(len(SSEUpstream.seen), 2)
        self.assertEqual(SSEUpstream.seen[0], SSEUpstream.seen[1])  # the same request, unchanged
        # The upstream saw the first connection close: llama.cpp then cancels the generation.
        deadline = time.monotonic() + 3
        while not SSEUpstream.disconnected and time.monotonic() < deadline:
            time.sleep(0.01)
        self.assertEqual(len(SSEUpstream.disconnected), 1)

    def test_a_second_degenerate_answer_fails_the_call_as_degenerate(self):
        SSEUpstream.script = [degenerate_stream]
        with self.assertRaises(adapters.DegenerateCompletion) as caught:
            self.adapter().complete(REQUEST)
        self.assertEqual((caught.exception.degenerate_retries, len(SSEUpstream.seen)), (1, 2))
        self.assertEqual(model_gateway.failure_class(caught.exception), "degenerate")
        # Corrupted tool arguments are guarded too.
        def corrupted_arguments(_body):
            yield sse_event(chunk(calls=[{"index": 0, "id": "x", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\""}}]))
            for _ in range(5000):
                yield sse_event(chunk(calls=[{"index": 0, "function": {"arguments": "a?"}}]))
        SSEUpstream.seen, SSEUpstream.script = [], [corrupted_arguments]
        with self.assertRaises(adapters.DegenerateCompletion):
            self.adapter().complete(REQUEST)
        self.assertEqual(len(SSEUpstream.seen), 2)

    def test_no_retry_without_budget_and_the_retry_shares_one_deadline(self):
        # 5 s of budget is below the retry minimum: fail at once, no retry.
        SSEUpstream.script = [degenerate_stream]
        with self.assertRaises(adapters.DegenerateCompletion) as caught:
            self.adapter(seconds=5).complete(REQUEST)
        self.assertEqual((caught.exception.degenerate_retries, len(SSEUpstream.seen)), (0, 1))
        # A retry that stalls ends at the original deadline, not a fresh one.
        def stalled(_body):
            yield sse_event(chunk(content="Reading", role="assistant"))
            for _ in range(100):
                yield b": ping\n\n"
                time.sleep(0.1)
        SSEUpstream.seen, SSEUpstream.script = [], [degenerate_stream, stalled]
        started = time.monotonic()
        with unittest.mock.patch.object(adapters, "DEGENERATE_RETRY_MIN_SECONDS", 1), \
                self.assertRaisesRegex(RuntimeError, "deadline") as caught:
            self.adapter(seconds=2).complete(REQUEST)
        self.assertLess(time.monotonic() - started, 3)
        self.assertEqual((caught.exception.degenerate_retries, len(SSEUpstream.seen)), (1, 2))

    def test_other_failures_are_never_retried(self):
        for reply in (stream(chunk(content="par", role="assistant"), chunk(finish="length")),
                      stream(chunk(content="x"), {"error": {"code": 500, "message": "boom"}}, done=False),
                      stream(chunk(content="cut off"), done=False),
                      # [DONE] without a finish reason is not a complete answer.
                      stream(chunk(content="no finish", role="assistant")),
                      # Bare-CR line ends are not split: one oversized or invalid line.
                      stream(chunk(content="x"), chunk(finish="stop")).replace(b"\n", b"\r"),
                      # A multi-line event over the per-event bound.
                      b"".join(b"data: " + b"x" * 1000 + b"\n" for _ in range(300)) + b"\n" + stream(chunk(finish="stop")),
                      stream(chunk(calls=[{"index": 0, "function": {"name": "run_shell", "arguments": "{}"}}]), chunk(finish="tool_calls")),
                      stream(chunk(calls=[{"index": 8, "function": {"name": "read_file", "arguments": "{}"}}])),
                      b"data: {not json\n\n",
                      stream(*[chunk(content="word " * 1000) for _ in range(60)])):
            SSEUpstream.seen, SSEUpstream.script = [], [reply]
            with self.subTest(reply=reply[:80]), self.assertRaises((ValueError, RuntimeError)) as caught:
                self.adapter().complete(REQUEST)
            self.assertNotIsInstance(caught.exception, adapters.DegenerateCompletion)
            self.assertEqual(len(SSEUpstream.seen), 1)
        classes = []
        for reply in (stream(chunk(content="par", role="assistant"), chunk(finish="length")),
                      stream(chunk(content="x"), {"error": {"code": 500}}, done=False),
                      stream(*[chunk(content="word " * 1000) for _ in range(60)]),
                      b"".join(b"data: " + b"x" * 1000 + b"\n" for _ in range(300)) + b"\n" + stream(chunk(finish="stop"))):
            SSEUpstream.script = [reply]
            try:
                self.adapter().complete(REQUEST)
            except Exception as error:
                classes.append(model_gateway.failure_class(error))
        self.assertEqual(classes, ["truncated", "backend", "oversized", "oversized"])

    def test_events_follow_the_sse_format(self):
        # Several data lines join with a line feed up to the blank line (with
        # or without the space after the colon, CRLF or LF); comments, other
        # fields and empty events are skipped; the end of the stream ends the
        # last event.
        first = json.dumps(chunk(content="Hel", role="assistant"), indent=1).encode().split(b"\n")
        events = (b"event: message\r\nid: 1\r\n" + b"\r\n".join(b"data: " + line for line in first[:3]) + b"\r\n: ping\r\n"
                  + b"\r\n".join(b"data:" + line for line in first[3:]) + b"\r\n\r\n"
                  + b"data:\n\n" + b"data\n\n" + b": comment only\n\n"
                  + sse_event(chunk(content="lo")) + b"data: " + json.dumps(chunk(finish="stop")).encode())
        SSEUpstream.script = [events]
        self.assertEqual(self.adapter().complete(REQUEST).message["content"], "Hello")
        # [DONE] split from nothing else still ends the stream; later bytes are ignored.
        SSEUpstream.script = [stream(chunk(content="ok"), chunk(finish="stop")) + b"data: {not json\n\n"]
        self.assertEqual(self.adapter().complete(REQUEST).message["content"], "ok")

    def test_reasoning_fields_are_watched_and_lone_surrogates_judged_as_before(self):
        # vLLM streams reasoning as "reasoning", llama.cpp as "reasoning_content".
        for key in ("reasoning", "reasoning_content"):
            def looping(_body, key=key):
                for _ in range(5000):
                    yield sse_event({"choices": [{"index": 0, "delta": {key: "?"}, "finish_reason": None}]})
            SSEUpstream.seen, SSEUpstream.script = [], [looping]
            with self.subTest(key=key), self.assertRaises(adapters.DegenerateCompletion):
                self.adapter().complete(REQUEST)
        # Reasoning text is never returned.
        SSEUpstream.script = [stream({"choices": [{"index": 0, "delta": {"reasoning": "plan"}}]}, chunk(content="Done."), chunk(finish="stop"))]
        self.assertEqual(self.adapter().complete(REQUEST).message["content"], "Done.")
        # A lone surrogate reaches the same check as in a JSON answer, with the same outcome.
        raw = b'data: {"choices": [{"index": 0, "delta": {"content": "x\\ud800"}}]}\n\n' + stream(chunk(finish="stop"))
        SSEUpstream.script = [raw]
        with self.assertRaises(ValueError) as streamed:
            self.adapter().complete(REQUEST)
        upstream = HTTPServer(("127.0.0.1", 0), FakeUpstream)
        threading.Thread(target=upstream.serve_forever, daemon=True).start()
        self.addCleanup(upstream.server_close)
        self.addCleanup(upstream.shutdown)
        FakeUpstream.reply = (200, b'{"choices": [{"index": 0, "finish_reason": "stop", "message": {"role": "assistant", "content": "x\\ud800"}}]}', {})
        with self.assertRaises(ValueError) as plain:
            adapters.OpenAIAdapter("http://127.0.0.1:%d/v1/chat/completions" % upstream.server_address[1], "m", 30).complete(REQUEST)
        self.assertEqual(type(streamed.exception), type(plain.exception))
        self.assertNotIsInstance(streamed.exception, adapters.DegenerateCompletion)

    def test_truncation_is_refused_except_for_benchmark_probes(self):
        SSEUpstream.script = [stream(chunk(content="1 2 3", role="assistant"), chunk(finish="length", usage={"prompt_tokens": 5, "completion_tokens": 3}))]
        with self.assertRaisesRegex(ValueError, "truncated"):
            self.adapter().complete(REQUEST)
        result = self.adapter().complete(REQUEST, probe=True)
        self.assertEqual((result.message["content"], result.completion_tokens), ("1 2 3", 3))

    def test_legitimate_code_with_long_separators_is_not_flagged(self):
        code = ("// " + "-" * 300 + "\n" + "=" * 1000 + "\n# " + "#" * 400 + "\n/" + "*" * 600 + "/\n"
                + "x = 1  " + " " * 3000 + "\n" + "\n" * 600 + "    " * 300 + "return 0\n"
                + "-" * 1023 + "\n" + "- " * 500 + "\n" + "| --- " * 150 + "|\n" + "0, " * 160 + "\n"
                + "ZERO = \"" + "A" * 256 + "\"\n" + "MASK = 0x" + "ff" * 128 + "\n" + "# " + "─" * 300 + "\n"
                + "DATA = [" + "0," * 255 + "0]\n" + "|---" * 128 + "|\n")
        arguments = json.dumps({"path": "src/" + "a" * 200 + ".c"})
        events = [chunk(content=code[i:i + 7], role="assistant" if not i else None) for i in range(0, len(code), 7)]
        events += [chunk(calls=[{"index": 0, "id": "c", "type": "function", "function": {"name": "read_file", "arguments": arguments}}]), chunk(finish="tool_calls")]
        SSEUpstream.script = [stream(*events)]
        result = self.adapter().complete(REQUEST)
        self.assertEqual(result.message["content"], code)
        self.assertEqual(result.degenerate_retries, 0)

    def test_guard_thresholds(self):
        guard = adapters.DegenerateGuard
        flagged = ["?" * 256, "ok " + "?" * 256, "G" * 512, "a" * 512, "0" * 512, "ab" * 512, "abc" * 342, "¿?" * 512,
                   "-" * 1024, "=" * 1024, "|" * 1024, "─" * 1024, "- " * 512, "|---" * 256, "0," * 512,
                   "ab\n" + "xy" * 512]
        clean = ["?" * 255, "G" * 511, "-" * 1023, "=" * 1023, "- " * 511, " " * 5000, "\n" * 5000, "\t" * 5000,
                 ("?" * 200 + "\n") * 10, ("ab" * 600 + "\\n") * 2, "abcde" * 300, "the same words " * 100,
                 # One-line data and drawings the audit found: base64 of 192 zero
                 # bytes, hex of zeros and ff, a written-out "a" * 256, a minified
                 # list of 256 zeros, box-drawing and table rules.
                 "\"" + "A" * 256 + "\"", "0" * 256, "ff" * 128, "\"" + "a" * 256 + "\"", "[" + "0," * 255 + "0]",
                 "─" * 256, "═" * 1023, "│║┄┈" * 200, "|---" * 128, "ab" * 511]
        for text in flagged:
            with self.subTest(flagged=text[:20]):
                self.assertTrue(guard().feed("content", text))
        for text in clean:
            with self.subTest(clean=text[:20]):
                self.assertFalse(guard().feed("content", text))
        # Streamed one character at a time, the same text trips at the same point.
        incremental = guard()
        self.assertFalse(any(incremental.feed("content", "?") for _ in range(255)))
        self.assertTrue(incremental.feed("content", "?"))
        # Channels are separate: two calls' arguments never join into one run.
        split = guard()
        self.assertFalse(split.feed(("arguments", 0), "?" * 200) or split.feed(("arguments", 1), "?" * 200))


class AnthropicAdapterTests(UpstreamCase):
    def adapter(self):
        return adapters.AnthropicAdapter(self.base + "/v1/messages", "claude-sonnet-5-5", 5, "key-1")

    def test_conversation_and_tools_translate_to_messages_api_and_back(self):
        FakeUpstream.reply = (200, {"role": "assistant", "content": [
            {"type": "text", "text": "Reading."},
            {"type": "tool_use", "id": "tu1", "name": "read_file", "input": {"path": "README.md"}}],
            "usage": {"input_tokens": 50, "output_tokens": 12}}, {})
        request = {"messages": [
            {"role": "system", "content": "Policy."},
            {"role": "user", "content": "Read README.md"},
            {"role": "assistant", "content": "", "tool_calls": READ_CALL},
            {"role": "tool", "tool_call_id": "x", "content": "# Title"},
            {"role": "user", "content": "Again."}], "tools": TOOLS, "tool_choice": "required", "temperature": 1.5}
        result = self.adapter().complete(request)
        self.assertEqual(result.message["content"], "Reading.")
        self.assertEqual(json.loads(result.message["tool_calls"][0]["function"]["arguments"]), {"path": "README.md"})
        self.assertEqual((result.prompt_tokens, result.completion_tokens, result.estimated), (50, 12, False))
        path, headers, sent = FakeUpstream.seen[0]
        self.assertEqual(path, "/v1/messages")
        self.assertEqual((headers["x-api-key"], headers["anthropic-version"]), ("key-1", "2023-06-01"))
        self.assertEqual(sent["system"], "Policy.")
        self.assertEqual([t["role"] for t in sent["messages"]], ["user", "assistant", "user"])
        self.assertEqual(sent["messages"][1]["content"][0], {"type": "tool_use", "id": "x", "name": "read_file", "input": {"path": "README.md"}})
        self.assertEqual(sent["messages"][2]["content"][0]["type"], "tool_result")
        self.assertEqual(sent["tools"][0]["input_schema"]["required"], ["path"])
        self.assertEqual((sent["tool_choice"], sent["temperature"], sent["max_tokens"]), ({"type": "any"}, 1.0, 2048))

    def test_tool_choice_none_keeps_tools_for_tool_history(self):
        FakeUpstream.reply = (200, {"role": "assistant", "content": [{"type": "text", "text": "ok"}]}, {})
        request = {"messages": [{"role": "user", "content": "x"}, {"role": "assistant", "content": "", "tool_calls": READ_CALL},
                                {"role": "tool", "tool_call_id": "x", "content": "y"}], "tools": TOOLS, "tool_choice": "none"}
        self.adapter().complete(request)
        sent = FakeUpstream.seen[0][2]
        self.assertEqual((sent["tool_choice"], len(sent["tools"])), ({"type": "none"}, 1))

    def test_unknown_blocks_and_unknown_tools_fail_closed(self):
        for content in ([{"type": "image", "source": {}}], [{"type": "tool_use", "name": "run_shell", "input": {}}]):
            FakeUpstream.reply = (200, {"role": "assistant", "content": content}, {})
            with self.subTest(content=content), self.assertRaises(ValueError):
                self.adapter().complete(REQUEST)
        FakeUpstream.reply = (200, {"role": "assistant", "stop_reason": "max_tokens", "content": [{"type": "text", "text": "par"}]}, {})
        with self.assertRaisesRegex(ValueError, "truncated"):
            self.adapter().complete(REQUEST)


class ConfigurationTests(unittest.TestCase):
    OK = {"AI_SDLC_MODEL_ADAPTER": "openai", "AI_SDLC_MODEL_UPSTREAM_URL": "http://10.89.0.1:18080/v1/chat/completions",
          "AI_SDLC_MODEL_UPSTREAM_MODEL": "gemma-4-26b-a4b"}

    def test_each_adapter_accepts_only_its_fixed_private_or_tls_endpoint(self):
        adapter = adapters.adapter_from_environ(self.OK)
        self.assertEqual((adapter.name, adapter.url, adapter.model, adapter.seconds),
                         ("openai", self.OK["AI_SDLC_MODEL_UPSTREAM_URL"], "gemma-4-26b-a4b", 300))
        self.assertEqual(adapters.adapter_from_environ({"AI_SDLC_MODEL_ADAPTER": "agent-cli"}).name, "agent-cli")
        for change in ({"AI_SDLC_MODEL_ADAPTER": "mystery"},
                       {"AI_SDLC_MODEL_UPSTREAM_URL": "http://models.example/v1/chat/completions"},
                       {"AI_SDLC_MODEL_UPSTREAM_URL": "http://203.0.113.9/v1/chat/completions"},
                       {"AI_SDLC_MODEL_UPSTREAM_URL": "http://127.0.0.1:8080/v1/chat/completions"},
                       {"AI_SDLC_MODEL_UPSTREAM_URL": "http://user:pw@10.89.0.1/v1/chat/completions"},
                       {"AI_SDLC_MODEL_UPSTREAM_URL": "http://10.89.0.1:18080/v1/other"},
                       {"AI_SDLC_MODEL_UPSTREAM_MODEL": ""}, {"AI_SDLC_MODEL_UPSTREAM_MODEL": "bad model"},
                       {"AI_SDLC_MODEL_UPSTREAM_SECONDS": "0"}, {"AI_SDLC_MODEL_UPSTREAM_SECONDS": "1"},
                       {"AI_SDLC_MODEL_UPSTREAM_SECONDS": "29"}, {"AI_SDLC_MODEL_UPSTREAM_SECONDS": "571"},
                       {"AI_SDLC_MODEL_ADAPTER": "anthropic", "AI_SDLC_MODEL_UPSTREAM_URL": "https://api.example/v1/messages"},
                       {"AI_SDLC_MODEL_UPSTREAM_CREDENTIAL_FILE": "/nonexistent/key"}):
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                adapters.adapter_from_environ(dict(self.OK, **change))

    def test_anthropic_requires_a_mounted_credential(self):
        with tempfile.NamedTemporaryFile("w", delete=False) as handle:
            handle.write("key-1\n")
        try:
            adapter = adapters.adapter_from_environ({"AI_SDLC_MODEL_ADAPTER": "anthropic",
                                                     "AI_SDLC_MODEL_UPSTREAM_URL": "https://api.example/v1/messages",
                                                     "AI_SDLC_MODEL_UPSTREAM_MODEL": "claude-sonnet-5-5",
                                                     "AI_SDLC_MODEL_UPSTREAM_CREDENTIAL_FILE": handle.name})
            self.assertEqual((adapter.name, adapter.credential), ("anthropic", "key-1"))
        finally:
            os.unlink(handle.name)


class ScriptedAdapter(adapters.Adapter):
    """Deterministic adapter: each probe advances a fake clock."""
    name = "openai"
    reports_usage = True

    def __init__(self, clock, prefill_rate=500.0, generation_rate=30.0, tool=True, seconds=300, latency=0.0):
        super().__init__("", "fake-model", seconds)
        self.clock, self.prefill_rate, self.generation_rate, self.tool = clock, prefill_rate, generation_rate, tool
        self.latency = latency

    def backend(self, request, messages, tools, names, tokens, seconds):
        prompt = max(1, len(json.dumps(messages)) // 4)
        completion = min(tokens, 150)
        self.clock[0] += self.latency + prompt / self.prefill_rate + completion / self.generation_rate
        calls = [{"name": "read_file", "arguments": "{\"path\":\"README.md\"}"}] if tools and self.tool else []
        return adapters.Completion(adapters.assistant_message("", calls, names), prompt, completion, False)


class BenchmarkTests(unittest.TestCase):
    def setUp(self):
        self.clock = [0.0]
        original = model_benchmark.time.monotonic
        model_benchmark.time.monotonic = lambda: self.clock[0]
        self.addCleanup(setattr, model_benchmark.time, "monotonic", original)

    def test_timeout_is_derived_from_measured_throughput_for_the_planning_envelope(self):
        profile = model_benchmark.benchmark(ScriptedAdapter(self.clock), 300)
        self.assertEqual(profile["basis"], "throughput")
        self.assertAlmostEqual(profile["promptTokensPerSecond"], 500, delta=60)
        self.assertAlmostEqual(profile["completionTokensPerSecond"], 30, delta=2)
        expected = 1.5 * (16384 / profile["promptTokensPerSecond"] + 4096 / profile["completionTokensPerSecond"]) + 5
        self.assertAlmostEqual(profile["timeoutSeconds"], expected, delta=8)
        self.assertLessEqual(profile["timeoutSeconds"], 300)

    def test_fixed_latency_is_measured_once_not_extrapolated(self):
        # A wrapper with 6 s fixed latency per call: the probes' latency must
        # not be multiplied into the 16k-token planning envelope.
        plain = model_benchmark.benchmark(ScriptedAdapter(self.clock), 300)
        slow_start = model_benchmark.benchmark(ScriptedAdapter(self.clock, latency=3.0), 300)
        self.assertAlmostEqual(slow_start["latencySeconds"], 3.0, delta=0.5)
        self.assertAlmostEqual(slow_start["promptTokensPerSecond"], plain["promptTokensPerSecond"], delta=60)
        for profile in (plain, slow_start):
            # Never below the measured unpadded estimate; never above the
            # former derivation (safety applied to the latency-inflated rates).
            self.assertGreaterEqual(profile["timeoutSeconds"], profile["unpaddedSeconds"] + 5)
            self.assertLessEqual(profile["timeoutSeconds"], 1.5 * profile["unpaddedSeconds"] + 5 + 1)
        self.assertLess(slow_start["timeoutSeconds"], 1.5 * slow_start["unpaddedSeconds"] + 5 - 1.5 * 3 * 2)

    def test_queued_latency_probes_are_bounded_by_the_tool_probe(self):
        class QueuedLatency(ScriptedAdapter):
            # Both minimal calls wait behind another gateway; nothing else does.
            def backend(self, request, messages, tools, names, tokens, seconds):
                if tokens == 1 and "Run " in json.dumps(messages) and "Line 1:" not in json.dumps(messages):
                    self.clock[0] += 30.0
                return super().backend(request, messages, tools, names, tokens, seconds)
        plain = model_benchmark.benchmark(ScriptedAdapter(self.clock), 300)
        queued = model_benchmark.benchmark(QueuedLatency(self.clock), 300)
        self.assertLessEqual(queued["latencySeconds"], queued["toolCallSeconds"])
        self.assertGreaterEqual(queued["timeoutSeconds"], queued["unpaddedSeconds"] + 5)

    def test_latency_can_at_most_double_a_rate(self):
        class NoisyLatency(ScriptedAdapter):
            # The latency probes are slow, the real probes are not.
            def backend(self, request, messages, tools, names, tokens, seconds):
                if tokens == 1 and "single word OK" in json.dumps(messages) and "Line 1:" not in json.dumps(messages):
                    self.clock[0] += 60.0
                return super().backend(request, messages, tools, names, tokens, seconds)
        plain = model_benchmark.benchmark(ScriptedAdapter(self.clock), 300)
        noisy = model_benchmark.benchmark(NoisyLatency(self.clock), 300)
        self.assertLessEqual(noisy["promptTokensPerSecond"], 2 * plain["promptTokensPerSecond"] + 1)
        self.assertLessEqual(noisy["completionTokensPerSecond"], 2 * plain["completionTokensPerSecond"] + 1)
        self.assertGreaterEqual(noisy["timeoutSeconds"], noisy["unpaddedSeconds"] + 5)

    def test_a_short_generation_probe_cannot_inflate_the_decoding_rate(self):
        class ShortGeneration(ScriptedAdapter):
            # Generation finishes almost instantly after a 1 s fixed latency.
            def backend(self, request, messages, tools, names, tokens, seconds):
                result = super().backend(request, messages, tools, names, tokens, seconds)
                if tokens == 192:
                    self.clock[0] -= result.completion_tokens / self.generation_rate - 0.1
                return result
        plain = model_benchmark.benchmark(ScriptedAdapter(self.clock, latency=1.0), 300)
        short = model_benchmark.benchmark(ShortGeneration(self.clock, latency=1.0), 300)
        self.assertGreaterEqual(short["timeoutSeconds"], short["unpaddedSeconds"] + 5)
        # 150 tokens decoded in ~0.1 s raw (net of a 0.004 s prompt share) is
        # ~1500 tok/s; latency subtraction may at most double that.
        self.assertLessEqual(short["completionTokensPerSecond"], 2 * 150 / 0.09)

    def test_fast_models_get_the_floor_and_slow_or_toolless_models_fail_closed(self):
        self.assertEqual(model_benchmark.benchmark(ScriptedAdapter(self.clock, 50000, 5000), 300)["timeoutSeconds"], 30)
        with self.assertRaisesRegex(model_benchmark.BenchmarkFailed, "too slow"):
            model_benchmark.benchmark(ScriptedAdapter(self.clock, 100, 5), 300)
        with self.assertRaisesRegex(model_benchmark.BenchmarkFailed, "tool call"):
            model_benchmark.benchmark(ScriptedAdapter(self.clock, tool=False), 300)

    def test_zero_reported_prompt_tokens_fail_with_a_diagnostic(self):
        class ZeroPrompt(ScriptedAdapter):
            def backend(self, request, messages, tools, names, tokens, seconds):
                result = super().backend(request, messages, tools, names, tokens, seconds)
                result.prompt_tokens = 0
                return result
        with self.assertRaisesRegex(model_benchmark.BenchmarkFailed, "unmeasurable"):
            model_benchmark.benchmark(ZeroPrompt(self.clock), 300)

    def test_prefill_probes_are_never_identical(self):
        self.assertNotEqual(model_benchmark.prefill_probe(), model_benchmark.prefill_probe())

    def test_adapters_without_usage_are_bounded_by_tool_call_latency(self):
        adapter = ScriptedAdapter(self.clock)
        adapter.reports_usage = False
        profile = model_benchmark.benchmark(adapter, 300)
        self.assertEqual(profile["basis"], "tool-call-latency")
        self.assertEqual(profile["timeoutSeconds"], max(30, int(1.5 * 4 * profile["toolCallSeconds"] + 0.999) + 5))


class GatewayTests(unittest.TestCase):
    def setUp(self):
        os.environ["CODEX_WRAPPER_TOKEN"] = TOKEN
        self.clock = [0.0]
        self.adapter = ScriptedAdapter(self.clock)
        self.server = model_gateway.GatewayServer(("127.0.0.1", 0), model_gateway.GatewayHandler, self.adapter)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.base = "http://127.0.0.1:%d" % self.server.server_address[1]
        # The scripted profile (~259 s of a 300 s ceiling) triggers the recheck;
        # its randomized pause must not slow the suite down.
        sleep = unittest.mock.patch.object(model_gateway.time, "sleep")
        self.sleep = sleep.start()
        self.addCleanup(sleep.stop)
        # The waits between attempts of a call are the same mocked sleep
        # (issue #1816: in production they wait on the call's cancellation).
        self.server.retry_sleep = self.sleep

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        os.environ.pop("CODEX_WRAPPER_TOKEN", None)

    def call(self, path, body=None, token=TOKEN):
        data = json.dumps(body).encode() if body is not None else None
        request = urllib.request.Request(self.base + path, data=data, headers={"Authorization": "Bearer " + token})
        try:
            with urllib.request.urlopen(request, timeout=5) as response:
                return response.status, json.loads(response.read())
        except urllib.error.HTTPError as error:
            return error.code, json.loads(error.read())

    def call_with_header(self, seconds):
        request = urllib.request.Request(self.base + "/v1/chat/completions", data=json.dumps(REQUEST).encode(),
                                         headers={"Authorization": "Bearer " + TOKEN, model_gateway.CALL_SECONDS_HEADER: seconds})
        with urllib.request.urlopen(request, timeout=5) as response:
            return response.status, json.loads(response.read())

    def test_not_ready_and_no_completions_until_benchmarked_then_profile_is_served(self):
        self.assertEqual(self.call("/readyz"), (503, {"ready": False}))
        self.assertEqual(self.call("/v1/chat/completions", REQUEST)[0], 503)
        # Unauthenticated callers learn nothing and never take the model slot.
        self.assertEqual(self.call("/v1/chat/completions", REQUEST, token="x" * 40)[0], 401)
        self.assertTrue(self.server.model_slot.acquire(blocking=False))
        self.server.model_slot.release()
        self.assertEqual(self.call("/readyz", token="x" * 40)[0], 401)
        original = model_benchmark.time.monotonic
        model_benchmark.time.monotonic = lambda: self.clock[0]
        try:
            profile = model_gateway.run_benchmark(self.server, 16384, 4096, attempts=1)
        finally:
            model_benchmark.time.monotonic = original
        self.assertEqual(self.call("/readyz"), (200, {"ready": True}))
        self.assertEqual(self.call("/v1/gateway/profile"), (200, {"timeoutSeconds": profile["timeoutSeconds"]}))
        status, answer = self.call("/v1/chat/completions", REQUEST)
        self.assertEqual(status, 200)
        self.assertEqual(answer["choices"][0]["message"]["tool_calls"][0]["function"]["name"], "read_file")

    def test_completions_run_to_the_broker_wait_capped_by_the_ceiling(self):
        original = model_benchmark.time.monotonic
        model_benchmark.time.monotonic = lambda: self.clock[0]
        try:
            profile = model_gateway.run_benchmark(self.server, 16384, 4096, attempts=1)
        finally:
            model_benchmark.time.monotonic = original
        seen = []
        real = self.adapter.complete
        def recording(request, seconds=None, probe=False):
            seen.append(seconds)
            return real(request, seconds, probe)
        self.adapter.complete = recording
        # Without the broker's header, the benchmarked timeout applies (older brokers).
        self.assertEqual(self.call("/v1/chat/completions", REQUEST)[0], 200)
        self.assertEqual(seen, [profile["timeoutSeconds"]])
        # With it, the call may run to the broker's remaining wait, capped by the ceiling.
        for header, expected in (("120", 120), (str(self.adapter.seconds + 100), self.adapter.seconds), ("0", profile["timeoutSeconds"]), ("x", profile["timeoutSeconds"]),
                                 ("601", profile["timeoutSeconds"]), ("\u00b2", profile["timeoutSeconds"])):
            seen.clear()
            status, _ = self.call_with_header(header)
            self.assertEqual((status, seen), (200, [expected]))

    def test_each_completion_logs_one_bounded_event_without_content(self):
        original = model_benchmark.time.monotonic
        model_benchmark.time.monotonic = lambda: self.clock[0]
        try:
            model_gateway.run_benchmark(self.server, 16384, 4096, attempts=1)
        finally:
            model_benchmark.time.monotonic = original
        import contextlib, io
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(self.call("/v1/chat/completions", REQUEST)[0], 200)
            real = self.adapter.complete
            def failing(request, seconds=None, probe=False):
                raise ValueError("truncated completion with secret-fixture text")
            self.adapter.complete = failing
            # A truncation is answered 502 and named for the broker (#1846);
            # its event still reads failed/truncated. Others are unchanged.
            self.assertEqual(self.call("/v1/chat/completions", REQUEST)[0], 502)
            def deadline(request, seconds=None, probe=False):
                raise RuntimeError("completion deadline exceeded")
            self.adapter.complete = deadline
            self.assertEqual(self.call("/v1/chat/completions", REQUEST)[0], 502)
            self.adapter.complete = real
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        self.assertEqual([e["outcome"] for e in events], ["ok", "failed", "failed"])
        self.assertIn("promptTokens", events[0])
        self.assertIn("estimated", events[0])
        self.assertNotIn("reason", events[0])
        self.assertEqual([events[1]["reason"], events[2]["reason"]], ["truncated", "deadline"])
        self.assertNotIn("secret-fixture", out.getvalue())
        self.assertEqual(model_gateway.failure_class(RuntimeError("completion deadline exceeded")), "deadline")
        self.assertEqual(model_gateway.failure_class(ValueError("invalid assistant tool call")), "invalid")
        self.assertEqual(model_gateway.failure_class(RuntimeError("anything else")), "other")

    def benchmarked(self):
        original = model_benchmark.time.monotonic
        model_benchmark.time.monotonic = lambda: self.clock[0]
        try:
            model_gateway.run_benchmark(self.server, 16384, 4096, attempts=1)
        finally:
            model_benchmark.time.monotonic = original

    def raw_call(self, body, path="/v1/chat/completions", token=TOKEN, seconds=None):
        """One completion request whose status, refusal header and body are
        returned; urllib would hide a header on an error status."""
        import http.client
        connection = http.client.HTTPConnection("127.0.0.1", self.server.server_address[1], timeout=5)
        headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json"}
        if seconds is not None:
            headers[model_gateway.CALL_SECONDS_HEADER] = seconds
        try:
            connection.request("POST", path, body=body, headers=headers)
            response = connection.getresponse()
            return response.status, response.getheader(model_gateway.MODEL_FAILURE_HEADER), response.read()
        finally:
            connection.close()

    @staticmethod
    def events(out):
        return [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]

    def test_requests_refused_before_forwarding_are_logged_and_named(self):
        """Issue #1747: every request the gateway answers without forwarding
        it has one refused event and names the refusal to the broker; a
        forwarded failure keeps its failed event and no refusal header."""
        calls = []
        real = self.adapter.complete
        def counting(request, seconds=None, probe=False):
            if not probe:
                calls.append(seconds)
            return real(request, seconds, probe)
        self.adapter.complete = counting
        body = json.dumps(REQUEST).encode()
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            refused = [self.raw_call(body, seconds="120")]
            refused.append(self.raw_call(body, token="x" * 40))
            self.benchmarked()
            calls.clear()
            self.assertTrue(self.server.model_slot.acquire(blocking=False))
            try:
                refused.append(self.raw_call(body))
            finally:
                self.server.model_slot.release()
            refused.append(self.raw_call(body, path="/v1/other"))
            refused.append(self.raw_call(b"{not json", seconds="77"))
            refused.append(self.raw_call(b'{"a": 1, "a": 2}'))
            def failing(request, seconds=None, probe=False):
                raise ValueError("invalid assistant tool call")
            self.adapter.complete = failing
            forwarded = self.raw_call(body)
            self.adapter.complete = counting
            ok = self.raw_call(body)
        self.assertEqual([(status, header) for status, header, _ in refused],
                         [(503, "gateway-refused"), (401, "gateway-refused"), (429, "gateway-refused"),
                          (404, "gateway-refused"), (400, "gateway-refused"), (400, "gateway-refused")])
        self.assertEqual(forwarded[:2], (400, None))
        self.assertEqual(ok[:2], (200, None))
        self.assertEqual(len(calls), 1)
        events = [e for e in self.events(out) if e.get("outcome") != "ok" or "promptTokens" in e]
        self.assertEqual([(e["outcome"], e.get("reason")) for e in events],
                         [("refused", "benchmarking"), ("refused", "unauthorized"), ("refused", "busy"),
                          ("refused", "unknown-endpoint"), ("refused", "invalid-request"), ("refused", "invalid-request"),
                          ("failed", "invalid"), ("ok", None)])
        for event in events[:6]:
            self.assertIsInstance(event["seconds"], float)
            self.assertGreaterEqual(event["seconds"], 0)
        # The broker's header is the refusal's reported budget when valid.
        self.assertEqual([e.get("budgetSeconds") for e in events[:6]], [120, None, None, None, 77, None])

    def test_refusal_reasons_stay_in_their_closed_set(self):
        handler = model_gateway.GatewayHandler.__new__(model_gateway.GatewayHandler)
        handler.request_started = time.monotonic()
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(handler.refused("secret-fixture text"), {model_gateway.MODEL_FAILURE_HEADER: "gateway-refused"})
            for reason in wrapper.REFUSAL_REASONS:
                handler.refused(reason)
        self.assertEqual([e["reason"] for e in self.events(out)], ["gateway-error"] + list(wrapper.REFUSAL_REASONS))
        self.assertNotIn("secret-fixture", out.getvalue())
        self.assertNotIn("budgetSeconds", self.events(out)[0])

    def abandon(self, outcome):
        """A forwarded call whose caller disconnects while the upstream still
        runs; the upstream then ends with ``outcome`` (a completion or an
        exception). Returns the events logged and whether the abandoned
        event was logged before the upstream ended."""
        import socket
        self.benchmarked()
        entered, release = threading.Event(), threading.Event()
        real = self.adapter.complete
        def blocking(request, seconds=None, probe=False):
            entered.set()
            self.assertTrue(release.wait(10))
            if isinstance(outcome, Exception):
                raise outcome
            return real(request, seconds, probe)
        self.adapter.complete = blocking
        body = json.dumps(REQUEST).encode()
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            client = socket.create_connection(self.server.server_address, timeout=5)
            client.sendall(b"POST /v1/chat/completions HTTP/1.0\r\nAuthorization: Bearer " + TOKEN.encode() +
                           b"\r\nContent-Type: application/json\r\n" + model_gateway.CALL_SECONDS_HEADER.encode() +
                           b": 200\r\nContent-Length: " + str(len(body)).encode() + b"\r\n\r\n" + body)
            self.assertTrue(entered.wait(5))
            client.close()
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline and not self.events(out):
                time.sleep(0.02)
            early = [e["outcome"] for e in self.events(out)]
            release.set()
            # The call ends and frees the model slot within its own bound.
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline and not self.server.model_slot.acquire(blocking=False):
                time.sleep(0.02)
            self.server.model_slot.release()
            time.sleep(3 * model_gateway.ABANDON_POLL_SECONDS)
        return self.events(out), early

    def test_a_caller_that_disconnects_mid_call_is_logged_as_abandoned_once(self):
        """Issue #1747: the broker's cancellation mid-call leaves one
        abandoned event, logged while the upstream still runs, and no second
        event when the upstream answers."""
        events, early = self.abandon(None)
        self.assertEqual(early, ["abandoned"])
        self.assertEqual([(e["outcome"], e["reason"], e["budgetSeconds"]) for e in events], [("abandoned", "caller-disconnected", 200)])
        self.assertNotIn("promptTokens", events[0])

    def test_an_abandoned_call_whose_upstream_then_fails_logs_one_event(self):
        events, early = self.abandon(RuntimeError("completion backend failed: upstream HTTP 502"))
        self.assertEqual(early, ["abandoned"])
        self.assertEqual([e["outcome"] for e in events], ["abandoned"])

    def test_a_caller_that_waits_is_never_logged_as_abandoned(self):
        self.benchmarked()
        real = self.adapter.complete
        def slow(request, seconds=None, probe=False):
            # A real delay: setUp patches time.sleep (the module's time is the
            # global one), so it would return at once and the watcher would
            # never poll during the call.
            threading.Event().wait(4 * model_gateway.ABANDON_POLL_SECONDS)
            return real(request, seconds, probe)
        self.adapter.complete = slow
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(self.raw_call(json.dumps(REQUEST).encode())[:2], (200, None))
        self.assertEqual([e["outcome"] for e in self.events(out)], ["ok"])
        # The call's end stops its watch within one poll.
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline and any(t.name == model_gateway.WATCH_THREAD for t in threading.enumerate()):
            time.sleep(0.02)
        self.assertFalse(any(t.name == model_gateway.WATCH_THREAD for t in threading.enumerate()))

    def test_watch_caller_reports_a_disconnect_only_before_the_call_ends(self):
        import socket
        for end_first in (False, True):
            a, b = socket.socketpair()
            seen = threading.Event()
            finished = model_gateway.watch_caller(a, seen.set, poll=0.01)
            if end_first:
                finished.set()
                time.sleep(0.05)
            b.close()
            self.assertEqual(seen.wait(0.5), not end_first)
            finished.set()
            a.close()

    def test_caller_left_reads_only_end_of_file_or_a_failure_as_a_disconnect(self):
        import socket
        a, b = socket.socketpair()
        try:
            self.assertIs(model_gateway.caller_left(a), False)
            b.sendall(b"x")
            self.assertIsNone(model_gateway.caller_left(a))
            self.assertEqual(a.recv(1), b"x")
            b.close()
            self.assertIs(model_gateway.caller_left(a), True)
        finally:
            a.close()
        self.assertIs(model_gateway.caller_left(a), True)

    def test_caller_left_reads_a_high_descriptor(self):
        # select() refuses descriptors from 1024 on; that must never read as
        # a disconnect (a false abandoned event).
        import resource, socket
        soft, hard = resource.getrlimit(resource.RLIMIT_NOFILE)
        if hard != resource.RLIM_INFINITY and hard <= 1500:
            self.skipTest("descriptor limit too low")
        if soft != resource.RLIM_INFINITY and soft <= 1500:
            resource.setrlimit(resource.RLIMIT_NOFILE, (min(4096, hard) if hard != resource.RLIM_INFINITY else 4096, hard))
            self.addCleanup(resource.setrlimit, resource.RLIMIT_NOFILE, (soft, hard))
        a, b = socket.socketpair()
        high = socket.socket(fileno=os.dup2(a.fileno(), 1500))
        a.close()
        try:
            self.assertGreaterEqual(high.fileno(), 1024)
            self.assertIs(model_gateway.caller_left(high), False)
            b.sendall(b"x")
            self.assertIsNone(model_gateway.caller_left(high))
            self.assertEqual(high.recv(1), b"x")
            b.close()
            self.assertIs(model_gateway.caller_left(high), True)
        finally:
            high.close()
            b.close()

    def test_event_lines_are_written_whole(self):
        # One write per line: events come from several threads.
        writes = []
        class Out:
            def write(self, text):
                writes.append(text)
            def flush(self):
                pass
        with unittest.mock.patch.object(model_gateway.sys, "stdout", Out()):
            model_gateway.log_call("refused", time.monotonic(), None, reason="busy")
        self.assertEqual(len(writes), 1)
        self.assertTrue(writes[0].endswith("\n") and json.loads(writes[0])["outcome"] == "refused")

    def test_degenerate_retries_are_logged_with_the_bounded_reason(self):
        original = model_benchmark.time.monotonic
        model_benchmark.time.monotonic = lambda: self.clock[0]
        try:
            model_gateway.run_benchmark(self.server, 16384, 4096, attempts=1)
        finally:
            model_benchmark.time.monotonic = original
        import contextlib, io
        real = self.adapter.complete
        def retried(request, seconds=None, probe=False):
            completion = real(request, seconds, probe)
            completion.degenerate_retries = 1
            return completion
        def degenerate(retries):
            def fail(request, seconds=None, probe=False):
                raise adapters.DegenerateCompletion(retries)
            return fail
        def deadline_after_retry(request, seconds=None, probe=False):
            error = RuntimeError("completion deadline exceeded")
            error.degenerate_retries = 1
            raise error
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            for complete, status in ((real, 200), (retried, 200), (degenerate(1), 400), (degenerate(0), 400), (deadline_after_retry, 502)):
                self.adapter.complete = complete
                self.assertEqual(self.call("/v1/chat/completions", REQUEST)[0], status)
        self.adapter.complete = real
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        self.assertEqual([(e["outcome"], e.get("reason"), e.get("degenerateRetries")) for e in events],
                         [("ok", None, None), ("ok", None, 1), ("failed", "degenerate", 1), ("failed", "degenerate", 0),
                          ("failed", "deadline", 1)])

    def test_failed_benchmark_never_becomes_ready(self):
        self.adapter.tool = False
        self.assertIsNone(model_gateway.run_benchmark(self.server, 16384, 4096, attempts=2, pause=0))
        self.assertEqual(self.call("/readyz")[0], 503)

    def test_production_backoff_is_randomized_between_attempts_only(self):
        self.adapter.tool = False
        with unittest.mock.patch.object(model_gateway.random, "uniform", return_value=7.5) as uniform, \
                unittest.mock.patch.object(model_gateway.time, "sleep") as sleep:
            self.assertIsNone(model_gateway.run_benchmark(self.server, 16384, 4096))
        self.assertEqual(uniform.call_count, model_gateway.ATTEMPTS - 1)
        uniform.assert_called_with(*model_gateway.RETRY_SECONDS)
        self.assertEqual([c.args for c in sleep.call_args_list], [(7.5,)] * (model_gateway.ATTEMPTS - 1))

    def scripted_profiles(self, *outcomes):
        """Replaces the benchmark with scripted outcomes: a timeout or a failure."""
        calls = []
        def fake(adapter, ceiling, prompt_tokens, completion_tokens):
            calls.append(ceiling)
            outcome = outcomes[len(calls) - 1]
            if isinstance(outcome, Exception):
                raise outcome
            return {"timeoutSeconds": outcome}
        patcher = unittest.mock.patch.object(model_gateway, "benchmark", side_effect=fake)
        patcher.start()
        self.addCleanup(patcher.stop)
        return calls

    def test_first_attempt_waits_a_bounded_random_stagger(self):
        calls = self.scripted_profiles(100)
        with unittest.mock.patch.object(model_gateway.random, "uniform", return_value=12.5) as uniform:
            profile = model_gateway.run_benchmark(self.server, 16384, 4096, stagger=30)
        self.assertEqual(profile, {"timeoutSeconds": 100})
        uniform.assert_called_once_with(0, 30)
        self.assertEqual([c.args for c in self.sleep.call_args_list], [(12.5,)])
        self.assertEqual(len(calls), 1)

    def test_no_stagger_by_default_or_when_disabled(self):
        self.scripted_profiles(100, 100)
        with unittest.mock.patch.object(model_gateway.random, "uniform") as uniform:
            model_gateway.run_benchmark(self.server, 16384, 4096)
            model_gateway.run_benchmark(self.server, 16384, 4096, stagger=0)
        uniform.assert_not_called()
        self.sleep.assert_not_called()

    def test_stagger_setting_is_bounded(self):
        self.assertEqual(model_gateway.stagger_seconds({}), 30)
        self.assertEqual(model_gateway.stagger_seconds({model_gateway.STAGGER_ENV: "0"}), 0)
        self.assertEqual(model_gateway.stagger_seconds({model_gateway.STAGGER_ENV: "120"}), 120)
        for bad in ("121", "-1", "", "x", "1.5", "\u00b2"):
            with self.subTest(bad=bad), self.assertRaises(RuntimeError):
                model_gateway.stagger_seconds({model_gateway.STAGGER_ENV: bad})

    def test_profile_near_the_ceiling_is_measured_once_more_and_the_faster_kept(self):
        # Ceiling 300 s: 250 s exceeds 0.8 x 300; a concurrent benchmark may have inflated it.
        calls = self.scripted_profiles(250, 120)
        with unittest.mock.patch.object(model_gateway.random, "uniform", return_value=9.0):
            self.assertEqual(model_gateway.run_benchmark(self.server, 16384, 4096), {"timeoutSeconds": 120})
        self.assertEqual(len(calls), 2)
        self.assertEqual([c.args for c in self.sleep.call_args_list], [(9.0,)])
        self.assertEqual(self.call("/v1/gateway/profile"), (200, {"timeoutSeconds": 120}))

    def test_recheck_keeps_the_first_profile_when_not_faster_or_failed(self):
        calls = self.scripted_profiles(250, 260, 250, model_benchmark.BenchmarkFailed("model too slow for the installation ceiling"))
        for _ in range(2):
            self.assertEqual(model_gateway.run_benchmark(self.server, 16384, 4096, pause=0), {"timeoutSeconds": 250})
        self.assertEqual(len(calls), 4)

    def test_profile_well_within_the_ceiling_is_not_rechecked(self):
        calls = self.scripted_profiles(240)
        self.assertEqual(model_gateway.run_benchmark(self.server, 16384, 4096, pause=0), {"timeoutSeconds": 240})
        self.assertEqual(len(calls), 1)

    def test_the_benchmark_event_names_the_enforced_per_call_timeout(self):
        """Issue #1650: the review gateway's log printed only the derived
        admission timeout (31 s) while its calls ran on about 157 s. The
        event names the bound calls really get: the ceiling, cut to the
        calling profile's window when the chart names it."""
        import contextlib, io
        for window, enforced in ((None, 300), (170, 170), (330, 300)):
            self.server.call_window = window
            self.scripted_profiles(31)
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                self.assertEqual(model_gateway.run_benchmark(self.server, 16384, 4096, pause=0), {"timeoutSeconds": 31})
            event = next(json.loads(line) for line in out.getvalue().splitlines() if '"model-benchmark"' in line)
            self.assertEqual(event["profile"], {"timeoutSeconds": 31})
            self.assertEqual(event["enforcedSeconds"], enforced, window)
            if window is None:
                self.assertNotIn("callWindowSeconds", event)
            else:
                self.assertEqual(event["callWindowSeconds"], window)

    def test_envelope_is_bounded(self):
        self.assertEqual(model_gateway.envelope({}), [16384, 4096])
        for bad in ({"AI_SDLC_MODEL_BENCHMARK_PROMPT_TOKENS": "1"}, {"AI_SDLC_MODEL_BENCHMARK_COMPLETION_TOKENS": "x"}):
            with self.subTest(bad=bad), self.assertRaises(RuntimeError):
                model_gateway.envelope(bad)


def tool(name):
    return {"type": "function", "function": {"name": name, "description": name,
            "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}}


SCC_TOOLS = [tool(name) for name in ("read_file", "write_file", "edit_file", "list_dir", "search_text", "run_shell",
                                     "web_fetch", "memory_read", "memory_write", "git", "code_query", "mcp_validate",
                                     "repo_probe")]
REVIEW_TOOLS = frozenset({"read_file", "list_dir", "search_text", "code_query"})
REVIEW_REQUEST = {"model": "codex-cli", "messages": [{"role": "user", "content": "Review"}], "tools": SCC_TOOLS}


def backend_failure(status=None):
    error = RuntimeError("completion backend failed")
    if status is not None:
        error.upstream_status = status
    return error


class TransientRetryTests(unittest.TestCase):
    """Bounded, backed-off retries of a transient upstream failure inside the
    same call (issues #1006, #1550). The clock and the sleep are injected:
    nothing really waits."""
    call = GatewayTests.call

    def setUp(self):
        GatewayTests.setUp(self)
        self.addCleanup(GatewayTests.tearDown, self)
        self.server.profile = {"timeoutSeconds": 200}
        # The gateway's clock: each attempt advances it by its scripted cost.
        self.now = [1000.0]
        monotonic = unittest.mock.patch.object(model_gateway.time, "monotonic", lambda: self.now[0])
        monotonic.start()
        self.addCleanup(monotonic.stop)
        self.attempts = []
        self.real = self.adapter.complete
        # The backoff's jitter factor is pinned at 1: each wait is its ladder step.
        jitter = unittest.mock.patch.object(model_gateway.random, "uniform", return_value=1.0)
        self.uniform = jitter.start()
        self.addCleanup(jitter.stop)

    def advance_on_sleep(self):
        self.sleep.side_effect = lambda seconds: self.now.__setitem__(0, self.now[0] + seconds)

    def waits(self):
        return [call.args[0] for call in self.sleep.call_args_list]

    def script(self, *steps):
        """Each step is (cost in seconds, an exception or None for success)."""
        steps = list(steps)
        def complete(request, seconds=None, probe=False):
            cost, failure = steps.pop(0)
            self.attempts.append((self.now[0], seconds))
            self.now[0] += cost
            if failure is not None:
                raise failure
            return self.real(request, seconds, probe)
        self.adapter.complete = complete

    def post(self, seconds="250"):
        import contextlib, io
        out = io.StringIO()
        request = urllib.request.Request(self.base + "/v1/chat/completions", data=json.dumps(REQUEST).encode(),
                                         headers={"Authorization": "Bearer " + TOKEN, model_gateway.CALL_SECONDS_HEADER: seconds})
        with contextlib.redirect_stdout(out):
            try:
                with urllib.request.urlopen(request, timeout=5) as response:
                    status, answer = response.status, json.loads(response.read())
            except urllib.error.HTTPError as error:
                status, answer = error.code, json.loads(error.read())
            # The handler releases the one model slot only after it has
            # written the response (and, before that, the event). Wait for
            # that release while stdout is still redirected: otherwise the
            # next post() on a loaded runner can find the slot held and get
            # 429 with no event (issue #1152).
            self.assertTrue(self.server.model_slot.acquire(timeout=5), "model slot never released")
            self.server.model_slot.release()
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        self.assertEqual(len(events), 1, "one event per call, retried or not")
        return status, answer, events[0]

    def test_a_transient_failure_then_success_returns_the_success_and_records_the_retry(self):
        for failure in (backend_failure(), backend_failure(502), backend_failure(503), backend_failure(504), backend_failure(529)):
            self.attempts.clear()
            self.sleep.reset_mock()
            self.script((65, failure), (10, None))
            status, answer, event = self.post()
            self.assertEqual(status, 200)
            self.assertEqual(answer["choices"][0]["message"]["tool_calls"][0]["function"]["name"], "read_file")
            self.assertEqual((event["outcome"], event["retried"], event["retriedReason"], event["budgetSeconds"]), ("ok", 1, "backend", 250))
            self.assertNotIn("reason", event)
            # The first step of the backoff ladder, not an immediate retry.
            self.sleep.assert_called_once_with(model_gateway.TRANSIENT_BACKOFF_SECONDS[0])
            # The recorded wait is measured: this mocked sleep took no time.
            self.assertNotIn("retryWaitSeconds", event)
            # The retry runs on what is left of the original 250 s, after the pause
            # (the pause is mocked, so no time passes for it here).
            (start, first), (_, second) = self.attempts
            self.assertEqual((first, second), (250, 250 - 65))

    def busy(self, retry_after=None):
        error = backend_failure(429)
        error.retry_after = retry_after
        return error

    def test_a_busy_upstream_then_success_waits_and_returns_the_success(self):
        # Without Retry-After: a random wait of 2-5 s, spent from the budget.
        self.advance_on_sleep()
        self.uniform.return_value = 3.5
        self.script((0, self.busy()), (10, None))
        status, _, event = self.post()
        self.uniform.assert_called_once_with(*model_gateway.BUSY_WAIT_SECONDS)
        self.sleep.assert_called_once_with(3.5)
        self.assertEqual((status, event["outcome"], event["retried"], event["retriedReason"]), (200, "ok", 1, "backend"))
        (start, _), (retry_start, retry_seconds) = self.attempts
        self.assertEqual((retry_start - start, retry_start + retry_seconds), (3.5, start + 250))
        # A Retry-After in whole seconds is a lower bound (issue #1634): a
        # shorter one than the backoff step waits the step; a 0 too.
        self.uniform.return_value = 1.0
        for after, wait in ((7, 7), (0, model_gateway.TRANSIENT_BACKOFF_SECONDS[0]), (1, model_gateway.TRANSIENT_BACKOFF_SECONDS[0]),
                            (45, 45)):
            self.attempts.clear()
            self.sleep.reset_mock()
            self.script((0, self.busy(after)), (1, None))
            status, _, event = self.post()
            self.sleep.assert_called_once_with(wait)
            self.assertEqual((status, event.get("retried")), (200, 1))

    def test_a_busy_upstream_that_stays_busy_fails_once_its_budget_is_spent(self):
        """Issue #1816: a paced call is bounded by its budget, not the 60 s
        window, and the stop is named."""
        self.advance_on_sleep()
        start = self.now[0]
        self.script(*[(0, self.busy())] * 40)
        status, _, event = self.post()
        self.assertEqual(status, 502)
        self.assertEqual((event["outcome"], event["reason"], event["retriedReason"], event["retryStop"]),
                         ("failed", "backend", "backend", model_gateway.STOP_BUDGET_PACED))
        # A random busy wait first (the jitter is pinned at 1.0 here), then the
        # ladder and its top step, the last wait clamped to leave the
        # last-chance margin (#1650) of the 250 s budget.
        self.assertEqual(self.waits(), [1.0, 5, 10, 20, 30, 30, 30, 30, 30, 30, 24])
        self.assertEqual((event["retried"], len(self.attempts)), (11, 12))
        self.assertEqual(event["retryWaitSeconds"], 240)
        self.assertLessEqual(self.now[0] - start, 250 - model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)

    def test_a_busy_upstream_is_not_retried_past_its_retry_after_or_the_budget(self):
        # Asked to wait longer than the budget can hold before its margin:
        # fail at once, named (issue #1816), never sleeping into the deadline.
        self.script((0, self.busy(250 - model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS + 1)), (0, None))
        status, _, event = self.post()
        self.assertEqual((status, len(self.attempts)), (502, 1))
        self.assertNotIn("retried", event)
        self.assertEqual(event["retryStop"], model_gateway.STOP_BUDGET_PACED)
        self.sleep.assert_not_called()
        # A wait that would leave less than even the last-chance minimum
        # (issue #1650): not retried either.
        self.attempts.clear()
        self.script((250 - model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS - 10, self.busy(11)), (0, None))
        status, _, event = self.post()
        self.assertEqual((status, len(self.attempts)), (502, 1))
        self.sleep.assert_not_called()

    def test_transient_failures_past_the_retry_window_fail_with_every_retry_recorded(self):
        self.advance_on_sleep()
        self.script((5, backend_failure(502)), *[(1, backend_failure())] * 40)
        status, _, event = self.post()
        self.assertEqual(status, 502)
        self.assertEqual((event["outcome"], event["reason"], event["retried"], event["retriedReason"], event["retriedStatus"]),
                         ("failed", "backend", 5, "backend", 502))
        self.assertEqual(len(self.attempts), 6)
        # The ladder, its last step cut to the end of the 60 s window.
        self.assertEqual(self.waits(), [2, 5, 10, 20, 23])
        self.assertEqual(event["retryWaitSeconds"], model_gateway.TRANSIENT_RETRY_WINDOW_SECONDS)
        # A connection failure is no rate limit: no failure header is sent.
        self.assertNotIn("upstreamStatus", event)

    def test_an_upstream_unreachable_for_seconds_then_healthy_succeeds(self):
        """The incident of issue #1550: connection-level failures, each fast,
        for about 5 s; the call waits on the ladder and then succeeds."""
        self.advance_on_sleep()
        start = self.now[0]
        def complete(request, seconds=None, probe=False):
            self.attempts.append((self.now[0], seconds))
            self.now[0] += 0.05  # a refused connection fails at once
            if self.now[0] < start + 5:
                raise backend_failure()
            return self.real(request, seconds, probe)
        self.adapter.complete = complete
        status, answer, event = self.post()
        self.assertEqual(status, 200)
        self.assertEqual(answer["choices"][0]["message"]["tool_calls"][0]["function"]["name"], "read_file")
        # 2 s, then 5 s: the third attempt, 7 s in, finds the upstream back.
        self.assertEqual(self.waits(), [2, 5])
        self.assertEqual((event["outcome"], event["retried"], event["retriedReason"], event["retryWaitSeconds"]), ("ok", 2, "backend", 7))
        self.assertNotIn("retriedStatus", event)
        # Every attempt ends at the call's original deadline.
        for at, seconds in self.attempts:
            self.assertAlmostEqual(at + seconds, start + 250)

    def test_an_upstream_unreachable_past_the_budget_fails_within_the_budget(self):
        self.advance_on_sleep()
        for budget in (60, 250):
            self.attempts.clear()
            self.sleep.reset_mock()
            start = self.now[0]
            self.script(*[(0.05, backend_failure())] * 40)
            status, _, event = self.post(str(budget))
            self.assertEqual((status, event["outcome"], event["reason"]), (502, "failed", "backend"), budget)
            # Failed before the deadline, keeping the last-chance minimum
            # after the last wait.
            self.assertLessEqual(self.now[0] - start, budget - model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
            self.assertEqual(event["retried"], len(self.attempts) - 1)
            self.assertEqual(event["retryWaitSeconds"], round(sum(self.waits()), 1))
            for at, seconds in self.attempts:
                self.assertAlmostEqual(at + seconds, start + budget)
                self.assertGreaterEqual(seconds, model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
            # 60 s: 2, 5 and 10 s fit; the 20 s wait leaves less than 30 s,
            # so it is the one last-chance retry (issue #1650) and the last.
            # 250 s: the 60 s retry window, not the budget, ends the call (its
            # last step cut to the window's end).
            expected = [2, 5, 10, 20] if budget == 60 else [2, 5, 10, 20, 23]
            self.assertEqual(len(self.waits()), len(expected))
            for got, want in zip(self.waits(), expected):
                self.assertAlmostEqual(got, want, places=6)

    def test_a_wait_whose_retry_the_budget_then_refuses_is_still_recorded(self):
        """The sleep overran: the 2 s wait took 2.5 s and left less than the
        minimum, so the retry is refused, but the wait, as measured, is in
        the event."""
        self.sleep.side_effect = lambda seconds: self.now.__setitem__(0, self.now[0] + seconds + 0.5)
        minimum = model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS + model_gateway.TRANSIENT_BACKOFF_SECONDS[0]
        self.script((250 - minimum, backend_failure()), (0, None))
        status, _, event = self.post()
        self.assertEqual((status, len(self.attempts), event["reason"]), (502, 1, "backend"))
        self.assertNotIn("retried", event)
        self.assertEqual(event["retryWaitSeconds"], model_gateway.TRANSIENT_BACKOFF_SECONDS[0] + 0.5)
        # The refusal after the overslept wait is named (issue #1816).
        self.assertEqual(event["retryStop"], "budget-exhausted")
        # After real retries, the refused last wait is added to theirs.
        self.attempts.clear()
        self.sleep.reset_mock()
        # A full retry first (30 s left after its 2.5 s wait), then a wait
        # that leaves less than the last-chance minimum once it overran.
        self.script((250 - 2.5 - model_gateway.TRANSIENT_RETRY_MIN_SECONDS, backend_failure()), (15, backend_failure()), (0, None))
        status, _, event = self.post()
        self.assertEqual((status, len(self.attempts), event["retried"]), (502, 2, 1))
        self.assertEqual(event["retryWaitSeconds"], 2.5 + 5.5)

    def test_a_gateway_error_honours_its_retry_after(self):
        self.advance_on_sleep()
        error = backend_failure(503)
        error.retry_after = 12
        self.script((1, error), (1, None))
        status, _, event = self.post()
        self.assertEqual((status, event["retried"], event["retryWaitSeconds"], event["retriedStatus"]), (200, 1, 12, 503))
        self.sleep.assert_called_once_with(12)
        # A longer Retry-After than the retry window: not retried, as for a 429.
        self.sleep.reset_mock()
        error = backend_failure(503)
        error.retry_after = model_gateway.TRANSIENT_RETRY_WINDOW_SECONDS + 1
        self.script((1, error), (1, None))
        status, _, event = self.post()
        self.assertEqual(status, 502)
        self.assertNotIn("retried", event)
        self.sleep.assert_not_called()

    def test_the_backoff_is_jittered_within_its_bounds(self):
        jitter = model_gateway.TRANSIENT_BACKOFF_JITTER
        for retry, base in enumerate(model_gateway.TRANSIENT_BACKOFF_SECONDS):
            self.uniform.reset_mock()
            self.uniform.return_value = 1 + jitter
            self.assertEqual(model_gateway.retry_pause(backend_failure(), retry),
                             (model_gateway.TRANSIENT_RETRY_PAUSE_SECONDS, base * (1 + jitter)))
            self.uniform.assert_called_once_with(1 - jitter, 1 + jitter)
        # Past the ladder: its last step again, until the window ends.
        self.uniform.return_value = 1.0
        self.assertEqual(model_gateway.retry_pause(backend_failure(), 99),
                         (model_gateway.TRANSIENT_RETRY_PAUSE_SECONDS, model_gateway.TRANSIENT_BACKOFF_SECONDS[-1]))
        # The lowest jitter never waits under the minimum, and a Retry-After
        # longer than the step is the wait (a lower bound).
        self.uniform.return_value = 1 - jitter
        self.assertGreaterEqual(model_gateway.retry_pause(backend_failure(503), 0)[1], model_gateway.TRANSIENT_RETRY_PAUSE_SECONDS)
        error = backend_failure(503)
        error.retry_after = 9
        self.assertEqual(model_gateway.retry_pause(error, 0), (9, 9))

    def paced(self, seconds, retry_after=1):
        """An upstream that answers 429 (with ``retry_after``) for its first
        ``seconds`` of the fake clock, then answers: issue #1634's
        token-paced provider."""
        self.advance_on_sleep()
        start = self.now[0]

        def complete(request, budget=None, probe=False):
            self.attempts.append((self.now[0], budget))
            self.now[0] += 0.5  # the refusal takes half a second
            if self.now[0] < start + seconds:
                raise self.busy(retry_after)
            return self.real(request, budget, probe)
        self.adapter.complete = complete
        return start

    def post_with_headers(self, seconds="250"):
        """``post``, also returning the failure header of the response."""
        import contextlib, io
        out = io.StringIO()
        request = urllib.request.Request(self.base + "/v1/chat/completions", data=json.dumps(REQUEST).encode(),
                                         headers={"Authorization": "Bearer " + TOKEN, model_gateway.CALL_SECONDS_HEADER: seconds})
        with contextlib.redirect_stdout(out):
            try:
                with urllib.request.urlopen(request, timeout=5) as response:
                    status, header = response.status, response.headers.get_all(model_gateway.MODEL_FAILURE_HEADER)
                    response.read()
            except urllib.error.HTTPError as error:
                status, header = error.code, error.headers.get_all(model_gateway.MODEL_FAILURE_HEADER)
                error.read()
            self.assertTrue(self.server.model_slot.acquire(timeout=5), "model slot never released")
            self.server.model_slot.release()
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        self.assertEqual(len(events), 1, "one event per call, retried or not")
        return status, header, events[0]

    def test_a_paced_provider_is_waited_out_within_the_budget(self):
        """Issues #1634, #1816: 429 with Retry-After 1 for N seconds, then
        200. While N is within the budget the call succeeds, also past the
        60 s window and past five retries, and the counters (#1618) record
        every retry and the time waited."""
        for seconds, waits in ((13, [2, 5, 10]), (45, [2, 5, 10, 20, 30]),
                               (150, [2, 5, 10, 20, 30, 30, 30, 30])):
            self.attempts.clear()
            self.sleep.reset_mock()
            start = self.paced(seconds)
            status, header, event = self.post_with_headers()
            self.assertEqual((status, header), (200, None), seconds)
            self.assertEqual(self.waits(), waits)
            self.assertEqual((event["outcome"], event["retried"], event["retriedReason"], event["retriedStatus"]),
                             ("ok", len(waits), "backend", 429))
            self.assertEqual(event["retryWaitSeconds"], sum(waits))
            self.assertNotIn("upstreamStatus", event)
            # Every attempt still ends at the call's original deadline.
            for at, budget in self.attempts:
                self.assertAlmostEqual(at + budget, start + 250)

    def test_paced_429s_until_the_budget_runs_out_stop_named_without_overrun(self):
        """Issues #1634, #1816: the budget spent, the call fails with a named
        stop, never past its deadline, and the answer names the provider's
        rate limit for the broker (its stop then reads
        model-provider-rate-limited)."""
        start = self.paced(600)
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header), (502, [model_gateway.RATE_LIMITED_FAILURE]))
        # The ladder, then its top step; the last wait leaves 28 s, under the
        # 30 s minimum, so its attempt is the one last-chance retry (#1650)
        # and the final one.
        self.assertEqual(self.waits(), [2, 5, 10, 20, 30, 30, 30, 30, 30, 30])
        self.assertEqual((event["outcome"], event["reason"], event["retried"], event["retriedStatus"], event["upstreamStatus"],
                          event["retryWaitSeconds"], event["retryStop"]),
                         ("failed", "backend", 10, 429, 429, 217, model_gateway.STOP_BUDGET_PACED))
        self.assertLessEqual(self.now[0], start + 250)
        for at, budget in self.attempts:
            self.assertAlmostEqual(at + budget, start + 250)
            self.assertGreaterEqual(budget, model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
        # The budget ends first on a short call: still a rate limit.
        self.attempts.clear()
        self.sleep.reset_mock()
        self.paced(600)
        status, header, event = self.post_with_headers("45")
        self.assertEqual((status, header, event["upstreamStatus"]), (502, [model_gateway.RATE_LIMITED_FAILURE], 429))
        self.assertLessEqual(event["retryWaitSeconds"], 45 - model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
        # A Retry-After past the budget: not waited, and named the same way.
        self.attempts.clear()
        self.sleep.reset_mock()
        self.paced(600, retry_after=250)
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header, len(self.attempts)), (502, [model_gateway.RATE_LIMITED_FAILURE], 1))
        self.sleep.assert_not_called()

    def test_only_a_final_429_or_a_paced_stop_is_named_rate_limited(self):
        # A 429 first, then 503s until the budget runs out: the provider's
        # pacing, named so (issue #1816).
        self.advance_on_sleep()
        self.script(*(((0, self.busy(1)),) + ((0, backend_failure(503)),) * 40))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header, event["retryStop"]), (502, [model_gateway.RATE_LIMITED_FAILURE],
                                                                 model_gateway.STOP_BUDGET_PACED))
        # A 429, then connection failures, a connection failure alone or a
        # refusal: a generic provider failure, as before (#1495 tells an
        # unreachable provider apart).
        for steps in (((0, self.busy(1)),) + ((0, backend_failure()),) * 40, ((0, backend_failure()),) * 40,
                      ((0, backend_failure(401)),), ((0, RuntimeError("completion deadline exceeded")),)):
            self.attempts.clear()
            self.script(*steps)
            status, header, event = self.post_with_headers()
            self.assertEqual((status, header), (502, None), steps[-1])
            self.assertNotEqual(event.get("upstreamStatus"), 429)

    def test_a_provider_that_answers_at_once_is_unchanged(self):
        self.script((3, None))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header), (200, None))
        self.sleep.assert_not_called()
        self.assertEqual(len(self.attempts), 1)
        for key in ("retried", "retriedReason", "retriedStatus", "retryWaitSeconds", "upstreamStatus", "reason"):
            self.assertNotIn(key, event)

    def test_a_paced_502_is_retried_and_its_budget_stop_named_rate_limited(self):
        """Issue #1816, the dogfooding failure: five 429s, then a 502 at
        about 198 s of a 300 s call. The 502 follows the pacing, so it is
        retried, and the call succeeds within its budget."""
        self.advance_on_sleep()
        start = self.now[0]
        self.script(*([(0.5, self.busy(1))] * 5 + [(130, backend_failure(502)), (5, None)]))
        status, header, event = self.post_with_headers("300")
        self.assertEqual((status, header), (200, None))
        self.assertEqual(self.waits(), [2, 5, 10, 20, 30, 30])
        self.assertEqual((event["outcome"], event["retried"], event["retriedStatus"]), ("ok", 6, 429))
        self.assertNotIn("retryStop", event)
        self.assertLessEqual(self.now[0], start + 300)
        # 502s after the pacing until the budget runs out: past the 60 s
        # window, then the named paced stop and the rate-limit header.
        self.attempts.clear()
        self.sleep.reset_mock()
        self.script(*([(0, self.busy(1))] + [(0, backend_failure(502))] * 40))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header), (502, [model_gateway.RATE_LIMITED_FAILURE]))
        self.assertGreater(sum(self.waits()), model_gateway.TRANSIENT_RETRY_WINDOW_SECONDS)
        self.assertEqual((event["upstreamStatus"], event["retryStop"]), (502, model_gateway.STOP_BUDGET_PACED))

    def test_a_paced_attempt_that_hits_the_deadline_is_named_rate_limited(self):
        """CodeRabbit and the delta audit on #1818: a paced call whose
        attempt, shortened by the pacing to under half the budget, runs out
        of it is answered like a final 429, with the paced stop. The twin: a
        429 early, then an attempt on a near-full budget that times out is
        the model's own deadline, with no rate-limit header."""
        self.advance_on_sleep()
        self.script((150, self.busy(1)), (98, RuntimeError("completion deadline exceeded")))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header), (502, [model_gateway.RATE_LIMITED_FAILURE]))
        self.assertEqual((event["upstreamStatus"], event["retryStop"]), (429, model_gateway.STOP_BUDGET_PACED))
        self.script((0.5, self.busy(1)), (247.5, RuntimeError("completion deadline exceeded")))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header, event["reason"]), (502, None, "deadline"))
        self.assertNotIn("retryStop", event)
        # Unpaced: the deadline stays a deadline, with no header.
        self.script((0.5, backend_failure(502)), (240, RuntimeError("completion deadline exceeded")))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header, event["reason"]), (502, None, "deadline"))
        self.assertNotIn("retryStop", event)

    @staticmethod
    def answered_deadline():
        """A deadline on an answer the upstream had accepted with 200 (the
        #1849 evidence: ``reason=deadline upstreamStatus=200``)."""
        error = RuntimeError("completion deadline exceeded")
        error.answered_status = 200
        return error

    def script_to_deadline(self, *before):
        """``before`` failures (0.5 s each), then an accepted answer that
        runs into the deadline."""
        steps = list(before)
        self.advance_on_sleep()

        def complete(request, budget=None, probe=False):
            self.attempts.append((self.now[0], budget))
            if steps:
                self.now[0] += 0.5
                raise steps.pop(0)
            self.now[0] += budget
            raise self.answered_deadline()
        self.adapter.complete = complete

    def seed(self, seconds, count=5):
        """``count`` successful answers of ``seconds`` in the gateway's
        recent-answer history."""
        for _ in range(count):
            self.server.answers.record(seconds)

    def test_a_deadline_the_paced_waits_caused_is_named_rate_limited(self):
        """Issue #1849, daily-release run 6: 429s paced for 67 s of a 300 s
        call, then a 200 answer that runs out the remaining 230.5 s (over
        half the budget, so #1818's rule does not claim it). Recent answers
        took up to 280 s: one would not fit 230.5 s but would with the 67 s
        given back. The call is answered like a final 429 (the broker then
        stops as model-provider-rate-limited), and its failed event keeps
        the attempt's own reason and status beside every retry field."""
        self.seed(280)
        self.script_to_deadline(*[self.busy(1)] * 5)
        status, header, event = self.post_with_headers("300")
        self.assertEqual((status, header), (502, [model_gateway.RATE_LIMITED_FAILURE]))
        self.assertEqual(self.waits(), [2, 5, 10, 20, 30])
        self.assertEqual({key: event.get(key) for key in ("outcome", "reason", "upstreamStatus", "retried", "retriedReason",
                                                          "retriedStatus", "retryWaitSeconds", "retryStop")},
                         {"outcome": "failed", "reason": "deadline", "upstreamStatus": 200, "retried": 5,
                          "retriedReason": "backend", "retriedStatus": 429, "retryWaitSeconds": 67,
                          "retryStop": model_gateway.STOP_DEADLINE_PACED})
        # At exactly the material threshold (30 s of 300 s) still named; one
        # second under it, the model's own deadline: no header, yet the
        # failed event still reports the retry fields.
        self.attempts.clear()
        self.sleep.reset_mock()
        self.script_to_deadline(self.busy(30))
        status, header, event = self.post_with_headers("300")
        self.assertEqual((status, header, event["retryStop"]), (502, [model_gateway.RATE_LIMITED_FAILURE],
                                                                 model_gateway.STOP_DEADLINE_PACED))
        self.sleep.reset_mock()
        self.script_to_deadline(self.busy(29))
        status, header, event = self.post_with_headers("300")
        self.assertEqual((status, header, event["reason"], event["upstreamStatus"]), (502, None, "deadline", 200))
        self.assertEqual((event["retried"], event["retriedStatus"], event["retryWaitSeconds"]), (1, 429, 29))
        self.assertNotIn("retryStop", event)

    def test_a_hung_model_after_a_paced_storm_stays_model_provider(self):
        """Audit P2 on #1851, the twin: the same 67 s storm, but recent
        answers took at most 20 s, so an attempt on 230.5 s that times out
        is the model's own (hung), answered without the rate-limit header
        (model-provider / deadline). With no history at all, the same."""
        for history in (20, None):
            self.attempts.clear()
            self.sleep.reset_mock()
            self.server.answers = model_gateway.AnswerLatency()
            if history is not None:
                self.seed(history)
            self.script_to_deadline(*[self.busy(1)] * 5)
            status, header, event = self.post_with_headers("300")
            self.assertEqual((status, header, event["reason"], event["retried"], event["retryWaitSeconds"]),
                             (502, None, "deadline", 5, 67), history)
            self.assertNotIn("retryStop", event)

    def test_a_deadline_after_unpaced_or_connection_failures_is_not_named(self):
        """#1495: the same waits after unpaced 502s, or a connection failure
        right before the deadline, stay the model provider's deadline."""
        self.seed(280)
        for before in ((backend_failure(502),) * 4, (self.busy(30), backend_failure())):
            self.attempts.clear()
            self.sleep.reset_mock()
            self.script_to_deadline(*before)
            status, header, event = self.post_with_headers("300")
            self.assertEqual((status, header, event["reason"]), (502, None, "deadline"), before)
            self.assertGreaterEqual(event["retryWaitSeconds"], 30)
            self.assertNotIn("retryStop", event)

    def test_a_truncated_answer_after_material_paced_waits_stays_truncated(self):
        self.seed(280)
        self.advance_on_sleep()
        self.script((0.5, self.busy(30)), (5, RuntimeError("truncated completion")))
        status, header, event = self.post_with_headers("300")
        self.assertEqual((status, header, event["reason"]), (502, [model_gateway.ANSWER_TRUNCATED_FAILURE], "truncated"))
        self.assertEqual((event["retried"], event["retryWaitSeconds"]), (1, 30))
        self.assertNotIn("retryStop", event)

    def test_the_history_takes_answering_attempts_only_and_never_refuses_a_retry(self):
        """Audit P1 on #1851: with a history of 100 s answers, a 429 at
        150 s of a 250 s call is still retried, and the 5 s answer after it
        succeeds. Failed calls never feed the history; the answering
        attempt's 5 s does, not the 157 s of the whole call."""
        self.advance_on_sleep()
        for _ in range(5):
            self.script((0.5, self.busy(1)), (150, RuntimeError("completion deadline exceeded")))
            self.post_with_headers()
        self.assertEqual(list(self.server.answers._samples), [])
        self.seed(100, 4)
        self.sleep.reset_mock()
        self.attempts.clear()
        self.script((150, self.busy(1)), (5, None))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header, self.waits(), len(self.attempts)), (200, None, [2], 2))
        self.assertEqual((event["outcome"], event["retried"]), ("ok", 1))
        self.assertEqual(list(self.server.answers._samples), [100.0] * 4 + [5.0])

    def abandon_during_wait(self, *steps, advance=0):
        """Posts a call scripted with ``steps`` whose caller leaves during
        the first wait of at least 50 s; the clock moves ``advance`` seconds
        into that wait before the caller leaves. The events."""
        import contextlib, io

        def sleeper(seconds):
            if seconds < 50:
                self.now[0] += seconds
            else:
                self.now[0] += advance
                threading.Event().wait(1.5)  # the caller leaves meanwhile
        self.server.retry_sleep = sleeper
        self.script(*steps)
        out = io.StringIO()
        request = urllib.request.Request(self.base + "/v1/chat/completions", data=json.dumps(REQUEST).encode(),
                                         headers={"Authorization": "Bearer " + TOKEN, model_gateway.CALL_SECONDS_HEADER: "250"})
        with contextlib.redirect_stdout(out):
            with self.assertRaises(OSError):
                urllib.request.urlopen(request, timeout=0.5)
            self.assertTrue(self.server.model_slot.acquire(timeout=10), "the wait was not cancelled")
            self.server.model_slot.release()
        return [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]

    def test_an_abandoned_call_reports_the_retries_it_spent(self):
        """Issue #1849: a call the broker gives up on during a paced wait is
        logged ``abandoned`` with its retries, counting the one it was
        waiting for (audit LOW on #1851: also during the first wait), and
        the waits so far including the one in progress (audit M26)."""
        events = self.abandon_during_wait((0, self.busy(1)), (0, self.busy(100)), (0, None), advance=7)
        self.assertEqual([(e["outcome"], e.get("retried"), e.get("retriedReason"), e.get("retriedStatus"),
                           e.get("retryWaitSeconds")) for e in events],
                         [("abandoned", 2, "backend", 429, 9)])
        self.assertEqual(len(self.attempts), 2)
        self.attempts.clear()
        events = self.abandon_during_wait((0, self.busy(100)), (0, None))
        self.assertEqual([(e["outcome"], e.get("retried"), e.get("retriedStatus")) for e in events],
                         [("abandoned", 1, 429)])
        self.assertEqual(len(self.attempts), 1)

    def test_an_error_that_refuses_attributes_still_reports_its_retries(self):
        """Audit M27 on #1851: the failed event reads the call's own
        Attempts, not an attribute on the error."""
        class Frozen(RuntimeError):
            def __setattr__(self, name, value):
                raise AttributeError(name)
        self.advance_on_sleep()
        self.script((0, self.busy(1)), (5, Frozen("invalid completion")))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, event["outcome"], event["reason"], event["retried"], event["retriedStatus"],
                          event["retryWaitSeconds"]), (502, "failed", "invalid", 1, 429, 2))

    def test_a_call_abandoned_before_its_answer_never_feeds_the_history(self):
        """CodeRabbit on #1851: the caller leaves, then the upstream answers.
        The call's one event is ``abandoned`` and its duration is no answer
        latency."""
        import contextlib, io
        real = self.real

        def complete(request, budget=None, probe=False):
            threading.Event().wait(1.5)  # the caller leaves meanwhile
            self.now[0] += 100
            return real(request, budget, probe)
        self.adapter.complete = complete
        out = io.StringIO()
        request = urllib.request.Request(self.base + "/v1/chat/completions", data=json.dumps(REQUEST).encode(),
                                         headers={"Authorization": "Bearer " + TOKEN, model_gateway.CALL_SECONDS_HEADER: "250"})
        with contextlib.redirect_stdout(out):
            with self.assertRaises(OSError):
                urllib.request.urlopen(request, timeout=0.5)
            self.assertTrue(self.server.model_slot.acquire(timeout=10))
            self.server.model_slot.release()
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        self.assertEqual([e["outcome"] for e in events], ["abandoned"])
        self.assertEqual(list(self.server.answers._samples), [])

    def test_an_unpaced_502_keeps_the_retry_window(self):
        """A 502 with no 429 before it is not pacing: the 60 s window bounds
        it as before (#1634), with no rate-limit header."""
        self.advance_on_sleep()
        self.script(*[(0, backend_failure(502))] * 40)
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header), (502, None))
        self.assertEqual(self.waits(), [2, 5, 10, 20, 23])
        self.assertEqual((event["retried"], event["retryStop"]), (5, model_gateway.STOP_WINDOW))

    def test_an_unpaced_502_that_runs_out_of_budget_is_not_named_paced(self):
        """Audit P2-1: 502s with no 429 before them that exhaust the budget
        stop as ``budget-exhausted``, never as paced, and send no rate-limit
        header (#1495 keeps them a generic provider failure)."""
        self.advance_on_sleep()
        # The ladder on a short call: the third wait leaves under 30 s, its
        # attempt is the last chance, and the next refusal is the stop.
        self.script(*[(0, backend_failure(502))] * 40)
        status, header, event = self.post_with_headers("45")
        self.assertEqual((status, header, self.waits()), (502, None, [2, 5, 10]))
        self.assertEqual(event["retryStop"], "budget-exhausted")
        # A 502 so late that the next wait does not fit before the margin:
        # refused at once, named by the budget, not the window (audit LOW-2).
        self.sleep.reset_mock()
        self.script((40, backend_failure(502)), (0, None))
        status, header, event = self.post_with_headers("45")
        self.assertEqual((status, header, self.waits()), (502, None, []))
        self.assertEqual(event["retryStop"], "budget-exhausted")

    def test_a_connection_failure_in_a_paced_call_keeps_the_window(self):
        """An outage inside a paced call is not pacing: the window bounds it
        and it is never named a rate limit (#1495)."""
        self.advance_on_sleep()
        self.script(*([(0, self.busy(1))] + [(0, backend_failure())] * 40))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header), (502, None))
        self.assertEqual(self.waits(), [2, 5, 10, 20, 23])
        self.assertEqual(event["retryStop"], model_gateway.STOP_WINDOW)
        self.assertNotIn("upstreamStatus", event)
        # On a short call the budget ends it first: an unpaced budget stop,
        # still no rate limit.
        self.sleep.reset_mock()
        self.script(*([(0, self.busy(1))] + [(0, backend_failure())] * 40))
        status, header, event = self.post_with_headers("45")
        self.assertEqual((status, header, self.waits()), (502, None, [2, 5, 10]))
        self.assertEqual(event["retryStop"], model_gateway.STOP_BUDGET)

    def test_a_malformed_or_huge_pacing_hint_is_clamped_or_refused(self):
        """A malformed Retry-After reads as absent (the ladder); one that
        fits is waited; one past the budget, or past any bound, is refused at
        once. A reset hint only lengthens a wait, up to the ladder's top
        step, and is then clamped to the budget like any other wait."""
        self.advance_on_sleep()
        # Without a Retry-After, the busy wait (its jitter pinned at 1.0).
        for after, waits, status in ((None, [1.0], 200), (200, [200], 200),
                                     (model_gateway.RETRY_AFTER_TOO_LONG, [], 502), (241, [], 502)):
            self.attempts.clear()
            self.sleep.reset_mock()
            self.script((0, self.busy(after)), (0, None))
            got, _, event = self.post_with_headers()
            self.assertEqual((got, self.waits()), (status, waits), after)
            if status == 502:
                self.assertEqual(event["retryStop"], model_gateway.STOP_BUDGET_PACED)
        # The documented cap is 30 s (the ladder's top step), asserted as such.
        for reset, wait in ((None, 2), (7, 7), (360, 30)):
            self.sleep.reset_mock()
            error = self.busy(1)
            error.reset_after = reset
            self.script((0, error), (0, None))
            got, _, _ = self.post_with_headers()
            self.assertEqual((got, self.waits()), (200, [wait]), reset)
        # Near the end of the budget the reset hint is clamped to the margin.
        self.sleep.reset_mock()
        error = self.busy(1)
        error.reset_after = 30
        self.script((250 - model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS - 12, error), (0, None))
        got, _, _ = self.post_with_headers()
        # 12 s less the 1 s slack (HINT_SLACK_SECONDS).
        self.assertEqual((got, self.waits()), (200, [11]))

    def test_a_caller_that_leaves_stops_the_waits(self):
        """Issue #1816: the wait between attempts ends as soon as the caller
        disconnects, and no further attempt is made. The real wait (the
        call's cancellation event) is used: a 100 s Retry-After would
        otherwise hold the model slot."""
        import contextlib, io
        self.server.retry_sleep = None
        self.script((0, self.busy(100)), (0, None))
        out = io.StringIO()
        request = urllib.request.Request(self.base + "/v1/chat/completions", data=json.dumps(REQUEST).encode(),
                                         headers={"Authorization": "Bearer " + TOKEN, model_gateway.CALL_SECONDS_HEADER: "250"})
        began = time.perf_counter()
        with contextlib.redirect_stdout(out):
            with self.assertRaises(OSError):
                urllib.request.urlopen(request, timeout=0.5)
            self.assertTrue(self.server.model_slot.acquire(timeout=10), "the wait was not cancelled")
            self.server.model_slot.release()
        self.assertLess(time.perf_counter() - began, 10)
        self.assertEqual(len(self.attempts), 1)
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        self.assertEqual([(e["outcome"], e["reason"]) for e in events], [("abandoned", "caller-disconnected")])

    def test_a_caller_that_leaves_is_logged_abandoned_even_when_the_handler_wakes_first(self):
        """Audit LOW-1: the cancellation wakes the handler, which then fails
        the call. Holding the window open right after the event is set (a
        real 0.3 s pause) must still leave ``abandoned`` as the call's one
        event, never a ``failed`` one with ``retryStop: cancelled``."""
        import contextlib, io
        real_event = threading.Event

        class SlowSet(real_event):
            def set(self):
                super().set()
                real_event().wait(0.3)  # time.sleep is mocked here

        self.server.retry_sleep = None
        self.script((0, self.busy(100)), (0, None))
        out = io.StringIO()
        request = urllib.request.Request(self.base + "/v1/chat/completions", data=json.dumps(REQUEST).encode(),
                                         headers={"Authorization": "Bearer " + TOKEN, model_gateway.CALL_SECONDS_HEADER: "250"})
        with contextlib.redirect_stdout(out), unittest.mock.patch.object(model_gateway.threading, "Event", SlowSet):
            with self.assertRaises(OSError):
                urllib.request.urlopen(request, timeout=0.5)
            self.assertTrue(self.server.model_slot.acquire(timeout=10), "the wait was not cancelled")
            self.server.model_slot.release()
            real_event().wait(0.5)  # let the watcher's delayed set() return
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        self.assertEqual([(e["outcome"], e.get("retryStop")) for e in events], [("abandoned", None)])

    def test_the_retry_stop_is_a_bounded_name(self):
        import contextlib, io
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            model_gateway.log_call("failed", time.monotonic(), 30, reason="backend", retry_stop="paced by admission")
            model_gateway.log_call("ok", time.monotonic(), 30, retry_stop=model_gateway.STOP_BUDGET_PACED)
            model_gateway.log_call("failed", time.monotonic(), 30, reason="backend", retry_stop=model_gateway.STOP_CANCELLED)
        events = [json.loads(line) for line in out.getvalue().splitlines()]
        self.assertEqual([e.get("retryStop") for e in events], [None, None, model_gateway.STOP_CANCELLED])
        self.assertEqual(set(model_gateway.RETRY_STOPS), {"budget-exhausted-while-paced", "budget-exhausted",
                                                         "window-exhausted", "retry-cap", "cancelled",
                                                         "deadline-after-pacing"})
        self.assertEqual(set(model_gateway.PACED_STOPS), {"budget-exhausted-while-paced", "deadline-after-pacing"})

    def test_the_installation_retry_window_bounds_the_waits(self):
        self.advance_on_sleep()
        for window, waits in ((0, []), (10, [2, 5, 3]), (120, [2, 5, 10, 20, 30, 30, 23])):
            self.server.retry_window = window
            self.attempts.clear()
            self.sleep.reset_mock()
            self.script(*[(0, backend_failure(503))] * 40)
            status, _, event = self.post_with_headers()
            self.assertEqual(status, 502)
            self.assertEqual(self.waits(), waits, window)
            self.assertEqual(event.get("retried"), len(waits) or None)
            self.assertEqual(event.get("retryWaitSeconds"), sum(waits) or None)
        # A window of 0 turns retries off for a paced call too (issue #1816).
        self.server.retry_window = 0
        self.sleep.reset_mock()
        self.script(*[(0, self.busy(1))] * 40)
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header, self.waits(), event["retryStop"]),
                         (502, [model_gateway.RATE_LIMITED_FAILURE], [], model_gateway.STOP_WINDOW))

    def test_the_retry_window_setting_is_validated(self):
        env = "AI_SDLC_MODEL_RETRY_WINDOW_SECONDS"  # the chart's modelGateway.retryWindowSeconds
        self.assertEqual(model_gateway.retry_window({}), 60)
        self.assertEqual(model_gateway.retry_window({env: ""}), 60)
        for raw, value in (("0", 0), ("1", 1), ("90", 90), ("600", 600)):
            self.assertEqual(model_gateway.retry_window({env: raw}), value)
        for raw in ("601", "-1", "1.5", "060", " 60", "60s", "\u0661", "1000", "abc"):
            with self.assertRaisesRegex(RuntimeError, "^model retry window invalid$"):
                model_gateway.retry_window({env: raw})

    # Issue #1650: the independent review's per-call budget on a paced
    # provider. The reviewer's window (reviewCallSeconds, default 170) reaches
    # the gateway as about 157 s; the provider stalled about 135 s and then
    # answered 502, which left about 20 s, below the 30 s minimum.
    REVIEW_BUDGET = "157"

    def test_a_review_call_survives_a_stall_then_502_when_the_next_call_is_fast(self):
        self.advance_on_sleep()
        self.script((135, backend_failure(502)), (4, None))
        status, header, event = self.post_with_headers(self.REVIEW_BUDGET)
        self.assertEqual((status, header), (200, None))
        self.assertEqual((event["outcome"], event["retried"], event["retriedReason"], event["retriedStatus"]), ("ok", 1, "backend", 502))
        # The 502's first backoff step, then the one last-chance retry on what
        # is left of the call, ending at its original deadline.
        self.assertEqual(self.waits(), [model_gateway.TRANSIENT_BACKOFF_SECONDS[0]])
        (start, first), (retry_start, retry_seconds) = self.attempts
        self.assertEqual(first, 157)
        self.assertAlmostEqual(retry_start + retry_seconds, start + 157)
        self.assertAlmostEqual(retry_seconds, 157 - 135 - model_gateway.TRANSIENT_BACKOFF_SECONDS[0])
        self.assertLess(retry_seconds, model_gateway.TRANSIENT_RETRY_MIN_SECONDS)

    def test_a_last_chance_retry_that_runs_out_of_time_names_the_providers_failure(self):
        self.advance_on_sleep()
        # The retry ran into its own short deadline: the call fails with the
        # 502 before it, a provider failure, never a deadline.
        self.script((135, backend_failure(502)), (20, RuntimeError("completion deadline exceeded")))
        status, header, event = self.post_with_headers(self.REVIEW_BUDGET)
        self.assertEqual((status, header), (502, None))
        self.assertEqual((event["outcome"], event["reason"], event["retried"], event["upstreamStatus"]), ("failed", "backend", 1, 502))
        # A rate limit before it keeps its name for the broker
        # (model-provider-rate-limited).
        self.attempts.clear()
        self.sleep.reset_mock()
        self.script((135, self.busy()), (20, RuntimeError("completion deadline exceeded")))
        status, header, event = self.post_with_headers(self.REVIEW_BUDGET)
        self.assertEqual((status, header, event["upstreamStatus"]), (502, [model_gateway.RATE_LIMITED_FAILURE], 429))
        # A real upstream answer on the last chance is reported as itself.
        self.attempts.clear()
        self.sleep.reset_mock()
        self.script((135, backend_failure(502)), (1, self.busy()), (0, None))
        status, header, event = self.post_with_headers(self.REVIEW_BUDGET)
        self.assertEqual((status, header, event["upstreamStatus"]), (502, [model_gateway.RATE_LIMITED_FAILURE], 429))

    def test_only_a_last_chance_deadline_names_the_failure_before_it(self):
        self.advance_on_sleep()
        # A request the upstream cannot take on the last chance is reported as
        # itself (HTTP 413, upstream-request-too-large), never as the 502
        # before it, and keeps its own size retry.
        too_large = wrapper.UpstreamRequestTooLarge()
        too_large.size_retries = 1
        self.script((135, backend_failure(502)), (1, too_large))
        status, header, event = self.post_with_headers(self.REVIEW_BUDGET)
        self.assertEqual((status, header), (413, None))
        self.assertEqual((event["outcome"], event["reason"], event["retried"], event["retriedReason"], event["retriedStatus"]),
                         ("failed", "upstream-request-too-large", 1, "backend", 502))
        self.assertEqual(event.get("sizeRetried"), 1)
        self.assertNotIn("upstreamStatus", event)
        # Any other upstream status on the last chance is reported as itself.
        for failure_status in (400, 401, 404):
            self.attempts.clear()
            self.sleep.reset_mock()
            self.script((135, backend_failure(502)), (1, backend_failure(failure_status)))
            status, header, event = self.post_with_headers(self.REVIEW_BUDGET)
            self.assertEqual((status, event["reason"], event["upstreamStatus"]), (502, "backend", failure_status), failure_status)
        # A degenerate answer keeps its own class and guard counter.
        self.attempts.clear()
        self.sleep.reset_mock()
        self.script((135, backend_failure(502)), (1, adapters.DegenerateCompletion(1)))
        status, _, event = self.post_with_headers(self.REVIEW_BUDGET)
        self.assertEqual((status, event["reason"], event["degenerateRetries"], event["retried"]), (400, "degenerate", 1, 1))
        # A last-chance deadline after a 502 or a 429 still names that cause.
        for cause, expected in ((backend_failure(502), (None, 502)), (self.busy(), ([model_gateway.RATE_LIMITED_FAILURE], 429))):
            self.attempts.clear()
            self.sleep.reset_mock()
            self.script((135, cause), (20, RuntimeError("completion deadline exceeded")))
            status, header, event = self.post_with_headers(self.REVIEW_BUDGET)
            self.assertEqual((status, header, event["reason"], event["upstreamStatus"]), (502, expected[0], "backend", expected[1]))

    def test_call_with_retries_masks_only_a_last_chance_deadline(self):
        self.advance_on_sleep()
        too_large = wrapper.UpstreamRequestTooLarge()
        for last, raised in ((RuntimeError("completion deadline exceeded"), "completion backend failed"),
                             (too_large, "upstream request too large")):
            outcomes = [(135, backend_failure(502)), (1, last)]
            def call(budget):
                cost, failure = outcomes.pop(0)
                self.now[0] += cost
                raise failure
            with self.assertRaises(Exception) as raised_error:
                model_gateway.call_with_retries(call, 157, window=60, last_chance=model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
            self.assertEqual(str(raised_error.exception), raised)
            self.assertEqual(model_gateway.failure_class(raised_error.exception),
                             "backend" if last is not too_large else "upstream-request-too-large")
            self.assertTrue(raised_error.exception.attempts.last_chance)

    def test_a_call_makes_at_most_one_last_chance_retry(self):
        self.advance_on_sleep()
        # Two fast 502s after the stall: the second is not retried, although
        # more than the last-chance minimum is still left.
        self.script((135, backend_failure(502)), (1, backend_failure(502)), (0, None))
        status, _, event = self.post_with_headers(self.REVIEW_BUDGET)
        self.assertEqual((status, len(self.attempts), event["retried"]), (502, 2, 1))
        self.assertEqual(self.waits(), [model_gateway.TRANSIENT_BACKOFF_SECONDS[0]])

    def test_the_last_chance_is_the_gateways_alone(self):
        # The startup benchmark and the installer's probe keep the 30 s
        # minimum: call_with_retries admits the last chance only when asked.
        self.advance_on_sleep()
        calls = []
        def call(budget):
            calls.append(budget)
            self.now[0] += 135
            raise backend_failure(502)
        with self.assertRaises(Exception):
            model_gateway.call_with_retries(call, 157, window=60)
        self.assertEqual(len(calls), 1)

    def test_the_call_window_setting_is_validated(self):
        env = model_gateway.CALL_WINDOW_ENV
        self.assertIsNone(model_gateway.call_window({}))
        self.assertIsNone(model_gateway.call_window({env: ""}))
        for raw, value in (("1", 1), ("170", 170), ("600", 600)):
            self.assertEqual(model_gateway.call_window({env: raw}), value)
        for raw in ("0", "601", "-1", "1.5", "0170", " 170", "170s", "\u0661", "1000", "abc"):
            with self.assertRaisesRegex(RuntimeError, "^model call window invalid$"):
                model_gateway.call_window({env: raw})

    def test_a_retry_failing_otherwise_reports_its_own_reason(self):
        degenerate = adapters.DegenerateCompletion(1)
        self.script((5, backend_failure()), (20, degenerate))
        status, _, event = self.post()
        self.assertEqual(status, 400)
        self.assertEqual((event["reason"], event["retried"], event["retriedReason"], event["degenerateRetries"]), ("degenerate", 1, "backend", 1))

    def test_the_upstream_http_status_is_recorded_so_a_credential_is_told_from_a_rate_limit(self):
        # A failed call answered with an HTTP error names its status.
        for failure, expected in ((backend_failure(401), 401), (backend_failure(403), 403), (backend_failure(404), 404),
                                  (backend_failure(), None), (backend_failure(0), None),
                                  (RuntimeError("completion deadline exceeded"), None)):
            self.script((5, failure))
            _, _, event = self.post()
            self.assertEqual(event.get("upstreamStatus"), expected, failure)
        # A retried call names the first attempt's status, whatever the outcome.
        self.script((0, self.busy(1)), (1, None))
        _, _, event = self.post()
        self.assertEqual((event["outcome"], event["retriedStatus"]), ("ok", 429))
        self.assertNotIn("upstreamStatus", event)
        self.script((0, self.busy(1)), *[(0, backend_failure(503))] * model_gateway.TRANSIENT_RETRIES)
        _, _, event = self.post()
        self.assertEqual((event["outcome"], event["retriedStatus"], event["upstreamStatus"]), ("failed", 429, 503))
        # A connection failure has no status to record.
        self.script((0, backend_failure()), (1, None))
        _, _, event = self.post()
        self.assertEqual(event["retried"], 1)
        self.assertNotIn("retriedStatus", event)

    def test_policy_and_contract_failures_are_never_retried(self):
        for failure, status in ((ValueError("invalid completion"), 400), (ValueError("invalid proposed tool"), 400),
                                (ValueError("truncated completion"), 502), (adapters.DegenerateCompletion(1), 400),
                                (ValueError("completion response exceeded bound"), 400),
                                (RuntimeError("completion deadline exceeded"), 502), (RuntimeError("upstream status"), 502),
                                (RuntimeError("model upstream unavailable"), 502), (RuntimeError("anything else"), 502),
                                (backend_failure(400), 502), (backend_failure(401), 502), (backend_failure(403), 502),
                                (backend_failure(404), 502), (backend_failure(409), 502), (backend_failure(422), 502),
                                (backend_failure(500), 502),
                                (backend_failure(302), 502), (backend_failure(0), 502)):
            self.attempts.clear()
            self.script((5, failure), (5, None))
            got, _, event = self.post()
            self.assertEqual((got, event["outcome"], len(self.attempts)), (status, "failed", 1), failure)
            self.assertNotIn("retried", event)
        self.sleep.assert_not_called()

    def test_a_truncated_answer_is_named_for_the_broker_and_never_retried(self):
        """Issue #1846: an answer cut at the token limit is not retried (the
        same request would be cut again); it is answered 502 with the
        answer-truncated failure header, never with upstream text, and its
        one event stays failed/truncated. No other failure carries it."""
        self.attempts.clear()
        self.script((5, ValueError("truncated completion secret-fixture")), (5, None))
        status, header, event = self.post_with_headers()
        self.assertEqual((status, header), (502, [model_gateway.ANSWER_TRUNCATED_FAILURE]))
        self.assertEqual((event["outcome"], event["reason"], len(self.attempts)), ("failed", "truncated", 1))
        self.assertNotIn("retried", event)
        for failure in (ValueError("invalid completion"), adapters.DegenerateCompletion(1),
                        RuntimeError("completion deadline exceeded"), backend_failure(500)):
            self.script((5, failure), (5, None))
            status, header, event = self.post_with_headers()
            self.assertNotEqual(header, [model_gateway.ANSWER_TRUNCATED_FAILURE], failure)
            self.assertNotEqual(event["reason"], "truncated", failure)
        self.sleep.assert_not_called()

    def test_a_refused_request_is_not_retried(self):
        def counted(request, seconds=None, probe=False):
            self.attempts.append((self.now[0], seconds))
            return self.real(request, seconds, probe)
        self.adapter.complete = counted
        bad = dict(REQUEST, tool_choice={"type": "function", "function": {"name": "write_file"}})
        status, _ = self.call("/v1/chat/completions", bad)
        self.assertEqual((status, len(self.attempts)), (400, 1))

    def test_a_retry_never_exceeds_the_calls_deadline(self):
        minimum = model_gateway.TRANSIENT_RETRY_MIN_SECONDS + model_gateway.TRANSIENT_BACKOFF_SECONDS[0]
        # Exactly the minimum (with the first backoff) left: retried, ending at the deadline.
        self.script((250 - minimum, backend_failure()), (0, None))
        self.advance_on_sleep()
        status, _, event = self.post()
        self.assertEqual((status, event.get("retried")), (200, 1))
        (start, _), (retry_start, retry_seconds) = self.attempts
        self.assertEqual(retry_start + retry_seconds, start + 250)
        self.assertEqual(retry_seconds, model_gateway.TRANSIENT_RETRY_MIN_SECONDS)
        # Less than that left but at least the last-chance minimum: the one
        # last-chance retry (issue #1650), also ending at the deadline.
        self.attempts.clear()
        self.sleep.reset_mock()
        self.script((250 - minimum + 0.5, backend_failure(503)), (0, None))
        status, _, event = self.post()
        self.assertEqual((status, event.get("retried")), (200, 1))
        (start, _), (retry_start, retry_seconds) = self.attempts
        self.assertEqual(retry_start + retry_seconds, start + 250)
        self.assertEqual(retry_seconds, model_gateway.TRANSIENT_RETRY_MIN_SECONDS - 0.5)
        # Less than the last-chance minimum left: fails at once, without a pause.
        last = model_gateway.TRANSIENT_RETRY_LAST_CHANCE_SECONDS + model_gateway.TRANSIENT_BACKOFF_SECONDS[0]
        self.attempts.clear()
        self.sleep.reset_mock()
        self.script((250 - last + 0.5, backend_failure(503)), (0, None))
        status, _, event = self.post()
        self.assertEqual((status, len(self.attempts), event["reason"]), (502, 1, "backend"))
        self.assertNotIn("retried", event)
        self.sleep.assert_not_called()
        # A call budget below the last-chance minimum and its wait never
        # leaves room for a retry.
        self.attempts.clear()
        self.script((0, backend_failure()), (0, None))
        status, _, event = self.post(str(last - 1))
        self.assertEqual((status, len(self.attempts)), (502, 1))

    def test_an_adapter_that_ignores_the_deadline_is_not_retried(self):
        self.adapter.honors_deadline = False
        self.script((1, backend_failure()), (1, None))
        status, _, event = self.post()
        self.assertEqual((status, len(self.attempts)), (502, 1))
        self.assertNotIn("retried", event)

    def test_transient_classification(self):
        self.assertTrue(model_gateway.transient(backend_failure()))
        for status in (429, 502, 503, 504, 529):
            self.assertTrue(model_gateway.transient(backend_failure(status)))
        for status in (0, 302, 400, 401, 403, 404, 413, 500):
            self.assertFalse(model_gateway.transient(backend_failure(status)))
        for error in (RuntimeError("completion deadline exceeded"), ValueError("invalid completion"), RuntimeError("upstream status"),
                      adapters.DegenerateCompletion(0), ValueError("truncated completion")):
            self.assertFalse(model_gateway.transient(error))


class UpstreamTransientRetryTests(UpstreamCase):
    """The real adapters against an upstream that fails once: the broker sees one answer."""

    def gateway(self, adapter):
        os.environ["CODEX_WRAPPER_TOKEN"] = TOKEN
        self.addCleanup(os.environ.pop, "CODEX_WRAPPER_TOKEN", None)
        server = model_gateway.GatewayServer(("127.0.0.1", 0), model_gateway.GatewayHandler, adapter)
        server.profile = {"timeoutSeconds": 120}
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        sleep = unittest.mock.patch.object(model_gateway.time, "sleep")
        server.retry_sleep = sleep.start()
        self.addCleanup(sleep.stop)
        return "http://127.0.0.1:%d/v1/chat/completions" % server.server_address[1]

    def post(self, url):
        import contextlib, io
        out = io.StringIO()
        request = urllib.request.Request(url, data=json.dumps(REQUEST).encode(), headers={"Authorization": "Bearer " + TOKEN})
        with contextlib.redirect_stdout(out):
            try:
                with urllib.request.urlopen(request, timeout=10) as response:
                    status, answer = response.status, json.loads(response.read())
            except urllib.error.HTTPError as error:
                status, answer = error.code, json.loads(error.read())
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        return status, answer, events

    def flaky(self, first_status, then):
        replies = [(first_status, {"error": {"message": "x"}}, {}), then]
        FakeUpstream.reply = lambda body: replies.pop(0) if len(replies) > 1 else replies[0]

    def test_openai_upstream_502_then_answer_is_one_call_with_one_answer(self):
        url = self.gateway(adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "local-model", 120))
        self.flaky(502, (200, openai_reply("", READ_CALL, {"prompt_tokens": 7, "completion_tokens": 3}), {}))
        status, answer, events = self.post(url)
        self.assertEqual(status, 200)
        self.assertEqual(answer["choices"][0]["message"]["tool_calls"][0]["function"]["name"], "read_file")
        self.assertEqual(len(FakeUpstream.seen), 2)
        self.assertEqual(FakeUpstream.seen[0][2], FakeUpstream.seen[1][2])  # the same request, unchanged
        self.assertEqual([(e["outcome"], e.get("retried"), e.get("retriedReason"), e.get("promptTokens")) for e in events],
                         [("ok", 1, "backend", 7)])

    def test_anthropic_upstream_overloaded_then_answer_is_retried(self):
        adapter = adapters.AnthropicAdapter(self.base + "/v1/messages", "claude-test", 120, "k" * 40)
        url = self.gateway(adapter)
        self.flaky(529, (200, {"role": "assistant", "content": [{"type": "text", "text": "done"}], "stop_reason": "end_turn",
                               "usage": {"input_tokens": 5, "output_tokens": 1}}, {}))
        status, answer, events = self.post(url)
        self.assertEqual((status, answer["choices"][0]["message"]["content"]), (200, "done"))
        self.assertEqual(len(FakeUpstream.seen), 2)
        self.assertEqual([(e["outcome"], e.get("retried")) for e in events], [("ok", 1)])

    def test_openai_upstream_busy_then_answer_honours_retry_after(self):
        url = self.gateway(adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "local-model", 120))
        # The jitter is pinned low: the 2 s Retry-After is the longer wait.
        jitter = unittest.mock.patch.object(model_gateway.random, "uniform", return_value=0.8)
        jitter.start()
        self.addCleanup(jitter.stop)
        replies = [(429, {"error": {"message": "local model service busy"}}, {"Retry-After": "2"}),
                   (200, openai_reply("", READ_CALL, {"prompt_tokens": 7, "completion_tokens": 3}), {})]
        FakeUpstream.reply = lambda body: replies.pop(0)
        status, _, events = self.post(url)
        self.assertEqual((status, len(FakeUpstream.seen)), (200, 2))
        model_gateway.time.sleep.assert_called_once_with(2)
        self.assertEqual([(e["outcome"], e.get("retried")) for e in events], [("ok", 1)])
        # Busy every time: the call fails after its bounded retries.
        FakeUpstream.seen = []
        FakeUpstream.reply = (429, {"error": {"message": "local model service busy"}}, {})
        status, _, events = self.post(url)
        retries = model_gateway.TRANSIENT_RETRIES
        self.assertEqual((status, len(FakeUpstream.seen)), (502, retries + 1))
        self.assertEqual([(e["reason"], e.get("retried")) for e in events], [("backend", retries)])

    def test_openai_upstream_refusing_connections_then_answering_is_one_call(self):
        """A real refused connection (nothing listens on port 1) until about
        5 s of backoff have been waited, then the live upstream: issue #1550."""
        adapter = adapters.OpenAIAdapter("http://127.0.0.1:1/v1/chat/completions", "local-model", 120)
        url = self.gateway(adapter)
        FakeUpstream.reply = (200, openai_reply("", READ_CALL, {"prompt_tokens": 7, "completion_tokens": 3}), {})
        waited = []
        def wait(seconds):
            waited.append(seconds)
            if sum(waited) >= 5:
                adapter.url = self.base + "/v1/chat/completions"
        model_gateway.time.sleep.side_effect = wait
        status, _, events = self.post(url)
        self.assertEqual((status, len(FakeUpstream.seen)), (200, 1))
        self.assertEqual(len(waited), 2)
        self.assertTrue(all(lo <= w <= hi for w, (lo, hi) in zip(waited, (
            (2 * (1 - model_gateway.TRANSIENT_BACKOFF_JITTER), 2 * (1 + model_gateway.TRANSIENT_BACKOFF_JITTER)),
            (5 * (1 - model_gateway.TRANSIENT_BACKOFF_JITTER), 5 * (1 + model_gateway.TRANSIENT_BACKOFF_JITTER))))), waited)
        self.assertEqual([(e["outcome"], e.get("retried"), e.get("retriedReason")) for e in events], [("ok", 2, "backend")])
        # The recorded wait is measured, and this mocked sleep takes no time.
        self.assertLess(events[0].get("retryWaitSeconds", 0), 1)

    def test_openai_upstream_busy_with_an_oversized_retry_after_is_not_retried(self):
        """A Retry-After past the kept bound must not degrade to ``None`` and a
        jittered retry (issue #1012): the gateway refuses the retry."""
        url = self.gateway(adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "local-model", 120))
        for header in ("601", "3600"):
            FakeUpstream.seen = []
            model_gateway.time.sleep.reset_mock()
            replies = [(429, {"error": {"message": "local model service busy"}}, {"Retry-After": header}),
                       (200, openai_reply("", READ_CALL), {})]
            FakeUpstream.reply = lambda body: replies.pop(0)
            status, _, events = self.post(url)
            self.assertEqual((status, len(FakeUpstream.seen)), (502, 1), header)
            model_gateway.time.sleep.assert_not_called()
            self.assertEqual([(e["reason"], e.get("retried")) for e in events], [("backend", None)])

    def test_a_retry_after_past_the_int_limit_fails_as_backend_not_other(self):
        """A digit-only Retry-After longer than Python's ``int()`` digit limit
        must not raise out of the HTTPError handler (issue #1012): it used to
        escape as an unclassified 400 and skip ``failure.close()``."""
        url = self.gateway(adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "local-model", 120))
        FakeUpstream.reply = (429, {"error": {"message": "local model service busy"}}, {"Retry-After": "9" * 5000})
        status, _, events = self.post(url)
        self.assertEqual((status, len(FakeUpstream.seen)), (502, 1))
        self.assertEqual([(e["reason"], e.get("retried")) for e in events], [("backend", None)])

    def test_retry_after_is_read_only_as_whole_seconds(self):
        import email.message
        too_long = adapters.RETRY_AFTER_TOO_LONG
        for values, expected in (([], None), (["5"], 5), ([" 12 "], 12), (["0"], 0), (["030"], 30), (["600"], 600),
                                 (["601"], too_long), (["999"], too_long), (["3600"], too_long), (["9" * 5000], too_long),
                                 (["-1"], None), (["1.5"], None), (["Wed, 21 Oct 2026 07:28:00 GMT"], None),
                                 (["1", "2"], None), (["\u00b2"], None)):
            headers = email.message.Message()
            for value in values:
                headers["Retry-After"] = value
            self.assertEqual(adapters.retry_after(headers), expected, values)
        self.assertIsNone(adapters.retry_after(None))

    def test_upstream_client_errors_are_not_retried(self):
        url = self.gateway(adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "local-model", 120))
        for status in (400, 401, 500):
            FakeUpstream.seen = []
            self.flaky(status, (200, openai_reply("ok"), {}))
            got, _, events = self.post(url)
            self.assertEqual((got, len(FakeUpstream.seen)), (502, 1), status)
            self.assertEqual([(e["reason"], e.get("retried")) for e in events], [("backend", None)])

    def test_the_adapter_tags_upstream_http_statuses_without_changing_the_message(self):
        adapter = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "local-model", 120)
        for status in (502, 404):
            FakeUpstream.reply = (status, {"error": "x"}, {})
            with self.assertRaises(RuntimeError) as failure:
                adapter.complete(REQUEST)
            self.assertEqual((str(failure.exception), failure.exception.upstream_status), ("completion backend failed", status))
        # A refused connection carries no status and is transient.
        closed = adapters.OpenAIAdapter("http://127.0.0.1:1/v1/chat/completions", "local-model", 120)
        with self.assertRaises(RuntimeError) as failure:
            closed.complete(REQUEST)
        self.assertEqual(str(failure.exception), "completion backend failed")
        self.assertTrue(model_gateway.transient(failure.exception))


class ToolNarrowingTests(unittest.TestCase):
    def test_allowlist_is_optional_and_strictly_parsed(self):
        self.assertIsNone(wrapper.tool_allowlist({}))
        self.assertEqual(wrapper.tool_allowlist({wrapper.TOOLS_ENV: "read_file,list_dir,search_text,code_query"}), REVIEW_TOOLS)
        for bad in ("", ",", "read_file,", "read_file,read_file", "read file", "1tool", ",".join("t%d" % i for i in range(65))):
            with self.subTest(bad=bad[:40]), self.assertRaises(RuntimeError):
                wrapper.tool_allowlist({wrapper.TOOLS_ENV: bad})

    def test_without_an_allowlist_the_request_is_untouched(self):
        request = dict(REVIEW_REQUEST)
        narrowed, withheld = wrapper.narrow_tools(request, None)
        self.assertIs(narrowed, request)
        self.assertEqual(withheld, 0)
        # Even a malformed request passes through unchanged, to be refused later as before.
        malformed = {"tools": "x"}
        self.assertIs(wrapper.narrow_tools(malformed, None)[0], malformed)

    def test_only_allowlisted_tools_remain_in_request_order_and_none_is_added(self):
        reordered = dict(REVIEW_REQUEST, tools=list(reversed(SCC_TOOLS)))
        for request in (REVIEW_REQUEST, reordered):
            original = json.dumps(request, sort_keys=True)
            narrowed, withheld = wrapper.narrow_tools(request, REVIEW_TOOLS)
            names = [t["function"]["name"] for t in narrowed["tools"]]
            self.assertEqual(names, [t["function"]["name"] for t in request["tools"] if t["function"]["name"] in REVIEW_TOOLS])
            self.assertEqual(withheld, len(SCC_TOOLS) - 4)
            self.assertEqual(json.dumps(request, sort_keys=True), original)
            self.assertEqual({k: v for k, v in narrowed.items() if k != "tools"}, {k: v for k, v in request.items() if k != "tools"})
            # Definitions that remain are passed through byte for byte.
            self.assertTrue(all(t in request["tools"] for t in narrowed["tools"]))
        partial = dict(REVIEW_REQUEST, tools=[tool("read_file"), tool("run_shell")])
        self.assertEqual([t["function"]["name"] for t in wrapper.narrow_tools(partial, REVIEW_TOOLS)[0]["tools"]], ["read_file"])
        toolless = {"model": "codex-cli", "messages": REVIEW_REQUEST["messages"]}
        self.assertEqual(wrapper.narrow_tools(toolless, REVIEW_TOOLS), (toolless, 0))

    def test_tool_choice_for_a_withheld_tool_is_refused(self):
        for choice in ({"type": "function", "function": {"name": "run_shell"}},
                       {"type": "function", "function": {"name": "not_offered"}},
                       {"type": "function", "function": "run_shell"}):
            with self.subTest(choice=choice), self.assertRaises(ValueError):
                wrapper.narrow_tools(dict(REVIEW_REQUEST, tool_choice=choice), REVIEW_TOOLS)
        with self.assertRaises(ValueError):
            wrapper.narrow_tools(dict(REVIEW_REQUEST, tools=[tool("run_shell")], tool_choice="required"), REVIEW_TOOLS)
        kept = {"type": "function", "function": {"name": "read_file"}}
        for choice in (kept, "auto", "none", "required"):
            narrowed, _ = wrapper.narrow_tools(dict(REVIEW_REQUEST, tool_choice=choice), REVIEW_TOOLS)
            self.assertEqual(narrowed["tool_choice"], choice)

    def test_malformed_tools_are_refused_as_before(self):
        for bad in (dict(REVIEW_REQUEST, tools="read_file"), dict(REVIEW_REQUEST, tools=[{"type": "function"}]),
                    dict(REVIEW_REQUEST, tools=[tool("read_file"), tool("read_file")]),
                    dict(REVIEW_REQUEST, tools=[{"type": "other", "function": {"name": "read_file"}}]),
                    dict(REVIEW_REQUEST, tools=[tool("run_shell")] * 65)):
            with self.subTest(bad=str(bad["tools"])[:40]):
                with self.assertRaises(ValueError):
                    wrapper.narrow_tools(bad, REVIEW_TOOLS)
                with self.assertRaises(ValueError):
                    wrapper.validate_request(bad)


class ReviewGatewayTests(unittest.TestCase):
    """The gateway with the review allowlist: the adapter sees only allowed tools."""
    call = GatewayTests.call

    def setUp(self):
        GatewayTests.setUp(self)
        self.addCleanup(GatewayTests.tearDown, self)
        self.server.tools = REVIEW_TOOLS
        original = model_benchmark.time.monotonic
        model_benchmark.time.monotonic = lambda: self.clock[0]
        try:
            model_gateway.run_benchmark(self.server, 16384, 4096, attempts=1)
        finally:
            model_benchmark.time.monotonic = original
        self.seen = []
        real = self.adapter.complete
        def recording(request, seconds=None, probe=False):
            self.seen.append(request)
            return real(request, seconds, probe)
        self.adapter.complete = recording

    def test_upstream_sees_only_allowlisted_tools_and_the_event_counts_the_rest(self):
        import contextlib, io
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            status, answer = self.call("/v1/chat/completions", REVIEW_REQUEST)
        self.assertEqual(status, 200)
        self.assertEqual(answer["choices"][0]["message"]["tool_calls"][0]["function"]["name"], "read_file")
        self.assertEqual([t["function"]["name"] for t in self.seen[0]["tools"]], ["read_file", "list_dir", "search_text", "code_query"])
        event = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line][0]
        self.assertEqual(event["toolsWithheld"], 9)
        self.assertNotIn("run_shell", out.getvalue())

    def test_withheld_tool_choice_is_refused_before_the_model_and_logged(self):
        import contextlib, io
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            status, _ = self.call("/v1/chat/completions",
                                  dict(REVIEW_REQUEST, tool_choice={"type": "function", "function": {"name": "run_shell"}}))
        self.assertEqual(status, 400)
        self.assertEqual(self.seen, [])
        event = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line][0]
        # Refused before the model, never forwarded (issue #1747).
        self.assertEqual((event["outcome"], event["reason"]), ("refused", "tool-allowlist"))

    def test_a_proposal_for_a_withheld_tool_is_unknown(self):
        def shell(request, seconds=None, probe=False):
            names = {t["function"]["name"] for t in request["tools"]}
            message = adapters.assistant_message("", [{"name": "run_shell", "arguments": "{}"}], names)
            return adapters.Completion(message, 1, 1, False)
        self.adapter.complete = shell
        self.assertEqual(self.call("/v1/chat/completions", REVIEW_REQUEST)[0], 400)

    def test_requests_without_tools_are_unchanged(self):
        request = {"model": "codex-cli", "messages": REVIEW_REQUEST["messages"]}
        self.assertEqual(self.call("/v1/chat/completions", request)[0], 200)
        self.assertEqual(self.seen, [request])


class OpenAIUpstreamNarrowingTests(UpstreamCase):
    def test_the_openai_upstream_payload_carries_only_the_narrowed_tools(self):
        FakeUpstream.reply = (200, openai_reply(calls=READ_CALL), {})
        adapter = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "qwen3-coder", 5)
        narrowed, _ = wrapper.narrow_tools(dict(REVIEW_REQUEST, tool_choice="auto"), REVIEW_TOOLS)
        adapter.complete(narrowed)
        sent = FakeUpstream.seen[0][2]
        self.assertEqual([t["function"]["name"] for t in sent["tools"]], ["read_file", "list_dir", "search_text", "code_query"])
        self.assertEqual(sent["tool_choice"], "auto")
        FakeUpstream.reply = (200, openai_reply(calls=[{"id": "y", "type": "function",
                                                        "function": {"name": "run_shell", "arguments": "{}"}}]), {})
        with self.assertRaises(ValueError):
            adapter.complete(narrowed)


# The review broker's last permitted turn (modelbroker.finalReviewTurnPayload):
# SCC's tools and tool history kept, tool_choice "none", and the fixed note.
FINAL_TURN_NOTE = "This is your last turn: give the final verdict now in the required format."
FINAL_TURN_REQUEST = dict(REVIEW_REQUEST, tool_choice="none", messages=[
    {"role": "system", "content": "Review."},
    {"role": "user", "content": "Review the candidate."},
    {"role": "assistant", "content": None, "tool_calls": READ_CALL},
    {"role": "tool", "tool_call_id": "x", "content": "# Title"},
    {"role": "user", "content": FINAL_TURN_NOTE}])


class FinalReviewTurnTests(UpstreamCase):
    def test_review_gateway_keeps_tools_and_tool_choice_none(self):
        narrowed, withheld = wrapper.narrow_tools(FINAL_TURN_REQUEST, REVIEW_TOOLS)
        self.assertEqual((narrowed["tool_choice"], withheld), ("none", len(SCC_TOOLS) - 4))
        self.assertEqual(narrowed["messages"], FINAL_TURN_REQUEST["messages"])
        wrapper.validate_request(narrowed)

    def test_anthropic_payload_keeps_tools_for_the_history_and_forbids_calls(self):
        FakeUpstream.reply = (200, {"role": "assistant", "content": [{"type": "text", "text": "Fine.\nVERDICT: approve"}]}, {})
        narrowed, _ = wrapper.narrow_tools(FINAL_TURN_REQUEST, REVIEW_TOOLS)
        adapter = adapters.AnthropicAdapter(self.base + "/v1/messages", "claude-sonnet-5-5", 5, "key-1")
        result = adapter.complete(narrowed)
        self.assertEqual(result.message["content"], "Fine.\nVERDICT: approve")
        sent = FakeUpstream.seen[0][2]
        # The Messages API requires tool definitions while the history holds
        # tool_use/tool_result blocks; "none" forbids a new call.
        self.assertEqual(sent["tool_choice"], {"type": "none"})
        self.assertEqual([t["name"] for t in sent["tools"]], ["read_file", "list_dir", "search_text", "code_query"])
        self.assertEqual([t["role"] for t in sent["messages"]], ["user", "assistant", "user"])
        self.assertEqual(sent["messages"][1]["content"], [{"type": "tool_use", "id": "x", "name": "read_file", "input": {"path": "README.md"}}])
        self.assertEqual(sent["messages"][2]["content"], [{"type": "tool_result", "tool_use_id": "x", "content": "# Title"},
                                                         {"type": "text", "text": FINAL_TURN_NOTE}])
        used = {block["id"] for turn in sent["messages"] for block in turn["content"] if block["type"] == "tool_use"}
        answered = {block["tool_use_id"] for turn in sent["messages"] for block in turn["content"] if block["type"] == "tool_result"}
        self.assertEqual(used, answered)

    def test_openai_payload_passes_tool_choice_none_upstream(self):
        FakeUpstream.reply = (200, openai_reply(content="Fine.\nVERDICT: approve"), {})
        narrowed, _ = wrapper.narrow_tools(FINAL_TURN_REQUEST, REVIEW_TOOLS)
        adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "qwen3-coder", 5).complete(narrowed)
        sent = FakeUpstream.seen[0][2]
        self.assertEqual((sent["tool_choice"], len(sent["tools"])), ("none", 4))
        self.assertEqual(sent["messages"][-1], {"role": "user", "content": FINAL_TURN_NOTE})


@unittest.skipUnless(os.environ.get("AI_SDLC_TEST_MODEL_UPSTREAM"), "requires a real OpenAI-compatible upstream")
class RealUpstreamTests(unittest.TestCase):
    def test_real_upstream_benchmarks_and_proposes_a_valid_tool_call(self):
        adapter = adapters.adapter_from_environ({"AI_SDLC_MODEL_ADAPTER": "openai",
                                                 "AI_SDLC_MODEL_UPSTREAM_URL": os.environ["AI_SDLC_TEST_MODEL_UPSTREAM"],
                                                 "AI_SDLC_MODEL_UPSTREAM_MODEL": os.environ.get("AI_SDLC_TEST_MODEL_NAME", "gemma-4-26b-a4b"),
                                                 "AI_SDLC_MODEL_UPSTREAM_DIRECT_ANSWERS": os.environ.get("AI_SDLC_TEST_MODEL_DIRECT", "true")})
        profile = model_benchmark.benchmark(adapter, adapter.seconds)
        print(json.dumps(profile))
        self.assertTrue(profile["toolCall"])
        self.assertLessEqual(profile["timeoutSeconds"], adapter.seconds)



class UnavailableUpstreamTests(UpstreamCase):
    """A retired or unreachable model upstream (issue #1103): the benchmark
    names the upstream's failure class and the gateway's exit names the
    reason in its termination message."""

    def adapter(self):
        return adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "claude-sonnet", 30, "")

    def test_an_upstream_502_names_its_status_in_the_event_and_the_termination_message(self):
        FakeUpstream.reply = (502, {"error": {"message": "model retired"}}, {})
        with self.assertRaises(model_benchmark.BenchmarkFailed) as failed:
            model_benchmark.benchmark(self.adapter(), 30)
        self.assertEqual((str(failed.exception), failed.exception.upstream), ("model unavailable", "upstream HTTP 502"))
        server = model_gateway.GatewayServer(("127.0.0.1", 0), model_gateway.GatewayHandler, self.adapter())
        self.addCleanup(server.server_close)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertIsNone(model_gateway.run_benchmark(server, 16384, 4096, attempts=2, pause=0))
        events = [json.loads(line) for line in out.getvalue().splitlines()]
        self.assertEqual(events, [{"event": "model-benchmark-failed", "attempt": n, "reason": "model unavailable",
                                   "upstream": "upstream HTTP 502"} for n in (1, 2)])
        message = model_gateway.termination_message(server.benchmark_failure, 2)
        self.assertEqual(message, "model-upstream-unavailable: model unavailable (upstream HTTP 502) "
                                  "after 2 startup benchmark attempts")
        self.assertNotIn("retired", message)

    def test_a_refused_connection_and_other_benchmark_failures(self):
        import socket
        with socket.socket() as closed:
            closed.bind(("127.0.0.1", 0))
            port = closed.getsockname()[1]
        adapter = adapters.OpenAIAdapter("http://127.0.0.1:%d/v1/chat/completions" % port, "claude-sonnet", 30, "")
        with self.assertRaises(model_benchmark.BenchmarkFailed) as failed:
            model_benchmark.benchmark(adapter, 30)
        self.assertEqual(failed.exception.upstream, "upstream connection failed")
        slow = model_benchmark.BenchmarkFailed("model too slow for the installation ceiling (600s > 300s)")
        self.assertEqual(model_gateway.termination_message(slow),
                         "model-benchmark-failed: model too slow for the installation ceiling (600s > 300s) "
                         "after 5 startup benchmark attempts")
        self.assertTrue(model_gateway.termination_message(None).startswith("model-benchmark-failed: "))

    def test_the_termination_message_is_written_where_kubernetes_reads_it(self):
        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, "termination-log")
            model_gateway.write_termination("model-upstream-unavailable: x", path)
            with open(path) as log:
                self.assertEqual(log.read(), "model-upstream-unavailable: x")
            # Outside Kubernetes the file may not be writable: never an error.
            model_gateway.write_termination("x", os.path.join(directory, "missing", "log"))

class StallUpstream(BaseHTTPRequestHandler):
    """An upstream scripted per request (issue #1857): ``("hang", seconds)``
    sends nothing for that long and then answers 502, as the provider's own
    gateway did in run 8 (``("hang", seconds, status)``: another status); ``("stream", delay, pieces, drip)`` answers 200
    after ``delay`` and streams ``pieces`` ``drip`` seconds apart. The last
    step repeats."""
    protocol_version = "HTTP/1.0"
    script = []
    seen = []
    cut = []

    def log_message(self, *_):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        StallUpstream.seen.append(body)
        step = StallUpstream.script[min(len(StallUpstream.seen), len(StallUpstream.script)) - 1]
        try:
            if step[0] == "slowbody":
                self.send_response(step[1])
                self.send_header("Content-Length", str(len(step[2])))
                self.end_headers()
                self.wfile.flush()
                time.sleep(step[3])
                self.wfile.write(step[2])
                return
            if step[0] == "hang":
                time.sleep(step[1])
                self.send_response(step[2] if len(step) > 2 else 502)
                self.send_header("Content-Length", "2")
                self.end_headers()
                self.wfile.write(b"{}")
                return
            time.sleep(step[1])
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            for piece in step[2]:
                self.wfile.write(piece)
                self.wfile.flush()
                time.sleep(step[3])
        except OSError:
            StallUpstream.cut.append(step[0])


def answer_stream(text="Reviewed.", tokens=3):
    return [stream(chunk(role="assistant", content=text), chunk(finish="stop"),
                   chunk(usage={"prompt_tokens": 7, "completion_tokens": tokens}, choices=False))]


class StallCase(unittest.TestCase):
    def setUp(self):
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), StallUpstream)
        self.server.daemon_threads = True
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.url = "http://127.0.0.1:%d/v1/chat/completions" % self.server.server_address[1]
        StallUpstream.seen, StallUpstream.cut = [], []

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()


class StallCapAdapterTests(StallCase):
    """The adapter's header stall timer (issue #1857), against real sockets."""

    def adapter(self, seconds=20):
        return adapters.OpenAIAdapter(self.url, "hosted-model", seconds)

    def test_an_upstream_that_hangs_before_its_headers_is_abandoned_at_the_cap(self):
        StallUpstream.script = [("hang", 3)]
        started = time.monotonic()
        with self.assertRaises(RuntimeError) as failed:
            self.adapter().complete(REQUEST, 20, stall=lambda now: 0.5)
        elapsed = time.monotonic() - started
        self.assertEqual(model_gateway.failure_class(failed.exception), "stall")
        self.assertEqual(failed.exception.stall_seconds, 0.5)
        self.assertIsNone(getattr(failed.exception, "upstream_status", None))
        self.assertGreaterEqual(elapsed, 0.5)
        self.assertLess(elapsed, 2.0)

    def test_without_a_cap_the_same_upstream_is_waited_for_until_its_502(self):
        StallUpstream.script = [("hang", 1)]
        for stall in (None, lambda now: None):
            started = time.monotonic()
            with self.assertRaises(RuntimeError) as failed:
                self.adapter().complete(REQUEST, 20, stall=stall)
            self.assertGreaterEqual(time.monotonic() - started, 1.0)
            self.assertEqual((model_gateway.failure_class(failed.exception), failed.exception.upstream_status), ("backend", 502))

    def test_a_slow_streaming_answer_is_never_cut_once_its_headers_arrived(self):
        """Headers at once, then a long answer dripped over about 1.6 s with
        a 0.5 s cap: the cap only covers the time to the headers."""
        pieces = [sse_event(chunk(role="assistant", content=""))] + [sse_event(chunk(content="word ")) for _ in range(8)]
        pieces += [sse_event(chunk(finish="stop")), sse_event(chunk(usage={"prompt_tokens": 7, "completion_tokens": 1872},
                                                                       choices=False)), sse_event(b"[DONE]")]
        StallUpstream.script = [("stream", 0, pieces, 0.15)]
        started = time.monotonic()
        try:
            result = self.adapter().complete(REQUEST, 20, stall=lambda now: 0.5)
        except RuntimeError as error:
            self.fail("a streaming answer was cut as %s" % model_gateway.failure_class(error))
        self.assertGreater(time.monotonic() - started, 1.0)
        self.assertEqual((result.message["content"].strip(), result.completion_tokens), (" ".join(["word"] * 8), 1872))
        self.assertEqual(StallUpstream.cut, [])

    def test_headers_just_inside_the_cap_pass_and_just_outside_stall(self):
        StallUpstream.script = [("stream", 0.2, answer_stream(), 0)]
        self.assertEqual(self.adapter().complete(REQUEST, 20, stall=lambda now: 1.0).message["content"], "Reviewed.")
        StallUpstream.script = [("stream", 1.0, answer_stream(), 0)]
        with self.assertRaises(RuntimeError) as failed:
            self.adapter().complete(REQUEST, 20, stall=lambda now: 0.3)
        self.assertEqual(model_gateway.failure_class(failed.exception), "stall")

    def test_the_total_deadline_keeps_precedence_over_a_longer_cap(self):
        StallUpstream.script = [("hang", 3)]
        with self.assertRaises(RuntimeError) as failed:
            self.adapter(1).complete(REQUEST, 1, stall=lambda now: 2)
        self.assertEqual(model_gateway.failure_class(failed.exception), "deadline")

    def test_the_admission_is_asked_once_per_post_with_the_post_start(self):
        StallUpstream.script = [("stream", 0, answer_stream(), 0)]
        asked = []
        before = time.monotonic()
        self.adapter().complete(REQUEST, 20, stall=lambda now: asked.append(now))
        self.assertEqual(len(asked), 1)
        self.assertTrue(before <= asked[0] <= time.monotonic())

    def test_a_buffered_anthropic_answer_is_never_capped(self):
        """Its headers come with the whole answer: the stall never applies."""
        StallUpstream.script = [("hang", 1)]
        adapter = adapters.AnthropicAdapter(self.url.replace("/chat/completions", "/messages"), "claude-test", 20, "k" * 40)
        with self.assertRaises(RuntimeError) as failed:
            adapter.complete(REQUEST, 20, stall=lambda now: 0.3)
        self.assertEqual((model_gateway.failure_class(failed.exception), failed.exception.upstream_status), ("backend", 502))

    def test_the_stream_evidence_needs_three_streams_and_no_buffered_answer(self):
        adapter = self.adapter()
        StallUpstream.script = [("stream", 0, answer_stream(), 0)]
        for expected in (False, False, True, True):
            adapter.complete(REQUEST, 20)
            self.assertIs(adapter.streams_reliably, expected)
        # One buffered answer turns it off for good.
        upstream = HTTPServer(("127.0.0.1", 0), FakeUpstream)
        threading.Thread(target=upstream.serve_forever, daemon=True).start()
        self.addCleanup(upstream.server_close)
        self.addCleanup(upstream.shutdown)
        FakeUpstream.seen, FakeUpstream.reply = [], (200, openai_reply("done"), {})
        adapter.url = "http://127.0.0.1:%d/v1/chat/completions" % upstream.server_address[1]
        adapter.complete(REQUEST, 20)
        adapter.url = self.url
        for _ in range(4):
            adapter.complete(REQUEST, 20)
        self.assertFalse(adapter.streams_reliably)

    def fire_stall_as_headers_arrive(self):
        """A deterministic race (audit N18, LOW-1): the stall cap fires right
        after the response headers were parsed and before the adapter
        disarms it. The patches are undone at cleanup."""
        made = []

        class Recorded(adapters._Deadline):
            def __init__(self, *args, **kwargs):
                super().__init__(*args, **kwargs)
                made.append(self)
        begin = http.client.HTTPResponse.begin

        def racing(response):
            begin(response)
            made[-1].fire_stall()
        for patcher in (unittest.mock.patch.object(adapters, "_Deadline", Recorded),
                        unittest.mock.patch.object(http.client.HTTPResponse, "begin", racing)):
            patcher.start()
            self.addCleanup(patcher.stop)
        return made

    def test_an_http_status_that_arrives_as_the_cap_fires_is_reported_as_that_status(self):
        made = self.fire_stall_as_headers_arrive()
        StallUpstream.script = [("hang", 0, 502)]
        with self.assertRaises(RuntimeError) as failed:
            self.adapter().complete(REQUEST, 20, stall=lambda now: 5)
        self.assertTrue(made[-1].stalled.is_set())  # the race really happened
        self.assertEqual((model_gateway.failure_class(failed.exception), getattr(failed.exception, "upstream_status", None)),
                         ("backend", 502))

    def test_a_202_that_arrives_as_the_cap_fires_is_never_retried_as_a_stall(self):
        """LOW-1: a 202 may be an asynchronous job (#1830): refused as an
        incomplete 202, not transient; a 200 in the same race is a stall."""
        made = self.fire_stall_as_headers_arrive()

        class Accepted(StallUpstream):
            def send_response(self, code, message=None):
                super().send_response(202, message)
        self.server.RequestHandlerClass = Accepted
        StallUpstream.script = [("stream", 0, answer_stream(), 0)]
        with self.assertRaises(RuntimeError) as failed:
            self.adapter().complete(REQUEST, 20, stall=lambda now: 5)
        self.assertTrue(made[-1].stalled.is_set())
        self.assertEqual((model_gateway.failure_class(failed.exception), getattr(failed.exception, "answered_status", None)),
                         ("upstream-status", 202))
        self.assertFalse(upstream_policy.transient(failed.exception))
        self.server.RequestHandlerClass = StallUpstream
        with self.assertRaises(RuntimeError) as failed:
            self.adapter().complete(REQUEST, 20, stall=lambda now: 5)
        self.assertEqual(model_gateway.failure_class(failed.exception), "stall")

    def test_an_unadmitted_2xx_that_arrives_as_the_cap_fires_is_refused_as_itself(self):
        """CodeRabbit on #1859: a 204 (or 201, 206) is refused as an upstream
        status and never retried, also when the cap fires as it arrives."""
        made = self.fire_stall_as_headers_arrive()

        class NoContent(StallUpstream):
            def send_response(self, code, message=None):
                super().send_response(204, message)
        self.server.RequestHandlerClass = NoContent
        self.addCleanup(setattr, self.server, "RequestHandlerClass", StallUpstream)
        StallUpstream.script = [("stream", 0, [], 0)]
        with self.assertRaises(RuntimeError) as failed:
            self.adapter().complete(REQUEST, 20, stall=lambda now: 5)
        self.assertTrue(made[-1].stalled.is_set())
        self.assertEqual((model_gateway.failure_class(failed.exception), getattr(failed.exception, "upstream_status", None)),
                         ("upstream-status", 204))
        self.assertFalse(upstream_policy.transient(failed.exception))

    def test_an_error_status_body_read_is_never_cut_by_the_cap(self):
        """CodeRabbit on #1859: a 400 whose size-refusal body comes after the
        cap still reads as a size refusal (the cap is disarmed at its
        headers); only the deadline bounds the body."""
        StallUpstream.script = [("slowbody", 400, b'{"error": {"message": "request too large"}}', 0.6)]
        call = adapters._Call(time.monotonic() + 20)
        call.stall = lambda now: 0.3
        try:
            adapters.post_completion(self.url, {"model": "m", "messages": []}, {}, 20, seen=call)
        except adapters.UpstreamRequestTooLarge:
            pass
        except RuntimeError as error:
            self.fail("the size refusal's body was cut: %s" % model_gateway.failure_class(error))
        else:
            self.fail("a 400 size refusal was accepted")

    def test_a_tls_handshake_that_hangs_is_abandoned_at_the_cap(self):
        """CodeRabbit on #1859: the cap also bounds connecting and the TLS
        handshake, before any socket is tracked. A listener that accepts and
        never answers the ClientHello."""
        listener = socket.socket()
        listener.bind(("127.0.0.1", 0))
        listener.listen(4)
        self.addCleanup(listener.close)
        adapter = adapters.OpenAIAdapter("https://127.0.0.1:%d/v1/chat/completions" % listener.getsockname()[1],
                                         "hosted-model", 20)
        started = time.monotonic()
        with self.assertRaises(RuntimeError) as failed:
            adapter.complete(REQUEST, 20, stall=lambda now: 0.5)
        self.assertEqual(model_gateway.failure_class(failed.exception), "stall")
        self.assertLess(time.monotonic() - started, 3)
        # The connect timeout alone names it, also when the timer thread has
        # not fired yet (here it never does).
        class SilentTimer(adapters._Deadline):
            def fire_stall(self):
                pass
        with unittest.mock.patch.object(adapters, "_Deadline", SilentTimer):
            with self.assertRaises(RuntimeError) as failed:
                adapter.complete(REQUEST, 20, stall=lambda now: 0.5)
        self.assertEqual(model_gateway.failure_class(failed.exception), "stall")
        # Without a cap the handshake keeps the call's own timeout.
        started = time.monotonic()
        with self.assertRaises(RuntimeError) as failed:
            adapter.complete(REQUEST, 1.5, stall=None)
        self.assertEqual(model_gateway.failure_class(failed.exception), "deadline")
        self.assertGreaterEqual(time.monotonic() - started, 1.4)

    def test_a_connect_timeout_under_the_cap_is_a_stall_only_before_headers_and_deadline(self):
        """The connect and handshake timeout is the cap's rest; when it runs
        out before the stall timer thread fires, the attempt is still a
        stall, never after the headers or the deadline."""
        now = [50.0]
        with unittest.mock.patch.object(adapters.time, "monotonic", lambda: now[0]):
            deadline = adapters._Deadline(10, 5)
            self.addCleanup(deadline.cancel)
            deadline.start()
            now[0] += 2
            self.assertEqual(deadline.connect_seconds(20), 3)
            self.assertEqual(deadline.connect_seconds(1.5), 1.5)
            now[0] += 10
            self.assertEqual(deadline.connect_seconds(20), 0.001)
        deadline.connect_timed_out()
        self.assertTrue(deadline.stalled.is_set())
        for spoil in ("headers", "fire"):
            deadline = adapters._Deadline(10, 5)
            self.addCleanup(deadline.cancel)
            getattr(deadline, spoil)()
            deadline.connect_timed_out()
            self.assertFalse(deadline.stalled.is_set(), spoil)
        uncapped = adapters._Deadline(10)
        self.assertEqual(uncapped.connect_seconds(20), 20)
        uncapped.connect_timed_out()
        self.assertFalse(uncapped.stalled.is_set())

    def test_a_socket_connected_after_the_cap_fired_is_closed(self):
        """Audit N3: a connection that completes after the cap fired is shut
        down as soon as it is tracked."""
        deadline = adapters._Deadline(10, 5)
        self.addCleanup(deadline.cancel)
        deadline.fire_stall()
        ours, peer = socket.socketpair()
        self.addCleanup(ours.close)
        self.addCleanup(peer.close)
        peer.settimeout(1)
        deadline.track(ours)
        try:
            data = peer.recv(1)
        except TimeoutError:
            self.fail("the socket tracked after the stall stayed open")
        self.assertEqual(data, b"")

    def test_a_buffered_answer_with_a_broken_body_still_turns_the_evidence_off(self):
        """CodeRabbit on #1859: the shape is known from the headers, so a
        malformed buffered body counts as a buffered answer."""
        adapter = self.adapter()
        StallUpstream.script = [("stream", 0, answer_stream(), 0)]
        for _ in range(3):
            adapter.complete(REQUEST, 20)
        self.assertTrue(adapter.streams_reliably)
        upstream = HTTPServer(("127.0.0.1", 0), FakeUpstream)
        threading.Thread(target=upstream.serve_forever, daemon=True).start()
        self.addCleanup(upstream.server_close)
        self.addCleanup(upstream.shutdown)
        FakeUpstream.seen, FakeUpstream.reply = [], (200, b"{broken", {})
        adapter.url = "http://127.0.0.1:%d/v1/chat/completions" % upstream.server_address[1]
        with self.assertRaises(ValueError):
            adapter.complete(REQUEST, 20)
        self.assertFalse(adapter.streams_reliably)

    def test_the_deadline_beats_a_stall_when_both_fired_before_the_headers_were_read(self):
        """CodeRabbit on #1859: both timers fired before the adapter read
        the headers of a 200; the failure is the deadline."""
        made = []

        class Recorded(adapters._Deadline):
            def __init__(self, *args, **kwargs):
                super().__init__(*args, **kwargs)
                made.append(self)
        begin = http.client.HTTPResponse.begin

        def racing(response):
            begin(response)
            made[-1].fire_stall()
            made[-1].fire()
        for patcher in (unittest.mock.patch.object(adapters, "_Deadline", Recorded),
                        unittest.mock.patch.object(http.client.HTTPResponse, "begin", racing)):
            patcher.start()
            self.addCleanup(patcher.stop)
        StallUpstream.script = [("stream", 0, answer_stream(), 0)]
        with self.assertRaises(RuntimeError) as failed:
            self.adapter().complete(REQUEST, 20, stall=lambda now: 5)
        self.assertTrue(made[-1].stalled.is_set() and made[-1].expired.is_set())
        self.assertEqual(model_gateway.failure_class(failed.exception), "deadline")

    def test_the_headers_and_the_stall_timer_decide_once(self):
        deadline = adapters._Deadline(10, 5)
        self.assertTrue(deadline.headers())
        deadline.fire_stall()
        self.assertFalse(deadline.stalled.is_set())
        deadline.cancel()
        deadline = adapters._Deadline(10, 5)
        deadline.fire_stall()
        self.assertTrue(deadline.stalled.is_set())
        self.assertFalse(deadline.headers())
        deadline.cancel()
        # An expired deadline is never renamed a stall.
        deadline = adapters._Deadline(10, 5)
        deadline.fire()
        deadline.fire_stall()
        self.assertFalse(deadline.stalled.is_set())
        deadline.cancel()


class StallCapGatewayTests(StallCase):
    """The review gateway against an upstream that hangs and then answers 502
    (issue #1857): one call, one answer, one event that names the stall."""
    PROFILE = {"timeoutSeconds": 120, "basis": "throughput", "latencySeconds": 0.001, "promptTokensPerSecond": 1e9,
               "planning": {"promptTokens": 1, "completionTokens": 1024}}

    def gateway(self, stall_cap=True, streams=3, seconds=120):
        os.environ["CODEX_WRAPPER_TOKEN"] = TOKEN
        self.addCleanup(os.environ.pop, "CODEX_WRAPPER_TOKEN", None)
        adapter = adapters.OpenAIAdapter(self.url, "hosted-model", seconds)
        adapter.streamed_answers = streams
        server = model_gateway.GatewayServer(("127.0.0.1", 0), model_gateway.GatewayHandler, adapter, stall_cap=stall_cap)
        server.profile = dict(self.PROFILE)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        server.retry_sleep = unittest.mock.Mock()
        # A 1 s cap (the formula's smallest whole second) keeps the test short.
        floor = unittest.mock.patch.object(upstream_policy, "STALL_FLOOR_SECONDS", 1)
        floor.start()
        self.addCleanup(floor.stop)
        self.server_under_test = server
        return "http://127.0.0.1:%d/v1/chat/completions" % server.server_address[1]

    def post(self, url, seconds=None):
        out = io.StringIO()
        headers = {"Authorization": "Bearer " + TOKEN}
        if seconds is not None:
            headers[model_gateway.CALL_SECONDS_HEADER] = seconds
        request = urllib.request.Request(url, data=json.dumps(REQUEST).encode(), headers=headers)
        with contextlib.redirect_stdout(out):
            try:
                with urllib.request.urlopen(request, timeout=15) as response:
                    status, answer = response.status, json.loads(response.read())
            except urllib.error.HTTPError as error:
                status, answer = error.code, json.loads(error.read())
            # The handler releases the model slot only after its response;
            # wait for it so a following post is never refused as busy.
            self.assertTrue(self.server_under_test.model_slot.acquire(timeout=10), "model slot never released")
            self.server_under_test.model_slot.release()
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        return status, answer, events

    def test_a_hang_then_502_is_abandoned_at_the_cap_and_retried_as_a_stall(self):
        url = self.gateway()
        StallUpstream.script = [("hang", 4), ("stream", 0, answer_stream(), 0)]
        started = time.monotonic()
        status, answer, events = self.post(url)
        self.assertLess(time.monotonic() - started, 3.5)
        self.assertEqual((status, answer["choices"][0]["message"]["content"]), (200, "Reviewed."))
        self.assertEqual(len(StallUpstream.seen), 2)
        self.assertEqual(StallUpstream.seen[0], StallUpstream.seen[1])  # the same request, unchanged
        self.assertEqual(len(events), 1)
        self.assertEqual({key: events[0].get(key) for key in ("outcome", "retried", "retriedReason", "retriedStatus",
                                                               "stalled", "stallCapSeconds", "retryStop")},
                         {"outcome": "ok", "retried": 1, "retriedReason": "stall", "retriedStatus": None,
                          "stalled": 1, "stallCapSeconds": 1, "retryStop": None})

    def test_without_the_review_setting_the_gateway_waits_for_the_502_as_before(self):
        url = self.gateway(stall_cap=False)
        StallUpstream.script = [("hang", 2), ("stream", 0, answer_stream(), 0)]
        started = time.monotonic()
        status, _, events = self.post(url)
        self.assertGreaterEqual(time.monotonic() - started, 2.0)
        self.assertEqual(status, 200)
        self.assertEqual([(e["retried"], e["retriedReason"], e["retriedStatus"], "stalled" in e) for e in events],
                         [(1, "backend", 502, False)])

    def test_no_cap_until_the_upstream_has_streamed_reliably(self):
        url = self.gateway(streams=2)
        StallUpstream.script = [("hang", 2), ("stream", 0, answer_stream(), 0)]
        status, _, events = self.post(url)
        self.assertEqual((status, events[0].get("retriedReason"), events[0].get("retriedStatus")), (200, "backend", 502))

    def test_no_cap_when_the_budget_cannot_hold_a_full_retry_after_it(self):
        """1 s cap + 2.5 s longest wait + 30 s + 1 s = 34.5 s: a 35 s call is
        capped, a 33 s one is not (it waits for the 502, then retries)."""
        url = self.gateway()
        StallUpstream.script = [("hang", 2), ("stream", 0, answer_stream(), 0)]
        status, _, events = self.post(url, "33")
        self.assertEqual((status, events[0].get("retriedReason"), events[0].get("retriedStatus")), (200, "backend", 502))
        StallUpstream.seen = []
        status, _, events = self.post(url, "35")
        self.assertEqual((status, events[0]["retriedReason"], events[0].get("stalled")), (200, "stall", 1))

    def test_a_second_stall_in_the_same_call_is_waited_for(self):
        url = self.gateway()
        StallUpstream.script = [("hang", 4), ("hang", 2), ("stream", 0, answer_stream(), 0)]
        status, _, events = self.post(url)
        self.assertEqual(status, 200)
        self.assertEqual(len(StallUpstream.seen), 3)
        self.assertEqual((events[0]["retried"], events[0]["retriedReason"], events[0]["stalled"]), (2, "stall", 1))

    def test_a_caller_that_leaves_during_the_wait_after_a_stall_is_logged_with_it(self):
        """The abandoned event counts the stalled attempt the call was about
        to retry (``Attempts.snapshot``) and names the stall."""
        url = self.gateway()
        StallUpstream.script = [("hang", 4), ("stream", 0, answer_stream(), 0)]
        self.server_under_test.retry_sleep = lambda seconds: threading.Event().wait(2.0)
        out = io.StringIO()
        request = urllib.request.Request(url, data=json.dumps(REQUEST).encode(), headers={"Authorization": "Bearer " + TOKEN})
        with contextlib.redirect_stdout(out):
            with self.assertRaises(OSError):
                urllib.request.urlopen(request, timeout=1.6)
            self.assertTrue(self.server_under_test.model_slot.acquire(timeout=10))
            self.server_under_test.model_slot.release()
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        self.assertEqual([(e["outcome"], e.get("retried"), e.get("retriedReason"), e.get("stalled"), e.get("stallCapSeconds"))
                          for e in events], [("abandoned", 1, "stall", 1, 1)])
        self.assertEqual(len(StallUpstream.seen), 1)

    def test_a_stall_after_another_failure_is_still_named_on_the_event(self):
        """Audit N14: the stall is not the first failure (a fast 502 came
        first), and the event still names it with its cap."""
        url = self.gateway()
        StallUpstream.script = [("hang", 0, 502), ("hang", 4), ("stream", 0, answer_stream(), 0)]
        status, _, events = self.post(url)
        self.assertEqual(status, 200)
        self.assertEqual({key: events[0].get(key) for key in ("retried", "retriedReason", "retriedStatus", "stalled",
                                                               "stallCapSeconds")},
                         {"retried": 2, "retriedReason": "backend", "retriedStatus": 502, "stalled": 1,
                          "stallCapSeconds": 1})

    def test_a_stall_whose_retry_is_refused_is_named_on_the_failed_event(self):
        """LOW-2: the stall is the call's last error (its retry window is
        spent before the wait), and the failed event still names it."""
        url = self.gateway()
        self.server_under_test.retry_window = 0.5
        StallUpstream.script = [("hang", 4)]
        with unittest.mock.patch.object(upstream_policy, "stall_admitted",
                                        lambda cap, *args, **kwargs: cap):
            status, _, events = self.post(url)
        self.assertEqual(status, 502)
        self.assertEqual({key: events[0].get(key) for key in ("outcome", "reason", "retried", "retryStop", "stalled",
                                                               "stallCapSeconds")},
                         {"outcome": "failed", "reason": "stall", "retried": None, "retryStop": "window-exhausted",
                          "stalled": 1, "stallCapSeconds": 1})

    def test_a_failed_call_after_a_stall_still_names_it(self):
        url = self.gateway()
        # The retry is refused by the upstream (400: never retried).
        StallUpstream.script = [("hang", 4), ("hang", 0, 400)]
        status, _, events = self.post(url)
        self.assertEqual(status, 502)
        self.assertEqual({key: events[0].get(key) for key in ("outcome", "reason", "upstreamStatus", "retried",
                                                               "retriedReason", "stalled", "stallCapSeconds")},
                         {"outcome": "failed", "reason": "backend", "upstreamStatus": 400, "retried": 1,
                          "retriedReason": "stall", "stalled": 1, "stallCapSeconds": 1})


class StallCapConfigurationTests(unittest.TestCase):
    def test_only_derived_turns_the_cap_on_and_anything_else_is_refused(self):
        self.assertFalse(model_gateway.stall_cap_enabled({}))
        self.assertFalse(model_gateway.stall_cap_enabled({model_gateway.STALL_CAP_ENV: ""}))
        self.assertTrue(model_gateway.stall_cap_enabled({model_gateway.STALL_CAP_ENV: "derived"}))
        # Whitespace is no value: refused like any other text, never "off".
        for bad in ("45", "true", "Derived", "derived ", "0", " ", "\t", "\n"):
            with self.subTest(bad=bad), self.assertRaises(RuntimeError) as refused:
                model_gateway.stall_cap_enabled({model_gateway.STALL_CAP_ENV: bad})
            self.assertEqual(str(refused.exception), "model stall cap invalid")

    def test_a_stall_raised_again_by_the_last_chance_rule_is_counted_once(self):
        """Delta re-audit P2: a stall's retry becomes the #1650 last-chance
        retry (the wake slipped 2 s) and runs into its deadline, so
        ``call_with_retries`` raises the stall itself, which is also in the
        failures. The event names it once, with its cap."""
        now = [100.0]
        for patcher in (unittest.mock.patch.object(upstream_policy.time, "monotonic", lambda: now[0]),
                        unittest.mock.patch.object(upstream_policy.random, "uniform", return_value=1.0)):
            patcher.start()
            self.addCleanup(patcher.stop)
        stall = RuntimeError(upstream_policy.STALL_FAILURE)

        def call(budget, admitted):
            cap = admitted(now[0])
            if cap is not None:
                stall.stall_seconds = cap
                now[0] += cap
                raise stall
            now[0] += budget
            raise RuntimeError("completion deadline exceeded")

        def sleep(seconds):
            now[0] += seconds + 2.0
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(call, 78.5, paced=True, window=60, sleep=sleep, stall_cap=45,
                                              last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
        error = failed.exception
        self.assertIs(error, stall)
        self.assertTrue(error.attempts.last_chance)
        fields = model_gateway.GatewayHandler._retried(error.attempts.failures, error.attempts.waited, error)
        self.assertEqual((fields["retries"], fields["stalled"], fields["stall_cap_seconds"]), (1, 1, 45))
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            model_gateway.log_call("failed", now[0], 78, reason="stall", **fields)
        event = json.loads(out.getvalue())
        self.assertEqual((event.get("stalled"), event.get("stallCapSeconds")), (1, 45))

    def test_the_event_names_a_stall_only_with_its_bounded_cap(self):
        stall = RuntimeError(upstream_policy.STALL_FAILURE)
        stall.stall_seconds = 45
        fields = model_gateway.GatewayHandler._retried([stall], 2.0)
        self.assertEqual((fields["retried_reason"], fields["stalled"], fields["stall_cap_seconds"]), ("stall", 1, 45))
        self.assertNotIn("stalled", model_gateway.GatewayHandler._retried([backend_failure(502)], 2.0))
        # Not the first failure (audit N14), or the call's last error (LOW-2).
        fields = model_gateway.GatewayHandler._retried([backend_failure(429), stall], 2.0)
        self.assertEqual((fields["retried_reason"], fields["stalled"], fields["stall_cap_seconds"]), ("backend", 1, 45))
        # The last error that is one of the failures (the #1650 rule) is
        # counted once (delta re-audit P2).
        fields = model_gateway.GatewayHandler._retried([stall], 2.0, stall)
        self.assertEqual((fields["retries"], fields["stalled"], fields["stall_cap_seconds"]), (1, 1, 45))
        fields = model_gateway.GatewayHandler._retried([], 0.0, stall)
        self.assertEqual((fields.get("retries"), fields["stalled"], fields["stall_cap_seconds"]), (None, 1, 45))
        for stalled, cap, shown in ((1, 45, True), (1, 1, True), (1, 3600, True), (0, 45, False), (2, 45, False), (1, None, False), (1, 0, False),
                                    (1, 3601, False), (1, 45.5, False), (True, 45, False)):
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                model_gateway.log_call("ok", time.monotonic(), 160, stalled=stalled, stall_cap_seconds=cap)
            event = json.loads(out.getvalue())
            self.assertEqual("stalled" in event and "stallCapSeconds" in event, shown, (stalled, cap))


if __name__ == "__main__":
    unittest.main()
