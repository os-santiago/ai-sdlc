"""The gateway never sends an upstream body over the upstream's limit (issue #1015)."""
import contextlib
import io
import json
import os
import threading
import unittest
import unittest.mock
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer

import codexcli_openai_wrapper as wrapper
import model_adapters as adapters
import model_gateway

TOKEN = "t" * 40
TOOLS = [{"type": "function", "function": {"name": "read_file", "description": "Read a file",
          "parameters": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]}}}]
ANSWER = {"choices": [{"index": 0, "message": {"role": "assistant", "content": "done"}}],
          "usage": {"prompt_tokens": 7, "completion_tokens": 1}}
ANTHROPIC_ANSWER = {"role": "assistant", "content": [{"type": "text", "text": "done"}], "stop_reason": "end_turn",
                    "usage": {"input_tokens": 7, "output_tokens": 1}}


def conversation(results, size, text="build output ✔ résumé → ok\n"):
    """A chat request with ``results`` read_file round trips of about ``size``
    bytes each; the default text is mostly non-ASCII-bearing build output, as
    Maven/Quarkus prints it."""
    messages = [{"role": "system", "content": "You are a coding agent."}, {"role": "user", "content": "Fix the issue."}]
    for i in range(results):
        messages.append({"role": "assistant", "content": "", "tool_calls": [
            {"id": "call-%d" % i, "type": "function", "function": {"name": "read_file", "arguments": json.dumps({"path": "f%d" % i})}}]})
        body = (text * (size // len(text.encode()) + 1))
        messages.append({"role": "tool", "tool_call_id": "call-%d" % i, "content": "%d:" % i + body[:size]})
    return {"model": "codex-cli", "messages": messages, "tools": TOOLS}


class LimitedUpstream(BaseHTTPRequestHandler):
    """An upstream that refuses a body over ``limit`` as the configured
    ``status`` (413, or the pre-#1015 bridge kit's bare 400), like Caddy's
    ``request_body max_size``."""
    limit = None
    status = 413
    error = b""
    sizes = []
    bodies = []
    anthropic = False
    # Statuses answered first, one per request, before the limit applies.
    script = []

    def log_message(self, *_):
        pass

    def do_POST(self):
        size = int(self.headers["Content-Length"])
        body = self.rfile.read(size)
        LimitedUpstream.sizes.append(size)
        if LimitedUpstream.script:
            status = LimitedUpstream.script.pop(0)
            self.send_response(status)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        if LimitedUpstream.limit is not None and size > LimitedUpstream.limit:
            self.send_response(LimitedUpstream.status)
            self.send_header("Content-Length", str(len(LimitedUpstream.error)))
            self.end_headers()
            self.wfile.write(LimitedUpstream.error)
            return
        LimitedUpstream.bodies.append(json.loads(body))
        raw = json.dumps(ANTHROPIC_ANSWER if LimitedUpstream.anthropic else ANSWER).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)


class LimitCase(unittest.TestCase):
    def setUp(self):
        self.server = HTTPServer(("127.0.0.1", 0), LimitedUpstream)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        self.base = "http://127.0.0.1:%d" % self.server.server_address[1]
        LimitedUpstream.limit, LimitedUpstream.status, LimitedUpstream.error = None, 413, b""
        LimitedUpstream.sizes, LimitedUpstream.bodies, LimitedUpstream.anthropic = [], [], False
        LimitedUpstream.script = []

    def openai(self, limit=wrapper.MAX_UPSTREAM_REQUEST_BYTES):
        return adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "local-model", 120, upstream_limit=limit)

    def anthropic(self, limit=wrapper.MAX_UPSTREAM_REQUEST_BYTES):
        LimitedUpstream.anthropic = True
        return adapters.AnthropicAdapter(self.base + "/v1/messages", "claude-test", 120, "k" * 40, upstream_limit=limit)


