#!/usr/bin/env python3
"""Loopback completion gateway with an installation-selected model adapter.

The worker/verifier contract is unchanged: the same authenticated loopback
endpoint, request validation and bounded assistant message. The backend is one
adapter from ``model_adapters.ADAPTERS`` (agent CLI, OpenAI-compatible or
Anthropic Messages), configured only by the installation, never by a request.

At startup the gateway benchmarks the model (``model_benchmark``) before it
reports ready. ``/readyz`` stays 503 until then, and the worker checks it
before claiming any work. The measured profile, including the derived per-call
timeout, is served at ``/v1/gateway/profile`` to the authenticated caller, which
uses it to admit the model. Each upstream call may run up to the configured
ceiling, bounded by the caller's remaining wait. No generated source,
database URI, Kubernetes token or forge credential is read here.

An installation may narrow the tools the model is offered
(``AI_SDLC_MODEL_GATEWAY_TOOLS``, set by the chart only on the independent
review gateway): definitions outside the allowlist are removed before the
adapter runs, and a proposal for a removed tool is refused as unknown.

The adapters' rewrite guard (``AI_SDLC_MODEL_GATEWAY_REWRITE_GUARD``, default
``true``; the chart sets ``false`` on the review gateway) judges a proposed
``write_file`` (a whole rewrite, or a new file copying a read one) and a
destructive ``edit_file`` (one deleting much of a read file) only from
the request's own messages, never the workspace.

A completion that fails with a transient upstream failure (``transient``: a
backend failure without an HTTP status, such as a refused or reset connection,
a DNS failure or an interrupted stream, or an upstream HTTP 429, 502, 503, 504
or 529) is attempted again inside the same call, up to ``TRANSIENT_RETRIES``
times, after a bounded, jittered backoff (``TRANSIENT_BACKOFF_SECONDS``) or the
upstream's own short ``Retry-After``, only while at least
``TRANSIENT_RETRY_MIN_SECONDS`` of the call's budget remain after the wait and
the adapter keeps to the deadline it is given (issue #1550: a 40 s outage of
the model bridge used to spend the one immediate retry in about 2 s). Every
retry ends at the original deadline. It is the same logical call: the broker
still sees one request and one response, a failed attempt's partial answer is
discarded, and each attempt keeps the adapter's own response bounds. The
call's one event records it (``"retried": N``, ``"retriedReason"``,
``"retryWaitSeconds"``).

Every upstream body is bounded by the upstream's request limit (issue #1015):
the installation's optional ``AI_SDLC_MODEL_UPSTREAM_MAX_REQUEST_BYTES``,
never above ``MAX_UPSTREAM_REQUEST_BYTES``. The adapter compacts earlier tool
results to fit and retries an upstream size refusal once
(``model_adapters.Adapter.send``); a request that still does not fit fails as
``upstream-request-too-large`` and is answered with HTTP 413, which the
broker names apart from any other provider failure. Each call's event
records the upstream body's size (``requestBytes``) and, when nonzero, the
tool results compacted (``toolResultsCompacted``) and the size retry
(``sizeRetried``).
"""
import hmac
import json
import os
import random
import sys
import threading
import time
from http.server import HTTPServer
from socketserver import ThreadingMixIn

from codexcli_openai_wrapper import Handler, narrow_tools, tool_allowlist
from model_adapters import adapter_from_environ
from model_benchmark import BenchmarkFailed, benchmark

