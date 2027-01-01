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
or 529) is attempted again inside the same call while its retry window lasts
(issue #1634: ``AI_SDLC_MODEL_RETRY_WINDOW_SECONDS``, default 60 s of waiting
per call, the chart's ``modelGateway.retryWindowSeconds``), after a jittered,
roughly doubling backoff (``TRANSIENT_BACKOFF_SECONDS``) that an upstream
``Retry-After`` only lengthens (a lower bound), only while at least
``TRANSIENT_RETRY_MIN_SECONDS`` of the call's budget remain after the wait and
the adapter keeps to the deadline it is given (issue #1550: a 40 s outage of
the model bridge used to spend the one immediate retry in about 2 s; issue
#1634: a token-paced provider's 1-3 s Retry-After spent a fixed five retries
in about 5 s). On every gateway call (generation and review alike), one
last-chance retry may run with less than that minimum but
at least ``TRANSIENT_RETRY_LAST_CHANCE_SECONDS`` left (issue #1650: a provider
that stalled about 135 s and then answered 502 left an independent review
call about 20 s); when it fails on its own deadline the call fails with the
provider's failure before it, and any other failure of it is reported as
itself. Every retry ends at the original deadline. It is the same
logical call: the broker still sees one request and one response, a failed
attempt's partial answer is discarded, and each attempt keeps the adapter's
own response bounds. The call's one event records it (``"retried": N``,
``"retriedReason"``, ``"retriedStatus"``, ``"retryWaitSeconds"``). A call that
still fails with an upstream 429 once its window or budget is spent is
answered with HTTP 502 and ``X-AI-SDLC-Model-Failure: upstream-rate-limited``,
so the broker names the stop ``model-provider-rate-limited`` instead of a
generic provider failure. An answer the upstream cut at its token limit
(``finish_reason: length``, a truncation; issue #1846) is never retried here,
because the same request would be cut again: it is answered with HTTP 502 and
``X-AI-SDLC-Model-Failure: answer-truncated``, so the broker can hand the
engine a bounded recoverable turn instead of stopping the generation.

A call the upstream is pacing (issue #1816: it answered 429) is not bounded
by that window: it is retried, on the same jittered ladder with the upstream's
``Retry-After`` as a lower bound (an ``x-ratelimit-reset`` hint only lengthens
the planned wait, clamped like it), while the call's own budget holds the wait and the response margin.
A 502 or other HTTP failure that follows the pacing is retried the same way;
one without prior pacing, and any connection-level failure, keeps the window.
A paced call that runs out of budget is answered like a final 429, and its
event names the stop (``"retryStop": "budget-exhausted-while-paced"``; the
other names are in ``upstream_policy.RETRY_STOPS``). A caller that disconnects
ends the wait at once and no further attempt is made.

Paced 429 waits share the call's deadline with the answer (issue #1849). A
paced call whose last attempt runs into the deadline because of its paced
waits (``upstream_policy.paced_deadline_caused``: material waits, and the
gateway's slowest recent answer, ``upstream_policy.AnswerLatency``, did not
fit the attempt's budget but would have with the waits given back) is
answered like a final 429 too; its event keeps ``reason: deadline`` and names
``"retryStop": "deadline-after-pacing"``. A deadline on a budget longer than
every recent answer (a hung model), or before any history, stays a deadline.
No retry is ever refused for this. Every forwarded call's event, ``ok``,
``failed`` or ``abandoned``, carries the retry fields when the call retried
or waited; an abandoned call counts the retry it was waiting for.

The review gateway (issue #1857: the chart renders ``AI_SDLC_MODEL_STALL_CAP``
as ``derived`` only there) caps how long one streamed attempt may go without
response headers (``upstream_policy.stall_cap``, derived from the benchmark
profile and the request's size, at least 45 s). An attempt past it is
abandoned and retried inside the same call, once per call, and only when that
retry is certain to be admitted with a full budget
(``upstream_policy.stall_admitted``); a long answer that is streaming is
never cut. The cap applies only once every answer of the upstream so far, at
least three, was an SSE stream (``Adapter.streams_reliably``). The event
counts the abandoned attempt in ``retried`` (``retriedReason: stall`` when it
was the first) and names it (``"stalled": 1``, ``stallCapSeconds``).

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

Every completion request has exactly one ``model-call`` event (issue #1747):
a request answered without forwarding it is ``refused`` (unauthenticated,
still benchmarking, busy, malformed, or refused by the tool allowlist; a
reason from ``REFUSAL_REASONS``) and its answer carries
``X-AI-SDLC-Model-Failure: gateway-refused``, so the broker never names the
model provider for it; a forwarded call whose caller disconnects is
``abandoned`` as soon as the gateway sees it leave, and the upstream's later
answer logs nothing more.
"""
import hmac
import json
import os
import random
import select
import socket
import sys
import threading
import time
from http.server import HTTPServer
from socketserver import ThreadingMixIn

from codexcli_openai_wrapper import REFUSAL_REASONS, Handler, narrow_tools, tool_allowlist
from model_adapters import adapter_from_environ
from model_benchmark import BenchmarkFailed, benchmark
from upstream_policy import (BUSY_STATUS, BUSY_WAIT_SECONDS, COMPLETION_STATUSES, FAILURE_CLASSES,  # noqa: F401
                             TRANSIENT_BACKOFF_JITTER, TRANSIENT_BACKOFF_SECONDS, TRANSIENT_CLASSES,
                             TRANSIENT_RETRIES, TRANSIENT_RETRY_LAST_CHANCE_SECONDS,
                             TRANSIENT_RETRY_MIN_SECONDS, TRANSIENT_RETRY_PAUSE_SECONDS,
                             TRANSIENT_RETRY_WINDOW_SECONDS, TRANSIENT_STATUSES, RESET_HINT_MAX_SECONDS,
                             PACED_STOPS, RETRY_AFTER_TOO_LONG, RETRY_STOPS, STOP_BUDGET,
                             STOP_BUDGET_PACED, STOP_CANCELLED, STOP_DEADLINE_PACED, STOP_RETRY_CAP, STOP_WINDOW,
                             AnswerLatency, Attempts, backoff_seconds, call_with_retries,
                             failure_class, retry_pause, retry_window, stall_cap, transient, wait_for_retry)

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
# The calling profile's per-call window in seconds (its callSeconds: the
# executor profile's for the worker gateway, the reviewer profile's for the
# review gateway), rendered by the chart (issue #1650). Optional and only
# reported: each call's budget is still the broker's header, which the
# window bounds. The startup benchmark event names the per-call timeout
# actually enforced (``enforcedSeconds``: the ceiling, cut to this window)
# beside the benchmark's derived admission timeout (``timeoutSeconds``).
CALL_WINDOW_ENV = "AI_SDLC_MODEL_CALL_WINDOW_SECONDS"
# Whether this gateway caps stalled attempts (issue #1857): "derived" (the
# chart renders it only on the independent review gateway) or unset. Not a
# setting: the cap itself is always derived (``upstream_policy.stall_cap``).
STALL_CAP_ENV = "AI_SDLC_MODEL_STALL_CAP"
STALL_CAP_DERIVED = "derived"
# The header that names why a failed call failed, for the broker
# (modelbroker.ModelFailureHeader): RATE_LIMITED_FAILURE or
# ANSWER_TRUNCATED_FAILURE on a forwarded call's 502, REFUSED_FAILURE below.
MODEL_FAILURE_HEADER = "X-AI-SDLC-Model-Failure"
RATE_LIMITED_FAILURE = "upstream-rate-limited"
# The header value of a forwarded call whose answer the upstream cut at its
# token limit (issue #1846; modelbroker.AnswerTruncatedFailure).
ANSWER_TRUNCATED_FAILURE = "answer-truncated"
# The header value of a call the gateway refused before forwarding it to the
# upstream (issue #1747): any status, so the broker never names the model
# provider for a call the provider never saw.
REFUSED_FAILURE = "gateway-refused"
# How often a forwarded call checks that its caller is still connected
# (watch_caller); a caller that left is logged as abandoned within this.
ABANDON_POLL_SECONDS = 0.25
# The name of a forwarded call's caller watch thread (watch_caller).
WATCH_THREAD = "model-call-caller-watch"
# The transient retry policy (issues #1006, #1550, #1604, #1634) lives in
# upstream_policy, shared with the startup benchmark and the installer's
# probe; its names stay importable from here.


def log_call(outcome, started, seconds, reason=None, prompt=None, completion=None, estimated=None, recounted=0,
             degenerate_retries=0, withheld=0, rewrite_retries=0, rewrite_passed=0, copy_retries=0, copy_passed=0,
             delete_retries=0, delete_passed=0, retried_reason=None, request_bytes=None, compacted=0, size_retries=0,
             upstream_status=None, retried_status=None, retries=0, retry_wait=None, retry_stop=None, stalled=0,
             stall_cap_seconds=None):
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
    operator can tell a refused credential from a rate limit, and a failed
    call whose answer was accepted and then failed (empty, cut off or outside
    the contract) records that answer's status (200 or 202); a successful
    call records the status that answered it (``upstreamStatus``: 200 or
    202, issue #1829), so a provider answering 202 stays visible. A transient
    failure that was not retried names why (``retryStop``, one of
    ``RETRY_STOPS``; issue #1816). An attempt abandoned by the stall cap
    (issue #1857) is one of the retries, and the event names it
    (``"stalled": 1`` and the cap, ``stallCapSeconds``). Never request or
    response content, tool names or paths.
    The outcome is ``ok``, ``failed`` (the upstream call failed or a bound
    refused its answer), ``refused`` (the gateway refused the request before
    forwarding it, by one of ``REFUSAL_REASONS``; issue #1747) or
    ``abandoned`` (the caller disconnected while the call was forwarded; the
    seconds are those until the gateway saw it leave). ``budgetSeconds`` is
    absent when no budget was derived (a refusal before one could be).
    Logging never changes the response: a failed write is ignored."""
    event = {"event": "model-call", "outcome": outcome, "seconds": round(time.monotonic() - started, 1)}
    if type(seconds) is int:
        event["budgetSeconds"] = seconds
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
    if type(stalled) is int and stalled == 1 and type(stall_cap_seconds) is int and 1 <= stall_cap_seconds <= 3600:
        event["stalled"], event["stallCapSeconds"] = stalled, stall_cap_seconds
    if type(retry_wait) in (int, float) and 0 < retry_wait <= 3600:
        event["retryWaitSeconds"] = round(retry_wait, 1)
    if outcome == "failed" and retry_stop in RETRY_STOPS:
        event["retryStop"] = retry_stop
    if outcome == "failed" and type(upstream_status) is int and 100 <= upstream_status <= 599:
        event["upstreamStatus"] = upstream_status
    elif outcome == "ok" and type(upstream_status) is int and upstream_status in COMPLETION_STATUSES:
        event["upstreamStatus"] = upstream_status
    if type(request_bytes) is int and 0 < request_bytes <= 64 * 1024 * 1024:
        event["requestBytes"] = request_bytes
    if type(compacted) is int and 0 < compacted <= 256:
        event["toolResultsCompacted"] = compacted
    if type(size_retries) is int and size_retries == 1:
        event["sizeRetried"] = 1
    # One write per event line: events are logged from several threads (a
    # refusal outside the model slot, an abandoned call's watcher), and
    # print() writes the line and its newline separately.
    try:
        sys.stdout.write(json.dumps(event) + "\n")
        sys.stdout.flush()
    except (OSError, ValueError):
        pass


def _authorized(handler):
    token = os.environ.get("CODEX_WRAPPER_TOKEN", "")
    supplied = handler.headers.get_all("Authorization", [])
    return (len(token) >= 32 and len(supplied) == 1
            and hmac.compare_digest(supplied[0].encode(), ("Bearer " + token).encode()))


def _retries(failures, outcome, name):
    """A guard counter (0 or 1) over every attempt of one call: the failed
    attempts before a transient retry (``failures``) and the last one."""
    values = [getattr(attempt, name, 0) for attempt in list(failures) + [outcome]]
    return max(value if type(value) is int else 0 for value in values)


def _status(error):
    """The upstream status a failed call's event names: the HTTP error that
    refused it (``upstream_status``), else the accepted status (200 or 202)
    of an answer that failed after it was received (``answered_status``,
    which the retry policy never reads; audit of #1830)."""
    status = getattr(error, "upstream_status", None)
    return status if status is not None else getattr(error, "answered_status", None)


def _sizes(failures, outcome):
    """The upstream body size fields of one call: the last attempt's body
    size and compaction (``outcome``, its completion or error), and a size
    retry spent by any attempt (``failures`` are the failed attempts before a
    transient retry), like the guard counters (``_retries``)."""
    return {"request_bytes": getattr(outcome, "request_bytes", None),
            "compacted": getattr(outcome, "tool_results_compacted", 0),
            "size_retries": _retries(failures, outcome, "size_retries")}


class UpstreamRateLimited(RuntimeError):
    """A call that still failed with an upstream HTTP 429 once its retry
    window or budget was spent: the provider rate-limited it. Answered with
    HTTP 502 and the ``MODEL_FAILURE_HEADER``, never with upstream text."""
    upstream_status = BUSY_STATUS

    def __init__(self):
        super().__init__("completion backend failed: upstream rate limited")


class AnswerTruncated(RuntimeError):
    """A forwarded call whose answer the upstream cut at its token limit (the
    ``truncated`` failure class, issue #1846). Never retried: the same request
    would be cut again. Answered with HTTP 502 and the
    ``MODEL_FAILURE_HEADER`` (``ANSWER_TRUNCATED_FAILURE``), never with
    upstream text; the partial answer is discarded."""

    def __init__(self):
        super().__init__("completion backend failed: answer truncated")


def rate_limited(error):
    """Whether a failed call's last attempt was refused by the upstream with
    HTTP 429 (a transient backend failure the retry window did not outlast)."""
    return failure_class(error) in TRANSIENT_CLASSES and getattr(error, "upstream_status", None) == BUSY_STATUS


class CallEvent:
    """The one ``model-call`` event of a forwarded call: whichever of the
    call's end (ok or failed) and its caller's disconnect (abandoned) comes
    first is logged, and the other is dropped."""

    def __init__(self):
        self._lock = threading.Lock()
        self._done = False

    def emit(self, write):
        with self._lock:
            if self._done:
                return False
            self._done = True
        write()
        return True


def caller_left(connection):
    """Whether the caller of a forwarded call has closed or reset its
    connection: the socket reads end-of-file or fails. Bytes waiting are not
    a disconnect, and leave the question open (``None``); so does a socket
    with nothing to read (``False``). Readiness is polled with ``poll``,
    which has no descriptor limit (``select`` refuses descriptors from 1024
    on, which must never read as a disconnect).

    End-of-file is also what a caller that only half-closes its side reads
    as. The broker's HTTP client never half-closes: it closes the connection
    when it gives up on a call. A half-closing caller would still get its
    answer, but the call is logged ``abandoned`` (without its token counts),
    never twice."""
    try:
        poller = select.poll()
        poller.register(connection, select.POLLIN | select.POLLPRI)
        ready = poller.poll(0)
    except (OSError, ValueError):
        # A socket that is already closed or failed.
        return True
    if not ready:
        return False
    if ready[0][1] & (select.POLLERR | select.POLLNVAL):
        return True
    try:
        data = connection.recv(1, socket.MSG_PEEK | socket.MSG_DONTWAIT)
    except (BlockingIOError, InterruptedError, TimeoutError):
        return False
    except OSError:
        return True
    return True if data == b"" else None


def watch_caller(connection, abandoned, poll=ABANDON_POLL_SECONDS):
    """Calls ``abandoned`` once if the caller disconnects before the returned
    event is set (the call ended). The broker closes its connection when it
    gives up on a call (its deadline or a cancellation). The gateway's
    ``abandoned`` logs the call's event at once, so a stop the broker names is
    backed by one, and then ends any wait between attempts so that no further
    attempt is sent (issue #1816); an attempt already in flight still runs to
    its own budget, which the broker's call-seconds header bounds. Watching ends at the first bytes the caller sends
    after its request, which this protocol never has."""
    finished = threading.Event()

    def run():
        while not finished.wait(poll):
            left = caller_left(connection)
            if left is None:
                return
            if left:
                if not finished.is_set():
                    abandoned()
                return

    threading.Thread(target=run, name=WATCH_THREAD, daemon=True).start()
    return finished


class GatewayHandler(Handler):
    def refused(self, reason):
        """Logs a request refused before forwarding (``outcome: refused``)
        and names the refusal to the broker (``REFUSED_FAILURE``), so it never
        reads as a model provider failure (issue #1747)."""
        log_call("refused", getattr(self, "request_started", time.monotonic()), self.budget_hint(),
                 reason=reason if reason in REFUSAL_REASONS else "gateway-error")
        return {MODEL_FAILURE_HEADER: REFUSED_FAILURE}

    def budget_hint(self):
        """The broker's call-seconds header as the refused call's budget,
        when it is well formed; None otherwise. Only reported."""
        headers = getattr(self, "headers", None)
        values = (headers.get_all(CALL_SECONDS_HEADER) if headers is not None else None) or []
        if len(values) == 1 and values[0].isascii() and values[0].isdigit() and 1 <= int(values[0]) <= 600:
            return int(values[0])
        return None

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
            # A request it refuses is never forwarded (do_POST logs it).
            request, withheld = narrow_tools(request, self.server.tools)
        except Exception as error:
            error.refusal = "tool-allowlist"
            raise
        self.forwarded = True
        event = CallEvent()
        # Set when the caller leaves: a wait between attempts ends at once and
        # no further attempt is made (issue #1816).
        cancelled = threading.Event()
        # The call's live retry state: every event of the call, also one
        # logged while a wait runs (abandoned), reads its retry fields here
        # (issue #1849).
        progress = Attempts()
        # The review gateway's stall cap (issue #1857), or None.
        cap = self.stall_cap(profile, request)
        adapter = self.server.adapter
        if cap is None:
            call = lambda budget: adapter.complete(request, budget)  # noqa: E731
        else:
            call = lambda budget, stall: adapter.complete(request, budget, stall=stall)  # noqa: E731

        def abandoned():
            # Log first, then wake the wait: the woken handler's own
            # ``failed`` event is then always the one dropped.
            event.emit(lambda: log_call("abandoned", started, seconds, reason="caller-disconnected", withheld=withheld,
                                        **self._retried(*progress.snapshot(time.monotonic()))))
            cancelled.set()
        finished = watch_caller(self.connection, abandoned)
        try:
            try:
                # The same logical call: one broker request, one response and
                # one event; a failed attempt's partial answer is discarded.
                completion, attempts = call_with_retries(
                    call, seconds, getattr(adapter, "honors_deadline", False), started=started,
                    window=self.server.retry_window, last_chance=TRANSIENT_RETRY_LAST_CHANCE_SECONDS,
                    paced=True, cancelled=cancelled, sleep=self.server.retry_sleep, attempts=progress,
                    recent_max=self.server.answers.recent_max(), stall_cap=cap)
                failures, waited = attempts.failures, attempts.waited
            except Exception as error:
                # The call's own Attempts, whatever the error carries (an
                # error that refuses attributes still reports its retries).
                failures, waited, stop = list(progress.failures), progress.waited, progress.stop
                event.emit(lambda: log_call("failed", started, seconds, reason=failure_class(error),
                                            degenerate_retries=_retries(failures, error, "degenerate_retries"), withheld=withheld,
                                            rewrite_retries=_retries(failures, error, "rewrite_retries"),
                                            copy_retries=_retries(failures, error, "copy_retries"),
                                            delete_retries=_retries(failures, error, "delete_retries"),
                                            upstream_status=_status(error), retry_stop=stop,
                                            **self._retried(failures, waited, error), **_sizes(failures, error)))
                # A final 429, a paced call whose budget ran out (whatever
                # HTTP failure came last) or a deadline its paced waits
                # caused (issue #1849) is the provider's rate limit.
                if rate_limited(error) or stop in PACED_STOPS:
                    raise UpstreamRateLimited() from error
                # A cut answer is named for the broker (issue #1846); its
                # event above still reads failed/truncated.
                if failure_class(error) == "truncated":
                    raise AnswerTruncated() from error
                raise
            logged = event.emit(lambda: log_call("ok", started, seconds, prompt=completion.prompt_tokens, completion=completion.completion_tokens,
                                                 estimated=completion.estimated,
                                                 recounted=getattr(completion, "edit_patches_recounted", 0),
                                                 degenerate_retries=_retries(failures, completion, "degenerate_retries"), withheld=withheld,
                                                 rewrite_retries=_retries(failures, completion, "rewrite_retries"),
                                                 rewrite_passed=getattr(completion, "rewrite_passed", 0),
                                                 copy_retries=_retries(failures, completion, "copy_retries"),
                                                 copy_passed=getattr(completion, "copy_passed", 0),
                                                 delete_retries=_retries(failures, completion, "delete_retries"),
                                                 delete_passed=getattr(completion, "delete_passed", 0),
                                                 upstream_status=getattr(completion, "upstream_status", None),
                                                 **self._retried(failures, waited), **_sizes(failures, completion)))
            # Only the answering attempt of a successful call is an answer
            # latency (issue #1849): never a wait, a failed attempt or a
            # call already logged abandoned (its caller left).
            if logged:
                self.server.answers.record(attempts.seconds)
            return completion.message
        finally:
            finished.set()

    def stall_cap(self, profile, request):
        """The stall cap in seconds for this call (issue #1857), or None:
        only on a gateway with ``STALL_CAP_ENV`` set, an adapter that keeps
        to its deadline and whose upstream streams reliably
        (``streams_reliably``), and a profile ``upstream_policy.stall_cap``
        can derive it from."""
        adapter = self.server.adapter
        if (not self.server.stall_cap or not getattr(adapter, "honors_deadline", False)
                or getattr(adapter, "streams_reliably", False) is not True):
            return None
        try:
            size = len(json.dumps(request, separators=(",", ":"), ensure_ascii=False).encode("utf-8", "surrogatepass"))
        except (TypeError, ValueError):
            return None
        return stall_cap(profile, size)

    @staticmethod
    def _retried(failures, waited, last=None):
        """The transient retry fields of one call's event: how many retries,
        the seconds waited between attempts (also a last wait whose retry the
        remaining budget then refused), the first failed attempt's class
        and upstream status, and an attempt the stall cap abandoned (issue
        #1857) with its cap, among ``failures`` or as the call's ``last``
        error (a stall whose retry was refused)."""
        # The call's last error may be one of ``failures`` itself (the
        # #1650 last-chance rule raises the failure before it): counted once.
        extra = [last] if last is not None and not any(last is failure for failure in failures) else []
        stalls = [failure for failure in list(failures) + extra if failure_class(failure) == "stall"]
        if not failures:
            fields = {"retry_wait": waited} if waited > 0 else {}
        else:
            fields = {"retries": len(failures), "retry_wait": waited, "retried_reason": failure_class(failures[0]),
                      "retried_status": getattr(failures[0], "upstream_status", None)}
        if stalls:
            fields["stalled"], fields["stall_cap_seconds"] = len(stalls), getattr(stalls[0], "stall_seconds", None)
        return fields

    def retry_seconds(self, error, started, seconds, retry=0):
        """``upstream_policy.wait_for_retry`` for this gateway's adapter, its
        retry window and a call that started at ``started`` with ``seconds``
        of budget."""
        return wait_for_retry(error, retry, started + seconds,
                              getattr(self.server.adapter, "honors_deadline", False), window=self.server.retry_window)

    def failure_headers(self, error):
        """The broker's failure header for a forwarded call that still failed
        with an upstream 429 (``UpstreamRateLimited``) or whose answer was cut
        at its token limit (``AnswerTruncated``); none otherwise."""
        if isinstance(error, UpstreamRateLimited):
            return {MODEL_FAILURE_HEADER: RATE_LIMITED_FAILURE}
        if isinstance(error, AnswerTruncated):
            return {MODEL_FAILURE_HEADER: ANSWER_TRUNCATED_FAILURE}
        return {}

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
        self.forwarded = False
        # Authenticate before revealing benchmark state or taking the slot.
        # Each refusal here is logged and named (refused).
        if not _authorized(self):
            self.reply(401, {"error": {"message": "authentication required"}}, self.refused("unauthorized"))
            return
        if self.server.profile is None:
            self.reply(503, {"error": {"message": "model gateway benchmarking"}}, self.refused("benchmarking"))
            return
        if not self.server.model_slot.acquire(blocking=False):
            self.reply(429, {"error": {"message": "completion gateway busy"}}, self.refused("busy"))
            return
        try:
            super().do_POST()
        finally:
            self.server.model_slot.release()


class GatewayServer(ThreadingMixIn, HTTPServer):
    daemon_threads = True

    def __init__(self, address, handler, adapter, tools=None, retry_window=TRANSIENT_RETRY_WINDOW_SECONDS,
                 call_window=None, stall_cap=False):
        self.adapter = adapter
        # Whether calls of this gateway get a stall cap (STALL_CAP_ENV).
        self.stall_cap = stall_cap
        self.tools = tools
        # The calling profile's per-call window (CALL_WINDOW_ENV), or None.
        self.call_window = call_window
        # The installation's retry window (upstream_policy.retry_window).
        self.retry_window = retry_window
        # The wait between attempts of a forwarded call: None waits on the
        # call's cancellation event (issue #1816); tests inject a sleeper.
        self.retry_sleep = None
        # The recent answer latencies of this gateway's successful calls
        # (issue #1849), the evidence for naming a deadline after pacing.
        self.answers = AnswerLatency()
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


def call_window(environ=os.environ):
    """The calling profile's per-call window in whole seconds
    (``CALL_WINDOW_ENV``, 1 to 600), or None when unset or empty. Any other
    value is refused with a fixed text, never the value."""
    raw = environ.get(CALL_WINDOW_ENV, "")
    if raw == "":
        return None
    if not raw.isascii() or not raw.isdigit() or len(raw) > 3 or raw[0] == "0" or int(raw) > 600:
        raise RuntimeError("model call window invalid")
    return int(raw)


def enforced_seconds(server):
    """The longest any call of this gateway may run (issue #1650): the
    adapter's ceiling, cut to the calling profile's window when the chart
    names it. The broker's per-call header bounds each call further by what
    is left of that window when the call reaches the gateway, which the
    call's event reports (``budgetSeconds``)."""
    ceiling = server.adapter.seconds
    return ceiling if server.call_window is None else min(ceiling, server.call_window)


def stall_cap_enabled(environ=os.environ):
    """Whether ``STALL_CAP_ENV`` turns the stall cap on (issue #1857):
    ``derived`` on, unset or empty off. Any other value is refused with a
    fixed text, never the value."""
    raw = environ.get(STALL_CAP_ENV, "")
    if raw == "":
        return False
    if raw != STALL_CAP_DERIVED:
        raise RuntimeError("model stall cap invalid")
    return True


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
            if getattr(failure, "retries", 0):
                event["transientRetries"] = failure.retries
            print(json.dumps(event), flush=True)
            if attempt + 1 < attempts:
                # Randomized backoff: gateways sharing one upstream start
                # together and would otherwise measure each other's load.
                _pause(pause)
            continue
        profile = _recheck(server, profile, prompt_tokens, completion_tokens, pause)
        # The profile's timeoutSeconds is the benchmark's derived admission
        # timeout; enforcedSeconds is the per-call bound calls really get
        # (issue #1650: a review gateway logged a 31 s timeout while its calls
        # ran on about 157 s).
        event = {"event": "model-benchmark", "profile": profile, "enforcedSeconds": enforced_seconds(server)}
        if server.call_window is not None:
            event["callWindowSeconds"] = server.call_window
        if server.stall_cap:
            event["stallCap"] = STALL_CAP_DERIVED
        print(json.dumps(event), flush=True)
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
        window = retry_window()
        caller = call_window()
        stalls = stall_cap_enabled()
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
    server = GatewayServer(("127.0.0.1", 8787), GatewayHandler, adapter, tools, window, caller, stalls)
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
