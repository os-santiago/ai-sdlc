"""Hosted OpenAI-compatible upstreams (issues #1603, #1604): a path prefix, the
installation's omitSamplingParameters, and the bounded transient retry that
the gateway's real calls and its startup benchmark share."""
import contextlib
import io
import json
import time
import threading
import unittest
import unittest.mock

import model_adapters as adapters
import model_benchmark
import model_gateway
import upstream_policy
from test_model_gateway import READ_CALL, REQUEST, FakeUpstream, UpstreamCase, openai_reply


class EndpointPathTests(unittest.TestCase):
    def test_any_clean_prefix_before_the_suffix_is_accepted(self):
        for path in ("/v1/chat/completions", "/oai/v1/chat/completions", "/chat/completions",
                     "/api/openai/v1/chat/completions", "/a_b~c-d/v1.2/chat/completions"):
            self.assertTrue(upstream_policy.endpoint_path(path), path)
        self.assertTrue(upstream_policy.endpoint_path("/proxy/v1/messages", upstream_policy.MESSAGES_SUFFIX))

    def test_unclean_or_other_paths_are_refused(self):
        for path in ("", "/", "/v1/chat/completions/", "/v1/chat/completionsx", "/v1/chat", "//chat/completions",
                     "/../chat/completions", "/./chat/completions", "/.hidden/chat/completions",
                     "/a%2fb/chat/completions", "/a b/chat/completions", "/v1/models", "v1/chat/completions",
                     "/" + "/".join(["p"] * 9) + "/chat/completions", "/" + "x" * 65 + "/chat/completions", None):
            self.assertFalse(upstream_policy.endpoint_path(path), path)
        self.assertFalse(upstream_policy.endpoint_path("/v1/chat/completions", upstream_policy.MESSAGES_SUFFIX))

    def test_the_gateway_accepts_a_prefixed_url_and_keeps_every_other_rule(self):
        base = {"AI_SDLC_MODEL_ADAPTER": "openai", "AI_SDLC_MODEL_UPSTREAM_MODEL": "hosted-model"}
        for url in ("https://models.example.org/oai/v1/chat/completions",
                    "http://10.89.0.1:18080/prefix/v1/chat/completions"):
            self.assertEqual(adapters.adapter_from_environ(dict(base, AI_SDLC_MODEL_UPSTREAM_URL=url)).url, url)
        for url in ("https://models.example.org/oai/v1/chat/completions?api-version=1",
                    "https://user:pw@models.example.org/oai/v1/chat/completions",
                    "https://models.example.org/oai/v1/chat/completions#x",
                    "https://models.example.org/oai/v1/embeddings",
                    "http://models.example.org/oai/v1/chat/completions"):
            with self.subTest(url=url), self.assertRaises(RuntimeError):
                adapters.adapter_from_environ(dict(base, AI_SDLC_MODEL_UPSTREAM_URL=url))


class OmitSamplingTests(UpstreamCase):
    def test_the_openai_adapter_omits_sampling_parameters_only_when_configured(self):
        FakeUpstream.reply = (200, openai_reply(content="ok"), {})
        url = self.base + "/oai/v1/chat/completions"
        adapters.OpenAIAdapter(url, "hosted-model", 5).complete(dict(REQUEST, temperature=0))
        adapters.OpenAIAdapter(url, "hosted-model", 5, omit_sampling=True).complete(
            dict(REQUEST, temperature=0, tool_choice="auto"))
        (path, _, kept), (_, _, omitted) = FakeUpstream.seen
        self.assertEqual((path, kept["temperature"]), ("/oai/v1/chat/completions", 0))
        self.assertNotIn("temperature", omitted)
        self.assertEqual(omitted["tool_choice"], "auto")  # not a sampling parameter

    def test_the_anthropic_adapter_honours_it_too(self):
        FakeUpstream.reply = (200, {"role": "assistant", "content": [{"type": "text", "text": "ok"}],
                                    "stop_reason": "end_turn", "usage": {"input_tokens": 1, "output_tokens": 1}}, {})
        adapters.AnthropicAdapter(self.base + "/v1/messages", "m", 5, "k" * 40, omit_sampling=True).complete(
            dict(REQUEST, temperature=0.5))
        self.assertNotIn("temperature", FakeUpstream.seen[0][2])

    def test_the_benchmark_sends_no_temperature_when_omitted(self):
        FakeUpstream.reply = lambda body: (200, openai_reply("1 2 3", READ_CALL if body.get("tools") else None,
                                                             {"prompt_tokens": 2000, "completion_tokens": 150}), {})
        adapter = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "hosted-model", 300, omit_sampling=True)
        model_benchmark.benchmark(adapter, 300)
        self.assertGreaterEqual(len(FakeUpstream.seen), 6)
        self.assertFalse([body for _, _, body in FakeUpstream.seen if "temperature" in body])

    def test_the_environment_switch_is_strict(self):
        base = {"AI_SDLC_MODEL_ADAPTER": "openai", "AI_SDLC_MODEL_UPSTREAM_MODEL": "m",
                "AI_SDLC_MODEL_UPSTREAM_URL": "https://models.example.org/v1/chat/completions"}
        self.assertFalse(adapters.adapter_from_environ(base).omit_sampling)
        self.assertTrue(adapters.adapter_from_environ(dict(base, **{adapters.OMIT_SAMPLING_ENV: "true"})).omit_sampling)
        for value in ("yes", "True", "1", ""):
            with self.subTest(value=value), self.assertRaises(RuntimeError):
                adapters.adapter_from_environ(dict(base, **{adapters.OMIT_SAMPLING_ENV: value}))


