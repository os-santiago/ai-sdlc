"""Detect an unavailable or retired model upstream (issue #1103).

Three read-only views of the same question, "can the gateways call the
configured model?":

- ``probe``: two bounded completion requests from the host to the reviewed
  OpenAI-compatible upstream, before ``./install.sh local`` changes anything,
  and on request from the doctor: the gateway benchmark's minimal latency
  call (one user message, ``max_tokens`` 1, temperature 0), then its first
  tool call as the openai adapter sends it (``stream`` with
  ``stream_options.include_usage``, the ``read_file`` tool and the document's
  ``directAnswers``; a non-SSE answer is read as bounded JSON, as the gateway
  reads it), so an endpoint that rejects the request shape or never proposes
  the read_file call first is refused at install instead of at rollout.
  Both omit temperature when the document sets omitSamplingParameters, and
  a transient refusal (429, 502, 503, 504, 529) is retried with the
  gateway's own policy (runtime/k8s/tools/upstream_policy.py), its waits
  excluded from the reported seconds (#1603, #1604). A probe that times
  out or loses its connection is attempted again inside the same window,
  up to PROBE_ATTEMPTS attempts, each listed in the result (#1696). Before
  any request,
  an https name is resolved and compared with the document's egress
  addresses (egress_check).
  Only a credential the operator passed to this process (--model-credential-file)
  is sent; a credential that exists only in the cluster is never read. With
  a private CA bundle (``caBundle`` in the reviewed values,
  --model-upstream-ca-file) the bundle is the probe's only trust pool, as it
  is the gateways'.
- ``gateway_states``: the model gateway containers' state in pod status (the
  termination message the gateway writes when its startup benchmark fails,
  or, from an older image, its last log lines through FallbackToLogsOnError).
- ``rollout_failure``: after ``helm upgrade --wait`` fails, the failing pods'
  waiting and termination reasons, read with ``kubectl get pods``.

Every result names a stable reason and a bounded error class; no request or
response content beyond a sanitized, truncated upstream error message, and
never a credential, header or Secret value.
"""
import http.client
import importlib.util
import ipaddress
import json
from pathlib import Path
import re
import secrets
import socket
import ssl
import subprocess
import threading
import time
import urllib.error
import urllib.request

import install_model_upstream_ca


