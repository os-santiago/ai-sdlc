"""Upstream completion statuses (issue #1829): an OpenAI-compatible provider
may answer a complete completion with HTTP 202. Only 200 and 202 are read as
a completion, both through the same body validation; every other status is
refused before its body is read and never retried. The status that answered
is recorded in the gateway's ``model-call`` event."""
import contextlib
import io
import json
import os
import threading
import time
import unittest
import unittest.mock
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import model_adapters as adapters
import model_benchmark
import model_gateway
import upstream_policy
from test_model_gateway import (READ_CALL, REQUEST, TOKEN, FakeUpstream, UpstreamCase, chunk, openai_reply,
                                stream)

SSE = {"Content-Type": "text/event-stream"}
USAGE = {"prompt_tokens": 7, "completion_tokens": 3}
# Not completion semantics, or a body that is partial or proxy-transformed
# by definition: refused whatever the body holds.
REFUSED_2XX = (201, 203, 204, 205, 206, 207, 208, 226)


def complete_body():
    return dict(openai_reply("", READ_CALL, USAGE),
                choices=[{"index": 0, "finish_reason": "tool_calls",
                          "message": {"role": "assistant", "content": "", "tool_calls": READ_CALL}}])


def complete_stream():
    return stream(chunk(role="assistant", content=""),
                  chunk(calls=[{"index": 0, "id": "a", "type": "function",
                                "function": {"name": "read_file", "arguments": "{\"path\": \"README.md\"}"}}]),
                  chunk(finish="tool_calls"), chunk(usage=USAGE, choices=False))


class AcceptedSetTests(unittest.TestCase):
    def test_the_accepted_set_is_exactly_200_and_202(self):
        self.assertEqual(upstream_policy.COMPLETION_STATUSES, frozenset((200, 202)))
        # The adapter and the gateway read the shared constant, not a copy.
        self.assertIs(adapters.COMPLETION_STATUSES, upstream_policy.COMPLETION_STATUSES)
        self.assertIs(model_gateway.COMPLETION_STATUSES, upstream_policy.COMPLETION_STATUSES)


