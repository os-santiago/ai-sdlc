"""Model upstream policy shared by every caller of the configured upstream.

One source for three rules that the gateway's real calls, its startup
benchmark (``model_benchmark``) and the installer's host probe
(``tools/install_model_probe.py``, which loads this file by path) must apply
identically, whatever the installation mode (issues #1603, #1604):

- the endpoint path (``endpoint_path``): an OpenAI-compatible upstream may
  serve Chat Completions under a path prefix (``/v1/chat/completions``,
  ``/oai/v1/chat/completions``), so any clean path ending in the adapter's
  suffix is accepted; query, fragment and credentials stay refused by the
  callers;
- the sampling parameters an installation may omit
  (``SAMPLING_PARAMETERS``, ``without_sampling``): some hosted models refuse
  any ``temperature``;
- the bounded transient retry (``call_with_retries``): an upstream HTTP 429,
  502, 503, 504 or 529, or a connection-level failure, is attempted again
  inside the same call budget while its retry window lasts (issue #1634: the
  seconds waited between attempts of one call, ``AI_SDLC_MODEL_RETRY_WINDOW_SECONDS``,
  default 60) and at least the caller's minimum of the budget remains after
  the wait. Each wait follows a jittered, roughly doubling backoff, and an
  upstream ``Retry-After`` is a lower bound for it, never the whole wait. The
  time spent waiting is reported apart from the attempt that answered, so a
  latency measurement never absorbs it. A caller that passes ``paced=True``
  (the gateway's real calls, issue #1816) keeps retrying a call the upstream
  is pacing (it answered 429) while the call's own budget lasts, not only its
  retry window, and every refused retry names why (``RETRY_STOPS``). Such a
  caller may also pass the slowest answer it recently observed
  (``recent_max``, ``AnswerLatency``; issue #1849), so that a deadline the
  paced waits caused is named so (``PACED_STOPS``). A caller that passes a
  ``stall_cap`` (the review gateway's real calls, issue #1857) lets one
  streamed attempt that has received no response headers within that many
  seconds be abandoned and retried, only when the retry is certain to be
  admitted with a full budget (``stall_admitted``).

Standard library only: the installer imports it from a repository checkout
and the gateway image copies it beside the gateway.
"""
import collections
import math
import os
import random
import re
import threading
import time

# --- Endpoint path -----------------------------------------------------------

# One path segment of a prefix: unreserved characters only, never starting
# with a dot (so never "." or ".."), at most 64 characters.
_SEGMENT = r"/[A-Za-z0-9_~-][A-Za-z0-9._~-]{0,63}"
# At most this many segments before the adapter's suffix.
MAX_PREFIX_SEGMENTS = 8
COMPLETIONS_SUFFIX = "/chat/completions"
MESSAGES_SUFFIX = "/messages"


def endpoint_path(path, suffix=COMPLETIONS_SUFFIX):
    """Whether ``path`` is a clean URL path ending in ``suffix``: up to
    ``MAX_PREFIX_SEGMENTS`` prefix segments of unreserved characters (no
    empty, "." or ".." segment, no percent-encoding), then the suffix."""
    if not isinstance(path, str) or not isinstance(suffix, str) or not suffix.startswith("/"):
        return False
    return re.fullmatch("(?:%s){0,%d}%s" % (_SEGMENT, MAX_PREFIX_SEGMENTS, re.escape(suffix)), path) is not None


# --- Sampling parameters -----------------------------------------------------

# The request parameters an installation may ask never to send upstream
# (``omitSamplingParameters``). Only ``temperature`` is ever sent today.
SAMPLING_PARAMETERS = ("temperature",)


def without_sampling(request):
    """A copy of ``request`` without the ``SAMPLING_PARAMETERS``."""
    return {key: value for key, value in request.items() if key not in SAMPLING_PARAMETERS}


# --- Transient retry ---------------------------------------------------------