class EncodingBoundTests(LimitCase):
    def test_the_live_expansion_no_longer_grows_the_body(self):
        """Call 23 of quarkus-super-heroes#75: a 123,943-byte mailbox request
        reached the bridge over 128 KiB. Python's default encoding escapes
        every non-ASCII character (2-3 UTF-8 bytes) as a 6-byte \\u escape and
        adds a space after every separator; the compact UTF-8 body does not."""
        request = conversation(40, 2900)
        size = wrapper.encoded_size(request)
        self.assertLess(size, wrapper.MAX_REQUEST_BYTES)
        legacy = len(json.dumps(request).encode())
        self.assertGreater(legacy, wrapper.MAX_REQUEST_BYTES)  # what the old gateway sent
        self.openai().complete(request)
        self.assertLessEqual(LimitedUpstream.sizes[0], size + 512)

    def test_every_valid_request_fits_the_gateway_ceiling(self):
        """The largest valid request, as many short messages as allowed (the
        anthropic translation's framing is per message) or as one large
        non-ASCII result, is sent within MAX_UPSTREAM_REQUEST_BYTES by both
        adapters, without compaction."""
        many = conversation(127, 1, text="é")
        many["messages"][-1]["content"] = "x" * (wrapper.MAX_REQUEST_BYTES - wrapper.encoded_size(many) - 64)
        large = conversation(1, wrapper.MAX_REQUEST_BYTES - 1024, text="中")
        while wrapper.encoded_size(large) > wrapper.MAX_REQUEST_BYTES:
            large["messages"][-1]["content"] = large["messages"][-1]["content"][:-64]
        for request in (many, large):
            wrapper.validate_request(request)
            for adapter in (self.openai(), self.anthropic()):
                with self.subTest(adapter=adapter.name, messages=len(request["messages"])):
                    LimitedUpstream.sizes, LimitedUpstream.anthropic = [], adapter.name == "anthropic"
                    result = adapter.complete(request)
                    self.assertLessEqual(LimitedUpstream.sizes[0], wrapper.MAX_UPSTREAM_REQUEST_BYTES)
                    self.assertEqual((result.tool_results_compacted, result.size_retries), (0, 0))
                    self.assertEqual(result.request_bytes, LimitedUpstream.sizes[0])

    def test_validation_measures_compact_utf8(self):
        request = conversation(1, 1000, text="é")
        self.assertEqual(wrapper.encoded_size(request), len(json.dumps(request, ensure_ascii=False, separators=(",", ":")).encode()))
        with self.assertRaises(ValueError):
            wrapper.validate_request(request, max_bytes=wrapper.encoded_size(request) - 1)
        wrapper.validate_request(request, max_bytes=wrapper.encoded_size(request))