class BenchmarkTransientRetryTests(UpstreamCase):
    """The startup benchmark against a fake paced upstream (#1604): the
    clock advances only by the waits, which are never really slept."""

    def setUp(self):
        super().setUp()
        self.offset = [0.0]
        real = time.monotonic
        patches = (unittest.mock.patch.object(upstream_policy.time, "monotonic", lambda: real() + self.offset[0]),
                   unittest.mock.patch.object(upstream_policy.time, "sleep", side_effect=self.wait))
        for patcher in patches:
            patcher.start()
            self.addCleanup(patcher.stop)
        self.waits = []

    def wait(self, seconds):
        self.waits.append(seconds)
        self.offset[0] += seconds

    def script(self, *failures):
        """The first calls fail with these (status, headers), then every call answers."""
        failures = list(failures)

        def reply(body):
            if failures:
                status, headers = failures.pop(0)
                return status, {"error": {"message": "paced by admission"}}, headers
            return 200, openai_reply("1 2 3", READ_CALL if body.get("tools") else None,
                                     {"prompt_tokens": 2000, "completion_tokens": 150}), {}
        FakeUpstream.reply = reply

    def adapter(self):
        return adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "hosted-model", 300)

    def test_a_429_then_200_passes_and_honours_retry_after(self):
        self.script((429, {"Retry-After": "3"}))
        profile = model_benchmark.benchmark(self.adapter(), 300)
        self.assertEqual(self.waits, [3])
        self.assertEqual((profile["transientRetries"], profile["retryWaitSeconds"]), (1, 3.0))
        # The wait is recorded but never measured: the tool call took well
        # under a second of fake time although 3 s passed before it answered.
        self.assertLess(profile["toolCallSeconds"], 1)
        self.assertLess(profile["latencySeconds"], 1)

    def test_a_passing_502_and_504_are_retried_on_the_backoff_ladder(self):
        self.script((502, {}), (504, {}))
        with unittest.mock.patch.object(upstream_policy.random, "uniform", return_value=1.0):
            profile = model_benchmark.benchmark(self.adapter(), 300)
        self.assertEqual(self.waits, [2, 5])
        self.assertEqual(profile["transientRetries"], 2)

    def test_a_persistent_429_fails_after_the_bounded_retries_with_a_clear_reason(self):
        self.script(*[(429, {"Retry-After": "1"})] * 50)
        with self.assertRaises(model_benchmark.BenchmarkFailed) as failed, \
                unittest.mock.patch.object(upstream_policy.random, "uniform", return_value=1.0):
            model_benchmark.benchmark(self.adapter(), 300)
        # The retry window (issue #1634), not a count: the ladder over 60 s.
        self.assertEqual([round(wait, 3) for wait in self.waits], [2, 5, 10, 20, 23])
        self.assertEqual((str(failed.exception), failed.exception.upstream, failed.exception.retries),
                         ("model unavailable", "upstream HTTP 429", 5))
        self.assertEqual(len(FakeUpstream.seen), 6)
        server = model_gateway.GatewayServer(("127.0.0.1", 0), model_gateway.GatewayHandler, self.adapter())
        self.addCleanup(server.server_close)
        self.script(*[(429, {"Retry-After": "1"})] * 50)
        out = io.StringIO()
        with contextlib.redirect_stdout(out), \
                unittest.mock.patch.object(upstream_policy.random, "uniform", return_value=1.0):
            self.assertIsNone(model_gateway.run_benchmark(server, 16384, 4096, attempts=1, pause=0))
        [event] = [json.loads(line) for line in out.getvalue().splitlines()]
        self.assertEqual(event, {"event": "model-benchmark-failed", "attempt": 1, "reason": "model unavailable",
                                 "upstream": "upstream HTTP 429", "transientRetries": 5})

    def test_the_benchmark_ignores_a_rate_limit_reset_hint(self):
        """Audit LOW-4: the startup benchmark keeps its #1634 waits; a reset
        hint (#1816) only lengthens the gateway's real calls."""
        self.script((429, {"x-ratelimit-reset-tokens": "20s"}))
        with unittest.mock.patch.object(upstream_policy.random, "uniform", return_value=3.0):
            profile = model_benchmark.benchmark(self.adapter(), 300)
        self.assertEqual(self.waits, [3.0])
        self.assertEqual(profile["transientRetries"], 1)

    def test_a_long_retry_after_or_a_deterministic_refusal_is_not_retried(self):
        for failure in ((429, {"Retry-After": "120"}), (400, {}), (401, {})):
            FakeUpstream.seen, self.waits = [], []
            self.script(failure)
            with self.subTest(failure=failure), self.assertRaises(model_benchmark.BenchmarkFailed):
                model_benchmark.benchmark(self.adapter(), 300)
            self.assertEqual((len(FakeUpstream.seen), self.waits), (1, []))

    def test_an_agent_cli_adapter_keeps_its_own_timeout_and_is_never_retried(self):
        calls = []

        class OwnTimeout(adapters.Adapter):
            name, reports_usage, honors_deadline = "agent-cli", False, False

            def complete(self, request, seconds=None, probe=False):
                calls.append(seconds)
                error = RuntimeError("completion backend failed")
                error.upstream_status = 429
                raise error
        with self.assertRaises(model_benchmark.BenchmarkFailed):
            model_benchmark.benchmark(OwnTimeout(), 300)
        self.assertEqual((calls, self.waits), ([300], []))


class SharedPolicyTests(unittest.TestCase):
    def test_the_gateway_re_exports_the_one_policy(self):
        for name in ("TRANSIENT_STATUSES", "TRANSIENT_BACKOFF_SECONDS", "TRANSIENT_RETRIES", "TRANSIENT_RETRY_WINDOW_SECONDS",
                     "TRANSIENT_RETRY_MIN_SECONDS", "transient", "retry_pause", "retry_window", "failure_class"):
            self.assertIs(getattr(model_gateway, name), getattr(upstream_policy, name), name)
        self.assertIs(adapters.retry_after, upstream_policy.retry_after)

    def test_attempts_record_waits_apart_from_the_answering_attempt(self):
        now, waits = [100.0], []

        def sleep(seconds):
            waits.append(seconds)
            now[0] += seconds

        def call(budget):
            now[0] += 0.5
            if len(waits) < 2:
                error = RuntimeError("completion backend failed")
                error.upstream_status, error.retry_after = 503, 4
                raise error
            return budget
        with unittest.mock.patch.object(upstream_policy.time, "monotonic", lambda: now[0]), \
                unittest.mock.patch.object(upstream_policy.random, "uniform", return_value=1.0), \
                unittest.mock.patch.object(upstream_policy.time, "sleep", side_effect=sleep):
            budget, attempts = upstream_policy.call_with_retries(call, 60, min_seconds=5)
        # Retry-After 4 is a lower bound: 4 over the 2 s step, then the 5 s step.
        self.assertEqual((waits, attempts.retries, attempts.waited, attempts.seconds), ([4, 5], 2, 9.0, 0.5))
        self.assertEqual(budget, 60 - 10.0)  # ends at the original deadline

    def test_a_retry_needs_the_minimum_left_after_its_wait(self):
        error = RuntimeError("completion backend failed")
        error.upstream_status, error.retry_after = 429, 5
        with unittest.mock.patch.object(upstream_policy.time, "sleep") as sleep:
            deadline = time.monotonic() + 12
            self.assertIsNone(upstream_policy.wait_for_retry(error, 0, deadline))
            self.assertIsNotNone(upstream_policy.wait_for_retry(error, 0, deadline, min_seconds=5))
        sleep.assert_called_once_with(5)



class Headers:
    """``get_all`` over a list of (name, value) pairs, like an HTTP message."""

    def __init__(self, *pairs):
        self.pairs = pairs

    def get_all(self, name, default=None):
        values = [value for key, value in self.pairs if key.lower() == name.lower()]
        return values or default