# More attempts after a transient upstream failure (issues #1006, #1550), each
# only when at least TRANSIENT_RETRY_MIN_SECONDS of the call's budget remain
# after its wait: the observed failures came 30-70 s into calls of about 250 s,
# a retry with less time rarely finishes a real turn, and failing then names
# the first cause instead of a ``deadline``. A caller with a shorter window
# (the installer's probe) passes its own minimum.
TRANSIENT_RETRY_MIN_SECONDS = 30
# The last-chance retry (issue #1650): a caller that passes it (the gateway's
# real calls) may make ONE retry with less than TRANSIENT_RETRY_MIN_SECONDS
# left, as long as at least this much remains after the wait. A paced
# provider that stalls about 135 s and then answers 502 leaves an independent
# review call (about 157 s) roughly 20 s: without it the call stopped with
# time left, while a generation call (300 s) survived the same stall. The
# retry cannot outlast the call's deadline, so it costs at most that rest,
# and when it then fails on its own deadline the call fails with the failure
# before it (the provider's, not a ``deadline``), so the stop names the same
# cause either way.
TRANSIENT_RETRY_LAST_CHANCE_SECONDS = 10
# The retry window (issue #1634): the most seconds one call waits between its
# attempts. A token-paced provider answers 429 with a Retry-After of 1-3 s
# while the real wait is about 10-15 s; a fixed count of five retries spent
# them in about 5 s and ended the generation attempt with most of its budget
# left. Retries go on while the window and the call's budget last, so only
# exhausting one of them ends the call. The installation sets it
# (``AI_SDLC_MODEL_RETRY_WINDOW_SECONDS``, the chart's
# modelGateway.retryWindowSeconds, the same for every installation mode);
# 0 turns transient retries off.
TRANSIENT_RETRY_WINDOW_ENV = "AI_SDLC_MODEL_RETRY_WINDOW_SECONDS"
TRANSIENT_RETRY_WINDOW_SECONDS = 60
TRANSIENT_RETRY_WINDOW_MAX_SECONDS = 600
# The wait before each retry, scaled by a random factor in
# 1 +/- TRANSIENT_BACKOFF_JITTER so callers sharing one upstream do not
# return together: a roughly doubling ladder, then its last step again. A
# connection-level outage fails each attempt fast; the ladder waits out one
# of about a minute instead of spending every attempt at once.
TRANSIENT_BACKOFF_SECONDS = (2, 5, 10, 20, 30)
TRANSIENT_BACKOFF_JITTER = 0.25
# A safety bound on the retries of one call (the window bounds them first:
# at the default window about 6, at the largest about 30), and the bound the
# event and the evaluation harness keep for ``retried``.
TRANSIENT_RETRIES = 32
# The shortest wait before any retry, also for an upstream Retry-After of 0.
TRANSIENT_RETRY_PAUSE_SECONDS = 1
# Upstream HTTP statuses retried: busy or rate-limited (429; the evaluation
# simulator refuses excess concurrency at once with it), gateway errors,
# unavailable and Anthropic's "overloaded". Any other status (a refused,
# unauthorized or invalid request) is deterministic: never retried.
TRANSIENT_STATUSES = frozenset((429, 502, 503, 504, 529))
# Upstream HTTP statuses whose body is read as a completion (issue #1829):
# 200, and 202, which some OpenAI-compatible providers answer with the same
# complete body. Both are then held to the same body validation. Any other
# status (204, 205, 206, 201, 203, ...) is refused before its body is read,
# as ``upstream status``, and is never retried: a fail-closed allowlist,
# widened only on evidence of a provider that needs it. The gateway and
# the installer's probe share it.
COMPLETION_STATUSES = frozenset((200, 202))
# A 202 means "accepted": some providers send it with a finished answer,
# but an asynchronous one may send it with a job that is still running
# (audit of #1830). A buffered (non-SSE) 202 answer is therefore complete
# only when it names a final reason, and a stream needs one whatever its
# status. OpenAI-compatible: "stop" (natural end or stop sequence) and
# "tool_calls" (the model hands over to a tool). "length" is a truncation
# (refused unless the startup benchmark truncates on purpose);
# "content_filter" is an answer cut by moderation; "function_call" is the
# legacy shape the adapter never reads; null or any other value is
# unfinished. Anthropic Messages: "end_turn", "tool_use" and
# "stop_sequence"; "max_tokens" is a truncation as above, "pause_turn" a
# paused server-tool turn and "refusal" a stopped answer. A 200 answer keeps
# its earlier rules (only a truncation is refused): no provider in use was
# checked to always send a final reason on 200.
FINISHED_202_OPENAI = frozenset(("stop", "tool_calls"))
FINISHED_202_ANTHROPIC = frozenset(("end_turn", "tool_use", "stop_sequence"))
# The status whose buffered answer must name a final reason.
ACCEPTED_STATUS = 202
# An upstream's Retry-After on a transient status, in whole seconds, is the
# least the next wait lasts (a provider pacing by token volume understates
# the wait it needs). A busy upstream (429) without one is first retried
# after a random wait in BUSY_WAIT_SECONDS, then on the backoff ladder. A
# Retry-After longer than what is left of the window or the budget is not
# waited: the call fails at once. Every wait is spent from the call's budget.
BUSY_STATUS = 429
BUSY_WAIT_SECONDS = (2, 5)

# The longest upstream Retry-After kept (seconds); the callers bound their own
# wait. A digit value past it is still reported, as ``RETRY_AFTER_TOO_LONG``,
# so the retry is refused instead of falling back to a short jitter.
# ``RETRY_AFTER_DIGITS`` bounds the ``int()`` conversion far under Python's
# own digit limit, which a hostile upstream could otherwise trip inside an
# HTTPError handler.
RETRY_AFTER_MAX = 600
RETRY_AFTER_DIGITS = 3
RETRY_AFTER_TOO_LONG = RETRY_AFTER_MAX + 1