class DeclaredLimitTests(LimitCase):
    def test_a_body_over_the_declared_limit_is_compacted_oldest_first_before_sending(self):
        request = conversation(10, 6000)
        original = json.dumps(request)
        limit = 40 * 1024
        result = self.openai(limit).complete(request)
        self.assertEqual(len(LimitedUpstream.sizes), 1)
        self.assertLessEqual(LimitedUpstream.sizes[0], limit)
        self.assertEqual(result.request_bytes, LimitedUpstream.sizes[0])
        sent = [m["content"] for m in LimitedUpstream.bodies[0]["messages"] if m["role"] == "tool"]
        compacted = [c.startswith("[ai-sdlc: this earlier tool result") for c in sent]
        self.assertEqual(compacted, sorted(compacted, reverse=True))  # oldest first
        self.assertEqual(result.tool_results_compacted, sum(compacted))
        self.assertFalse(compacted[-1])  # the newest result is kept verbatim here
        # The conversation stays well formed and the caller's request is unchanged.
        self.assertEqual(len(LimitedUpstream.bodies[0]["messages"]), len(request["messages"]))
        self.assertEqual(json.dumps(request), original)

    def test_the_newest_tool_result_is_never_compacted(self):
        """#1015: the result the model is about to act on stays verbatim; a
        body that fits only without it is refused, so the broker salvages."""
        request = conversation(1, 12 * 1024, text="x")
        request["messages"][1]["content"] = "y" * (24 * 1024)
        wrapper.validate_request(request)
        for adapter in (self.openai(32 * 1024), self.anthropic(32 * 1024)):
            with self.subTest(adapter=adapter.name), self.assertRaises(wrapper.UpstreamRequestTooLarge):
                adapter.complete(request)
        self.assertEqual(LimitedUpstream.sizes, [])

    def test_a_resent_payload_keeps_its_compaction_count(self):
        """A degenerate retry sends the same, already compacted payload: it
        fits without more compaction, and the count still describes it."""
        adapter = self.openai(40 * 1024)
        messages = [dict(m) for m in conversation(10, 6000)["messages"]]
        results = [(m, "content") for m in messages if m["role"] == "tool"]
        payload = {"model": "local-model", "messages": messages}
        call = adapters._Call(0)
        adapter.send(lambda body, left: None, payload, results, 60, call)
        first = call.compacted
        self.assertGreater(first, 0)
        adapter.send(lambda body, left: None, payload, results, 60, call)
        self.assertEqual(call.compacted, first)
        fresh = {"model": "local-model", "messages": [{"role": "user", "content": "x"}]}
        adapter.send(lambda body, left: None, fresh, [], 60, call)
        self.assertEqual(call.compacted, 0)

    def test_compaction_is_deterministic(self):
        request = conversation(10, 6000)
        for _ in range(2):
            self.openai(40 * 1024).complete(request)
        self.assertEqual(LimitedUpstream.bodies[0], LimitedUpstream.bodies[1])

    def test_anthropic_tool_results_are_compacted_too(self):
        result = self.anthropic(40 * 1024).complete(conversation(10, 6000))
        self.assertLessEqual(LimitedUpstream.sizes[0], 40 * 1024)
        self.assertGreater(result.tool_results_compacted, 0)

    def test_a_request_that_cannot_fit_is_refused_without_any_upstream_call(self):
        request = conversation(0, 0)
        request["messages"][1]["content"] = "x" * (60 * 1024)  # a user prompt is never compacted
        for adapter in (self.openai(40 * 1024), self.anthropic(40 * 1024)):
            with self.subTest(adapter=adapter.name), self.assertRaises(wrapper.UpstreamRequestTooLarge) as refused:
                adapter.complete(request)
            self.assertEqual(model_gateway.failure_class(refused.exception), "upstream-request-too-large")
        self.assertEqual(LimitedUpstream.sizes, [])

    def test_the_gateway_ceiling_bounds_any_declaration_and_any_caller(self):
        self.assertEqual(self.openai(10 ** 9).upstream_limit, wrapper.MAX_UPSTREAM_REQUEST_BYTES)
        with self.assertRaises(wrapper.UpstreamRequestTooLarge):
            adapters.post_json(self.base + "/v1/chat/completions", b"x" * (wrapper.MAX_UPSTREAM_REQUEST_BYTES + 1), {}, 5)
        self.assertEqual(LimitedUpstream.sizes, [])

    def test_the_installation_declares_the_limit(self):
        env = {"AI_SDLC_MODEL_ADAPTER": "openai", "AI_SDLC_MODEL_UPSTREAM_URL": "http://10.89.0.1:18080/v1/chat/completions",
               "AI_SDLC_MODEL_UPSTREAM_MODEL": "local-model"}
        self.assertEqual(adapters.adapter_from_environ(env).upstream_limit, wrapper.MAX_UPSTREAM_REQUEST_BYTES)
        self.assertEqual(adapters.adapter_from_environ(dict(env, AI_SDLC_MODEL_UPSTREAM_MAX_REQUEST_BYTES="65536")).upstream_limit, 65536)
        self.assertEqual(adapters.adapter_from_environ(dict(env, AI_SDLC_MODEL_UPSTREAM_MAX_REQUEST_BYTES="1048576")).upstream_limit,
                         wrapper.MAX_UPSTREAM_REQUEST_BYTES)
        for bad in ("0", "1024", "65536 ", "+65536", "065536", "64KiB", "99999999999", "١٢"):
            with self.subTest(value=bad), self.assertRaises(RuntimeError):
                adapters.adapter_from_environ(dict(env, AI_SDLC_MODEL_UPSTREAM_MAX_REQUEST_BYTES=bad))