class OpenAIStatusTests(UpstreamCase):
    def adapter(self):
        return adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "gpt-oss-120b", 5)

    def test_a_complete_json_answer_succeeds_on_200_and_202_and_records_the_status(self):
        for status in (200, 202):
            with self.subTest(status=status):
                FakeUpstream.reply = (status, complete_body(), {})
                result = self.adapter().complete(REQUEST)
                self.assertEqual(result.message["tool_calls"][0]["function"]["name"], "read_file")
                self.assertEqual((result.prompt_tokens, result.completion_tokens, result.estimated), (7, 3, False))
                self.assertEqual(result.upstream_status, status)

    def test_a_complete_stream_succeeds_on_202(self):
        FakeUpstream.reply = (202, complete_stream(), SSE)
        result = self.adapter().complete(REQUEST)
        self.assertEqual(result.message["tool_calls"][0]["function"]["name"], "read_file")
        self.assertEqual(result.upstream_status, 202)

    def test_an_incomplete_202_answer_fails_closed_like_200(self):
        """Empty, cut off, an async job ticket, a choice that is not an
        assistant message, a truncated answer and a stream without a finish
        reason: each fails on 202 exactly as on 200."""
        cases = (("empty", b"", {}, "invalid completion"),
                 ("partial", json.dumps(complete_body()).encode()[:40], {}, "invalid completion"),
                 ("ticket", {"id": "job-1", "object": "response", "status": "queued"}, {}, "invalid completion"),
                 ("no choices", {"choices": []}, {}, "invalid completion"),
                 ("not assistant", {"choices": [{"message": {"role": "user", "content": "x"}}]}, {}, "invalid completion"),
                 ("truncated", {"choices": [{"finish_reason": "length",
                                             "message": {"role": "assistant", "content": "par"}}]}, {}, "truncated completion"))
        for name, payload, headers, message in cases:
            outcomes = []
            for status in (200, 202):
                FakeUpstream.reply = (status, payload, headers)
                with self.assertRaises((ValueError, RuntimeError)) as caught:
                    self.adapter().complete(REQUEST)
                outcomes.append(str(caught.exception))
            with self.subTest(case=name):
                self.assertEqual(outcomes[0], outcomes[1])
                self.assertTrue(outcomes[1].startswith(message), outcomes[1])

    def test_a_202_stream_cut_off_after_content_keeps_the_200_class(self):
        """Delta audit of #1830 (coordinator decision): a 202 stream that
        delivered events and then dropped is retried like 200; the 202 stays
        visible for the event."""
        payload = stream(chunk(role="assistant", content="Hello"), chunk(content=" world"))
        for status in (200, 202):
            FakeUpstream.reply = (status, payload, SSE)
            with self.assertRaises(RuntimeError) as caught:
                self.adapter().complete(REQUEST)
            error = caught.exception
            self.assertEqual(str(error), "completion backend failed")
            self.assertTrue(upstream_policy.transient(error))
            self.assertEqual((error.answered_status, getattr(error, "upstream_status", None)), (status, None))

    def test_a_202_stream_without_a_final_reason_set_is_accepted_but_not_a_buffered_one(self):
        """The final-reason set binds only buffered 202 answers (a stream
        needs a reason, any reason)."""
        FakeUpstream.reply = (202, stream(chunk(role="assistant", content="Hi"), chunk(finish="content_filter")), SSE)
        self.assertEqual(self.adapter().complete(REQUEST).upstream_status, 202)
        FakeUpstream.reply = (202, {"choices": [{"index": 0, "finish_reason": "content_filter",
                                                 "message": {"role": "assistant", "content": "Hi"}}]}, {})
        with self.assertRaises(ValueError):
            self.adapter().complete(REQUEST)

    def test_a_reason_that_is_not_a_string_is_invalid_not_a_crash(self):
        for reason in (["stop"], {"a": 1}, 1, True):
            with self.subTest(reason=reason):
                FakeUpstream.reply = (202, {"choices": [{"index": 0, "finish_reason": reason,
                                                         "message": {"role": "assistant", "content": "Hi"}}]}, {})
                with self.assertRaises(ValueError) as caught:
                    self.adapter().complete(REQUEST)
                self.assertEqual(upstream_policy.failure_class(caught.exception), "invalid")
            with self.subTest(reason=reason, streamed=True):
                # Review of #1830: a 202 stream needs a string reason too.
                FakeUpstream.reply = (202, stream(chunk(role="assistant", content="Hi"), chunk(finish=reason)), SSE)
                with self.assertRaises(ValueError) as caught:
                    self.adapter().complete(REQUEST)
                self.assertEqual(upstream_policy.failure_class(caught.exception), "invalid")
                self.assertEqual(caught.exception.answered_status, 202)
        # Residual: a 200 stream keeps its earlier rule (any non-null reason).
        FakeUpstream.reply = (200, stream(chunk(role="assistant", content="Hi"), chunk(finish=["stop"])), SSE)
        self.assertEqual(self.adapter().complete(REQUEST).upstream_status, 200)

    def test_an_empty_or_eventless_202_is_refused_while_200_keeps_its_class(self):
        """Audit P2 of #1830: a 202 that delivered no stream event is
        ``upstream status`` (never transient); on 200 it stays a transient
        backend failure."""
        # Mutation round 3 of #1830: an error chunk as the first event, or
        # [DONE] alone, delivered no completion event either.
        for payload in (b"", b": ping\n\n", stream(done=True), stream({"error": {"message": "overloaded"}}),
                        stream({"error": {"message": "overloaded"}}, chunk(role="assistant", content="Hi"))):
            FakeUpstream.reply = (200, payload, SSE)
            with self.assertRaises(RuntimeError) as caught:
                self.adapter().complete(REQUEST)
            self.assertEqual(str(caught.exception), "completion backend failed")
            self.assertTrue(upstream_policy.transient(caught.exception))
            self.assertEqual(caught.exception.answered_status, 200)
            FakeUpstream.reply = (202, payload, SSE)
            with self.assertRaises(RuntimeError) as caught:
                self.adapter().complete(REQUEST)
            error = caught.exception
            self.assertEqual(str(error), "upstream status: incomplete 202 answer")
            self.assertEqual(upstream_policy.failure_class(error), "upstream-status")
            self.assertFalse(upstream_policy.transient(error))
            # For the event only: the retry and pacing policy never see it.
            self.assertEqual((error.answered_status, getattr(error, "upstream_status", None)), (202, None))

    def test_an_eventless_202_after_a_degenerate_retry_is_refused(self):
        """Mutation round 3 of #1830: the event count is reset for each post.
        The first 202 stream delivers events and degenerates; its retry, in
        the same attempt, answers 202 with nothing: that post delivered no
        event, so it is refused and never retried."""
        answers = [(202, stream(chunk(role="assistant", content="I will read the file"), chunk(content="?" * 300),
                                chunk(finish="stop")), SSE),
                   (202, b"", SSE)]
        FakeUpstream.reply = lambda _body: answers.pop(0)
        with self.assertRaises(RuntimeError) as caught:
            adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "gpt-oss-120b", 30).complete(REQUEST)
        error = caught.exception
        self.assertEqual((len(FakeUpstream.seen), error.degenerate_retries), (2, 1))
        self.assertEqual(str(error), "upstream status: incomplete 202 answer")
        self.assertFalse(upstream_policy.transient(error))
        self.assertEqual(error.answered_status, 202)

    def test_a_buffered_202_needs_a_final_finish_reason(self):
        """Audit P1 of #1830: an asynchronous job's 202 (``finish_reason``
        null) is not an answer. A 200 keeps its earlier rule (residual)."""
        def body(reason):
            return {"id": "job", "status": "in_progress",
                    "choices": [{"index": 0, "finish_reason": reason,
                                 "message": {"role": "assistant", "content": "partial answ"}}]}
        for reason in (None, "content_filter", "function_call", "length", "pause", ""):
            with self.subTest(reason=reason):
                FakeUpstream.reply = (202, body(reason), {})
                with self.assertRaises(ValueError) as caught:
                    self.adapter().complete(REQUEST)
                self.assertTrue(str(caught.exception).startswith(("invalid completion", "truncated completion")))
                self.assertEqual(caught.exception.answered_status, 202)
        for reason in ("stop", "tool_calls"):
            FakeUpstream.reply = (202, body(reason), {})
            self.assertEqual(self.adapter().complete(REQUEST).message["content"], "partial answ")
        # The startup benchmark truncates on purpose: "length" passes there.
        FakeUpstream.reply = (202, body("length"), {})
        self.assertEqual(self.adapter().complete(REQUEST, probe=True).upstream_status, 202)
        # Residual: 200 is unchanged (only a truncation is refused).
        FakeUpstream.reply = (200, body(None), {})
        self.assertEqual(self.adapter().complete(REQUEST).message["content"], "partial answ")

    def test_a_refusal_after_an_earlier_accepted_post_names_no_status(self):
        seen = adapters._Call(0)
        seen.upstream_status, seen.upstream_streamed = 202, True
        FakeUpstream.reply = (500, {"error": "x"}, {})
        with self.assertRaises(RuntimeError):
            adapters.post_completion(self.base + "/v1/chat/completions", {"x": 1}, {}, 5, seen=seen)
        self.assertEqual((seen.upstream_status, seen.upstream_streamed), (None, False))

    def test_any_other_2xx_is_refused_with_its_status_and_never_retried(self):
        for status in REFUSED_2XX:
            with self.subTest(status=status):
                # Even with a complete body: the status alone refuses it.
                FakeUpstream.reply = (status, complete_body(), {})
                with self.assertRaises(RuntimeError) as caught:
                    self.adapter().complete(REQUEST)
                error = caught.exception
                self.assertEqual(str(error), "upstream status")
                self.assertEqual(error.upstream_status, status)
                self.assertEqual(upstream_policy.failure_class(error), "upstream-status")
                self.assertFalse(upstream_policy.transient(error))

    def test_a_status_is_not_carried_over_from_an_earlier_answer(self):
        adapter = self.adapter()
        FakeUpstream.reply = (202, complete_body(), {})
        self.assertEqual(adapter.complete(REQUEST).upstream_status, 202)
        FakeUpstream.reply = (200, complete_body(), {})
        self.assertEqual(adapter.complete(REQUEST).upstream_status, 200)