class RateLimitResetTests(UpstreamCase):
    """The rate-limit reset hint (issue #1816): a bounded number or nothing."""

    def test_plain_seconds_and_durations_are_read_rounded_up(self):
        for value, seconds in (("0", 0), ("7", 7), ("600", 600), ("1s", 1), ("1.5s", 2), ("250ms", 1), ("6m0s", 360),
                               ("1m", 60), ("10m", 600), ("007", 7), ("0007", 7), ("0600", 600), ("0000", 0),
                               ("0030s", 30), ("00010m", 600), ("0001.5s", 2), ("0250ms", 1)):
            self.assertEqual(upstream_policy.rate_limit_reset(Headers(("x-ratelimit-reset", value))), seconds, value)

    def test_malformed_negative_epoch_or_repeated_hints_are_ignored(self):
        for value in ("", " ", "-5", "1e3", "abc", "1767225600", "601", "11m", "1h", "1d", "1.5", "s", "ms", "1,5s",
                      "\u0661s", "1.2345s", "1000ms0"):
            self.assertIsNone(upstream_policy.rate_limit_reset(Headers(("x-ratelimit-reset", value))), value)
        self.assertIsNone(upstream_policy.rate_limit_reset(Headers(("x-ratelimit-reset", "3"), ("x-ratelimit-reset", "4"))))
        self.assertIsNone(upstream_policy.rate_limit_reset(None))
        self.assertIsNone(upstream_policy.rate_limit_reset(object()))
        # A negative or malformed Retry-After reads as absent too.
        for value in ("-1", "1.5", "Wed, 21 Oct 2026 07:28:00 GMT", ""):
            self.assertIsNone(upstream_policy.retry_after(Headers(("Retry-After", value))), value)

    def test_unbounded_zero_padding_never_raises_or_changes_the_failure(self):
        """Delta audit round 3: zero padding is unbounded in the pattern, and
        Python refuses ``int`` past about 4,300 digits. A padded hint near
        the 64 KiB header-line limit is read as its value, raises nothing,
        and a 429 that carries it stays a transient backend failure with its
        status."""
        pad = "0" * 60000
        for value, seconds in ((pad + "1m", 60), (pad + "1s", 1), (pad + "250ms", 1), (pad + "1.5s", 2), (pad + "7", 7)):
            self.assertEqual(upstream_policy.rate_limit_reset(Headers(("x-ratelimit-reset", value))), seconds, value[-6:])
        for unit in ("1m", "1s", "250ms"):
            FakeUpstream.seen = []
            FakeUpstream.reply = (429, {"error": {"message": "paced"}}, {"x-ratelimit-reset": pad + unit})
            adapter = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "hosted-model", 5)
            with self.assertRaises(RuntimeError) as failed:
                adapter.complete(REQUEST)
            error = failed.exception
            self.assertEqual((upstream_policy.failure_class(error), error.upstream_status), ("backend", 429), unit)
            self.assertTrue(upstream_policy.transient(error), unit)

    def test_a_hint_conversion_error_is_no_hint(self):
        """The guard in ``_reset_seconds``: any conversion it refuses (here a
        pattern that lets 5,000 unpadded digits through) reads as no hint."""
        with unittest.mock.patch.object(upstream_policy, "_RESET_DURATION", __import__("re").compile(r"(\d+)m()?()?")):
            self.assertIsNone(upstream_policy.rate_limit_reset(Headers(("x-ratelimit-reset", "9" * 5000 + "m"))))

    def test_a_hint_parser_that_raises_never_changes_the_failure(self):
        """The adapter's guard: whatever a hint parser raises, the 429 stays
        a transient backend failure with its status, and no hint."""
        FakeUpstream.reply = (429, {"error": {"message": "paced"}}, {"x-ratelimit-reset": "5"})
        adapter = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "hosted-model", 5)
        for name in ("rate_limit_reset", "retry_after"):
            with unittest.mock.patch.object(adapters, name, side_effect=ValueError("hostile")), \
                    self.assertRaises(RuntimeError) as failed:
                adapter.complete(REQUEST)
            error = failed.exception
            self.assertEqual((upstream_policy.failure_class(error), error.upstream_status), ("backend", 429), name)
            self.assertIsNone(getattr(error, "reset_after" if name == "rate_limit_reset" else "retry_after"), name)

    def test_the_largest_well_formed_hint_wins(self):
        headers = Headers(("x-ratelimit-reset-requests", "250ms"), ("x-ratelimit-reset-tokens", "12s"),
                          ("x-ratelimit-reset", "1767225600"))
        self.assertEqual(upstream_policy.rate_limit_reset(headers), 12)

    def test_the_adapter_records_the_hint_beside_retry_after_and_never_the_text(self):
        FakeUpstream.reply = (429, {"error": {"message": "paced by admission"}}, {"x-ratelimit-reset-tokens": "6m0s"})
        adapter = adapters.OpenAIAdapter(self.base + "/v1/chat/completions", "hosted-model", 5)
        with self.assertRaises(RuntimeError) as failed:
            adapter.complete(REQUEST)
        error = failed.exception
        self.assertEqual((error.upstream_status, error.retry_after, error.reset_after), (429, None, 360))
        self.assertNotIn("paced", str(error))
        # A soft target, capped at the documented 30 s, that never becomes the
        # least wait: the pause itself ignores it.
        self.assertEqual(upstream_policy.reset_extension(error), 30)
        with unittest.mock.patch.object(upstream_policy.random, "uniform", return_value=3.0):
            self.assertEqual(upstream_policy.retry_pause(error, 0), (upstream_policy.TRANSIENT_RETRY_PAUSE_SECONDS, 3.0))


