"""Startup benchmark: measure the configured model, then derive its timeout.

Runs once in the gateway before it reports ready, so the worker (which runs
SCC) never claims work against a model whose behavior and speed are unknown.

Probes, all through the installation-selected adapter and the shared contract:
  1. tool call   the model proposes a valid call to a supplied tool (function)
  2. prefill     a long prompt with a 1-token answer (prompt tokens/second)
  3. generation  a short prompt with a bounded answer (completion tokens/second)
  and two minimal calls that, with the tool call, bound the fixed per-call latency

The per-call timeout is derived for the planning envelope (the largest prompt
and answer one SCC step may need) with a safety factor:

  timeout = ceil(safety * (latency + promptTokens/prefillRate + completionTokens/generationRate)) + overhead

The fixed per-call latency (connection, queueing, a wrapper's start-up) is
measured with a minimal call and removed from each probe before its rate is
computed, then added once: otherwise the latency inside a short probe would be
extrapolated to the whole planning envelope. The smallest of three samples
(two minimal calls and the tool-call probe) is used, so one queued sample
cannot inflate it, and latency may account for at most half of a probe's
duration. The timeout is never shorter than the unpadded estimate with the
latency left inside every probe (the measured worst case without safety), so
removing the extrapolated latency can only remove padding.

clamped below at 30 s. A model that cannot meet the installation ceiling, or
cannot propose a valid tool call, fails the benchmark: the gateway exits and
never reports ready (fail closed, visible as a restarting container).
Adapters that do not report token usage (an agent CLI) are bounded by their
measured tool-call latency instead.

Every probe call goes through the same bounded transient retry as the
gateway's real calls (``upstream_policy.call_with_retries``, issue #1604): a
paced upstream's 429 with a short Retry-After, or a passing 502/503/504, is
attempted again inside the probe's budget instead of failing the whole
attempt. Only the attempt that answered is timed: the failed attempts and
the waits between them never enter a rate or the latency. The profile
records them (``transientRetries``, ``retryWaitSeconds``).
"""
import math
import secrets
import time

from upstream_policy import call_with_retries, hintless_pause

MIN_SECONDS = 30
TOOLS = [{"type": "function", "function": {
    "name": "read_file", "description": "Read one repository file.",
    "parameters": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]}}}]
TOOL_PROBE = {"messages": [
    {"role": "system", "content": "You are a coding agent. Use the provided tools."},
    {"role": "user", "content": "Read the file README.md using the read_file tool."}],
    "tools": TOOLS, "max_tokens": 128, "temperature": 0}
# About 1,800 tokens of varied text, so caches and repetition do not inflate the rate.
PREFILL_TEXT = " ".join("Line %d: the service records event %d with checksum %x and state %s." %
                        (i, i * 7, i * 2654435761 % 2**32, ("ready", "queued", "done")[i % 3]) for i in range(120))
def prefill_probe():
    # A fresh leading nonce defeats prompt/prefix caches (retries, restarts and
    # a second gateway benchmarking the same upstream).
    return {"messages": [{"role": "user", "content": "Run " + secrets.token_hex(16) + ".\n" + PREFILL_TEXT
                          + "\nReply with the single word OK."}], "max_tokens": 1, "temperature": 0}


def latency_probe():
    return {"messages": [{"role": "user", "content": "Run " + secrets.token_hex(16) + ". Reply with the single word OK."}],
            "max_tokens": 1, "temperature": 0}


def _net(seconds, latency):
    # Latency may account for at most half of a probe's duration.
    return max(seconds - latency, seconds / 2)


GENERATION_PROBE = {"messages": [{"role": "user", "content": "Write the numbers from 1 to 400 separated by spaces."}],
                    "max_tokens": 192, "temperature": 0}


class BenchmarkFailed(RuntimeError):
    """``upstream`` is set only for "model unavailable": the bounded class of
    the upstream failure (``upstream_class``), never its content."""
    upstream = None
    retries = 0


def upstream_class(error):
    """A bounded, content-free class of an adapter failure (issue #1103): the
    upstream HTTP status the adapter recorded, a timeout, a failed
    connection or an answer outside the contract."""
    status = getattr(error, "upstream_status", None)
    if type(status) is int and 100 <= status <= 599:
        return "upstream HTTP %d" % status
    text = str(error)
    if "deadline" in text:
        return "upstream timeout"
    if "backend failed" in text:
        return "upstream connection failed"
    return "invalid upstream answer"


def _unavailable(error):
    failure = BenchmarkFailed("model unavailable")
    failure.upstream = upstream_class(error)
    # The transient retries the failing call spent before giving up.
    attempts = getattr(error, "attempts", None)
    failure.retries = attempts.retries if attempts is not None else 0
    return failure