# The rate-limit reset hints an upstream may send beside a 429 (issue #1816):
# plain whole seconds or a Go-style duration ("1s", "1.5s", "6m0s", "250ms"),
# rounded up. A value that is not one of them, or longer than
# RETRY_AFTER_MAX (an epoch timestamp, a date), is ignored rather than read
# as a long wait. The largest hint wins. Unlike Retry-After it is only a soft
# target, and only on the gateway's real calls (``paced=True``): it lengthens
# the planned wait up to RESET_HINT_MAX_SECONDS (the ladder's top step), but
# only by what the window and the budget still allow, so it never refuses a
# retry the wait without it would have made (a reset hint names when a limit
# is whole again, often much later than the next request is admitted).
RATE_LIMIT_RESET_HEADERS = ("x-ratelimit-reset", "x-ratelimit-reset-tokens", "x-ratelimit-reset-requests")
RESET_HINT_MAX_SECONDS = TRANSIENT_BACKOFF_SECONDS[-1]
# A paced call's attempt that runs into the call's deadline is named by the
# pacing (issue #1816) only when the pacing shortened it materially: it began
# with at most this share of the call's budget (or under the minimum, the
# #1650 last chance). An attempt that still had most of the budget timed out
# on its own (a slow or hung model) and stays a ``deadline``.
PACED_DEADLINE_SHARE = 0.5
# A paced call's attempt that runs into the deadline with more than that
# share left is still named by the pacing (issue #1849, ``STOP_DEADLINE_PACED``)
# only when the paced waits caused it (``paced_deadline_caused``): they took
# a material part of the budget (at least PACED_WAIT_MATERIAL_SHARE of it and
# never under TRANSIENT_RETRY_MIN_SECONDS), AND the gateway's slowest recent
# answer did not fit the attempt's budget but would have fit it with the
# waits given back. An attempt whose budget already exceeded every recent
# answer timed out on its own (a hung or unusually slow model) and stays a
# ``deadline``, as does any deadline before the gateway has a history.
# Daily-release run 6 (#1849): 429 waits of 42-77 s per call on a 300 s
# budget; the slowest answer of an earlier run on the same key class took
# 251.9 s, so waits of that size are what pushes such an answer past it.
PACED_WAIT_MATERIAL_SHARE = 0.1
# The slack a reset hint leaves below each bound it is clamped to, so a wait
# that oversleeps a little never loses a retry, or a full retry, that the
# plain wait would have kept (CodeRabbit on #1818).
HINT_SLACK_SECONDS = 1
# The last attempt's own guard counters and body size fields, carried onto
# the earlier failure raised in its place (``call_with_retries``), so the
# call's event still reports them.
_ATTEMPT_COUNTERS = ("degenerate_retries", "rewrite_retries", "copy_retries", "delete_retries", "size_retries")
_ATTEMPT_SIZES = ("request_bytes", "tool_results_compacted")
_RESET_DURATION = re.compile(r"(?:(0*\d{1,3})m)?(?:(0*\d{1,3}(?:\.\d{1,3})?)(s|ms))?")

# Why a transient failure was not retried (issue #1816), the event's
# ``retryStop``. A paced call (an upstream 429 seen, ``paced=True``) whose
# budget cannot hold the next wait and the response margin stops as
# STOP_BUDGET_PACED; an unpaced call as STOP_BUDGET or, when its retry window
# is spent first, STOP_WINDOW. STOP_RETRY_CAP is the TRANSIENT_RETRIES safety
# bound and STOP_CANCELLED a caller that left during the call.
STOP_BUDGET_PACED = "budget-exhausted-while-paced"
STOP_BUDGET = "budget-exhausted"
STOP_WINDOW = "window-exhausted"
STOP_RETRY_CAP = "retry-cap"
STOP_CANCELLED = "cancelled"
# Issue #1849. STOP_DEADLINE_PACED: a paced call whose last attempt ran into
# the deadline because of its paced waits (``paced_deadline_caused``); the
# event keeps the attempt's own ``reason: deadline``. It only names a
# failure: no retry is ever refused for it (the broker's
# provider-rate-limited stop is terminal).
STOP_DEADLINE_PACED = "deadline-after-pacing"
RETRY_STOPS = (STOP_BUDGET_PACED, STOP_BUDGET, STOP_WINDOW, STOP_RETRY_CAP, STOP_CANCELLED, STOP_DEADLINE_PACED)
# The stops that name the provider's rate limit: the gateway answers them
# like a final 429 (``upstream-rate-limited``).
PACED_STOPS = (STOP_BUDGET_PACED, STOP_DEADLINE_PACED)

# The per-attempt stall cap (issue #1857). Run 8: a review call of about
# 160 s lost about 136 s to one attempt that produced nothing until the
# provider's own gateway answered 502, and the retry then answered in a few
# seconds. A caller that passes a ``stall_cap`` (only the review gateway, and
# only on a streamed upstream) has an attempt that received no response
# headers within it abandoned as STALL_FAILURE and retried. The cap measures
# only the time to the response headers of a streamed request, never the
# answer: a long streamed answer is not cut. It is derived from the gateway's
# benchmark profile and the request's size (``stall_cap``), never configured:
#   cap = max(STALL_FLOOR_SECONDS,
#             ceil(STALL_SAFETY * (latencySeconds
#                  + max(planning promptTokens, requestBytes / STALL_BYTES_PER_TOKEN) / promptTokensPerSecond)))
# STALL_BYTES_PER_TOKEN is a low estimate of bytes per token (JSON-escaped
# code runs about 3-4), so the prompt is overestimated and the cap with it.
# An attempt is capped only when the retry after it is certain to be
# admitted with at least TRANSIENT_RETRY_MIN_SECONDS (``stall_admitted``),
# and at most STALL_RETRIES times per call: a call's last attempt keeps its
# whole budget, and a model that hangs on every attempt costs one cap and
# one wait more than before, then is waited for to the deadline.
STALL_FLOOR_SECONDS = 45
STALL_SAFETY = 3
STALL_BYTES_PER_TOKEN = 2
STALL_RETRIES = 1
# The slack kept beside the retry's minimum budget, for the time between the
# admission check and the stall timer, and between the timer and the wait.
STALL_SLACK_SECONDS = 1
STALL_FAILURE = "upstream stall: no response headers"

# The recent answer latencies (issue #1849): the last ANSWER_SAMPLES
# answering attempts of successful calls; their maximum is used once at
# least ANSWER_SAMPLES_MIN are known (``AnswerLatency.recent_max``). The
# maximum, not a median: naming a deadline the provider's needs evidence that
# an answer the model really gave would have fit without the waits.
ANSWER_SAMPLES = 16
ANSWER_SAMPLES_MIN = 5
ANSWER_SECONDS_MAX = 3600