ATTEMPTS = 5
# Short randomized backoff: contention between gateways sharing one upstream
# lasts one benchmark (~15-30 s, plus two minimal latency calls). A failed
# attempt usually fails fast; the rollout convergence window (300 s) bounds a
# gateway that keeps failing, which then stays unready (fail closed).
RETRY_SECONDS = (5, 25)
# Bounded random delay before the first attempt (issue #758). The worker and
# verifier gateways start together; with one shared single-slot model the
# second benchmark would wait behind the first and measure about half the
# rate. Spreading the starts makes an overlap unlikely; 0 disables it.
STAGGER_ENV = "AI_SDLC_MODEL_BENCHMARK_STAGGER_SECONDS"
STAGGER_DEFAULT = "30"
STAGGER_MAX = 120
# A profile whose timeout exceeds this share of the ceiling may be inflated by
# a concurrent benchmark: measure once more and keep the faster profile.
RECHECK_FRACTION = 0.8
# The broker's remaining wait for this call (modelbroker.CallSecondsHeader).
CALL_SECONDS_HEADER = "X-AI-SDLC-Call-Seconds"
# More attempts after a transient upstream failure (issues #1006, #1550), each
# only when at least TRANSIENT_RETRY_MIN_SECONDS of the call's budget remain
# after its wait: the observed failures came 30-70 s into calls of about 250 s,
# a retry with less time rarely finishes a real turn, and failing then names
# the first cause instead of a ``deadline``.
TRANSIENT_RETRY_MIN_SECONDS = 30
# The wait before each retry of a failure without a usable Retry-After (a
# refused or reset connection, DNS, a timeout, a 502/503/504/529), each
# scaled by a random factor in 1 +/- TRANSIENT_BACKOFF_JITTER so gateways
# sharing one upstream do not return together. A connection-level outage
# fails each attempt fast; the ladder waits out one of about a minute (at
# least 50 s at the lowest jitter) instead of spending every attempt at once.
# Its length is the most retries of one call.
TRANSIENT_BACKOFF_SECONDS = (2, 5, 10, 20, 30)
TRANSIENT_BACKOFF_JITTER = 0.25
TRANSIENT_RETRIES = len(TRANSIENT_BACKOFF_SECONDS)
# The shortest wait honoured for an upstream Retry-After (a "0" included).
TRANSIENT_RETRY_PAUSE_SECONDS = 1
# Upstream HTTP statuses retried: busy or rate-limited (429; the evaluation
# simulator refuses excess concurrency at once with it), gateway errors,
# unavailable and Anthropic's "overloaded". Any other status (a refused,
# unauthorized or invalid request) is deterministic: never retried.
TRANSIENT_STATUSES = frozenset((429, 502, 503, 504, 529))
# An upstream's Retry-After on a transient status is honoured when it sends
# whole seconds (a longer one than BUSY_WAIT_MAX_SECONDS is not retried: the
# provider asked for more than a short wait). A busy upstream (429) without
# one is first retried after a random wait in BUSY_WAIT_SECONDS, then on the
# backoff ladder. Every wait is spent from the call's budget.
BUSY_STATUS = 429
BUSY_WAIT_MAX_SECONDS = 30
BUSY_WAIT_SECONDS = (2, 5)


def log_call(outcome, started, seconds, reason=None, prompt=None, completion=None, estimated=None, recounted=0,
             degenerate_retries=0, withheld=0, rewrite_retries=0, rewrite_passed=0, copy_retries=0, copy_passed=0,
             delete_retries=0, delete_passed=0, retried_reason=None, request_bytes=None, compacted=0, size_retries=0,
             upstream_status=None, retried_status=None, retries=0, retry_wait=None):
    """One bounded event per completion: outcome, duration, the call budget,
    token counts, how many edit_file patches had their hunk counts repaired,
    when the degenerate-output guard fired, how many retries it spent
    (``degenerateRetries``, 0 or 1), whether the rewrite guard retried a
    refused whole-file rewrite (``rewriteRetries``) or passed one through
    (``rewritePassed``), the same for a refused copy into a new file
    (``copyRetries``, ``copyPassed``) and a refused destructive edit_file
    (``deleteRetries``, ``deletePassed``), each present only as 1, and, when the installation
    narrows the tools, how many tool definitions the model did not see
    (``toolsWithheld``). A call attempted again after a transient upstream
    failure records how many retries it spent (``"retried": N``, at most
    ``TRANSIENT_RETRIES``), the seconds waited between attempts
    (``retryWaitSeconds``), the first failed attempt's bounded class
    (``retriedReason``) and, when it was an upstream HTTP status, that status
    (``retriedStatus``); a failed call answered by the upstream with an HTTP
    error records the status (``upstreamStatus``: 401, 403, 429, ...), so an
    operator can tell a refused credential from a rate limit. Never request or
    response content, tool names or paths.
    Logging never changes the response: a failed write is ignored."""
    event = {"event": "model-call", "outcome": outcome, "seconds": round(time.monotonic() - started, 1), "budgetSeconds": seconds}
    if reason is not None:
        event["reason"] = reason
    if isinstance(prompt, int) and isinstance(completion, int):
        event["promptTokens"], event["completionTokens"] = prompt, completion
        event["estimated"] = bool(estimated)
    if type(recounted) is int and 0 < recounted <= 8:
        event["editPatchesRecounted"] = recounted
    if type(degenerate_retries) is int and 0 <= degenerate_retries <= 1 and (degenerate_retries or reason == "degenerate"):
        event["degenerateRetries"] = degenerate_retries
    for key, value in (("rewriteRetries", rewrite_retries), ("rewritePassed", rewrite_passed),
                       ("copyRetries", copy_retries), ("copyPassed", copy_passed),
                       ("deleteRetries", delete_retries), ("deletePassed", delete_passed)):
        if type(value) is int and value == 1:
            event[key] = value
    if type(withheld) is int and 0 < withheld <= 64:
        event["toolsWithheld"] = withheld
    if retried_reason in TRANSIENT_CLASSES and type(retries) is int and 1 <= retries <= TRANSIENT_RETRIES:
        event["retried"], event["retriedReason"] = retries, retried_reason
        if type(retried_status) is int and 100 <= retried_status <= 599:
            event["retriedStatus"] = retried_status
    if type(retry_wait) in (int, float) and 0 < retry_wait <= 3600:
        event["retryWaitSeconds"] = round(retry_wait, 1)
    if outcome == "failed" and type(upstream_status) is int and 100 <= upstream_status <= 599:
        event["upstreamStatus"] = upstream_status
    if type(request_bytes) is int and 0 < request_bytes <= 64 * 1024 * 1024:
        event["requestBytes"] = request_bytes
    if type(compacted) is int and 0 < compacted <= 256:
        event["toolResultsCompacted"] = compacted
    if type(size_retries) is int and size_retries == 1:
        event["sizeRetried"] = 1
    try:
        print(json.dumps(event), flush=True)
    except (OSError, ValueError):
        pass