def _load_policy():
    """The gateway's own upstream policy (runtime/k8s/tools/upstream_policy.py):
    one source for the endpoint path rule, the sampling parameters an
    installation may omit and the transient retry (#1603, #1604)."""
    path = Path(__file__).resolve().parents[1] / 'runtime/k8s/tools/upstream_policy.py'
    spec = importlib.util.spec_from_file_location('ai_sdlc_upstream_policy', path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


upstream_policy = _load_policy()

REASON = 'model-upstream-unavailable'
BENCHMARK_REASON = 'model-benchmark-failed'
CREDENTIAL_UNAVAILABLE = 'model-upstream-credential-unavailable'
GATEWAY_CONTAINER = 'model-gateway'
# A short window shared by both probe requests, never the gateway's full call
# window: the streamed second request asks for up to 128 tokens, so a model
# that answers only near the deadline is refused at install as a timeout.
PROBE_SECONDS = 30
BODY_LIMIT = 8192
# A streamed answer may carry content and reasoning before its tool call: its
# bound is larger than one buffered body (the gateway allows 8 MiB).
STREAM_LIMIT = 1 << 20
MESSAGE_LIMIT = 160
SKIP_FLAG = '--skip-model-probe'
# The same switches as OpenShift configuration keys (openshift up passes the flags).
SKIP_OPTION = SKIP_FLAG + ' (OpenShift: install.skipModelProbe)'
CREDENTIAL_OPTION = '--model-credential-file (OpenShift: install.modelCredentialFile)'
DOCS = 'docs/operations/model-gateway-adapters.md#model-upstream-availability'
# The least of the probe window that must remain after a transient retry's
# wait (the gateways keep 30 s of a real call's budget): a paced upstream's
# 429 is retried inside the window, with its Retry-After as the least wait; a
# Retry-After longer than what is left is not waited. Statuses, the backoff
# ladder and the retry window are the gateway's (upstream_policy, issue
# #1634).
PROBE_RETRY_MIN_SECONDS = 5
# A whole probe (both requests) that times out or loses its connection is
# attempted again inside the same window (#1696): a provider that answers a
# bare request slowly or drops one connection must not refuse an install,
# or extend a repository rotation's outage, on its first slow answer. Up to
# PROBE_ATTEMPTS attempts; every attempt but the last stops waiting for an
# upstream that has sent nothing PROBE_ATTEMPT_RESERVE_SECONDS before the
# window ends, so the next one has room (once any response arrives, the
# attempt keeps the whole window), unless that would leave it less than
# PROBE_ATTEMPT_MIN_SECONDS (a short window then gets one attempt, the
# whole window). The wait before
# retry n is PROBE_BACKOFF_SECONDS[n - 1], and a retry starts only while
# PROBE_ATTEMPT_MIN_SECONDS of the window remain after it. Every other
# class (an HTTP answer, a refused connection, a name that does not
# resolve, TLS, an invalid answer) is refused at once, as before: it is not
# a transient slowness. The last attempt still ends at the window, so the
# probe never takes longer than before, and a provider that stays slow or
# down is still refused with model-upstream-unavailable.
PROBE_ATTEMPTS = 3
PROBE_RETRY_CLASSES = frozenset({'timeout', 'connection-failed'})
PROBE_ATTEMPT_RESERVE_SECONDS = 10
PROBE_ATTEMPT_MIN_SECONDS = 5
PROBE_BACKOFF_SECONDS = (1, 2)


def _sampling(request, omit_sampling):
    """request without the sampling parameters when the installation omits
    them (omitSamplingParameters), exactly as the gateway's adapter sends it."""
    return upstream_policy.without_sampling(request) if omit_sampling else request


def probe_request(model, omit_sampling=False):
    """The gateway benchmark's minimal latency probe (model_benchmark.latency_probe),
    non-streaming, for the configured model."""
    return _sampling({'model': model, 'messages': [{'role': 'user', 'content': 'Run ' + secrets.token_hex(16)
                                                    + '. Reply with the single word OK.'}],
                      'max_tokens': 1, 'temperature': 0, 'stream': False}, omit_sampling)


# The benchmark's single tool (model_benchmark.TOOLS / TOOL_PROBE).
READ_TOOL = {'type': 'function', 'function': {
    'name': 'read_file', 'description': 'Read one repository file.',
    'parameters': {'type': 'object', 'properties': {'path': {'type': 'string'}}, 'required': ['path']}}}


def shape_request(model, direct_answers=False, omit_sampling=False):
    """The gateway benchmark's first call (model_benchmark.TOOL_PROBE) as the
    openai adapter sends it (model_adapters.OpenAIAdapter.backend): streamed
    with usage, the read_file tool, for directAnswers the chat template
    kwargs, and without temperature when the installation omits sampling
    parameters."""
    request = {'model': model,
               'messages': [{'role': 'system', 'content': 'You are a coding agent. Use the provided tools.'},
                            {'role': 'user', 'content': 'Read the file README.md using the read_file tool.'}],
               'tools': [READ_TOOL], 'max_tokens': 128, 'temperature': 0,
               'stream': True, 'stream_options': {'include_usage': True}}
    if direct_answers:
        request['chat_template_kwargs'] = {'enable_thinking': False}
    return _sampling(request, omit_sampling)


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def _opener(upstream=None):
    # Like the gateway: no proxy and no redirects; system TLS trust, or only
    # the installation's private CA bundle when it declares one (#1594).
    handlers = [_NoRedirect(), urllib.request.ProxyHandler({})]
    bundle = (upstream or {}).get('caBundle')
    if bundle:
        handlers.append(urllib.request.HTTPSHandler(context=install_model_upstream_ca.tls_context(bundle)))
    return urllib.request.build_opener(*handlers)


# (prefix kept, secret replaced): a bearer or basic scheme, a key=value or
# key: value pair named like a secret (also in a query string), URL
# userinfo, JWTs, and common provider key shapes (sk-, sk_live_, gsk_,
# AIza..., key-/token-).
_SECRET_LIKE = (
    re.compile(r'(?i)(\b(?:bearer|basic)\s+)[^\s,;"\']+'),
    re.compile(r'(?i)(\b[\w-]*(?:api[_-]?key|key|token|secret|password|passwd|authorization|credential)s?'
               r'["\']?\s*[:=]\s*["\']?)[^\s&,;"\']+'),
    re.compile(r'(?i)(\b[a-z][a-z0-9+.-]*://)[^\s/@:]+(?::[^\s/@]*)?@'),
    re.compile(r'()\beyJ[A-Za-z0-9_-]{4,}\.eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*'),
    re.compile(r'()\b(?:sk|gsk|rk|pk|key|token)[-_](?:[a-z]+_)?[A-Za-z0-9_-]{8,}'),
    re.compile(r'()\bAIza[0-9A-Za-z_-]{20,}'),
    # A provider echoing (part of) the presented key: "Incorrect API key provided: sk-pr****abcd." The
    # value follows a colon or a space and keeps its sentence's final period ("... provided." is no echo).
    re.compile(r'(?i)(\bapi[ _-]?key provided(?::\s*|\s+))[^\s,;"\']*[^\s,;"\'.]'),
)
# A fragment of the presented credential this long, at its start or its end,
# is a partial echo ("dummy1234...", "...abcd"): the word that holds it is
# redacted.
FRAGMENT = 4
_WORD_STOP = ' \t\r\n,;"\'`()[]{}<>'


def _fragment_spans(text, credential):
    """(start, end) of every run of text that repeats the credential's first
    or last FRAGMENT or more characters."""
    spans = []
    if len(credential) < FRAGMENT:
        return spans
    head, tail = credential[:FRAGMENT], credential[-FRAGMENT:]
    at = text.find(head)
    while at != -1:
        length = FRAGMENT
        while length < len(credential) and at + length < len(text) and text[at + length] == credential[length]:
            length += 1
        spans.append((at, at + length))
        at = text.find(head, at + 1)
    at = text.find(tail)
    while at != -1:
        start, length = at, FRAGMENT
        while length < len(credential) and start > 0 and text[start - 1] == credential[-length - 1]:
            start, length = start - 1, length + 1
        spans.append((start, at + FRAGMENT))
        at = text.find(tail, at + 1)
    return spans


def redact_fragments(text, credential):
    """text with every word that holds a FRAGMENT-character or longer prefix
    or suffix of the credential replaced by [redacted]. A word ends at a
    space, a quote, a bracket, a comma or a semicolon; a sentence's final
    period stays outside it (an ellipsis stays inside)."""
    spans = _fragment_spans(text, credential)
    if not spans:
        return text
    words = []
    for start, end in spans:
        found = end
        while start > 0 and text[start - 1] not in _WORD_STOP:
            start -= 1
        while end < len(text) and text[end] not in _WORD_STOP:
            end += 1
        if (end > found and text[end - 1] == '.' and text[end - 2] != '.'
                and (end == len(text) or text[end] in _WORD_STOP)):
            end -= 1
        words.append((start, end))
    out, last = [], 0
    for start, end in sorted(words):
        if start < last:
            last = max(last, end)
            continue
        out.append(text[last:start] + '[redacted]')
        last = end
    return ''.join(out) + text[last:]


def sanitize(text, credential=None, limit=MESSAGE_LIMIT):
    """One line of printable ASCII, the credential (whole, or a prefix or
    suffix of FRAGMENT or more characters) and token-like words redacted, at
    most limit characters."""
    if not isinstance(text, str):
        return ''
    if credential:
        text = redact_fragments(text, credential).replace(credential, '[redacted]')
    for pattern in _SECRET_LIKE:
        text = pattern.sub(lambda m: m.group(1) + ('[redacted]@' if m.group(0).endswith('@') else '[redacted]'),
                           text)
    text = ' '.join(''.join(c if 0x20 <= ord(c) < 0x7f else ' ' for c in text).split())
    return text if len(text) <= limit else text[:limit - 3] + '...'


def upstream_message(body, credential=None):
    """The upstream's own error message from an error body: OpenAI's
    error.message, a plain error or detail string, otherwise the text."""
    text = body.decode('utf-8', 'replace') if isinstance(body, bytes) else str(body or '')
    try:
        document = json.loads(text)
    except ValueError:
        document = None
    if isinstance(document, dict):
        error = document.get('error')
        for value in ((error or {}).get('message') if isinstance(error, dict) else error,
                      document.get('message'), document.get('detail')):
            if isinstance(value, str) and value.strip():
                return sanitize(value, credential)
    return sanitize(text, credential)


def _result(status, error_class=None, seconds=None, **extra):
    result = {'status': status}
    if error_class:
        result['errorClass'] = error_class
    if seconds is not None:
        result['seconds'] = round(seconds, 1)
    result.update({k: v for k, v in extra.items() if v not in (None, '')})
    return result


def _connection_class(error):
    reason = getattr(error, 'reason', error)
    if isinstance(reason, (socket.timeout, TimeoutError)):
        return 'timeout'
    if isinstance(reason, ConnectionRefusedError):
        return 'connection-refused'
    if isinstance(reason, socket.gaierror):
        return 'name-resolution'
    if isinstance(reason, (ssl.SSLError, ssl.CertificateError)):
        return 'tls'
    return 'connection-failed'


def _error_body(error):
    """The bounded body of an HTTPError answer, the response closed."""
    try:
        return error.read(BODY_LIMIT)
    except (OSError, http.client.HTTPException):
        return b''
    finally:
        error.close()


def _refusal(code, body, credential, seconds, spent):
    """A refused probe request, classified the same way for either of the two
    (a model that requires max_completion_tokens refuses max_tokens on the
    first, non-streamed request already): a 400 naming stream or
    stream_options is streaming-unsupported, a 400 naming max_tokens is
    parameter-unsupported, a 400 declining tool calling ('"auto" tool choice
    requires --enable-auto-tool-choice', vLLM without the flag) is
    tool-calls-unsupported, and anything else a plain http-status. All carry
    httpStatus and the upstream's sanitized message, and the transient
    retries spent before it (spent)."""
    text = body.decode('utf-8', 'replace').lower()
    message = upstream_message(body, credential)
    retried = spent.fields()
    if code == 400 and re.search(r'\bstream', text):
        return _result('unavailable', 'streaming-unsupported', seconds, httpStatus=code, message=message, **retried)
    if code == 400 and re.search(r'\bmax_tokens\b', text):
        return _result('unavailable', 'parameter-unsupported', seconds, httpStatus=code, message=message, **retried)
    if code == 400 and re.search(r'\btool[ _-]?choice\b|auto-tool-choice', text):
        return _result('unavailable', 'tool-calls-unsupported', seconds, httpStatus=code, message=message, **retried)
    return _result('unavailable', 'http-status', seconds, httpStatus=code, message=message, **retried)


def probe(upstream, credential=None, seconds=None, opener=None, clock=time.monotonic):
    """The probe within min(seconds, the upstream's window), PROBE_SECONDS by
    default (read when called), as up to PROBE_ATTEMPTS bounded attempts
    (#1696): an attempt that ends in a PROBE_RETRY_CLASSES class is attempted
    again after its backoff while the window leaves room (see
    PROBE_ATTEMPTS); any other result, or the last attempt's, is the
    probe's. The total never exceeds the window. When more than one attempt
    ran, the result lists them in order (attempts: [{'outcome': 'reachable'
    or the error class, 'seconds': ...}, ...]) and seconds is the last
    attempt's, so a refusal names each attempt's latency and outcome."""
    seconds = PROBE_SECONDS if seconds is None else seconds
    limit = max(1, min(int(seconds), int(upstream.get('seconds') or seconds)))
    deadline = time.monotonic() + limit
    attempts = []
    while True:
        remaining = deadline - time.monotonic()
        # The first attempt is judged on the whole window, not on what is
        # left of it a moment later: a window of exactly the reserve plus the
        # minimum keeps its retry.
        room = limit if not attempts else remaining
        final = (len(attempts) + 1 >= PROBE_ATTEMPTS
                 or room - PROBE_ATTEMPT_RESERVE_SECONDS < PROBE_ATTEMPT_MIN_SECONDS)
        budget = remaining if final else remaining - PROBE_ATTEMPT_RESERVE_SECONDS
        result = _attempt(upstream, credential, max(budget, 0.001), deadline, opener, clock)
        attempts.append({'outcome': result.get('errorClass') or result['status'],
                         'seconds': result.get('seconds', 0.0)})
        if final or result['status'] == 'reachable' or result.get('errorClass') not in PROBE_RETRY_CLASSES:
            break
        backoff = PROBE_BACKOFF_SECONDS[min(len(attempts), len(PROBE_BACKOFF_SECONDS)) - 1]
        if deadline - time.monotonic() - backoff < PROBE_ATTEMPT_MIN_SECONDS:
            break
        time.sleep(backoff)
        if deadline - time.monotonic() < PROBE_ATTEMPT_MIN_SECONDS:
            break  # the wait overran: no attempt starts with less than the minimum
    if len(attempts) > 1:
        result = dict(result, attempts=attempts)
    return result


def _attempt(upstream, credential, budget, deadline, opener, clock):
    """One attempt: ``_probe`` within the window (until deadline, a
    time.monotonic value), watched for budget seconds. The socket timeout
    bounds each wait, not a body dripped a byte at a time, so the exchange
    runs in a daemon thread that is abandoned (reported as a timeout) when
    the watch ends. An attempt whose upstream has answered (the status line
    of any response, a 200 or an error, of either request) is watched to the
    window's end instead: the budget bounds only an upstream that has sent
    nothing yet, never a slow but answering model, a known refusal or the
    gateway's transient retry, which keep the whole window as before #1696. The timeout keeps the retry
    accounting spent so far, its waits excluded from seconds as in every
    other result. An abandoned attempt starts no request after its watchdog
    gave up, except one whose open had already passed the cancellation check
    (a narrow race; its result is never read). A request already in flight
    is not interrupted: its connection closes at its socket timeout, or
    later while the upstream keeps sending a byte within each timeout; the
    probe's result and its window are unaffected."""
    outcome = []
    started = clock()
    spent = _Spent()
    worker = threading.Thread(
        target=lambda: outcome.append(_probe(upstream, credential, max(deadline - time.monotonic(), 0.001), opener,
                                             clock, spent)), daemon=True)
    worker.start()
    worker.join(budget)
    if not outcome and spent.answered.is_set():
        worker.join(max(deadline - time.monotonic(), 0.0))
    if not outcome:
        spent.cancelled.set()
        return _result('unavailable', 'timeout', max(clock() - started - spent.waited, 0.0), **spent.fields())
    return outcome[0]


class _Refused(Exception):
    """An HTTP error answer, its bounded body already read and the response
    closed, so a transient one can be retried without leaking it."""

    def __init__(self, code, body, after):
        super().__init__('upstream refused')
        self.code, self.body, self.after = code, body, after


class _Abandoned(Exception):
    """The watchdog gave up on this attempt: its result is never read."""


def _transient(error):
    return isinstance(error, _Refused) and error.code in upstream_policy.TRANSIENT_STATUSES


def _pause(error, retry):
    return upstream_policy.pause_seconds(error.code, error.after, retry)


class _Spent:
    """The transient retries and waits of one probe (both requests), read
    live: the watchdog in probe may report them while a request or a wait
    is still running."""

    def __init__(self):
        self.calls = []
        # Set when the watchdog abandons the attempt: no further request.
        self.cancelled = threading.Event()
        # Set as soon as any response's status line arrives (a 200 or an
        # error), before its body is read: the attempt is then watched to the
        # window's end, so a slow but answering model passes as before and a
        # known refusal (a transient one under its retry, or a 401) is
        # reported as itself, never as a timeout that is sent again. Only an
        # upstream that has sent nothing yet is cut at the attempt budget.
        self.answered = threading.Event()

    def attempts(self):
        """A new upstream_policy.Attempts, counted from now on."""
        attempts = upstream_policy.Attempts()
        self.calls.append(attempts)
        return attempts

    @property
    def retries(self):
        return sum(attempts.retries for attempts in list(self.calls))

    @property
    def waited(self):
        now = time.monotonic()
        return sum(attempts.waited_until(now) for attempts in list(self.calls))

    def fields(self):
        """retries and retryWaitSeconds once any wait began, even one whose
        retry the remaining window then refused (retries 0)."""
        retries, waited = self.retries, self.waited
        return {'retries': retries, 'retryWaitSeconds': round(waited, 1)} if retries or waited > 0 else {}


def _exchange(opener, request, upstream, deadline, read, spent):
    """``read(response)`` of one request with the gateway's transient retry
    (upstream_policy): an HTTP 429, 502, 503, 504 or 529 answer is sent again
    after the jittered backoff, never less than its Retry-After, within the
    gateway's retry window and while at least PROBE_RETRY_MIN_SECONDS of the
    probe window remain after the wait. A
    connection-level failure is not retried: at install a wrong address or
    name must be named at once. Raises _Refused for an HTTP error answer."""
    def call(budget):
        handler = opener or _opener(upstream)
        if spent.cancelled.is_set():
            raise _Abandoned()
        try:
            with handler.open(request, timeout=budget) as response:
                # The status line arrived: the upstream is answering, so the
                # attempt keeps the whole window while the body is read and
                # for the second request (a slow but healthy model).
                spent.answered.set()
                return read(response)
        except urllib.error.HTTPError as error:
            code = error.code if type(error.code) is int else 0
            spent.answered.set()
            raise _Refused(code, _error_body(error), upstream_policy.retry_after(error.headers)) from None
    result, _ = upstream_policy.call_with_retries(
        call, max(deadline - time.monotonic(), 0.001), True, PROBE_RETRY_MIN_SECONDS, _transient, _pause,
        attempts=spent.attempts())
    return result


def _probe(upstream, credential, limit, opener, clock, spent=None):
    """Two completion requests to upstream ({'url', 'model', 'seconds',
    'directAnswers', 'omitSamplingParameters', ...} from the reviewed
    modelGateway values) within min(seconds, the upstream's window): first
    the benchmark's minimal latency call (probe_request), then its first tool
    call as the gateway streams it (shape_request). A transient refusal of
    either (429, 502, 503, 504, 529) is retried as the gateway retries it
    (_exchange); the waits are reported (retries, retryWaitSeconds) and never
    counted in seconds. A refusal of either request gets the same 400
    classification (_refusal): a model that requires max_completion_tokens
    rejects the first request's max_tokens: 1 and is reported
    parameter-unsupported, not a bare http-status. Returns {'status':
    'reachable'} with the HTTP status, or {'status': 'unavailable',
    'errorClass': ...} where errorClass is http-status (with httpStatus and
    the upstream's sanitized message), streaming-unsupported,
    tool-calls-unsupported, parameter-unsupported, timeout,
    connection-refused, name-resolution, tls, connection-failed or
    invalid-response. As in the gateway, an answer is accepted only with a status
    in upstream_policy.COMPLETION_STATUSES (200, or 202 from providers that
    answer a complete completion with it; issue #1829) and any other status
    is http-status, refused from its status line before any body is read;
    httpStatus reports the real one. A buffered 202 answer must also name a
    final finish_reason and be an assistant message (FIRST_FINISHED_202 on
    the first request, SHAPE_FINISHED_202 on the second), and a 202 stream
    must name a final finish_reason other than length and hold one
    assistant choice per event (_read_stream), else it is
    invalid-response.
    A reachable result's httpStatus is the second request's (the one shaped
    like the gateway's calls); the first request's status is checked by the
    same rule but not reported. Never raises for an upstream failure."""
    headers = {'Content-Type': 'application/json'}
    if credential:
        headers['Authorization'] = 'Bearer ' + credential
    omit = bool(upstream.get('omitSamplingParameters'))
    request = urllib.request.Request(upstream['url'],
                                     data=json.dumps(probe_request(upstream['model'], omit)).encode(),
                                     method='POST', headers=headers)
    started, spent = clock(), spent if spent is not None else _Spent()
    deadline = time.monotonic() + limit

    def measured():
        return max(clock() - started - spent.waited, 0.0)

    def read(response):
        # The status first: a body is read only under an accepted status.
        if response.status not in upstream_policy.COMPLETION_STATUSES:
            return response.status, b''
        return response.status, response.read(BODY_LIMIT + 1)
    try:
        status, body = _exchange(opener, request, upstream, deadline, read, spent)
    except _Refused as refused:
        return _refusal(refused.code, refused.body, credential, measured(), spent)
    except (urllib.error.URLError, OSError, http.client.HTTPException, ValueError) as error:
        return _result('unavailable', _connection_class(error), measured(), **spent.fields())
    except Exception:  # never let the worker thread die into a false timeout
        return _result('unavailable', 'invalid-response', measured(), **spent.fields())
    if status not in upstream_policy.COMPLETION_STATUSES:
        return _result('unavailable', 'http-status', measured(), httpStatus=status, **spent.fields())
    try:
        answer = json.loads(body[:BODY_LIMIT])
    except ValueError:
        answer = None
    if not isinstance(answer, dict) or not isinstance(answer.get('choices'), list) or not answer['choices']:
        return _result('unavailable', 'invalid-response', measured(), httpStatus=status, **spent.fields())
    if status == upstream_policy.ACCEPTED_STATUS and not _finished(answer['choices'][0], FIRST_FINISHED_202):
        return _result('unavailable', 'invalid-response', measured(), httpStatus=status,
                       message=UNFINISHED_202, **spent.fields())
    # Reachable: the second request is the gateway's first benchmark call, in
    # the window the first request left (#1306).
    return _shape(upstream, headers, credential, deadline, opener, measured, spent)


def _shape(upstream, headers, credential, deadline, opener, measured, spent):
    """The probe's second request: the benchmark's tool call streamed
    (shape_request), read inside the window the reachability request left
    (until deadline). A non-SSE 200 or 202 is read as bounded JSON, the same
    fallback the gateway applies (model_adapters._read_completion). Same
    result contract as _probe: a refusal is classified by _refusal like the
    first request's, and a 200 or 202 whose first proposed tool call is not
    read_file (as the benchmark requires) is tool-calls-unsupported."""
    request = urllib.request.Request(upstream['url'],
                                     data=json.dumps(shape_request(upstream['model'],
                                                                   bool(upstream.get('directAnswers')),
                                                                   bool(upstream.get('omitSamplingParameters')))).encode(),
                                     method='POST', headers=headers)

    def read(response):
        # The status first: a body is read only under an accepted status.
        if response.status not in upstream_policy.COMPLETION_STATUSES:
            return response.status, None, None
        media = (response.headers.get('Content-Type') or '').split(';')[0].strip().lower()
        if media == 'text/event-stream':
            accepted = response.status == upstream_policy.ACCEPTED_STATUS
            names, problem, finish = _read_stream(response, credential, accepted)
            # As the gateway reads a stream: a final reason, never a
            # truncation (the benchmark's tool call is not truncated).
            if (accepted and problem is None
                    and (not isinstance(finish, str) or finish == 'length')):
                problem = 'the 202 stream named no final finish_reason'
            return response.status, names, problem
        return (response.status,) + _json_answer(response.read(BODY_LIMIT + 1),
                                                 response.status == upstream_policy.ACCEPTED_STATUS)
    try:
        status, names, problem = _exchange(opener, request, upstream, max(deadline, time.monotonic() + 1), read,
                                           spent)
    except _Refused as refused:
        return _refusal(refused.code, refused.body, credential, measured(), spent)
    except (urllib.error.URLError, OSError, http.client.HTTPException, ValueError) as error:
        return _result('unavailable', _connection_class(error), measured(), **spent.fields())
    except Exception:  # never let the worker thread die into a false timeout
        return _result('unavailable', 'invalid-response', measured(), **spent.fields())
    elapsed = measured()
    if status not in upstream_policy.COMPLETION_STATUSES:
        return _result('unavailable', 'http-status', elapsed, httpStatus=status, **spent.fields())
    if problem is not None:
        return _result('unavailable', 'invalid-response', elapsed, httpStatus=status, message=problem,
                       **spent.fields())
    if names.get(0) != 'read_file':
        first = names.get(0) or next((names[key] for key in sorted(names)), None)
        detail = ('the answer proposed no tool call' if not first else
                  'the first proposed tool call was ' + sanitize(first, credential, 40) + ', not read_file')
        return _result('unavailable', 'tool-calls-unsupported', elapsed, httpStatus=status, message=detail,
                       **spent.fields())
    return _result('reachable', None, elapsed, httpStatus=status, **spent.fields())


# A buffered 202 answer must be an assistant message with a final reason,
# as in the gateway (upstream_policy.FINISHED_202_OPENAI). The first request
# is the benchmark's latency probe, which asks for one token and which the
# gateway runs with truncation allowed, so "length" passes there; the
# second is the benchmark's tool call, which the gateway runs without it.
FIRST_FINISHED_202 = upstream_policy.FINISHED_202_OPENAI | {'length'}
SHAPE_FINISHED_202 = upstream_policy.FINISHED_202_OPENAI
UNFINISHED_202 = 'the 202 answer was not a finished assistant message (role, finish_reason)'


def _finished(choice, final):
    """Whether a buffered 202 answer's first choice is an assistant
    message (its role absent or "assistant", as the adapter reads it) whose
    finish_reason is in ``final``."""
    if not isinstance(choice, dict):
        return False
    message = choice.get('message')
    if not isinstance(message, dict) or message.get('role', 'assistant') != 'assistant':
        return False
    reason = choice.get('finish_reason')
    # Only a string can be a reason: a list or object must not reach the
    # set lookup, where it would raise and kill the probe's worker.
    return isinstance(reason, str) and reason in final


def _json_answer(body, accepted=False):
    """A 200 or 202 answer that is not SSE, parsed the way the gateway reads a server
    that ignored ``stream`` (model_adapters._read_completion): (names,
    problem) where names is {0: the name of the first tool call
    choices[0].message proposed} and problem a fixed line when the body is not
    a Chat Completions answer."""
    try:
        answer = json.loads(body[:BODY_LIMIT])
    except ValueError:
        return None, 'the answer was not a Chat Completions JSON object'
    choices = answer.get('choices') if isinstance(answer, dict) else None
    if not isinstance(choices, list) or not choices or not isinstance(choices[0], dict):
        return None, 'the answer was not a Chat Completions JSON object'
    if accepted and not _finished(choices[0], SHAPE_FINISHED_202):
        return None, UNFINISHED_202
    calls = (choices[0].get('message') or {}).get('tool_calls')
    names = {}
    if isinstance(calls, list) and calls and isinstance(calls[0], dict):
        name = (calls[0].get('function') or {}).get('name')
        if isinstance(name, str) and name:
            names[0] = name
    return names, None


SHAPE_202_STREAM = 'the 202 stream was not one assistant choice (role, index) as the gateway reads it'


def _one_assistant_choice(choices):
    """Whether one stream event's choices are as the gateway accepts them:
    a list of at most one choice, index 0 (or absent), whose delta is an
    object without a role other than "assistant" (or null). An empty list
    (a usage-only event) passes."""
    if not isinstance(choices, list) or len(choices) > 1:
        return False
    for choice in choices:
        if not isinstance(choice, dict) or choice.get('index', 0) != 0:
            return False
        delta = choice.get('delta') or {}
        if not isinstance(delta, dict) or delta.get('role', 'assistant') not in ('assistant', None):
            return False
    return True


def _read_stream(response, credential, accepted=False):
    """One bounded SSE answer read to ``data: [DONE]`` or close:
    (names, problem, finish). finish is the last non-null finish_reason a
    choice named (None when none did). names maps each streamed tool-call index to the name its
    deltas assembled; problem is the sanitized message of an in-stream error
    event, or a fixed line when an event is not a completion chunk or the
    stream passed STREAM_LIMIT, else None. As SSE defines and the gateway
    reads it (_Stream.line/dispatch), an event's ``data:`` lines accumulate
    until a blank line dispatches them. When ``accepted`` (a 202 answer),
    each event must also hold at most one choice, index 0, whose delta is an
    assistant one (role absent, null or "assistant"), as the gateway reads
    every chunk (_Stream.chunk); else problem is SHAPE_202_STREAM. A 200
    stream keeps the earlier, lenient reading."""
    names, problem, buffer, total, done, data = {}, None, b'', 0, False, []
    finish = None

    def dispatch():
        """The accumulated data: lines of one event, joined with a line feed."""
        nonlocal problem, done, finish
        if not data:
            return
        payload = b'\n'.join(data)
        data.clear()
        if not payload.strip():
            return
        if payload.strip() == b'[DONE]':
            done = True
            return
        try:
            event = json.loads(payload)
        except ValueError:
            event = None
        if not isinstance(event, dict):
            problem, done = 'a stream event was not a chat.completion.chunk object', True
            return
        if event.get('error'):
            problem = problem or upstream_message(payload, credential)
            return
        choices = event.get('choices') or []
        if accepted and not _one_assistant_choice(choices):
            problem = problem or SHAPE_202_STREAM
        if not isinstance(choices, list):
            return
        for choice in choices:
            if isinstance(choice, dict) and choice.get('finish_reason') is not None:
                finish = choice['finish_reason']
            calls = (choice.get('delta') or {}).get('tool_calls') if isinstance(choice, dict) else None
            for call in calls or []:
                if not isinstance(call, dict):
                    continue
                fragment = (call.get('function') or {}).get('name')
                if isinstance(fragment, str) and fragment:
                    index = call.get('index')
                    key = index if type(index) is int else 0
                    names[key] = names.get(key, '') + fragment

    def feed(line):
        """One SSE line: a blank line dispatches the event, a ``data:`` field
        accumulates (one leading space removed), other fields are skipped."""
        if line.endswith(b'\r'):
            line = line[:-1]
        if not line:
            dispatch()
            return
        field, _, value = line.partition(b':')
        if field != b'data':
            return
        data.append(value[1:] if value.startswith(b' ') else value)

    while not done:
        chunk = response.read1(16384)
        if not chunk:
            break
        total += len(chunk)
        if total > STREAM_LIMIT:
            problem = 'the stream exceeded %d bytes without [DONE]' % STREAM_LIMIT
            break
        *lines, buffer = (buffer + chunk).split(b'\n')
        for line in lines:
            feed(line)
            if done:
                break
    if not done:
        if buffer:
            feed(buffer)
        dispatch()  # close ends the last line and event
    return names, problem, finish


_FQDN = re.compile(r'(?=.{4,253}\Z)([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?\Z')
_PRIVATE = ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16', 'fc00::/7')


def completions_path(path):
    """Whether path is a reviewed completions path: any clean path ending in
    /chat/completions (/v1/chat/completions, or under a provider's prefix
    such as /oai/v1/chat/completions), the gateway's own rule (#1603)."""
    return upstream_policy.endpoint_path(path, upstream_policy.COMPLETIONS_SUFFIX)


def safe_target(url):
    """The reviewed endpoint forms (model_upstream_runtime_upgrade.validate_upstream):
    HTTPS to one lowercase fully qualified DNS name on 443, or plain HTTP to a
    literal private address; always a completions path (completions_path), no
    userinfo, query or fragment."""
    from urllib.parse import urlsplit
    if not isinstance(url, str) or len(url) > 512 or any(ord(c) < 0x21 for c in url):
        return False
    try:
        parts = urlsplit(url)
        port = parts.port
    except ValueError:
        return False
    if (not completions_path(parts.path) or parts.query or parts.fragment or parts.username
            or parts.password or '?' in url or '#' in url):
        return False
    if url.startswith('https://'):
        host = parts.hostname or ''
        return bool(_FQDN.fullmatch(host)) and parts.netloc in (host, host + ':443') and port in (None, 443)
    if not url.startswith('http://') or port is None:
        return False
    try:
        address = ipaddress.ip_address(parts.hostname)
    except (TypeError, ValueError):
        return False
    return any(address.version == n.version and address in n for n in map(ipaddress.ip_network, _PRIVATE))


# The likely remedy for a failed probe, by error class and HTTP status, for a
# team bringing its own endpoint (docs/operations/bring-your-own-model.md).
GUIDE = 'docs/operations/bring-your-own-model.md#troubleshooting'
HINTS = {
    401: 'the upstream refused the credential: pass ' + CREDENTIAL_OPTION + ' with one bearer token the endpoint '
         'accepts as "Authorization: Bearer <token>"',
    403: 'the credential is valid but not allowed this model or endpoint: check the key\'s project, model access '
         'and any source-address allowlist',
    404: 'the model name or the endpoint path is unknown to the upstream: check "model" and that the URL is the '
         'service\'s full Chat Completions path (for example /v1/chat/completions, or under its prefix such as '
         '/oai/v1/chat/completions)',
    400: 'the upstream refused the request shape: check "model" and that it accepts OpenAI Chat Completions with '
         'max_tokens; a model that refuses temperature needs "omitSamplingParameters": true in the upstream document',
    413: 'a proxy in front of the upstream refuses even this small request: raise its body limit (the gateways '
         'send up to 144 KiB, or declare a lower limit of at least 32 KiB as maxRequestBytes)',
    429: 'the upstream is rate limiting or out of quota (the probe already retried inside its window, honouring '
         'Retry-After, as the gateways do): raise the quota or retry later',
}
CLASS_HINTS = {
    'name-resolution': 'this host cannot resolve the name: when only the cluster can, pass ' + SKIP_OPTION,
    'tls': 'the certificate must be valid for the name and chain to a public CA in the system trust store; for '
           'an endpoint whose certificate comes from a private (internal) CA, pass its CA certificates with '
           + install_model_upstream_ca.OPTION,
    'timeout': 'no answer within the probe window: check the address, firewalls and that the model is loaded',
    'connection-refused': 'nothing listens at that address and port',
    'invalid-response': 'the answer is not an OpenAI Chat Completions response with a choices list',
    'streaming-unsupported': 'the endpoint refused the streamed request shape: it must accept stream:true with '
                             'stream_options.include_usage (the gateways send every call streamed)',
    'tool-calls-unsupported': 'the model must answer the benchmark with a read_file tool call: enable tool calling '
                              'on the server (vLLM: --enable-auto-tool-choice --tool-call-parser <parser for the '
                              'model>) or use a model that supports tool calling',
    'parameter-unsupported': 'the endpoint refuses a request parameter: use a model that accepts max_tokens '
                             '(models that require max_completion_tokens instead are not supported)',
}


# The tls remedy when the installation declares a private CA bundle.
PRIVATE_CA_TLS_HINT = ('the certificate must be valid for the name and chain to a CA in '
                       + install_model_upstream_ca.OPTION + ', which is the only trust pool for this endpoint: '
                       'include the CA that issued the server certificate (its root or its issuing intermediate)')


def hint(result, private_ca=False):
    """One remedy for a failed probe result, or None."""
    if private_ca and result.get('errorClass') == 'tls':
        return PRIVATE_CA_TLS_HINT
    status = result.get('httpStatus')
    if result.get('errorClass') == 'http-status' and status in HINTS:
        return HINTS[status]
    if result.get('errorClass') == 'http-status' and isinstance(status, int) and status >= 500:
        return 'the upstream failed or is unavailable: check the model server and anything in front of it'
    return CLASS_HINTS.get(result.get('errorClass'))


def describe(result):
    """One line for people: the error class, the HTTP status and message."""
    parts = [result.get('errorClass', result['status'])]
    if 'httpStatus' in result:
        parts.append('HTTP %d' % result['httpStatus'])
    if result.get('message'):
        parts.append(result['message'])
    line = ': '.join(parts)
    if result.get('retries') or result.get('retryWaitSeconds'):
        line += ' (after %d transient retries, %.1f s waited)' % (result.get('retries', 0),
                                                                    result.get('retryWaitSeconds', 0))
    if result.get('attempts'):
        line += ' (%d attempts: %s)' % (len(result['attempts']), ', '.join(
            '%s %.1f s' % (attempt['outcome'], attempt['seconds']) for attempt in result['attempts']))
    return line


def target(gateway_values):
    """The probe target and credential need of the reviewed modelGateway
    values: (upstream, needs_credential)."""
    upstream = (gateway_values or {}).get('upstream') or {}
    return upstream, bool(upstream.get('credentialSecret'))


EGRESS_REASON = 'model-upstream-egress-mismatch'
# The chart's public TCP 443 rule (templates/execution.yaml,
# verification.yaml): IPv4 0.0.0.0/0 except these networks. An https
# upstream with no cidr reaches only addresses outside them.
PUBLIC_EGRESS_EXCEPT = tuple(ipaddress.ip_network(n) for n in (
    '0.0.0.0/8', '10.0.0.0/8', '100.64.0.0/10', '127.0.0.0/8', '169.254.0.0/16', '172.16.0.0/12',
    '192.168.0.0/16', '224.0.0.0/4', '240.0.0.0/4'))
# The most outside addresses a warning or refusal names.
EGRESS_SHOWN = 8


def egress_networks(upstream):
    """The networks the gateways' egress rule opens for the upstream: its
    cidr and every entry of cidrs (#1603), both validated by the installer."""
    values = ([upstream['cidr']] if upstream.get('cidr') else []) + list(upstream.get('cidrs') or [])
    networks = []
    for value in values:
        try:
            networks.append(ipaddress.ip_network(value, strict=False))
        except (TypeError, ValueError):
            continue
    return networks


# The longest the egress check waits for this host's resolver: it runs before
# the probe and its watchdog, so it has its own deadline.
EGRESS_DNS_SECONDS = 5
_PRIVATE_V6 = tuple(ipaddress.ip_network(n) for n in ('fc00::/7', 'fe80::/10', '::1/128', '::/128'))


def _resolve(resolve, host, seconds=EGRESS_DNS_SECONDS):
    """resolve(host, 443, 0, SOCK_STREAM) in a daemon thread abandoned after
    seconds: the answers, or None when it fails or does not finish."""
    outcome = []

    def run():
        try:
            outcome.append(resolve(host, 443, 0, socket.SOCK_STREAM))
        except Exception:  # any resolver failure: nothing to compare
            outcome.append(None)
    worker = threading.Thread(target=run, daemon=True)
    worker.start()
    worker.join(seconds)
    return outcome[0] if outcome else None


def egress_check(upstream, resolve=socket.getaddrinfo, seconds=EGRESS_DNS_SECONDS):
    """Where this host resolves an https upstream's name (within seconds),
    against the addresses the gateways' egress NetworkPolicy admits for it:
    None when there is nothing to compare (plain HTTP, a literal address, or
    a name that does not resolve here in time, which the probe then
    reports), else {'resolved': n, 'outside': [address, ...], 'declared':
    bool}. Admitted are the listed networks (cidr, cidrs) and, by the public
    TCP 443 rule, any IPv4 address outside PUBLIC_EGRESS_EXCEPT. The public
    rule is IPv4 only, so an IPv6 answer outside the listed networks is not
    admitted. Without a listed network (cidr "") only private, link-local
    or loopback IPv6 answers are reported: a public dual-stack name keeps
    its IPv4 path."""
    from urllib.parse import urlsplit
    url = upstream.get('url')
    if not isinstance(url, str) or not url.startswith('https://'):
        return None
    networks = egress_networks(upstream)
    host = urlsplit(url).hostname
    try:
        ipaddress.ip_address(host or '')
        return None  # a literal address: nothing is resolved
    except ValueError:
        pass
    answers = _resolve(resolve, host, seconds)
    try:
        addresses = sorted({ipaddress.ip_address(answer[4][0].split('%', 1)[0]) for answer in answers or ()},
                           key=lambda a: (a.version, int(a)))
    except (UnicodeError, ValueError, IndexError, TypeError, AttributeError):
        return None
    if not networks:
        addresses = [a for a in addresses if a.version == 4 or any(a in n for n in _PRIVATE_V6)]
    if not addresses:
        return None

    def admitted(address):
        if any(address.version == n.version and address in n for n in networks):
            return True
        return address.version == 4 and not any(address in n for n in PUBLIC_EGRESS_EXCEPT)
    return {'resolved': len(addresses), 'outside': [str(a) for a in addresses if not admitted(a)],
            'declared': bool(networks)}


def _egress_line(check):
    outside = check['outside']
    shown = ', '.join(outside[:EGRESS_SHOWN]) + (', ...' if len(outside) > EGRESS_SHOWN else '')
    return ('the upstream name resolves from this host to %d address(es), %d outside the gateways\' egress rule (%s)'
            % (check['resolved'], len(outside), shown))


EGRESS_REMEDY = ('list every address the name resolves to in the upstream document\'s "cidr" (a list of up to 8 '
                 'private addresses or networks; see docs/operations/bring-your-own-model.md#private-ca-internal-endpoints)')


def egress_warning(report):
    """The warning line for a preflight report whose upstream name also
    resolves outside the egress rule, or None."""
    check = report.get('egress')
    if not check or not check.get('outside'):
        return None
    return ('Warning: ' + _egress_line(check) + ' (' + EGRESS_REASON + '): the gateways\' connections to those '
            'are dropped and each waits out its connect timeout before the next address; ' + EGRESS_REMEDY)


def preflight(gateway_values, credential_file, skip, read_credential, probe_fn=None, resolve=socket.getaddrinfo):
    """The installer's check before any cluster effect. Returns the public
    report for installation.json; raises ValueError naming REASON when the
    upstream does not answer. credential_file is the operator's
    --model-credential-file (read with read_credential, never printed)."""
    upstream, needs_credential = target(gateway_values)
    base = {'url': upstream.get('url'), 'model': upstream.get('model')}
    if skip:
        return dict(base, result='skipped', reason='probe-skipped-by-operator')
    # Before any request (#1603): an https name that resolves only outside
    # the egress rule would leave every gateway connection dropped; one that
    # also resolves outside it makes calls stall on the dropped addresses.
    check = egress_check(upstream, resolve)
    # Only addresses the document declares make a full mismatch fatal; with
    # cidr "" the host's DNS may differ from the cluster's (split DNS), so it
    # only warns.
    if check and check['declared'] and check['outside'] and len(check['outside']) == check['resolved']:
        raise ValueError('Model upstream unreachable from the gateways (' + EGRESS_REASON + '): ' + _egress_line(check)
                         + ', so their egress NetworkPolicy would drop every connection; ' + EGRESS_REMEDY
                         + ', or pass ' + SKIP_OPTION + ' when this host resolves the name differently from the cluster')
    if check and check['outside']:
        base['egress'] = {k: check[k] for k in ('resolved', 'outside')}
    credential = None
    if needs_credential:
        if credential_file is None:
            # The token exists only in the cluster Secret: never read it.
            return dict(base, result='skipped', reason=CREDENTIAL_UNAVAILABLE)
        credential = read_credential(credential_file)
    result = (probe_fn or probe)(upstream, credential)
    if result['status'] != 'reachable':
        remedy = hint(result, private_ca=bool(upstream.get('caBundle')))
        raise ValueError('Model upstream unavailable (' + REASON + '): ' + describe(result)
                         + ('; likely cause: ' + remedy + ' (' + GUIDE + ')' if remedy else '')
                         + '; the model gateways would fail their startup benchmark and the rollout would time out. '
                         'Fix the upstream or select another model (' + DOCS + '), or pass ' + SKIP_OPTION
                         + ' when this host cannot reach an upstream the cluster can')
    return dict(base, result='reachable', **{k: result[k] for k in ('httpStatus', 'seconds', 'retries', 'retryWaitSeconds',
                                                                    'attempts')
                                             if k in result})


def plan_report(gateway_values, skip):
    """What local will check, without any network access."""
    upstream, needs_credential = target(gateway_values)
    report = {'url': upstream.get('url'), 'model': upstream.get('model')}
    if upstream.get('caBundle'):
        # The probe and the gateways trust only this bundle (#1594).
        report['caBundle'] = install_model_upstream_ca.report(upstream['caBundle'])
    if skip:
        return dict(report, probe='skipped', reason='probe-skipped-by-operator')
    report.update(probe='before-chart', seconds=min(PROBE_SECONDS, int(upstream.get('seconds') or PROBE_SECONDS)),
                  attempts=PROBE_ATTEMPTS)
    if needs_credential:
        # plan takes no credential: local sends --model-credential-file, and
        # without it skips the probe (CREDENTIAL_UNAVAILABLE).
        report['credential'] = 'model-credential-file'
    return report


def credential_warning(report):
    if report.get('reason') == CREDENTIAL_UNAVAILABLE:
        return ('Warning: model upstream not probed (' + CREDENTIAL_UNAVAILABLE + '): its credential is only in the '
                'cluster Secret, which the installer does not read; pass ' + CREDENTIAL_OPTION + ' to probe it')
    return None


def _terminated(status):
    for key in ('state', 'lastState'):
        terminated = (status.get(key) or {}).get('terminated')
        if terminated:
            return key, terminated
    return None, None


def classify(message):
    """The reason a gateway termination message names: REASON (the model
    could not be called), BENCHMARK_REASON (any other benchmark failure), or
    None. Accepts the line the gateway writes and, from an image without it,
    the benchmark's JSON log events."""
    if not isinstance(message, str):
        return None
    if message.startswith(REASON) or '"reason": "model unavailable"' in message:
        return REASON
    if message.startswith(BENCHMARK_REASON) or '"model-benchmark-failed"' in message:
        return BENCHMARK_REASON
    return None


def _gateway_message(message, classified):
    """The line to show: the gateway's own line, or for old-image logs the
    last benchmark failure event's reason and upstream class."""
    if not isinstance(message, str):
        return None
    if message.startswith((REASON, BENCHMARK_REASON)):
        return sanitize(message.splitlines()[0], limit=240)
    for line in reversed(message.splitlines()):
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if isinstance(event, dict) and event.get('event') == 'model-benchmark-failed':
            detail = sanitize(str(event.get('reason', '')), limit=120)
            upstream = sanitize(str(event.get('upstream', '')), limit=60)
            return (classified or BENCHMARK_REASON) + ': ' + detail + (' (' + upstream + ')' if upstream else '')
    return None


def container_states(pods, gateway_only=False):
    """Containers that are not ready, or are gateways that restarted, with
    their waiting reason, restarts and last termination (reason, exit code;
    the message only for a model gateway, whose output is bounded events)."""
    states = []
    for pod in pods:
        name = pod.get('metadata', {}).get('name')
        labels = pod.get('metadata', {}).get('labels') or {}
        status = pod.get('status') or {}
        for status_key in ('initContainerStatuses', 'containerStatuses'):
            for item in status.get(status_key) or []:
                gateway = item.get('name') == GATEWAY_CONTAINER
                if gateway_only and not gateway:
                    continue
                if item.get('ready') and not (gateway and item.get('restartCount')):
                    continue
                if status_key == 'initContainerStatuses' and ((item.get('state') or {}).get('terminated') or {}).get('exitCode') == 0:
                    continue
                entry = {'pod': name, 'container': item.get('name'), 'ready': bool(item.get('ready')),
                         'restarts': item.get('restartCount', 0)}
                component = labels.get('app.kubernetes.io/component') or labels.get('app.kubernetes.io/name')
                if component:
                    entry['component'] = component
                waiting = (item.get('state') or {}).get('waiting')
                if waiting and waiting.get('reason'):
                    entry['waiting'] = sanitize(waiting['reason'], limit=60)
                when, terminated = _terminated(item)
                if terminated:
                    entry['terminated'] = {'reason': sanitize(terminated.get('reason', ''), limit=60),
                                           'exitCode': terminated.get('exitCode')}
                    if gateway:
                        classified = classify(terminated.get('message'))
                        line = _gateway_message(terminated.get('message'), classified)
                        if classified:
                            entry['reason'] = classified
                        if line:
                            entry['terminated']['message'] = line
                if gateway and item.get('ready') and terminated:
                    # Running again since after its last exit. The gateway
                    # container has no readiness probe, so this alone does not
                    # show that its new benchmark passed: the doctor confirms
                    # it from the container's own log (#1126).
                    started = _epoch(((item.get('state') or {}).get('running') or {}).get('startedAt'))
                    finished = _epoch(terminated.get('finishedAt'))
                    if started is not None and finished is not None and started >= finished:
                        entry['startedAfterExit'] = True
                states.append(entry)
    return states


def gateway_states(pods):
    return container_states(pods, gateway_only=True)


def gateway_pods(pods):
    """How many pods report a model-gateway container status at all (a
    Pending pod without container statuses reports none)."""
    return sum(1 for pod in pods if any(item.get('name') == GATEWAY_CONTAINER
                                        for item in (pod.get('status') or {}).get('containerStatuses') or []))


def rollout_failure(run, kubectl, namespace):
    """After a failed rollout: the failing pods' states (read-only) and the
    named reason when a gateway's startup benchmark is the cause. Returns
    (states, reason); never raises."""
    try:
        result = run(kubectl + ['get', 'pods', '-n', namespace, '-o', 'json'], capture_output=True, check=False,
                     timeout=60)
        pods = json.loads(result.stdout).get('items', []) if result.returncode == 0 and result.stdout.strip() else []
    except (OSError, ValueError, subprocess.SubprocessError):
        return [], None
    states = container_states(pods)
    # A gateway that recovered keeps its earlier termination: only a gateway
    # that is not ready now can be the cause.
    reasons = {s.get('reason') for s in states if not s['ready']}
    reason = REASON if REASON in reasons else BENCHMARK_REASON if BENCHMARK_REASON in reasons else None
    return states, reason


def rollout_summary(states, reason):
    """Lines for standard error naming each failing container."""
    lines = []
    for state in states:
        parts = [state['pod'] + '/' + state['container'], 'restarts=%s' % state.get('restarts', 0)]
        if state.get('waiting'):
            parts.append('waiting=' + state['waiting'])
        terminated = state.get('terminated')
        if terminated:
            parts.append('terminated=%s(exit %s)' % (terminated.get('reason') or 'unknown', terminated.get('exitCode')))
            if terminated.get('message'):
                parts.append(terminated['message'])
        lines.append('  ' + ' '.join(parts))
    if reason == REASON:
        lines.append('The model gateways cannot call the configured model (' + REASON + '): fix the upstream or select '
                     'another model (' + DOCS + '), then rerun ./install.sh local')
    elif reason == BENCHMARK_REASON:
        lines.append('A model gateway failed its startup benchmark (' + BENCHMARK_REASON + '); see ' + DOCS)
    return lines


def _epoch(value):
    """Seconds since the epoch of a Kubernetes RFC 3339 timestamp, or None."""
    import datetime
    if not isinstance(value, str):
        return None
    try:
        return datetime.datetime.strptime(value, '%Y-%m-%dT%H:%M:%SZ').replace(
            tzinfo=datetime.timezone.utc).timestamp()
    except ValueError:
        return None


def fresh_unavailable(pods, since):
    """The model gateway containers that are not ready and whose termination
    named REASON and finished at or after since (seconds since the epoch):
    the signal to stop waiting for a rollout (#1125). Only a container
    instance that both started and terminated after the wait started counts:
    a termination from before the wait, or an instance that started before it
    and is still finishing a benchmark against the pre-fix upstream (a pod
    of an earlier, failed rollout on a rerun), never stops the rollout."""
    failing = []
    for pod in pods:
        for item in (pod.get('status') or {}).get('containerStatuses') or []:
            if item.get('name') != GATEWAY_CONTAINER or item.get('ready'):
                continue
            for key in ('state', 'lastState'):
                terminated = (item.get(key) or {}).get('terminated') or {}
                finished = _epoch(terminated.get('finishedAt'))
                started = _epoch(terminated.get('startedAt'))
                if (classify(terminated.get('message')) == REASON and finished is not None
                        and started is not None and started >= since and finished >= since):
                    failing.append(pod.get('metadata', {}).get('name'))
                    break
    return failing