# Failure messages raised by the adapters, mapped to bounded log classes.
# Anything else is logged as "other"; no message text or content is logged.
FAILURE_CLASSES = (
    ("upstream request too large", "upstream-request-too-large"),
    (STALL_FAILURE, "stall"),
    ("truncated completion", "truncated"),
    ("degenerate completion", "degenerate"),
    ("completion deadline exceeded", "deadline"),
    ("upstream status", "upstream-status"),
    ("completion response exceeded bound", "oversized"),
    ("completion backend failed", "backend"),
    ("model upstream unavailable", "unavailable"),
    ("invalid", "invalid"),
)
# The failure classes a retry may follow: "backend", and "stall" (issue
# #1857), which only an attempt under a ``stall_cap`` can raise.
TRANSIENT_CLASSES = ("backend", "stall")


def retry_after(headers):
    """An upstream ``Retry-After`` in whole seconds (0-600), or ``None`` when
    absent, repeated or not a plain number (an HTTP date is not honoured). A
    digit value past the bound reports as ``RETRY_AFTER_TOO_LONG``: present,
    but asking for more than any caller waits."""
    try:
        values = headers.get_all("Retry-After") or [] if headers is not None else []
    except AttributeError:
        return None
    if len(values) != 1:
        return None
    value = values[0].strip()
    if not value.isascii() or not value.isdigit():
        return None
    value = value.lstrip("0") or "0"  # leading zeros never widen the value
    if len(value) > RETRY_AFTER_DIGITS:
        return RETRY_AFTER_TOO_LONG
    seconds = int(value)
    return seconds if seconds <= RETRY_AFTER_MAX else RETRY_AFTER_TOO_LONG


def _reset_seconds(value):
    """One rate-limit reset hint in whole seconds (rounded up), or None,
    also for any value a conversion refuses: a hostile upstream must never
    raise from here (it runs inside the adapter's HTTPError handler)."""
    try:
        return _parse_reset(value)
    except (ValueError, OverflowError):
        return None


def _parse_reset(value):
    """``_reset_seconds`` without its guard. Zero padding, unbounded in the
    pattern, is stripped before any conversion (Python refuses ``int`` of
    more than about 4,300 digits)."""
    value = value.strip()
    if not value or not value.isascii():
        return None
    if value.isdigit():
        digits = value.lstrip("0") or "0"  # leading zeros never widen the value
        seconds = int(digits) if len(digits) <= RETRY_AFTER_DIGITS else RETRY_AFTER_TOO_LONG
    else:
        match = _RESET_DURATION.fullmatch(value)
        if match is None or (match.group(1) is None and match.group(2) is None):
            return None
        total = int((match.group(1) or "0").lstrip("0") or "0") * 60.0
        if match.group(2) is not None:
            total += float(match.group(2).lstrip("0") or "0") / (1000.0 if match.group(3) == "ms" else 1.0)
        seconds = int(total) + (1 if total > int(total) else 0)
    return seconds if seconds <= RETRY_AFTER_MAX else None


def rate_limit_reset(headers):
    """The largest well-formed ``RATE_LIMIT_RESET_HEADERS`` hint in whole
    seconds (0-600), or ``None`` (issue #1816). Each header counts only when
    sent once; a value that is malformed or past ``RETRY_AFTER_MAX`` is
    ignored. Only a number is ever kept, never the header text."""
    hints = []
    for name in RATE_LIMIT_RESET_HEADERS:
        try:
            values = headers.get_all(name) or [] if headers is not None else []
        except AttributeError:
            return None
        if len(values) == 1 and isinstance(values[0], str):
            seconds = _reset_seconds(values[0])
            if seconds is not None:
                hints.append(seconds)
    return max(hints) if hints else None


def failure_class(error):
    text = str(error)
    for prefix, name in FAILURE_CLASSES:
        if text.startswith(prefix):
            return name
    return "other"


def transient_status(status):
    """Whether an upstream answer with HTTP ``status`` (``None``: no answer,
    a connection-level failure) may be attempted again."""
    return status is None or status in TRANSIENT_STATUSES


def transient(error):
    """Whether an adapter ``error`` is a transient upstream failure worth one
    more attempt: a backend failure with no HTTP status (connection refused
    or reset, a socket timeout before the deadline, a stream cut off or
    reporting an error), or with a status in ``TRANSIENT_STATUSES``. A
    deadline, a refused or invalid request or answer, a truncated, degenerate
    or oversized answer and any other status are never transient."""
    if failure_class(error) not in TRANSIENT_CLASSES:
        return False
    return transient_status(getattr(error, "upstream_status", None))


def retry_window(environ=os.environ):
    """The installation's retry window in whole seconds
    (``TRANSIENT_RETRY_WINDOW_ENV``, 0 to ``TRANSIENT_RETRY_WINDOW_MAX_SECONDS``;
    ``TRANSIENT_RETRY_WINDOW_SECONDS`` when unset or empty). Any other value
    is refused with a fixed text, never the value."""
    raw = environ.get(TRANSIENT_RETRY_WINDOW_ENV, "")
    if raw == "":
        return TRANSIENT_RETRY_WINDOW_SECONDS
    if (not isinstance(raw, str) or not raw.isascii() or not raw.isdigit() or len(raw) > 3
            or (len(raw) > 1 and raw[0] == "0") or int(raw) > TRANSIENT_RETRY_WINDOW_MAX_SECONDS):
        raise RuntimeError("model retry window invalid")
    return int(raw)