class AnthropicStatusTests(UpstreamCase):
    def adapter(self):
        return adapters.AnthropicAdapter(self.base + "/v1/messages", "claude-test", 5, "k" * 40)

    def answer(self):
        return {"role": "assistant", "content": [{"type": "text", "text": "done"}], "stop_reason": "end_turn",
                "usage": {"input_tokens": 5, "output_tokens": 1}}

    def test_the_same_rule_applies_to_the_messages_api(self):
        for status in (200, 202):
            FakeUpstream.reply = (status, self.answer(), {})
            result = self.adapter().complete(REQUEST)
            self.assertEqual((result.message["content"], result.upstream_status), ("done", status))
        FakeUpstream.reply = (202, b"", {})
        with self.assertRaises(ValueError):
            self.adapter().complete(REQUEST)
        FakeUpstream.reply = (204, self.answer(), {})
        with self.assertRaises(RuntimeError) as caught:
            self.adapter().complete(REQUEST)
        self.assertEqual((str(caught.exception), caught.exception.upstream_status), ("upstream status", 204))

    def test_a_202_needs_a_final_stop_reason(self):
        for reason in (None, "pause_turn", "refusal", "max_tokens", ["end_turn"], {"a": 1}):
            with self.subTest(reason=reason):
                FakeUpstream.reply = (202, dict(self.answer(), stop_reason=reason), {})
                with self.assertRaises(ValueError):
                    self.adapter().complete(REQUEST)
        for reason in ("end_turn", "tool_use", "stop_sequence"):
            FakeUpstream.reply = (202, dict(self.answer(), stop_reason=reason), {})
            self.assertEqual(self.adapter().complete(REQUEST).upstream_status, 202)
        FakeUpstream.reply = (202, dict(self.answer(), stop_reason="max_tokens"), {})
        self.assertEqual(self.adapter().complete(REQUEST, probe=True).upstream_status, 202)
        # Residual: 200 is unchanged.
        FakeUpstream.reply = (200, dict(self.answer(), stop_reason=None), {})
        self.assertEqual(self.adapter().complete(REQUEST).upstream_status, 200)