def _authorized(handler):
    token = os.environ.get("CODEX_WRAPPER_TOKEN", "")
    supplied = handler.headers.get_all("Authorization", [])
    return (len(token) >= 32 and len(supplied) == 1
            and hmac.compare_digest(supplied[0].encode(), ("Bearer " + token).encode()))


# Failure messages raised by the adapters, mapped to bounded log classes.
# Anything else is logged as "other"; no message text or content is logged.
FAILURE_CLASSES = (
    ("upstream request too large", "upstream-request-too-large"),
    ("truncated completion", "truncated"),
    ("degenerate completion", "degenerate"),
    ("completion deadline exceeded", "deadline"),
    ("upstream status", "upstream-status"),
    ("completion response exceeded bound", "oversized"),
    ("completion backend failed", "backend"),
    ("model upstream unavailable", "unavailable"),
    ("invalid", "invalid"),
)


def failure_class(error):
    text = str(error)
    for prefix, name in FAILURE_CLASSES:
        if text.startswith(prefix):
            return name
    return "other"


# The failure classes a retry may follow; only "backend" today.
TRANSIENT_CLASSES = ("backend",)


def transient(error):
    """Whether ``error`` is a transient upstream failure worth one more attempt:
    a backend failure with no HTTP status (connection refused or reset, a
    socket timeout before the deadline, a stream cut off or reporting an
    error), or with a status in ``TRANSIENT_STATUSES``. A deadline, a refused
    or invalid request or answer, a truncated, degenerate or oversized answer
    and any other status are never transient."""
    if failure_class(error) not in TRANSIENT_CLASSES:
        return False
    status = getattr(error, "upstream_status", None)
    return status is None or status in TRANSIENT_STATUSES


def backoff_seconds(retry):
    """The jittered wait before retry number ``retry`` (0 for the first) on
    the ``TRANSIENT_BACKOFF_SECONDS`` ladder."""
    base = TRANSIENT_BACKOFF_SECONDS[min(retry, len(TRANSIENT_BACKOFF_SECONDS) - 1)]
    return base * random.uniform(1 - TRANSIENT_BACKOFF_JITTER, 1 + TRANSIENT_BACKOFF_JITTER)


def retry_pause(error, retry=0):
    """Seconds to wait before retry number ``retry`` (0 for the first), or
    ``None`` for no retry: an upstream HTTP status's Retry-After in whole
    seconds (at least ``TRANSIENT_RETRY_PAUSE_SECONDS``; ``None`` above
    ``BUSY_WAIT_MAX_SECONDS``); without one, a random ``BUSY_WAIT_SECONDS``
    for a busy upstream's (429) first retry, otherwise the jittered backoff
    (``backoff_seconds``)."""
    status = getattr(error, "upstream_status", None)
    after = getattr(error, "retry_after", None)
    if status is not None and type(after) is int and 0 <= after:
        return max(TRANSIENT_RETRY_PAUSE_SECONDS, after) if after <= BUSY_WAIT_MAX_SECONDS else None
    if status == BUSY_STATUS and retry == 0:
        return random.uniform(*BUSY_WAIT_SECONDS)
    return backoff_seconds(retry)