def _configured_window():
    """``retry_window`` for a caller that passes none; the gateway refuses an
    invalid value at startup, so a library caller falls back to the default."""
    try:
        return retry_window()
    except RuntimeError:
        return TRANSIENT_RETRY_WINDOW_SECONDS


def backoff_seconds(retry):
    """The jittered wait before retry number ``retry`` (0 for the first) on
    the ``TRANSIENT_BACKOFF_SECONDS`` ladder (its last step past its end)."""
    base = TRANSIENT_BACKOFF_SECONDS[min(retry, len(TRANSIENT_BACKOFF_SECONDS) - 1)]
    return base * random.uniform(1 - TRANSIENT_BACKOFF_JITTER, 1 + TRANSIENT_BACKOFF_JITTER)


def pause_seconds(status, after, retry=0):
    """``(least, wait)`` before retry number ``retry`` (0 for the first) of a
    failure with HTTP ``status`` (``None`` without an answer) and Retry-After
    ``after`` (``retry_after``): ``least`` is the shortest acceptable wait,
    the upstream's Retry-After in whole seconds when it sent one (a lower
    bound, issue #1634), never under ``TRANSIENT_RETRY_PAUSE_SECONDS``;
    ``wait`` is the planned wait, at least ``least``: a random
    ``BUSY_WAIT_SECONDS`` for a busy upstream's (429) first retry without a
    Retry-After, otherwise the jittered backoff (``backoff_seconds``). A
    caller waits less than ``wait`` only to stay in its window or budget, and
    never less than ``least``; ``wait_for_retry`` may lengthen it by a reset
    hint (``reset_extension``)."""
    stated = status is not None and type(after) is int and 0 <= after
    least = max(TRANSIENT_RETRY_PAUSE_SECONDS, after) if stated else TRANSIENT_RETRY_PAUSE_SECONDS
    if status == BUSY_STATUS and retry == 0 and not stated:
        wait = random.uniform(*BUSY_WAIT_SECONDS)
    else:
        wait = backoff_seconds(retry)
    return least, max(least, wait)


def retry_pause(error, retry=0):
    """``pause_seconds`` for an adapter ``error``."""
    return pause_seconds(getattr(error, "upstream_status", None), getattr(error, "retry_after", None), retry)


def reset_extension(error):
    """The seconds an adapter ``error``'s rate-limit reset hint
    (``reset_after``, ``rate_limit_reset``) asks a wait to last, at most
    ``RESET_HINT_MAX_SECONDS``; 0 without a hint or without an HTTP status
    (issue #1816). A soft target: ``wait_for_retry`` only lengthens a wait to
    it as far as the window and the budget allow."""
    reset = getattr(error, "reset_after", None)
    if getattr(error, "upstream_status", None) is None or type(reset) is not int or not 0 <= reset <= RETRY_AFTER_MAX:
        return 0
    return min(reset, RESET_HINT_MAX_SECONDS)


def paced_wait_material(waited, seconds):
    """Whether ``waited`` seconds of paced waits are a material part of a
    call of ``seconds`` (``PACED_WAIT_MATERIAL_SHARE``, at least
    ``TRANSIENT_RETRY_MIN_SECONDS``; inclusive)."""
    return waited >= max(TRANSIENT_RETRY_MIN_SECONDS, PACED_WAIT_MATERIAL_SHARE * seconds)


def paced_deadline_caused(paced_waited, budget, seconds, recent_max):
    """Whether a paced call's last attempt, given ``budget`` seconds of a
    call of ``seconds`` after ``paced_waited`` seconds of paced waits, ran
    into the deadline because of those waits: they are material
    (``paced_wait_material``) and the slowest recent answer (``recent_max``,
    ``AnswerLatency.recent_max``) did not fit ``budget`` but fits
    ``budget + paced_waited``. Without a usable ``recent_max``, never."""
    if type(recent_max) not in (int, float) or not 0 < recent_max <= ANSWER_SECONDS_MAX:
        return False
    return paced_wait_material(paced_waited, seconds) and budget < recent_max <= budget + paced_waited


class AnswerLatency:
    """The recent answer latencies of one gateway's successful calls (issue
    #1849): bounded (``ANSWER_SAMPLES``) and safe across handler threads."""

    def __init__(self, size=ANSWER_SAMPLES):
        self._lock = threading.Lock()
        self._samples = collections.deque(maxlen=size)

    def record(self, seconds):
        """Keeps one answering attempt's duration; anything else is ignored."""
        if type(seconds) in (int, float) and 0 < seconds <= ANSWER_SECONDS_MAX:
            with self._lock:
                self._samples.append(float(seconds))

    def recent_max(self):
        """The slowest kept sample, or None under ``ANSWER_SAMPLES_MIN``."""
        with self._lock:
            samples = list(self._samples)
        if len(samples) < ANSWER_SAMPLES_MIN:
            return None
        return max(samples)