class GatewayStatusTests(UpstreamCase):
    """The gateway always answers the broker with its own 200; the provider's
    status is visible only in the event."""

    def gateway(self):
        os.environ["CODEX_WRAPPER_TOKEN"] = TOKEN
        self.addCleanup(os.environ.pop, "CODEX_WRAPPER_TOKEN", None)
        adapter = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "gpt-oss-120b", 120)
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
        out = io.StringIO()
        request = urllib.request.Request(url, data=json.dumps(REQUEST).encode(), headers={"Authorization": "Bearer " + TOKEN})
        with contextlib.redirect_stdout(out):
            try:
                with urllib.request.urlopen(request, timeout=10) as response:
                    status = response.status
                    response.read()
            except urllib.error.HTTPError as error:
                status = error.code
                error.read()
        events = [json.loads(line) for line in out.getvalue().splitlines() if '"model-call"' in line]
        return status, events

    def test_ok_event_records_the_upstream_status(self):
        url = self.gateway()
        for upstream in (200, 202):
            with self.subTest(upstream=upstream):
                FakeUpstream.reply = (upstream, complete_stream(), SSE)
                status, events = self.post(url)
                self.assertEqual(status, 200)
                self.assertEqual([(e["outcome"], e.get("upstreamStatus"), e.get("promptTokens")) for e in events],
                                 [("ok", upstream, 7)])

    def test_a_refused_2xx_fails_once_with_its_status_in_the_event(self):
        url = self.gateway()
        FakeUpstream.seen = []
        FakeUpstream.reply = (204, b"", {})
        status, events = self.post(url)
        self.assertEqual(status, 502)
        self.assertEqual(len(FakeUpstream.seen), 1)  # never retried
        [event] = events
        self.assertEqual((event["outcome"], event["reason"], event["upstreamStatus"]), ("failed", "upstream-status", 204))
        self.assertNotIn("retried", event)

    def test_an_empty_202_fails_closed_through_the_gateway(self):
        url = self.gateway()
        FakeUpstream.reply = (202, b"", {})
        status, events = self.post(url)
        self.assertEqual(status, 400)
        self.assertEqual([(e["outcome"], e["reason"], e.get("upstreamStatus")) for e in events],
                         [("failed", "invalid", 202)])

    def test_an_empty_202_stream_is_one_attempt_naming_202(self):
        """Audit P2 of #1830: it was 33 attempts logged as backend/retry-cap
        without a status."""
        url = self.gateway()
        FakeUpstream.seen = []
        FakeUpstream.reply = (202, b"", SSE)
        status, events = self.post(url)
        self.assertEqual((status, len(FakeUpstream.seen)), (502, 1))
        [event] = events
        self.assertEqual((event["outcome"], event["reason"], event["upstreamStatus"]), ("failed", "upstream-status", 202))
        self.assertNotIn("retried", event)
        self.assertNotIn("retryStop", event)

    def test_a_202_stream_cut_off_after_content_is_retried_like_200(self):
        url = self.gateway()
        payload = stream(chunk(role="assistant", content="Hello"), chunk(content=" world"))
        hits = {}
        for upstream in (200, 202):
            FakeUpstream.seen = []
            FakeUpstream.reply = (upstream, payload, SSE)
            status, events = self.post(url)
            hits[upstream] = len(FakeUpstream.seen)
            [event] = events
            self.assertEqual(status, 502)
            self.assertEqual((event["outcome"], event["reason"], event["upstreamStatus"]), ("failed", "backend", upstream))
            self.assertGreaterEqual(event["retried"], 1)
        self.assertGreater(hits[202], 1)
        self.assertEqual(hits[202], hits[200])

    def test_an_empty_200_stream_keeps_its_transient_retry(self):
        url = self.gateway()
        FakeUpstream.seen = []
        FakeUpstream.reply = (200, b"", SSE)
        status, events = self.post(url)
        self.assertEqual(status, 502)
        self.assertGreater(len(FakeUpstream.seen), 1)
        [event] = events
        self.assertEqual((event["outcome"], event["reason"], event["upstreamStatus"]), ("failed", "backend", 200))
        self.assertGreaterEqual(event["retried"], 1)