def _retries(failures, outcome, name):
    """A guard counter (0 or 1) over every attempt of one call: the failed
    attempts before a transient retry (``failures``) and the last one."""
    values = [getattr(attempt, name, 0) for attempt in list(failures) + [outcome]]
    return max(value if type(value) is int else 0 for value in values)


def _sizes(failures, outcome):
    """The upstream body size fields of one call: the last attempt's body
    size and compaction (``outcome``, its completion or error), and a size
    retry spent by any attempt (``failures`` are the failed attempts before a
    transient retry), like the guard counters (``_retries``)."""
    return {"request_bytes": getattr(outcome, "request_bytes", None),
            "compacted": getattr(outcome, "tool_results_compacted", 0),
            "size_retries": _retries(failures, outcome, "size_retries")}


class GatewayHandler(Handler):
    def complete_request(self, request):
        profile = self.server.profile
        if profile is None:
            raise RuntimeError("model gateway not benchmarked")
        seconds = self.call_seconds(profile)
        started = time.monotonic()
        withheld = 0
        try:
            # The installation's tool allowlist (review gateway only) narrows
            # what the model is offered; the broker's own records and policy
            # are unchanged. Proposals for a withheld tool are then unknown.
            request, withheld = narrow_tools(request, self.server.tools)
        except Exception as error:
            log_call("failed", started, seconds, reason=failure_class(error), withheld=withheld)
            raise
        failures, waited, budget = [], 0.0, seconds
        try:
            while True:
                try:
                    completion = self.server.adapter.complete(request, budget)
                    break
                except Exception as error:
                    retry = self.retry_seconds(error, started, seconds, len(failures))
                    if retry is None:
                        raise
                    # A wait is spent (and recorded) even when the budget
                    # left after it no longer admits the retry.
                    budget, slept = retry
                    waited += slept
                    if budget is None:
                        raise
                    # The same logical call: one broker request, one response
                    # and one event; a failed attempt's partial answer is
                    # discarded.
                    failures.append(error)
        except Exception as error:
            log_call("failed", started, seconds, reason=failure_class(error),
                     degenerate_retries=_retries(failures, error, "degenerate_retries"), withheld=withheld,
                     rewrite_retries=_retries(failures, error, "rewrite_retries"),
                     copy_retries=_retries(failures, error, "copy_retries"),
                     delete_retries=_retries(failures, error, "delete_retries"),
                     upstream_status=getattr(error, "upstream_status", None),
                     **self._retried(failures, waited), **_sizes(failures, error))
            raise
        log_call("ok", started, seconds, prompt=completion.prompt_tokens, completion=completion.completion_tokens, estimated=completion.estimated,
                 recounted=getattr(completion, "edit_patches_recounted", 0),
                 degenerate_retries=_retries(failures, completion, "degenerate_retries"), withheld=withheld,
                 rewrite_retries=_retries(failures, completion, "rewrite_retries"),
                 rewrite_passed=getattr(completion, "rewrite_passed", 0),
                 copy_retries=_retries(failures, completion, "copy_retries"),
                 copy_passed=getattr(completion, "copy_passed", 0),
                 delete_retries=_retries(failures, completion, "delete_retries"),
                 delete_passed=getattr(completion, "delete_passed", 0),
                 **self._retried(failures, waited), **_sizes(failures, completion))
        return completion.message

    @staticmethod
    def _retried(failures, waited):
        """The transient retry fields of one call's event: how many retries,
        the seconds waited between attempts (also a last wait whose retry the
        remaining budget then refused), and the first failed attempt's class
        and upstream status."""
        if not failures:
            return {"retry_wait": waited} if waited > 0 else {}
        return {"retries": len(failures), "retry_wait": waited, "retried_reason": failure_class(failures[0]),
                "retried_status": getattr(failures[0], "upstream_status", None)}

    def retry_seconds(self, error, started, seconds, retry=0):
        """``(budget, waited)`` for retry number ``retry`` (0 for the first)
        of a transient failure, after waiting ``retry_pause`` seconds
        (``waited`` is the time the wait really took);
        the budget ends at the call's original deadline, and is ``None`` when
        less than ``TRANSIENT_RETRY_MIN_SECONDS`` is left after the wait (the
        wait was still spent). ``None`` without waiting when it is not
        retried: ``TRANSIENT_RETRIES`` already spent, a failure that is not
        transient, an adapter that does not keep to the seconds it is given
        (the agent CLI runs on its own timeout), a Retry-After longer than a
        short wait, or too little budget for the wait and the minimum."""
        if retry >= TRANSIENT_RETRIES or not transient(error) or not getattr(self.server.adapter, "honors_deadline", False):
            return None
        deadline = started + seconds
        pause = retry_pause(error, retry)
        if pause is None or deadline - time.monotonic() < TRANSIENT_RETRY_MIN_SECONDS + pause:
            return None
        slept = time.monotonic()
        time.sleep(pause)
        woke = time.monotonic()
        remaining = deadline - woke
        return (remaining if remaining >= TRANSIENT_RETRY_MIN_SECONDS else None), max(0.0, woke - slept)

    def call_seconds(self, profile):
        """The benchmarked timeout admits the model; each real call may run up
        to the installation's ceiling, because real calls have a latency tail
        the startup probes do not show, but never longer than the broker that
        sent it will wait (its call-seconds header). Without that header (an
        older broker) the benchmarked timeout applies, as before."""
        values = self.headers.get_all(CALL_SECONDS_HEADER) or []
        if len(values) == 1 and values[0].isascii() and values[0].isdigit() and 1 <= int(values[0]) <= 600:
            return min(int(values[0]), self.server.adapter.seconds)
        return profile["timeoutSeconds"]

    def do_GET(self):
        self.read_deadline.cancel()
        if self.path not in ("/readyz", "/v1/gateway/profile"):
            super().do_GET()
            return
        if not _authorized(self):
            self.reply(401, {"ready": False})
            return
        profile = self.server.profile
        if profile is None:
            self.reply(503, {"ready": False})
        elif self.path == "/readyz":
            self.reply(200, {"ready": True})
        else:
            self.reply(200, {"timeoutSeconds": profile["timeoutSeconds"]})

    def do_POST(self):
        # Authenticate before revealing benchmark state or taking the slot.
        if not _authorized(self):
            self.reply(401, {"error": {"message": "authentication required"}})
            return
        if self.server.profile is None:
            self.reply(503, {"error": {"message": "model gateway benchmarking"}})
            return
        if not self.server.model_slot.acquire(blocking=False):
            self.reply(429, {"error": {"message": "completion gateway busy"}})
            return
        try:
            super().do_POST()
        finally:
            self.server.model_slot.release()