class UpstreamSizeRefusalTests(LimitCase):
    def test_an_upstream_413_is_retried_once_with_a_compacted_body(self):
        LimitedUpstream.limit = 48 * 1024
        result = self.openai().complete(conversation(10, 6000))
        self.assertEqual(len(LimitedUpstream.sizes), 2)
        self.assertLessEqual(LimitedUpstream.sizes[1], int(LimitedUpstream.sizes[0] * adapters.SIZE_RETRY_FRACTION))
        self.assertEqual((result.size_retries, result.request_bytes), (1, LimitedUpstream.sizes[1]))
        self.assertGreater(result.tool_results_compacted, 0)

    def test_a_size_retry_counts_each_compacted_result_once(self):
        """The second fit sees the first fit's markers; a shorter limit makes
        each marker a byte shorter, yet a marker is never compacted or
        counted again: the count is the markers in the body sent."""
        LimitedUpstream.script = [413]
        result = self.openai(100000).complete(conversation(18, 6000, text="x"))
        self.assertEqual(len(LimitedUpstream.sizes), 2)
        sent = [m["content"] for m in LimitedUpstream.bodies[-1]["messages"] if m["role"] == "tool"]
        markers = sum(c.startswith("[ai-sdlc: this earlier tool result") for c in sent)
        self.assertGreater(markers, 0)
        self.assertEqual((result.tool_results_compacted, result.size_retries), (markers, 1))
        # The first fit's markers name the first limit: they were kept, not redone.
        self.assertTrue(any("under 100000 bytes" in c for c in sent))

    def test_a_retry_body_that_cannot_fit_spends_no_size_retry(self):
        """After a 413, a second body that cannot fit (the newest result stays
        verbatim) is refused without a second post, and no retry is counted."""
        LimitedUpstream.script = [413]
        with self.assertRaises(wrapper.UpstreamRequestTooLarge) as refused:
            self.openai().complete(conversation(1, 60000, text="x"))
        self.assertEqual(len(LimitedUpstream.sizes), 1)
        self.assertEqual(refused.exception.size_retries, 0)

    def test_a_second_size_refusal_fails_as_upstream_request_too_large(self):
        LimitedUpstream.limit = 4 * 1024
        with self.assertRaises(wrapper.UpstreamRequestTooLarge) as refused:
            self.openai().complete(conversation(10, 6000))
        self.assertEqual(len(LimitedUpstream.sizes), 2)
        self.assertEqual(refused.exception.size_retries, 1)

    def test_no_size_retry_without_time_left(self):
        LimitedUpstream.limit = 48 * 1024
        adapter = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "local-model", 20)
        with self.assertRaises(wrapper.UpstreamRequestTooLarge):
            adapter.complete(conversation(10, 6000))
        self.assertEqual(len(LimitedUpstream.sizes), 1)

    def test_a_400_is_a_size_refusal_only_when_recognizable(self):
        LimitedUpstream.limit, LimitedUpstream.status = 48 * 1024, 400
        for error, expected in ((b'{"error":{"message":"http: request body too large"}}', 2), (b"", 1),
                                (b'{"error":{"message":"invalid completion request"}}', 1)):
            LimitedUpstream.sizes, LimitedUpstream.error = [], error
            with self.subTest(error=error):
                if expected == 2:
                    self.openai().complete(conversation(10, 6000))
                else:
                    with self.assertRaises(RuntimeError) as failed:
                        self.openai().complete(conversation(10, 6000))
                    self.assertEqual(model_gateway.failure_class(failed.exception), "backend")
                self.assertEqual(len(LimitedUpstream.sizes), expected)

    def test_a_bare_400_over_the_legacy_bridge_bound_is_a_size_refusal(self):
        """The pre-#1015 bridge kit (Caddy ``max_size 128KiB``) answers a bare
        400. A request at the mailbox bound is framed just past it; that body
        is retried compacted instead of failing the call."""
        LimitedUpstream.limit, LimitedUpstream.status = wrapper.MAX_REQUEST_BYTES, 400
        request = conversation(20, 3000, text="x")
        request["messages"][-1]["content"] += "x" * (wrapper.MAX_REQUEST_BYTES - wrapper.encoded_size(request))
        self.assertEqual(wrapper.encoded_size(request), wrapper.MAX_REQUEST_BYTES)
        result = self.openai().complete(request)
        self.assertEqual(len(LimitedUpstream.sizes), 2)
        self.assertGreater(LimitedUpstream.sizes[0], wrapper.MAX_REQUEST_BYTES)
        self.assertEqual(result.size_retries, 1)