def stall_cap(profile, request_bytes):
    """The per-attempt stall cap in whole seconds for a request of
    ``request_bytes`` (issue #1857), from the gateway's benchmark ``profile``
    (basis ``throughput``: ``latencySeconds``, ``promptTokensPerSecond`` and
    the planning ``promptTokens``); None when either is missing or out of
    bounds, so no cap applies. See STALL_FLOOR_SECONDS for the formula."""
    if not isinstance(profile, dict) or profile.get("basis") != "throughput":
        return None
    latency, rate = profile.get("latencySeconds"), profile.get("promptTokensPerSecond")
    planning = profile.get("planning")
    planned = planning.get("promptTokens") if isinstance(planning, dict) else None
    if (type(latency) not in (int, float) or not 0 <= latency <= ANSWER_SECONDS_MAX
            or type(rate) not in (int, float) or not 0 < rate <= 1e9 or math.isnan(rate)
            or type(planned) is not int or not 0 < planned <= 10_000_000
            or type(request_bytes) is not int or not 0 < request_bytes <= 64 * 1024 * 1024):
        return None
    tokens = max(planned, request_bytes / STALL_BYTES_PER_TOKEN)
    return max(STALL_FLOOR_SECONDS, math.ceil(STALL_SAFETY * (latency + tokens / rate)))


def stall_admitted(cap, now, deadline, attempts, window, min_seconds=TRANSIENT_RETRY_MIN_SECONDS):
    """``cap`` when an upstream post starting at ``now`` may be abandoned
    after ``cap`` seconds without response headers (issue #1857), else None.
    Only when the retry after it is certain to be admitted by
    ``wait_for_retry`` with a full budget: no earlier stall in this call
    (``STALL_RETRIES``), under ``TRANSIENT_RETRIES``, the last-chance retry
    (#1650) not spent, at least the shortest pause left in the retry
    ``window``, and at least ``min_seconds`` plus STALL_SLACK_SECONDS left
    after the cap and the longest wait the retry could plan (its backoff step
    at the top of its jitter, cut to the window left). A stall has no HTTP
    status, so that wait is never the paced one."""
    if type(cap) not in (int, float) or cap <= 0 or attempts is None:
        return None
    failures = attempts.failures
    if sum(1 for failure in failures if failure_class(failure) == "stall") >= STALL_RETRIES:
        return None
    retry = len(failures)
    if retry >= TRANSIENT_RETRIES or attempts.last_chance:
        return None
    window_left = window - attempts.waited
    if window_left < TRANSIENT_RETRY_PAUSE_SECONDS:
        return None
    step = TRANSIENT_BACKOFF_SECONDS[min(retry, len(TRANSIENT_BACKOFF_SECONDS) - 1)]
    longest = min(step * (1 + TRANSIENT_BACKOFF_JITTER), window_left)
    if deadline - (now + cap) - longest < min_seconds + STALL_SLACK_SECONDS:
        return None
    return cap


def wait_for_retry(error, retry, deadline, honors_deadline=True, min_seconds=TRANSIENT_RETRY_MIN_SECONDS,
                   is_transient=transient, pause=retry_pause, attempts=None, window=None, last_chance=None,
                   paced=False, cancelled=None, sleep=None):
    """``(budget, waited)`` for retry number ``retry`` (0 for the first) of a
    transient failure, after a wait (``waited`` is the time it really took);
    the budget ends at ``deadline`` (a ``time.monotonic`` value) and is
    ``None`` when less than ``min_seconds`` is left after the wait (the wait
    was still spent).

    The wait is ``pause``'s planned one, cut to what is left of the retry
    ``window`` (seconds of waiting for the whole call, the installation's
    ``retry_window`` by default; ``attempts.waited`` were already spent).
    ``None`` without waiting when it is not retried: ``TRANSIENT_RETRIES``
    already spent, a failure that is not transient, a caller that does not
    keep to the seconds it is given (the agent CLI runs on its own timeout),
    a window whose rest is shorter than ``pause``'s least wait (spent, or an
    upstream Retry-After asking for more than is left), or too little budget
    for the wait and the minimum (the window is capped by the call's budget).
    With ``attempts`` (an ``Attempts``), the wait is visible there while it
    runs (``waiting_since``) and added to its ``waited`` when it ends, so a
    watchdog that gives up meanwhile still reads it.

    With ``last_chance`` (seconds, below ``min_seconds``) and ``attempts``,
    one retry of the call may run with less than ``min_seconds`` but at least
    ``last_chance`` left after the wait (issue #1650); ``attempts.last_chance``
    then records it, and no retry follows it.

    With ``paced`` and ``attempts`` (issue #1816), an upstream 429 marks the
    call paced (``attempts.paced``). From then on a failure with an HTTP
    status is retried while the call's budget lasts instead of its window:
    the planned wait is clamped to the budget left after the minimum, and the
    call stops only when that is shorter than the least wait (an upstream
    Retry-After that does not fit is never slept). A connection-level failure
    keeps the window, and a window of 0 still turns every retry off. With ``cancelled`` (a ``threading.Event``), the wait is
    ``cancelled.wait`` (or ``sleep``, when given, for tests) and a set event
    stops retrying. Every refusal to retry a transient failure of a caller
    that keeps to its deadline records its name in ``attempts.stop``
    (``RETRY_STOPS``); a caller that does not (``honors_deadline`` false) is
    never retried and records none."""
    if not honors_deadline or not is_transient(error):
        return None
    status = getattr(error, "upstream_status", None)
    if paced and attempts is not None and status == BUSY_STATUS:
        attempts.paced = True
    by_budget = paced and attempts is not None and attempts.paced and status is not None
    # Named paced only for a failure the upstream answered: a connection
    # failure is never a rate limit (issue #1495 names it unreachable).
    budget_stop = STOP_BUDGET_PACED if attempts is not None and attempts.paced and status is not None else STOP_BUDGET

    def stop(reason):
        if attempts is not None:
            attempts.stop = reason
        return None

    if retry >= TRANSIENT_RETRIES:
        return stop(STOP_RETRY_CAP)
    if attempts is not None and attempts.last_chance:
        return stop(budget_stop)
    if cancelled is not None and cancelled.is_set():
        return stop(STOP_CANCELLED)
    floor = min_seconds
    if last_chance is not None and attempts is not None and 0 < last_chance < min_seconds:
        floor = last_chance
    planned = pause(error, retry)
    if planned is None:
        return None
    least, wait = planned
    window = _configured_window() if window is None else window
    # A reset hint, on the gateway's real calls only, lengthens the wait as
    # far as the room left allows; it never decides whether to retry.
    soft = reset_extension(error) if paced else 0
    left = deadline - time.monotonic()
    room = left - floor

    def soft_room(plain):
        # The hint never turns what would be a full retry (at least
        # min_seconds left after the plain wait) into a last-chance one.
        return (left - min_seconds if left - plain >= min_seconds else room) - HINT_SLACK_SECONDS
    if by_budget and window > 0:
        # The hard ceiling: never wait into the margin the response needs.
        wait = min(wait, room)
        wait = max(wait, min(soft, soft_room(wait)))
        if wait < least:
            return stop(budget_stop)
    else:
        spent = attempts.waited if attempts is not None else 0.0
        wait = min(wait, window - spent)
        if wait < least:
            return stop(STOP_WINDOW)
        if room < wait:
            return stop(budget_stop)
        wait = max(wait, min(soft, soft_room(wait), window - spent))
    slept = time.monotonic()
    if attempts is not None:
        attempts.begin_wait(slept, error)
    interrupted = False
    try:
        if sleep is not None:
            sleep(wait)
        elif cancelled is not None:
            cancelled.wait(wait)
        else:
            time.sleep(wait)
        interrupted = cancelled is not None and cancelled.is_set()
    finally:
        woke = time.monotonic()
        if attempts is not None:
            attempts.end_wait(max(0.0, woke - slept))
    if interrupted:
        stop(STOP_CANCELLED)
        return None, max(0.0, woke - slept)
    remaining = deadline - woke
    if remaining < floor:
        stop(budget_stop)
        return None, max(0.0, woke - slept)
    if remaining < min_seconds:
        attempts.last_chance = True
    return remaining, max(0.0, woke - slept)