class GatewayServer(ThreadingMixIn, HTTPServer):
    daemon_threads = True

    def __init__(self, address, handler, adapter, tools=None):
        self.adapter = adapter
        self.tools = tools
        self.profile = None
        # The last startup benchmark failure, for the termination message.
        self.benchmark_failure = None
        self.model_slot = threading.BoundedSemaphore(1)
        super().__init__(address, handler)


def envelope(environ=os.environ):
    values = []
    for key, default, low, high in (("AI_SDLC_MODEL_BENCHMARK_PROMPT_TOKENS", "16384", 256, 262144),
                                    ("AI_SDLC_MODEL_BENCHMARK_COMPLETION_TOKENS", "4096", 64, 32768)):
        raw = environ.get(key, default)
        if not raw.isdigit() or not low <= int(raw) <= high:
            raise RuntimeError("model benchmark envelope invalid")
        values.append(int(raw))
    return values


def stagger_seconds(environ=os.environ):
    """The upper bound of the random delay before the first benchmark attempt."""
    raw = environ.get(STAGGER_ENV, STAGGER_DEFAULT)
    if not raw.isascii() or not raw.isdigit() or not 0 <= int(raw) <= STAGGER_MAX:
        raise RuntimeError("model benchmark stagger invalid")
    return int(raw)


def _pause(pause):
    time.sleep(random.uniform(*pause) if isinstance(pause, (tuple, list)) else pause)


def _recheck(server, profile, prompt_tokens, completion_tokens, pause):
    """One more measurement when the profile is close to the ceiling; the faster
    profile wins. A failed recheck keeps the first profile."""
    if profile["timeoutSeconds"] <= RECHECK_FRACTION * server.adapter.seconds:
        return profile
    print(json.dumps({"event": "model-benchmark-recheck", "timeoutSeconds": profile["timeoutSeconds"]}), flush=True)
    _pause(pause)
    try:
        second = benchmark(server.adapter, server.adapter.seconds, prompt_tokens, completion_tokens)
    except BenchmarkFailed as failure:
        print(json.dumps({"event": "model-benchmark-recheck-failed", "reason": str(failure)}), flush=True)
        return profile
    return second if second["timeoutSeconds"] < profile["timeoutSeconds"] else profile