class GatewaySizeTests(LimitCase):
    def gateway(self, adapter):
        os.environ["CODEX_WRAPPER_TOKEN"] = TOKEN
        self.addCleanup(os.environ.pop, "CODEX_WRAPPER_TOKEN", None)
        server = model_gateway.GatewayServer(("127.0.0.1", 0), model_gateway.GatewayHandler, adapter)
        server.profile = {"timeoutSeconds": 120}
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return "http://127.0.0.1:%d/v1/chat/completions" % server.server_address[1]

    def post(self, url, body):
        out = io.StringIO()
        request = urllib.request.Request(url, data=json.dumps(body).encode(), headers={"Authorization": "Bearer " + TOKEN})
        with contextlib.redirect_stdout(out):
            try:
                with urllib.request.urlopen(request, timeout=10) as response:
                    status, answer = response.status, json.loads(response.read())
            except urllib.error.HTTPError as error:
                with error:
                    status, answer = error.code, json.loads(error.read())
        return status, answer, [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]

    def test_a_request_too_large_for_the_upstream_is_answered_413_with_its_own_reason(self):
        url = self.gateway(self.openai(40 * 1024))
        request = conversation(0, 0)
        request["messages"][1]["content"] = "x" * (60 * 1024)
        status, answer, events = self.post(url, request)
        self.assertEqual((status, answer), (413, {"error": {"message": "upstream request too large"}}))
        self.assertEqual([e["reason"] for e in events], ["upstream-request-too-large"])
        self.assertGreater(events[0]["requestBytes"], 40 * 1024)  # the smallest body it could send
        self.assertEqual(LimitedUpstream.sizes, [])
        # Never retried as transient by the gateway.
        self.assertNotIn("retried", events[0])

    def test_a_size_retry_is_kept_across_a_transient_retry(self):
        """413 (size retry), then 502 (the gateway's transient retry), then
        200: the call's one event keeps sizeRetried; requestBytes is the last
        body's size."""
        sleep = unittest.mock.patch.object(model_gateway.time, "sleep")
        sleep.start()
        self.addCleanup(sleep.stop)
        url = self.gateway(self.openai())
        LimitedUpstream.script = [413, 502]
        status, _, events = self.post(url, conversation(10, 6000))
        self.assertEqual((status, len(LimitedUpstream.sizes)), (200, 3))
        self.assertEqual((events[0]["sizeRetried"], events[0]["retried"], events[0]["requestBytes"]),
                         (1, 1, LimitedUpstream.sizes[-1]))

    def test_each_call_records_its_upstream_body_size_and_compaction(self):
        url = self.gateway(self.openai(40 * 1024))
        status, _, events = self.post(url, conversation(10, 6000))
        self.assertEqual(status, 200)
        self.assertEqual(events[0]["requestBytes"], LimitedUpstream.sizes[0])
        self.assertGreater(events[0]["toolResultsCompacted"], 0)
        self.assertNotIn("sizeRetried", events[0])
        LimitedUpstream.sizes, LimitedUpstream.limit = [], 48 * 1024
        url = self.gateway(self.openai())
        status, _, events = self.post(url, conversation(10, 6000))
        self.assertEqual((status, events[0]["sizeRetried"], events[0]["requestBytes"]), (200, 1, LimitedUpstream.sizes[1]))


if __name__ == "__main__":
    unittest.main()