class PacedRetryPolicyTests(unittest.TestCase):
    """``call_with_retries(paced=True)`` (issue #1816) with an injected clock
    and sleeper: nothing really waits."""

    def setUp(self):
        self.now, self.waits = [100.0], []
        for patcher in (unittest.mock.patch.object(upstream_policy.time, "monotonic", lambda: self.now[0]),
                        unittest.mock.patch.object(upstream_policy.random, "uniform", return_value=1.0)):
            patcher.start()
            self.addCleanup(patcher.stop)

    def sleep(self, seconds):
        self.waits.append(seconds)
        self.now[0] += seconds

    @staticmethod
    def busy(status=429, after=1):
        error = RuntimeError("completion backend failed")
        error.upstream_status, error.retry_after = status, after
        return error

    def failing(self, *errors, then=None):
        """A call that raises ``errors`` in turn, then returns ``then``; with
        no ``then`` its last error repeats forever."""
        errors = list(errors)

        def call(budget):
            self.now[0] += 0.5
            if errors:
                raise errors.pop(0) if len(errors) > 1 or then is not None else errors[0]
            return then
        return call

    def test_more_than_five_429s_then_an_answer_succeed_within_budget(self):
        call = self.failing(*[self.busy()] * 8, then="ok")
        result, attempts = upstream_policy.call_with_retries(call, 300, window=60, paced=True, sleep=self.sleep)
        self.assertEqual((result, attempts.retries, attempts.stop, attempts.paced), ("ok", 8, None, True))
        self.assertEqual(self.waits, [2, 5, 10, 20, 30, 30, 30, 30])

    def test_without_paced_the_window_still_bounds_429s(self):
        # The startup benchmark and the installer probe keep #1634's window.
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(self.failing(self.busy()), 300, window=60, sleep=self.sleep)
        self.assertEqual(self.waits, [2, 5, 10, 20, 23])
        self.assertEqual((failed.exception.attempts.stop, failed.exception.attempts.paced), (upstream_policy.STOP_WINDOW, False))

    def test_the_retry_cap_still_bounds_a_paced_call(self):
        call = self.failing(self.busy())
        with unittest.mock.patch.object(upstream_policy, "TRANSIENT_RETRIES", 3), self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(call, 300, paced=True, sleep=self.sleep)
        self.assertEqual((failed.exception.attempts.retries, failed.exception.attempts.stop), (3, upstream_policy.STOP_RETRY_CAP))

    def test_the_budget_stop_is_named_and_never_overruns(self):
        start = self.now[0]
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(self.failing(self.busy()), 120, paced=True, sleep=self.sleep,
                                              last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
        self.assertEqual(failed.exception.attempts.stop, upstream_policy.STOP_BUDGET_PACED)
        self.assertLessEqual(self.now[0], start + 120)
        # Without the last chance the margin is the full minimum.
        self.now[0], self.waits = 100.0, []
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(self.failing(self.busy()), 120, paced=True, sleep=self.sleep)
        self.assertLessEqual(self.now[0] - 100.0, 120 - upstream_policy.TRANSIENT_RETRY_MIN_SECONDS + 0.5)
        self.assertEqual(failed.exception.attempts.stop, upstream_policy.STOP_BUDGET_PACED)

    def test_cancellation_before_or_during_a_wait_stops_retrying(self):
        import threading
        cancelled = threading.Event()
        calls = []

        def call(budget):
            calls.append(budget)
            raise self.busy()

        def sleep(seconds):
            self.sleep(seconds)
            cancelled.set()  # the caller leaves during the first wait
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(call, 300, paced=True, cancelled=cancelled, sleep=sleep)
        self.assertEqual((len(calls), self.waits, failed.exception.attempts.stop), (1, [2], upstream_policy.STOP_CANCELLED))
        self.assertEqual(failed.exception.attempts.waited, 2)
        # Already cancelled: no wait at all.
        calls.clear()
        self.waits = []
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(call, 300, paced=True, cancelled=cancelled, sleep=self.sleep)
        self.assertEqual((len(calls), self.waits, failed.exception.attempts.stop), (1, [], upstream_policy.STOP_CANCELLED))

    def test_the_real_wait_is_the_cancellation_event(self):
        import threading
        cancelled = threading.Event()
        threading.Timer(0.2, cancelled.set).start()
        began = time.perf_counter()
        attempts = upstream_policy.Attempts()
        result = upstream_policy.wait_for_retry(self.busy(after=60), 0, self.now[0] + 300, attempts=attempts,
                                                window=600, paced=True, cancelled=cancelled)
        self.assertLess(time.perf_counter() - began, 10)
        self.assertEqual((result[0], attempts.stop), (None, upstream_policy.STOP_CANCELLED))

    def test_a_last_chance_retry_that_hits_its_deadline_names_the_budget_stop(self):
        """The one last-chance retry (#1650) ran into its own deadline: the
        call fails with the provider's failure before it, and the stop is
        named by the budget, paced or not."""
        for status, paced, stop in ((429, True, upstream_policy.STOP_BUDGET_PACED),
                                    (502, False, upstream_policy.STOP_BUDGET),
                                    (None, False, upstream_policy.STOP_BUDGET)):
            self.now[0], self.waits = 100.0, []
            first = self.busy(status) if status is not None else RuntimeError("completion backend failed")
            errors = [first, RuntimeError("completion deadline exceeded")]

            def call(budget):
                self.now[0] += 95  # 25 s left: the 2 s wait makes the retry the last chance
                raise errors.pop(0)
            with self.assertRaises(RuntimeError) as failed:
                upstream_policy.call_with_retries(call, 120, paced=True, sleep=self.sleep,
                                                  last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
            self.assertIs(failed.exception, first)
            self.assertEqual((failed.exception.attempts.last_chance, failed.exception.attempts.paced,
                              failed.exception.attempts.stop), (True, paced, stop), status)

    def test_no_overrun_at_either_jitter_edge(self):
        """Checklist A2 at the jitter's edges (0.75 and 1.25, and the busy
        wait's 2 and 5 s): a call that stays paced never runs past its
        deadline, and every attempt keeps at least the last-chance margin."""
        for edge in (min, max):
            for after in (None, 1, 7):
                for budget in (45, 157, 300, 600):
                    self.now[0], self.waits = 100.0, []
                    starts = []

                    def call(remaining):
                        starts.append(remaining)
                        self.now[0] += 0.7
                        raise self.busy(after=after)
                    with unittest.mock.patch.object(upstream_policy.random, "uniform", side_effect=lambda a, b: edge(a, b)), \
                            self.assertRaises(RuntimeError) as failed:
                        upstream_policy.call_with_retries(call, budget, paced=True, sleep=self.sleep,
                                                          last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
                    case = (edge.__name__, after, budget)
                    self.assertLessEqual(self.now[0], 100.0 + budget, case)
                    self.assertTrue(all(left >= upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS for left in starts), case)
                    self.assertEqual(failed.exception.attempts.stop, upstream_policy.STOP_BUDGET_PACED, case)

    def test_a_reset_hint_never_refuses_a_retry_the_plain_wait_allows(self):
        """CodeRabbit on #1818: an unpaced 503 with 25 s left and a 30 s
        reset hint. The 2 s ladder wait fits, so the call retries; the hint
        only lengthens the wait to the room left (15 s past the 10 s
        margin)."""
        error = self.busy(503, after=None)
        error.reset_after = 30
        attempts = upstream_policy.Attempts()
        result = upstream_policy.wait_for_retry(error, 0, self.now[0] + 25, attempts=attempts, window=60, paced=True,
                                                sleep=self.sleep, last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
        self.assertIsNotNone(result[0])
        self.assertEqual((self.waits, attempts.stop), ([14], None))
        # Inside a short window, the window bounds the hint too.
        self.waits, attempts = [], upstream_policy.Attempts()
        upstream_policy.wait_for_retry(error, 0, self.now[0] + 300, attempts=attempts, window=8, paced=True, sleep=self.sleep)
        self.assertEqual(self.waits, [8])

    def test_a_paced_attempt_shortened_by_the_pacing_names_the_paced_stop(self):
        """CodeRabbit and the delta audit on #1818: after a 429, an attempt
        that runs into the call's deadline is named by the pacing only when
        the pacing left it at most half the budget (PACED_DEADLINE_SHARE). It
        then fails with the 429 before it, stopped as
        budget-exhausted-while-paced. An attempt that still had most of the
        budget timed out on its own and stays a deadline, and so does any
        deadline without pacing or after a connection failure."""
        def run(*steps):
            """``steps``: (seconds the attempt takes, or None for its whole
            budget; the error it raises)."""
            self.now[0], self.waits = 100.0, []
            steps = list(steps)

            def call(budget):
                cost, error = steps.pop(0)
                self.now[0] += budget if cost is None else cost
                raise error
            with self.assertRaises(RuntimeError) as failed:
                upstream_policy.call_with_retries(call, 300, paced=True, sleep=self.sleep, window=60,
                                                  last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
            return failed.exception

        def deadline():
            return RuntimeError("completion deadline exceeded")
        # A 429 after 160 s: the 2 s wait leaves 138 s, under half the
        # 300 s budget, so the pacing is the cause.
        late = self.busy()
        raised = run((160, late), (None, deadline()))
        self.assertIs(raised, late)
        self.assertEqual(raised.attempts.stop, upstream_policy.STOP_BUDGET_PACED)
        # The twin: a 429 after 0.5 s leaves 297.5 s; the model was slow.
        raised = run((0.5, self.busy()), (None, deadline()))
        self.assertEqual((upstream_policy.failure_class(raised), raised.attempts.stop), ("deadline", None))
        # Exactly half (a 429 after 148 s and the 2 s wait leave 150 s):
        # still the pacing's (the bound is inclusive).
        exact = self.busy()
        raised = run((148, exact), (None, deadline()))
        self.assertIs(raised, exact)
        self.assertEqual(raised.attempts.stop, upstream_policy.STOP_BUDGET_PACED)
        # Just over the share (a 429 after 140 s leaves 158 s): a deadline.
        raised = run((140, self.busy()), (None, deadline()))
        self.assertEqual((upstream_policy.failure_class(raised), raised.attempts.stop), ("deadline", None))
        # Unpaced, or after a connection failure: the deadline as itself.
        raised = run((160, self.busy(502)), (None, deadline()))
        self.assertEqual((upstream_policy.failure_class(raised), raised.attempts.stop), ("deadline", None))
        raised = run((160, self.busy()), (0.5, RuntimeError("completion backend failed")), (None, deadline()))
        self.assertEqual(upstream_policy.failure_class(raised), "deadline")

    def test_a_reset_hint_never_turns_a_full_retry_into_the_last_chance(self):
        """Delta audit LOW-A: 45 s left, a 429 with a 30 s reset hint and a
        2 s ladder wait. The plain wait leaves 43 s, a full retry, so the
        hint lengthens the wait only to 15 s, keeping the 30 s minimum."""
        error = self.busy()
        error.reset_after = 30
        attempts = upstream_policy.Attempts()
        result = upstream_policy.wait_for_retry(error, 0, self.now[0] + 45, attempts=attempts, window=60, paced=True,
                                                sleep=self.sleep, last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
        # 15 s less the 1 s slack (HINT_SLACK_SECONDS).
        self.assertEqual((self.waits, result[0], attempts.last_chance), ([14], 31, False))

    def test_a_hint_lengthened_wait_that_oversleeps_keeps_its_retry(self):
        """CodeRabbit on #1818: with a clock that runs on during the wait (a
        0.5 s oversleep), a hint-lengthened wait still keeps the retry, and
        the full retry, that the plain wait would have kept."""
        def oversleep(seconds):
            self.waits.append(seconds)
            self.now[0] += seconds + 0.5
        for left, hint, status, last_chance in ((25, 30, 503, True), (45, 30, 429, False)):
            self.now[0], self.waits = 100.0, []
            error = self.busy(status, after=None if status == 503 else 1)
            error.reset_after = hint
            attempts = upstream_policy.Attempts()
            result = upstream_policy.wait_for_retry(error, 0, self.now[0] + left, attempts=attempts, window=60,
                                                    paced=True, sleep=oversleep,
                                                    last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
            self.assertIsNotNone(result[0], left)
            self.assertEqual((attempts.stop, attempts.last_chance), (None, last_chance), left)

    def test_an_earlier_failure_raised_for_a_deadline_keeps_the_attempt_counters(self):
        """CodeRabbit on #1818: the deadline attempt's guard counters and
        body sizes survive when the 429 before it is raised in its place."""
        self.now[0], self.waits = 100.0, []
        late = self.busy()
        late.copy_retries = 1  # an earlier attempt's counter is never lowered
        deadline = RuntimeError("completion deadline exceeded")
        deadline.degenerate_retries, deadline.rewrite_retries, deadline.size_retries = 1, 1, 1
        deadline.request_bytes, deadline.tool_results_compacted = 4096, 2
        errors = [late, deadline]

        def call(budget):
            self.now[0] += 160 if errors[0] is late else budget
            raise errors.pop(0)
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(call, 300, paced=True, sleep=self.sleep, window=60)
        raised = failed.exception
        self.assertIs(raised, late)
        self.assertEqual((raised.degenerate_retries, raised.rewrite_retries, raised.size_retries, raised.request_bytes,
                          raised.tool_results_compacted), (1, 1, 1, 4096, 2))
        self.assertEqual(raised.copy_retries, 1)
        # A deadline attempt without size fields never clears the earlier
        # failure's own.
        self.now[0] = 100.0
        late = self.busy()
        late.request_bytes, late.tool_results_compacted = 2048, 1
        errors = [late, RuntimeError("completion deadline exceeded")]
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(call, 300, paced=True, sleep=self.sleep, window=60)
        self.assertEqual((failed.exception.request_bytes, failed.exception.tool_results_compacted), (2048, 1))

    def test_a_non_transient_failure_names_no_stop(self):
        attempts = upstream_policy.Attempts()
        self.assertIsNone(upstream_policy.wait_for_retry(self.busy(401), 0, self.now[0] + 300, attempts=attempts,
                                                         paced=True, sleep=self.sleep))
        self.assertEqual((attempts.stop, self.waits), (None, []))

    # --- Issue #1849: a deadline the paced waits caused -----------------------

    def deadline_after(self, *before, recent_max=280):
        """``call_with_retries`` on a 300 s paced call whose attempts raise
        ``before`` (0.5 s each) and then a deadline that runs out the rest;
        the gateway's slowest recent answer is ``recent_max``. The raised
        error."""
        steps = list(before)

        def call(budget):
            if steps:
                self.now[0] += 0.5
                raise steps.pop(0)
            self.now[0] += budget
            raise RuntimeError("completion deadline exceeded")
        self.now[0], self.waits = 100.0, []
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(call, 300, paced=True, sleep=self.sleep, window=60, recent_max=recent_max,
                                              last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS)
        return failed.exception

    def test_a_deadline_the_paced_waits_caused_is_named_deadline_after_pacing(self):
        """A 429 whose Retry-After makes the wait exactly the material
        threshold (max(30 s, 10 % of 300 s) = 30 s, inclusive), then an
        attempt on 269.5 s that runs out: over half the budget, so #1818's
        rule does not claim it. The slowest recent answer (280 s) did not
        fit 269.5 s but fits 299.5 s: the waits caused it. One second less
        of waiting is not material."""
        raised = self.deadline_after(self.busy(after=30))
        self.assertEqual(self.waits, [30])
        self.assertEqual((upstream_policy.failure_class(raised), raised.attempts.stop),
                         ("deadline", upstream_policy.STOP_DEADLINE_PACED))
        self.assertEqual((raised.attempts.retries, raised.attempts.waited), (1, 30))
        raised = self.deadline_after(self.busy(after=29))
        self.assertEqual((upstream_policy.failure_class(raised), raised.attempts.stop), ("deadline", None))
        # Waits spread over several 429s count together: 2+5+10+20 = 37 s.
        raised = self.deadline_after(*[self.busy()] * 4)
        self.assertEqual((self.waits, raised.attempts.stop), ([2, 5, 10, 20], upstream_policy.STOP_DEADLINE_PACED))

    def test_a_hung_model_after_paced_waits_stays_a_deadline(self):
        """Audit P2 on #1851, the twins. The same 30 s paced wait, but every
        recent answer took at most 20 s: an attempt on 269.5 s that times
        out is the model's own (hung or unusually slow), never a rate limit.
        An answer slower than the attempt's budget plus the waits (299.6 s)
        would not have fit either. Exactly at budget plus waits it would
        have (inclusive), and exactly at the budget it fit (not caused).
        Without a history: never named."""
        for recent, named in ((20, False), (299.6, False), (299.5, True), (269.5, False), (269.6, True), (None, False)):
            raised = self.deadline_after(self.busy(after=30), recent_max=recent)
            self.assertEqual(raised.attempts.stop, upstream_policy.STOP_DEADLINE_PACED if named else None, recent)
            self.assertEqual(upstream_policy.failure_class(raised), "deadline")

    def test_no_pacing_or_a_connection_failure_last_never_names_the_deadline(self):
        # Unpaced 502s with the same waits: the model's own deadline.
        raised = self.deadline_after(self.busy(502, after=30))
        self.assertEqual((upstream_policy.failure_class(raised), raised.attempts.stop), ("deadline", None))
        # A 429, then a connection failure right before the deadline (#1495).
        raised = self.deadline_after(self.busy(after=30), upstream_policy_failure())
        self.assertEqual((upstream_policy.failure_class(raised), raised.attempts.stop), ("deadline", None))
        # Without paced=True (benchmark, installer probe): never named.
        steps = [self.busy(after=30)]

        def call(budget):
            if steps:
                raise steps.pop(0)
            self.now[0] += budget
            raise RuntimeError("completion deadline exceeded")
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(call, 300, sleep=self.sleep, window=60, recent_max=280)
        self.assertIsNone(failed.exception.attempts.stop)

    def test_only_a_deadline_is_named_after_paced_waits(self):
        """A truncated or refused last answer after the same waits keeps its
        own class and no paced stop."""
        for last in (RuntimeError("truncated completion"), RuntimeError("invalid completion")):
            steps = [self.busy(after=30), last]

            def call(budget):
                self.now[0] += 0.5
                raise steps.pop(0)
            with self.assertRaises(RuntimeError) as failed:
                upstream_policy.call_with_retries(call, 300, paced=True, sleep=self.sleep, window=60, recent_max=280)
            self.assertIs(failed.exception, last)
            self.assertIsNone(failed.exception.attempts.stop)

    def test_only_waits_while_paced_count_toward_the_deadline_name(self):
        """CodeRabbit on #1851: a 502 with Retry-After 30 before any 429
        waits 30 s unpaced; the 429 after it waits 5 s paced. Only those 5 s
        count, so the deadline stays the model's own."""
        raised = self.deadline_after(self.busy(502, after=30), self.busy())
        self.assertEqual(self.waits, [30, 5])
        self.assertEqual((raised.attempts.waited, raised.attempts.paced_waited), (35, 5))
        self.assertEqual((upstream_policy.failure_class(raised), raised.attempts.stop), ("deadline", None))
        # The 429's own wait counts from the first 429 on.
        raised = self.deadline_after(self.busy(after=30))
        self.assertEqual(raised.attempts.paced_waited, 30)

    def test_paced_retries_are_never_refused_for_an_answer_floor(self):
        """Audit P1 on #1851: the early stop is gone. A 429 at 150 s of a
        250 s call is retried (2 s wait) whatever the history, and the 5 s
        answer after it succeeds."""
        self.now[0], self.waits = 100.0, []
        steps = [(150, self.busy())]

        def call(budget):
            if steps:
                spent, error = steps.pop(0)
                self.now[0] += spent
                raise error
            self.now[0] += 5
            return "ok"
        result, attempts = upstream_policy.call_with_retries(call, 250, paced=True, sleep=self.sleep, window=60,
                                                             recent_max=200)
        self.assertEqual((result, self.waits, attempts.stop), ("ok", [2], None))
        self.assertEqual(set(upstream_policy.RETRY_STOPS) & {"answer-unfit-while-paced"}, set())

    def test_a_finished_wait_is_read_once_across_threads(self):
        """CodeRabbit on #1851 and audit M20: the real ``end_wait`` adds the
        wait and clears the wait in progress inside one hold of the lock
        ``waited_until`` and ``snapshot`` read under."""
        attempts = upstream_policy.Attempts()
        sections = []

        class Recording:
            def __init__(self):
                self.inner = threading.Lock()

            def __enter__(self):
                self.inner.acquire()
                self.before = (attempts.waited, attempts.waiting_since)

            def __exit__(self, *exc):
                sections.append((self.before, (attempts.waited, attempts.waiting_since)))
                self.inner.release()
        attempts.begin_wait(100.0)
        attempts._lock = Recording()
        attempts.end_wait(30.0)
        self.assertEqual(sections, [((0.0, 100.0), (30.0, None))])
        sections.clear()
        self.assertEqual(attempts.waited_until(130.0), 30)
        self.assertEqual(attempts.snapshot(130.0), ([], 30))
        self.assertEqual(len(sections), 2)
        # A reader blocked behind a writer sees the writer's whole result.
        attempts._lock = threading.Lock()
        attempts.begin_wait(130.0)
        seen = []
        with attempts._lock:
            reader = threading.Thread(target=lambda: seen.append(attempts.waited_until(160.0)))
            reader.start()
            reader.join(0.2)
            self.assertTrue(reader.is_alive(), "waited_until does not take the wait lock")
        reader.join(5)
        self.assertEqual(seen, [60])

    def test_a_held_failure_is_counted_until_its_retry_is_decided(self):
        """Audit LOW on #1851: while the first paced wait runs, ``snapshot``
        already counts the 429 being waited out; once the retry is made it
        is a failure, and a refused retry leaves nothing held."""
        attempts = upstream_policy.Attempts()
        first, second = self.busy(), self.busy()
        seen = []

        def sleep(seconds):
            seen.append(attempts.snapshot(self.now[0]))
            self.sleep(seconds)
        steps = [first, second]

        def call(budget):
            if steps:
                raise steps.pop(0)
            return "ok"
        self.now[0] = 100.0
        upstream_policy.call_with_retries(call, 300, paced=True, sleep=sleep, window=60, attempts=attempts)
        self.assertEqual([failures for failures, _ in seen], [[first], [first, second]])
        self.assertEqual((attempts.failures, attempts.pending), ([first, second], None))
        # CodeRabbit on #1851: a failure refused before any wait (a 401) is
        # never held, so a reader in between sees no retry.
        refused = upstream_policy.Attempts()
        reads = []
        real_wait = upstream_policy.wait_for_retry

        def reading(*args, **kwargs):
            reads.append(refused.snapshot(self.now[0]))
            result = real_wait(*args, **kwargs)
            reads.append(refused.snapshot(self.now[0]))
            return result
        with unittest.mock.patch.object(upstream_policy, "wait_for_retry", reading):
            with self.assertRaises(RuntimeError):
                upstream_policy.call_with_retries(lambda budget: (_ for _ in ()).throw(self.busy(401)), 300, paced=True,
                                                  sleep=self.sleep, window=60, attempts=refused)
        self.assertEqual(reads, [([], 0.0), ([], 0.0)])
        self.assertEqual((refused.failures, refused.pending), ([], None))
        # A retry refused after its wait (the budget left is under the
        # minimum) is released, never counted as made.
        late = upstream_policy.Attempts()
        steps = [(260, self.busy())]

        def call(budget):
            spent, error = steps.pop(0) if steps else (budget, RuntimeError("completion deadline exceeded"))
            self.now[0] += spent
            raise error
        self.now[0] = 100.0
        with self.assertRaises(RuntimeError):
            upstream_policy.call_with_retries(call, 300, paced=True, window=60, attempts=late,
                                              sleep=lambda seconds: self.sleep(seconds + 20))
        self.assertEqual((late.failures, late.pending), ([], None))

    def test_paced_wait_material_bounds(self):
        material = upstream_policy.paced_wait_material
        self.assertEqual([material(29.9, 300), material(30, 300), material(59.9, 600), material(60, 600),
                          material(29.9, 45), material(30, 45)], [False, True, False, True, False, True])

    def test_the_recent_answers_are_bounded_and_need_five(self):
        latency = upstream_policy.AnswerLatency()
        latency.record(1000)
        for value in (10, 40, 20):
            latency.record(value)
        self.assertIsNone(latency.recent_max())  # under ANSWER_SAMPLES_MIN
        latency.record(50)
        self.assertEqual(latency.recent_max(), 1000)
        for value in (0, -1, True, 3601, "9", None, float("nan")):
            latency.record(value)
        self.assertEqual(len(latency._samples), 5)
        # Only the last ANSWER_SAMPLES are kept: the 1000 s answer ages out.
        for _ in range(upstream_policy.ANSWER_SAMPLES):
            latency.record(10)
        self.assertEqual((latency.recent_max(), len(latency._samples)), (10, upstream_policy.ANSWER_SAMPLES))
        caused = upstream_policy.paced_deadline_caused
        self.assertEqual([caused(30, 269.5, 300, 280), caused(30, 269.5, 300, None), caused(30, 269.5, 300, 0),
                          caused(30, 269.5, 300, True), caused(30, 269.5, 300, 4000)], [True, False, False, False, False])


def upstream_policy_failure():
    """A connection-level failure: no HTTP status."""
    return RuntimeError("completion backend failed")


class StallCapPolicyTests(unittest.TestCase):
    """The per-attempt stall cap (issue #1857): its derivation, its admission
    and ``call_with_retries(stall_cap=...)`` with an injected clock."""
    PROFILE = {"basis": "throughput", "latencySeconds": 1.5, "promptTokensPerSecond": 2000.0,
               "planning": {"promptTokens": 16384, "completionTokens": 1024}}

    def setUp(self):
        self.now, self.waits = [100.0], []
        for patcher in (unittest.mock.patch.object(upstream_policy.time, "monotonic", lambda: self.now[0]),
                        unittest.mock.patch.object(upstream_policy.random, "uniform", return_value=1.0)):
            patcher.start()
            self.addCleanup(patcher.stop)

    def sleep(self, seconds):
        self.waits.append(seconds)
        self.now[0] += seconds

    def profile(self, **changes):
        profile = dict(self.PROFILE, **changes)
        return profile

    @staticmethod
    def stalled(cap):
        error = RuntimeError(upstream_policy.STALL_FAILURE)
        error.stall_seconds = cap
        return error

    def test_the_cap_is_derived_from_the_profile_and_the_request_never_under_the_floor(self):
        # A hosted reviewer: 3 x (1.5 + 16384 / 2000) = 29.1 s, under the floor.
        self.assertEqual(upstream_policy.stall_cap(self.profile(), 10_000), upstream_policy.STALL_FLOOR_SECONDS)
        # A large request counts at 2 bytes per token: 3 x (1.5 + 200000 / 2000) = 304.5 s.
        self.assertEqual(upstream_policy.stall_cap(self.profile(), 400_000), 305)
        # The floor, inclusive: exactly 45 s stays 45, a hair more rounds up.
        exact = self.profile(latencySeconds=0, planning={"promptTokens": 30000})
        self.assertEqual(upstream_policy.stall_cap(exact, 1), 45)
        self.assertEqual(upstream_policy.stall_cap(dict(exact, planning={"promptTokens": 30002}), 1), 46)
        # The request overrides the planning envelope only when it is larger.
        self.assertEqual(upstream_policy.stall_cap(exact, 60000), 45)
        self.assertEqual(upstream_policy.stall_cap(exact, 60004), 46)

    def test_no_cap_without_a_usable_profile_or_request_size(self):
        for profile in (None, {}, self.profile(basis="tool-call-latency"), self.profile(latencySeconds=None),
                        self.profile(latencySeconds=-1), self.profile(latencySeconds=True),
                        self.profile(promptTokensPerSecond=0), self.profile(promptTokensPerSecond=float("nan")),
                        self.profile(promptTokensPerSecond="2000"), self.profile(planning=None),
                        self.profile(planning={"promptTokens": 0})):
            with self.subTest(profile=profile):
                self.assertIsNone(upstream_policy.stall_cap(profile, 10_000))
        for size in (None, 0, -1, True, 1.5, 64 * 1024 * 1024 + 1):
            with self.subTest(size=size):
                self.assertIsNone(upstream_policy.stall_cap(self.profile(), size))

    def test_admission_needs_a_full_retry_after_the_cap_and_the_longest_wait(self):
        """First retry: the longest wait is 2 s x 1.25 = 2.5 s, so 45 + 2.5 +
        30 + 1 = 78.5 s must be left; at 78.4 s the attempt is not capped."""
        attempts = upstream_policy.Attempts()
        admitted = lambda left, window=60: upstream_policy.stall_admitted(45, 100.0, 100.0 + left, attempts, window)
        self.assertEqual(admitted(78.5), 45)
        self.assertIsNone(admitted(78.4))
        # The wait is cut to the window left, which must hold the shortest pause.
        self.assertEqual(admitted(77.0, window=1), 45)
        self.assertIsNone(admitted(76.9, window=1))
        self.assertIsNone(admitted(500, window=0.9))
        self.assertIsNone(admitted(500, window=0))
        # A later retry plans a longer wait: after two failures, 10 x 1.25.
        attempts.failures = [RuntimeError("completion backend failed")] * 2
        self.assertEqual(admitted(88.5), 45)
        self.assertIsNone(admitted(88.4))

    def test_admission_refuses_a_second_stall_the_last_chance_the_retry_cap_and_no_cap(self):
        attempts = upstream_policy.Attempts()
        admitted = lambda cap=45: upstream_policy.stall_admitted(cap, 100.0, 400.0, attempts, 60)
        self.assertEqual(admitted(), 45)
        for cap in (None, 0, -1, "45"):
            self.assertIsNone(admitted(cap))
        attempts.failures = [self.stalled(45)]
        self.assertIsNone(admitted())
        attempts.failures, attempts.last_chance = [], True
        self.assertIsNone(admitted())
        attempts.last_chance = False
        attempts.failures = [RuntimeError("completion backend failed")] * upstream_policy.TRANSIENT_RETRIES
        self.assertIsNone(admitted())
        self.assertIsNone(upstream_policy.stall_admitted(45, 100.0, 400.0, None, 60))

    def test_a_stall_counts_toward_the_one_per_call_bound_wherever_it_is(self):
        """Audit N7: a stall, then a fast backend failure, then an attempt
        that must not be capped again although the last failure is no stall."""
        caps = []

        def call(budget, stall):
            cap = stall(self.now[0])
            caps.append(cap)
            if len(caps) == 1:
                self.now[0] += cap
                raise self.stalled(cap)
            if len(caps) == 2:
                self.now[0] += 0.5
                raise RuntimeError("completion backend failed")
            return "ok"
        result, attempts = upstream_policy.call_with_retries(call, 300, paced=True, window=60, sleep=self.sleep,
                                                             stall_cap=45)
        self.assertEqual(result, "ok")
        self.assertEqual(caps, [45, None, None])
        self.assertEqual([upstream_policy.failure_class(f) for f in attempts.failures], ["stall", "backend"])

    def test_admission_counts_the_waits_already_spent_in_the_window(self):
        """Audit N9: the retry window left is the window minus the waits
        already spent; with 59.5 s of a 60 s window spent the shortest pause
        no longer fits, and with 50 s spent the longest wait is cut to 10 s."""
        attempts = upstream_policy.Attempts()
        attempts.failures = [RuntimeError("completion backend failed")] * 2
        attempts.waited = 59.5
        self.assertIsNone(upstream_policy.stall_admitted(45, 100.0, 400.0, attempts, 60))
        attempts.waited = 50
        # 10 x 1.25 = 12.5 s would need 88.5 s; cut to the 10 s left, 86 s.
        self.assertEqual(upstream_policy.stall_admitted(45, 100.0, 186.0, attempts, 60), 45)
        self.assertIsNone(upstream_policy.stall_admitted(45, 100.0, 185.9, attempts, 60))

    def test_a_stall_is_a_transient_failure_named_stall_and_never_paced(self):
        error = self.stalled(45)
        self.assertEqual(upstream_policy.failure_class(error), "stall")
        self.assertTrue(upstream_policy.transient(error))
        attempts = upstream_policy.Attempts()
        retry = upstream_policy.wait_for_retry(error, 0, self.now[0] + 100, attempts=attempts, window=60, paced=True,
                                               sleep=self.sleep)
        self.assertEqual((retry, attempts.paced, attempts.stop), ((98.0, 2.0), False, None))

    def test_a_stalled_attempt_is_abandoned_and_retried_inside_the_budget(self):
        """Run 8's shape on a 160 s review call: the first attempt would hang
        136 s and then get a 502. With the cap it is abandoned at 45 s, the
        retry gets the whole rest of the budget and no cap of its own."""
        seen = []

        def call(budget, stall):
            cap = stall(self.now[0])
            seen.append((round(budget, 1), cap))
            if len(seen) == 1:
                self.now[0] += cap
                raise self.stalled(cap)
            self.now[0] += 3
            return "ok"
        result, attempts = upstream_policy.call_with_retries(call, 160, paced=True, window=60, sleep=self.sleep,
                                                             last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS,
                                                             stall_cap=45)
        self.assertEqual(result, "ok")
        self.assertEqual(seen, [(160, 45), (113.0, None)])
        self.assertEqual(self.waits, [2])
        self.assertEqual(([upstream_policy.failure_class(f) for f in attempts.failures], attempts.stop, attempts.paced),
                         (["stall"], None, False))
        self.assertLessEqual(self.now[0], 100.0 + 160)

    def test_without_a_cap_the_call_is_unchanged(self):
        calls = []

        def call(budget):
            calls.append(budget)
            return "ok"
        self.assertEqual(upstream_policy.call_with_retries(call, 160, paced=True, sleep=self.sleep)[0], "ok")
        self.assertEqual(calls, [160])

    def test_a_call_too_short_for_a_retry_after_the_cap_is_never_capped(self):
        caps = []

        def call(budget, stall):
            caps.append(stall(self.now[0]))
            return "ok"
        upstream_policy.call_with_retries(call, 78, paced=True, window=60, sleep=self.sleep, stall_cap=45)
        upstream_policy.call_with_retries(call, 79, paced=True, window=60, sleep=self.sleep, stall_cap=45)
        self.assertEqual(caps, [None, 45])

    def test_a_retry_after_a_stall_that_fails_is_raised_as_itself(self):
        """The retry after a stall is not capped; if it then runs into the
        deadline, the deadline is raised (a stall has no HTTP status, so no
        #1650 or #1818 rule names the earlier failure)."""
        def call(budget, stall):
            cap = stall(self.now[0])
            if cap is not None:
                self.now[0] += cap
                raise self.stalled(cap)
            self.now[0] += budget
            raise RuntimeError("completion deadline exceeded")
        with self.assertRaises(RuntimeError) as failed:
            upstream_policy.call_with_retries(call, 160, paced=True, window=60, sleep=self.sleep,
                                              last_chance=upstream_policy.TRANSIENT_RETRY_LAST_CHANCE_SECONDS, stall_cap=45)
        self.assertEqual(upstream_policy.failure_class(failed.exception), "deadline")
        self.assertEqual((failed.exception.attempts.retries, failed.exception.attempts.stop), (1, None))
        self.assertLessEqual(self.now[0], 100.0 + 160)

    def test_after_paced_429s_a_stall_keeps_the_window_rules_and_the_pacing(self):
        busy = RuntimeError("completion backend failed")
        busy.upstream_status, busy.retry_after = 429, 1
        steps = [busy]

        def call(budget, stall):
            if steps:
                self.now[0] += 0.5
                raise steps.pop(0)
            cap = stall(self.now[0])
            if cap is not None:
                self.now[0] += cap
                raise self.stalled(cap)
            return "ok"
        result, attempts = upstream_policy.call_with_retries(call, 160, paced=True, window=60, sleep=self.sleep,
                                                             stall_cap=45)
        self.assertEqual(result, "ok")
        self.assertEqual([upstream_policy.failure_class(f) for f in attempts.failures], ["backend", "stall"])
        # The 429's wait (Retry-After 1 s is only a lower bound: the first
        # ladder step, 2 s), then the stall's on the window ladder: 5 s.
        self.assertEqual(self.waits, [2, 5])
        self.assertTrue(attempts.paced)
        self.assertEqual(attempts.paced_waited, sum(self.waits))


if __name__ == "__main__":
    unittest.main()