def _carry_attempt_fields(cause, error):
    """Copies the last attempt's guard counters (the larger value) and body
    size fields from ``error`` onto ``cause``, the earlier failure raised in
    its place, so the call's event keeps reporting them."""
    for name in _ATTEMPT_COUNTERS:
        value = getattr(error, name, 0)
        if type(value) is int and value > (getattr(cause, name, 0) if type(getattr(cause, name, 0)) is int else 0):
            try:
                setattr(cause, name, value)
            except AttributeError:
                pass
    for name in _ATTEMPT_SIZES:
        if getattr(error, name, None) is not None:
            try:
                setattr(cause, name, getattr(error, name))
            except AttributeError:
                pass


class Attempts:
    """What ``call_with_retries`` spent on one logical call: the failed
    attempts before each retry (``failures``), the seconds waited between
    attempts (``waited``, also a last wait whose retry the remaining budget
    then refused) and the duration of the last attempt alone (``seconds``).
    ``waiting_since`` is the start of a wait in progress, else None.
    ``last_chance`` is set once the call made its last-chance retry (issue
    #1650, ``wait_for_retry``). ``paced`` is set once the upstream answered
    429 on a call retried by its budget, and ``stop`` names why a transient
    failure was not retried (``RETRY_STOPS``), else None (issue #1816)."""

    def __init__(self):
        self.failures, self.waited, self.seconds, self.waiting_since = [], 0.0, 0.0, None
        # The waits spent while the call was paced (issue #1849): only these
        # count toward ``paced_wait_material``, never a wait after an unpaced
        # 502 or a connection failure before the first 429.
        self.paced_waited = 0.0
        # A wait's end and a reader on another thread (the gateway's caller
        # watch, ``waited_until``) see ``waited`` and ``waiting_since`` change
        # together, so a finished wait is never counted twice or not at all.
        self._lock = threading.Lock()
        # The failure whose retry wait was admitted (``begin_wait``), until
        # the retry is made (``commit``) or refused (``release``): a reader
        # on another thread (``snapshot``) counts it, so a call abandoned
        # during its first wait still reports the 429 it was waiting out. A
        # failure refused before any wait is never held (CodeRabbit on #1851).
        self.pending = None
        self.last_chance = False
        self.paced = False
        self.stop = None

    def commit(self, error):
        """``error``'s retry is made: it joins ``failures`` and nothing is
        held any more."""
        with self._lock:
            self.failures.append(error)
            self.pending = None

    def release(self):
        """The held failure is not retried."""
        with self._lock:
            self.pending = None

    def snapshot(self, now):
        """``(failures, waited)`` as one consistent reading for a reader on
        another thread: the failed attempts so far, with a held one, and
        ``waited_until(now)``."""
        with self._lock:
            failures = list(self.failures) + ([self.pending] if self.pending is not None else [])
            waited, since = self.waited, self.waiting_since
        return failures, waited + (max(0.0, now - since) if since is not None else 0.0)

    def begin_wait(self, now, error=None):
        """Marks a wait in progress from ``now``, admitted for the retry of
        ``error`` (held until ``commit`` or ``release``)."""
        with self._lock:
            self.waiting_since = now
            if error is not None:
                self.pending = error

    def end_wait(self, seconds):
        """Adds a finished wait of ``seconds`` (also to ``paced_waited`` when
        the call is paced) and clears the wait in progress, atomically."""
        with self._lock:
            self.waited += seconds
            if self.paced:
                self.paced_waited += seconds
            self.waiting_since = None

    def waited_until(self, now):
        """``waited`` plus the part of a wait in progress elapsed by ``now``,
        read under the same lock as ``end_wait``."""
        with self._lock:
            waited, since = self.waited, self.waiting_since
        return waited + (max(0.0, now - since) if since is not None else 0.0)

    @property
    def retries(self):
        return len(self.failures)