class _Spent:
    """The transient retries and waits of one benchmark run."""

    def __init__(self):
        self.retries, self.waited = 0, 0.0

    def add(self, attempts):
        if attempts is not None:
            self.retries += attempts.retries
            self.waited += attempts.waited

    def record(self, profile):
        if self.retries or self.waited:
            profile["transientRetries"] = self.retries
            profile["retryWaitSeconds"] = round(self.waited, 1)


def _timed(adapter, request, seconds, probe=False, spent=None):
    """One probe call with the gateway's transient retry, and the duration
    of the attempt that answered alone (retry waits excluded)."""
    try:
        # The benchmark keeps its #1634 waits: no rate-limit reset hint (#1816).
        completion, attempts = call_with_retries(lambda budget: adapter.complete(request, budget, probe), seconds,
                                                 getattr(adapter, "honors_deadline", False), pause=hintless_pause)
    except Exception as error:
        if spent is not None:
            spent.add(getattr(error, "attempts", None))
        raise
    if spent is not None:
        spent.add(attempts)
    return completion, max(attempts.seconds, 1e-3)


def benchmark(adapter, ceiling, prompt_tokens=16384, completion_tokens=4096, safety=1.5, overhead=5):
    """Returns the published profile or raises BenchmarkFailed."""
    if not MIN_SECONDS <= ceiling <= 570 or prompt_tokens < 1 or completion_tokens < 1 or safety < 1:
        raise BenchmarkFailed("invalid benchmark envelope")
    spent = _Spent()
    try:
        tool, tool_seconds = _timed(adapter, TOOL_PROBE, ceiling, spent=spent)
    except Exception as error:
        raise _unavailable(error) from None
    calls = tool.message.get("tool_calls") or []
    if not calls or calls[0]["function"]["name"] != "read_file":
        raise BenchmarkFailed("model did not propose a valid tool call")
    profile = {"adapter": adapter.name, "model": adapter.model or adapter.name, "toolCall": True,
               "toolCallSeconds": round(tool_seconds, 3), "ceilingSeconds": ceiling,
               "planning": {"promptTokens": prompt_tokens, "completionTokens": completion_tokens,
                            "safety": safety, "overheadSeconds": overhead}}
    if not getattr(adapter, "reports_usage", False):
        timeout = math.ceil(safety * 4 * tool_seconds) + overhead
        profile["basis"] = "tool-call-latency"
    else:
        try:
            # The smallest of three samples is the fixed per-call latency.
            latency = min([tool_seconds] + [_timed(adapter, latency_probe(), ceiling, True, spent)[1] for _ in range(2)])
            # The slower of two uncached prefill runs.
            rates, raw_rates = [], []
            for _ in range(2):
                prefill, prefill_seconds = _timed(adapter, prefill_probe(), ceiling, True, spent)
                rates.append(prefill.prompt_tokens / _net(prefill_seconds, latency))
                raw_rates.append(prefill.prompt_tokens / prefill_seconds)
            generation, generation_seconds = _timed(adapter, GENERATION_PROBE, ceiling, True, spent)
        except Exception as error:
            raise _unavailable(error) from None
        prefill_rate = min(rates)
        if prefill_rate <= 0:
            raise BenchmarkFailed("model throughput unmeasurable")
        # Remove the latency and the (short) prompt's share so the rate reflects decoding only.
        raw_decode = max(generation_seconds - generation.prompt_tokens / min(raw_rates), 1e-3)
        # Like the prefill rates, the decoding rate may at most double.
        decode_seconds = max(_net(generation_seconds, latency) - generation.prompt_tokens / prefill_rate, raw_decode / 2)
        generation_rate = generation.completion_tokens / decode_seconds
        if prefill_rate <= 0 or generation_rate <= 0 or generation.completion_tokens < 8:
            raise BenchmarkFailed("model throughput unmeasurable")
        unpadded = prompt_tokens / min(raw_rates) + completion_tokens / (generation.completion_tokens / raw_decode)
        timeout = max(math.ceil(safety * (latency + prompt_tokens / prefill_rate + completion_tokens / generation_rate)),
                      math.ceil(unpadded)) + overhead
        profile.update({"basis": "throughput", "estimatedUsage": prefill.estimated or generation.estimated,
                        "latencySeconds": round(latency, 3), "unpaddedSeconds": math.ceil(unpadded),
                        "promptTokensPerSecond": round(prefill_rate, 1),
                        "completionTokensPerSecond": round(generation_rate, 1)})
    timeout = max(MIN_SECONDS, timeout)
    spent.record(profile)
    profile["derivedSeconds"] = timeout
    if timeout > ceiling:
        raise BenchmarkFailed("model too slow for the installation ceiling (%ds > %ds)" % (timeout, ceiling))
    profile["timeoutSeconds"] = timeout
    profile["measuredAt"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    return profile