def run_benchmark(server, prompt_tokens, completion_tokens, attempts=ATTEMPTS, pause=RETRY_SECONDS, stagger=0):
    """Benchmarks with a bounded number of attempts (a model may still be
    loading). Returns the profile, or None after the last failure.

    ``stagger`` bounds a random delay before the first attempt, so gateways
    sharing one upstream rarely measure each other's load. A first profile
    near the ceiling is measured once more (``_recheck``)."""
    if stagger > 0:
        time.sleep(random.uniform(0, stagger))
    for attempt in range(attempts):
        try:
            profile = benchmark(server.adapter, server.adapter.seconds, prompt_tokens, completion_tokens)
        except BenchmarkFailed as failure:
            server.benchmark_failure = failure
            event = {"event": "model-benchmark-failed", "attempt": attempt + 1, "reason": str(failure)}
            if failure.upstream:
                event["upstream"] = failure.upstream
            print(json.dumps(event), flush=True)
            if attempt + 1 < attempts:
                # Randomized backoff: gateways sharing one upstream start
                # together and would otherwise measure each other's load.
                _pause(pause)
            continue
        profile = _recheck(server, profile, prompt_tokens, completion_tokens, pause)
        print(json.dumps({"event": "model-benchmark", "profile": profile}), flush=True)
        server.profile = profile
        return profile
    return None


# Where Kubernetes reads a container's termination message (the default
# terminationMessagePath); the chart also sets FallbackToLogsOnError.
TERMINATION_LOG = "/dev/termination-log"
UNAVAILABLE_REASON = "model-upstream-unavailable"
BENCHMARK_REASON = "model-benchmark-failed"


def termination_message(failure, attempts=ATTEMPTS):
    """One bounded line naming why the gateway never became ready (issue
    #1103), shown by ``kubectl describe pod`` and the installer's rollout
    failure report: ``model-upstream-unavailable`` when the model could not
    be called (with the upstream's failure class), otherwise
    ``model-benchmark-failed`` with the benchmark's reason. Never request or
    response content, credentials or headers."""
    if failure is None:
        return BENCHMARK_REASON + ": the startup benchmark did not complete"
    reason = UNAVAILABLE_REASON if str(failure) == "model unavailable" else BENCHMARK_REASON
    detail = str(failure) + (" (" + failure.upstream + ")" if getattr(failure, "upstream", None) else "")
    return (reason + ": " + detail + " after %d startup benchmark attempts" % attempts)[:512]


def write_termination(message, path=TERMINATION_LOG):
    try:
        with open(path, "w") as log:
            log.write(message)
    except OSError:
        pass  # outside Kubernetes: the events on standard output remain


def main():
    if len(os.environ.get("CODEX_WRAPPER_TOKEN", "")) < 32:
        raise RuntimeError("model client identity unavailable")
    try:
        adapter = adapter_from_environ()
    except RuntimeError as error:
        # Every configuration refusal is a fixed text (never a value), such
        # as "model upstream CA bundle unavailable": name it in the
        # termination message instead of the generic startup failure.
        message = str(error)[:512]
        print(json.dumps({"event": "model-gateway-exit", "reason": "model-gateway-configuration",
                          "message": message}), flush=True)
        write_termination(message)
        raise
    tools = tool_allowlist()
    prompt_tokens, completion_tokens = envelope()
    stagger = stagger_seconds()
    if tools is not None:
        print(json.dumps({"event": "model-gateway-tools", "allowed": sorted(tools)}), flush=True)
    server = GatewayServer(("127.0.0.1", 8787), GatewayHandler, adapter, tools)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    if run_benchmark(server, prompt_tokens, completion_tokens, stagger=stagger) is None:
        # Never ready with an unmeasured model; the restart is the signal,
        # and the termination message names the reason.
        message = termination_message(server.benchmark_failure)
        print(json.dumps({"event": "model-gateway-exit", "reason": message.split(":", 1)[0], "message": message}),
              flush=True)
        write_termination(message)
        server.shutdown()
        sys.exit(1)
    threading.Event().wait()


if __name__ == "__main__":
    try:
        main()
    except SystemExit:
        raise
    except Exception:
        raise SystemExit("model gateway startup failed") from None