def call_with_retries(call, seconds, honors_deadline=True, min_seconds=TRANSIENT_RETRY_MIN_SECONDS,
                      is_transient=transient, pause=retry_pause, started=None, attempts=None, window=None,
                      last_chance=None, paced=False, cancelled=None, sleep=None, recent_max=None, stall_cap=None):
    """``call(budget)`` within ``seconds``, attempted again after each
    transient failure as ``wait_for_retry`` decides, while the retry
    ``window`` (default: the installation's ``retry_window``) lasts. Returns ``(result,
    attempts)``; a failure that is not retried is raised with its
    ``Attempts`` as the ``attempts`` attribute. Every attempt ends at the
    original deadline (``started``, default now, plus ``seconds``): it is the
    same logical call. A caller may pass its own ``attempts`` to read the
    progress while the call runs.

    ``last_chance`` (``TRANSIENT_RETRY_LAST_CHANCE_SECONDS`` for the
    gateway's real calls; off by default) admits the one last-chance retry
    of ``wait_for_retry`` (issue #1650). When that retry runs into its own
    (short) deadline, the call fails with the failure before it, so the stop
    keeps naming the provider's failure instead of a deadline that only the
    shortened retry ran into. Any other failure of the last-chance retry (a
    request the upstream cannot take, another upstream status, a truncated,
    degenerate or oversized answer) is raised as itself, with its own class
    and guard counters.

    ``paced``, ``cancelled`` and ``sleep`` are ``wait_for_retry``'s (issue
    #1816): the gateway's real calls retry a paced upstream by their budget
    and stop waiting when their caller leaves.

    ``recent_max`` (issue #1849, the gateway's ``AnswerLatency.recent_max``)
    only names a failure, never refuses a retry: a paced call's last attempt
    that runs into the deadline because of its paced waits
    (``paced_deadline_caused``), and that the rules above did not name, is
    raised as itself with ``attempts.stop`` ``STOP_DEADLINE_PACED``.

    ``stall_cap`` (issue #1857, the review gateway's ``stall_cap``) calls
    ``call(budget, stall)`` instead, where ``stall(now)`` is
    ``stall_admitted`` for this call: the cap for an upstream post starting
    at ``now``, or None. A post abandoned by it fails as STALL_FAILURE, a
    transient failure without an HTTP status that the unchanged
    ``wait_for_retry`` then retries."""
    deadline = (time.monotonic() if started is None else started) + seconds
    window = _configured_window() if window is None else window
    attempts, budget = attempts if attempts is not None else Attempts(), seconds

    def stall(now):
        return stall_admitted(stall_cap, now, deadline, attempts, window, min_seconds)
    while True:
        attempt = time.monotonic()
        try:
            result = call(budget) if stall_cap is None else call(budget, stall)
        except Exception as error:
            attempts.seconds = time.monotonic() - attempt
            if (attempts.failures and failure_class(error) == "deadline"
                    and (attempts.last_chance
                         or (attempts.paced and getattr(attempts.failures[-1], "upstream_status", None) is not None
                             and budget <= max(min_seconds, PACED_DEADLINE_SHARE * seconds)))):
                # The last-chance retry ran into its own (short) deadline,
                # or a paced call's attempt that the pacing left at most
                # PACED_DEADLINE_SHARE of the budget ran out of it (issue
                # #1816): the provider's failure before it is the call's
                # cause. An attempt that still had most of the budget timed
                # out on its own and is raised as itself, like any other
                # failure that is a real answer.
                cause = attempts.failures[-1]
                _carry_attempt_fields(cause, error)
                attempts.stop = (STOP_BUDGET_PACED if attempts.paced and getattr(cause, "upstream_status", None) is not None
                                 else STOP_BUDGET)
                try:
                    cause.attempts = attempts
                except AttributeError:
                    pass
                raise cause from error
            retry = wait_for_retry(error, attempts.retries, deadline, honors_deadline, min_seconds, is_transient,
                                   pause, attempts, window, last_chance, paced, cancelled, sleep)
            if retry is not None:
                retried_budget, _ = retry
            if retry is None or retried_budget is None:
                attempts.release()
                if (attempts.failures and attempts.paced and failure_class(error) == "deadline"
                        and getattr(attempts.failures[-1], "upstream_status", None) is not None
                        and paced_deadline_caused(attempts.paced_waited, budget, seconds, recent_max)):
                    # Issue #1849: the waits, not the model alone, took the
                    # time this answer needed. Only after an HTTP failure,
                    # like the rule above: a connection failure is never a
                    # rate limit (#1495).
                    attempts.stop = STOP_DEADLINE_PACED
                try:
                    error.attempts = attempts
                except AttributeError:
                    pass
                raise
            attempts.commit(error)
            budget = retried_budget
            continue
        attempts.seconds = time.monotonic() - attempt
        return result, attempts
