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
  inside the same call budget after the upstream's short ``Retry-After`` or a
  jittered backoff, at most ``TRANSIENT_RETRIES`` times and only while at
  least the caller's minimum of the budget remains after the wait. The time
  spent waiting is reported apart from the attempt that answered, so a
  latency measurement never absorbs it.

Standard library only: the installer imports it from a repository checkout
and the gateway image copies it beside the gateway.
"""
import random
import re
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
# The wait before each retry of a failure without a usable Retry-After (a
# refused or reset connection, DNS, a timeout, a 502/503/504/529), each
# scaled by a random factor in 1 +/- TRANSIENT_BACKOFF_JITTER so callers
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

# The longest upstream Retry-After kept (seconds); the callers bound their own
# wait. A digit value past it is still reported, as ``RETRY_AFTER_TOO_LONG``,
# so the retry is refused instead of falling back to a short jitter.
# ``RETRY_AFTER_DIGITS`` bounds the ``int()`` conversion far under Python's
# own digit limit, which a hostile upstream could otherwise trip inside an
# HTTPError handler.
RETRY_AFTER_MAX = 600
RETRY_AFTER_DIGITS = 3
RETRY_AFTER_TOO_LONG = RETRY_AFTER_MAX + 1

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
# The failure classes a retry may follow; only "backend" today.
TRANSIENT_CLASSES = ("backend",)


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


def backoff_seconds(retry):
    """The jittered wait before retry number ``retry`` (0 for the first) on
    the ``TRANSIENT_BACKOFF_SECONDS`` ladder."""
    base = TRANSIENT_BACKOFF_SECONDS[min(retry, len(TRANSIENT_BACKOFF_SECONDS) - 1)]
    return base * random.uniform(1 - TRANSIENT_BACKOFF_JITTER, 1 + TRANSIENT_BACKOFF_JITTER)


def pause_seconds(status, after, retry=0):
    """Seconds to wait before retry number ``retry`` (0 for the first) of a
    failure with HTTP ``status`` (``None`` without an answer) and Retry-After
    ``after`` (``retry_after``), or ``None`` for no retry: the Retry-After in
    whole seconds (at least ``TRANSIENT_RETRY_PAUSE_SECONDS``; ``None`` above
    ``BUSY_WAIT_MAX_SECONDS``); without one, a random ``BUSY_WAIT_SECONDS``
    for a busy upstream's (429) first retry, otherwise the jittered backoff
    (``backoff_seconds``)."""
    if status is not None and type(after) is int and 0 <= after:
        return max(TRANSIENT_RETRY_PAUSE_SECONDS, after) if after <= BUSY_WAIT_MAX_SECONDS else None
    if status == BUSY_STATUS and retry == 0:
        return random.uniform(*BUSY_WAIT_SECONDS)
    return backoff_seconds(retry)


def retry_pause(error, retry=0):
    """``pause_seconds`` for an adapter ``error``."""
    return pause_seconds(getattr(error, "upstream_status", None), getattr(error, "retry_after", None), retry)


def wait_for_retry(error, retry, deadline, honors_deadline=True, min_seconds=TRANSIENT_RETRY_MIN_SECONDS,
                   is_transient=transient, pause=retry_pause, attempts=None):
    """``(budget, waited)`` for retry number ``retry`` (0 for the first) of a
    transient failure, after waiting ``pause`` seconds (``waited`` is the time
    the wait really took); the budget ends at ``deadline`` (a
    ``time.monotonic`` value) and is ``None`` when less than ``min_seconds``
    is left after the wait (the wait was still spent). ``None`` without
    waiting when it is not retried: ``TRANSIENT_RETRIES`` already spent, a
    failure that is not transient, a caller that does not keep to the
    seconds it is given (the agent CLI runs on its own timeout), a
    Retry-After longer than a short wait, or too little budget for the wait
    and the minimum. With ``attempts`` (an ``Attempts``), the wait is
    visible there while it runs (``waiting_since``) and added to its
    ``waited`` when it ends, so a watchdog that gives up meanwhile still
    reads it."""
    if retry >= TRANSIENT_RETRIES or not honors_deadline or not is_transient(error):
        return None
    wait = pause(error, retry)
    if wait is None or deadline - time.monotonic() < min_seconds + wait:
        return None
    slept = time.monotonic()
    if attempts is not None:
        attempts.waiting_since = slept
    try:
        time.sleep(wait)
    finally:
        woke = time.monotonic()
        if attempts is not None:
            attempts.waited += max(0.0, woke - slept)
            attempts.waiting_since = None
    remaining = deadline - woke
    return (remaining if remaining >= min_seconds else None), max(0.0, woke - slept)


class Attempts:
    """What ``call_with_retries`` spent on one logical call: the failed
    attempts before each retry (``failures``), the seconds waited between
    attempts (``waited``, also a last wait whose retry the remaining budget
    then refused) and the duration of the last attempt alone (``seconds``).
    ``waiting_since`` is the start of a wait in progress, else None."""

    def __init__(self):
        self.failures, self.waited, self.seconds, self.waiting_since = [], 0.0, 0.0, None

    def waited_until(self, now):
        """``waited`` plus the part of a wait in progress elapsed by ``now``."""
        since = self.waiting_since
        return self.waited + (max(0.0, now - since) if since is not None else 0.0)

    @property
    def retries(self):
        return len(self.failures)


def call_with_retries(call, seconds, honors_deadline=True, min_seconds=TRANSIENT_RETRY_MIN_SECONDS,
                      is_transient=transient, pause=retry_pause, started=None, attempts=None):
    """``call(budget)`` within ``seconds``, attempted again after each
    transient failure as ``wait_for_retry`` decides. Returns ``(result,
    attempts)``; a failure that is not retried is raised with its
    ``Attempts`` as the ``attempts`` attribute. Every attempt ends at the
    original deadline (``started``, default now, plus ``seconds``): it is the
    same logical call. A caller may pass its own ``attempts`` to read the
    progress while the call runs."""
    deadline = (time.monotonic() if started is None else started) + seconds
    attempts, budget = attempts if attempts is not None else Attempts(), seconds
    while True:
        attempt = time.monotonic()
        try:
            result = call(budget)
        except Exception as error:
            attempts.seconds = time.monotonic() - attempt
            retry = wait_for_retry(error, attempts.retries, deadline, honors_deadline, min_seconds, is_transient,
                                   pause, attempts)
            if retry is not None:
                budget, _ = retry
            if retry is None or budget is None:
                try:
                    error.attempts = attempts
                except AttributeError:
                    pass
                raise
            attempts.failures.append(error)
            continue
        attempts.seconds = time.monotonic() - attempt
        return result, attempts