class ScopedFailureTests(unittest.TestCase):
    """Delta audit LOW-4 of #1830: only a failure of the attempt that
    received an answer names its status; an error after it does not."""

    def test_a_refused_retry_request_after_an_accepted_answer_names_no_status(self):
        class Accepted(adapters.Adapter):
            def backend(self, request, messages, tools, names, tokens, seconds):
                self._call.upstream_status = 202
                return adapters.Completion({"role": "assistant", "content": "x"}, upstream_status=202)

        class Refusal:
            kind = "rewrite"

        class Guard:
            def __init__(self, *args, **kwargs):
                pass

            def refused(self, message):
                return Refusal()

            def retry(self, refusal):
                return {"messages": []}  # a retry request validate_request refuses

        request = dict(REQUEST, tools=REQUEST["tools"] + [
            {"type": "function", "function": {"name": "write_file", "description": "Write a file",
             "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}}])
        with unittest.mock.patch.object(adapters, "RewriteGuard", Guard), self.assertRaises(ValueError) as caught:
            Accepted(seconds=30).complete(request)
        self.assertFalse(hasattr(caught.exception, "answered_status"))


class AttemptScopeTests(unittest.TestCase):
    """Mutation round 3 of #1830: each attempt starts with no status and no
    event count; it never inherits the attempt before it (a rewrite retry
    after a stream stopped early, which keeps no answer to fail open to)."""

    def run_attempts(self, second):
        refusal = adapters.Refusal("rewrite", "README.md", None)
        request = dict(REQUEST, tools=REQUEST["tools"] + [
            {"type": "function", "function": {"name": "write_file", "description": "Write a file",
             "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}}])

        class Guard:
            def __init__(self, *args, **kwargs):
                self.retries = {refusal: request}

        class TwoAttempts(adapters.Adapter):
            attempts = 0

            def backend(self, request, messages, tools, names, tokens, seconds):
                TwoAttempts.attempts += 1
                if TwoAttempts.attempts == 1:
                    # A 202 stream that delivered events, stopped by the guard.
                    self._call.upstream_status, self._call.upstream_events = 202, 3
                    raise adapters.RewriteRefused(refusal)
                second(self._call)
                raise RuntimeError("completion backend failed")

        with unittest.mock.patch.object(adapters, "RewriteGuard", Guard), self.assertRaises(RuntimeError) as caught:
            TwoAttempts(seconds=30).complete(request)
        self.assertEqual(TwoAttempts.attempts, 2)
        return caught.exception

    def test_a_failure_before_any_answer_names_no_earlier_status(self):
        error = self.run_attempts(lambda call: None)
        self.assertEqual(str(error), "completion backend failed")
        self.assertFalse(hasattr(error, "answered_status"))
        self.assertTrue(upstream_policy.transient(error))

    def test_an_eventless_202_never_inherits_an_earlier_event_count(self):
        def accepted_without_events(call):
            call.upstream_status = 202

        error = self.run_attempts(accepted_without_events)
        self.assertEqual(str(error), "upstream status: incomplete 202 answer")
        self.assertEqual(error.answered_status, 202)
        self.assertFalse(upstream_policy.transient(error))


class SlowBody(BaseHTTPRequestHandler):
    """A 206 status line at once, its body only when the test ends."""
    released = threading.Event()

    def log_message(self, *_):
        pass

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        body = json.dumps(complete_body()).encode()
        try:
            self.send_response(206)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.flush()
            SlowBody.released.wait(10)
            self.wfile.write(body)
        except OSError:
            pass


class RefusedBeforeBodyTests(unittest.TestCase):
    def test_a_refused_status_never_waits_for_its_body(self):
        server = ThreadingHTTPServer(("127.0.0.1", 0), SlowBody)
        server.daemon_threads = True
        threading.Thread(target=server.serve_forever, daemon=True).start()
        SlowBody.released.clear()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.addCleanup(SlowBody.released.set)
        adapter = adapters.OpenAIAdapter("http://127.0.0.1:%d/v1/chat/completions" % server.server_address[1],
                                         "gpt-oss-120b", 30)
        started = time.monotonic()
        with self.assertRaises(RuntimeError) as caught:
            adapter.complete(REQUEST)
        self.assertLess(time.monotonic() - started, 1.0)
        self.assertEqual((str(caught.exception), caught.exception.upstream_status), ("upstream status", 206))


class BenchmarkStatusTests(UpstreamCase):
    def failure(self):
        adapter = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "gpt-oss-120b", 300)
        with unittest.mock.patch.object(upstream_policy.time, "sleep") as slept, \
                self.assertRaises(model_benchmark.BenchmarkFailed) as failed:
            model_benchmark.benchmark(adapter, 300)
        slept.assert_not_called()
        return failed.exception

    def test_a_refused_2xx_names_its_status_and_an_empty_202_is_an_invalid_answer(self):
        FakeUpstream.reply = (204, b"", {})
        failure = self.failure()
        self.assertEqual((str(failure), failure.upstream, failure.retries), ("model unavailable", "upstream HTTP 204", 0))
        FakeUpstream.reply = (202, b"", SSE)
        failure = self.failure()
        self.assertEqual((str(failure), failure.upstream, failure.retries),
                         ("model unavailable", "invalid upstream answer", 0))


class LogCallStatusTests(unittest.TestCase):
    def event(self, outcome, status):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            model_gateway.log_call(outcome, 0.0, 30, upstream_status=status)
        return json.loads(out.getvalue())

    def test_an_ok_event_records_only_an_accepted_status(self):
        self.assertEqual(self.event("ok", 200)["upstreamStatus"], 200)
        self.assertEqual(self.event("ok", 202)["upstreamStatus"], 202)
        for status in (None, 204, 201, 429, 999, "202", 202.0, True):
            with self.subTest(status=status):
                self.assertNotIn("upstreamStatus", self.event("ok", status))

    def test_a_failed_event_names_the_accepted_status_after_an_answer(self):
        error = RuntimeError("completion backend failed")
        error.answered_status = 202
        self.assertEqual(model_gateway._status(error), 202)
        error.upstream_status = 429
        self.assertEqual(model_gateway._status(error), 429)
        self.assertIsNone(model_gateway._status(RuntimeError("completion backend failed")))

    def test_refused_and_abandoned_events_never_carry_it(self):
        for outcome in ("refused", "abandoned"):
            self.assertNotIn("upstreamStatus", self.event(outcome, 202))


if __name__ == "__main__":
    unittest.main()
