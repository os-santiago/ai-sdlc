"""Model backend adapters behind one loopback completion contract.

The worker and verifier always speak the same authenticated, bounded
OpenAI-style chat-completions contract to their loopback gateway. The gateway
validates every request with the shared contract, then hands it to exactly one
adapter selected by the installation:

  agent-cli  a local agent CLI used as a completion model (Codex CLI today)
  openai     any OpenAI-compatible Chat Completions endpoint (llama.cpp,
             vLLM, Ollama, LM Studio, LiteLLM, hosted OpenAI-compatible APIs)
  anthropic  the Anthropic Messages API (or a compatible proxy)

Adapters never execute tools: proposed calls are normalized and bounded by
``assistant_message`` and executed only by SCC. The hunk counts of proposed
``edit_file`` patches, redundant metadata models often get wrong, are then
recomputed from the hunk bodies (``recount_edit_patches``). An adapter receives only the
validated messages and tool schemas, plus the single upstream URL, model alias
and optional credential the installation configured. Adding a provider means
adding one class to ``ADAPTERS``; the gateway, worker and chart are unchanged.

The ``openai`` adapter streams from its upstream (``stream: true``) and
assembles the same final message the non-streaming contract returns, so it can
stop a degenerate generation (``DegenerateGuard``) as soon as it starts,
instead of waiting for it to run to ``max_tokens``. It then retries the same
request at most once, inside the same call budget.

Every adapter also refuses, once per call, a ``write_file`` that would replace
a whole file which existed before the conversation (``RewriteGuard``), judged
only from the request's own messages. The ``openai`` adapter stops such a
stream as soon as the call's path is known. It also refuses a ``write_file``
to a new path whose content copies a file the model read (the copy guard),
as soon as enough content has streamed, and an ``edit_file`` whose patches
delete much of a file the model read (the destructive-edit guard). Such a
patch is stopped at a completed hunk only while it has added no non-trivial
line and the next hunk's header declares fewer new lines than old ones;
otherwise it is judged when it ends. The request is then repeated with one
short correction appended, inside the same call budget; one such retry per
call in total, and a second refusal is passed through unchanged (fail open).

Every upstream body is compact UTF-8 JSON (``encode_payload``), so it is at
most the validated request plus the adapter's fixed framing
(``UPSTREAM_OVERHEAD_BYTES``), and never larger than the upstream's limit: the
installation's declared ``AI_SDLC_MODEL_UPSTREAM_MAX_REQUEST_BYTES``, bounded
by ``MAX_UPSTREAM_REQUEST_BYTES`` (``Adapter.send``). A body over that limit
has its earlier tool results replaced by a fixed marker, oldest first, as the
mailbox does, except that the newest result is always kept (``fit_payload``);
one that still does not fit is refused before
anything is sent (``UpstreamRequestTooLarge``). An upstream refusal on size
(HTTP 413, or a 400 recognizable as one) is retried once with the body
compacted to three quarters of its size, inside the same call budget.

An HTTPS upstream is verified against the image's system trust store, unless
the installation declares a private CA bundle
(``AI_SDLC_MODEL_UPSTREAM_CA_FILE``, ``upstream_tls_context``): that bundle is
then the upstream connection's only trust pool. Hostname verification, TLS
1.2 or later, no proxy and no redirects hold either way.
"""
import http.client
import ipaddress
import json
import os
import re
import socket
import ssl
import threading
import time
import urllib.error
import urllib.request
from collections import namedtuple
from dataclasses import dataclass, field
from urllib.parse import urlsplit

from codexcli_openai_wrapper import (MAX_REQUEST_BYTES, MAX_RESPONSE_BYTES, MAX_UPSTREAM_REQUEST_BYTES,
                                     UpstreamRequestTooLarge, assistant_message, encoded_size, validate_request)
# Retry-After is read once, by the shared upstream policy (also the startup
# benchmark's and the installer probe's); its names stay importable here.
from upstream_policy import (ACCEPTED_STATUS, COMPLETION_STATUSES, COMPLETIONS_SUFFIX, FINISHED_202_ANTHROPIC,
                             FINISHED_202_OPENAI, MESSAGES_SUFFIX, RETRY_AFTER_DIGITS,  # noqa: F401
                             RETRY_AFTER_MAX, RETRY_AFTER_TOO_LONG, SAMPLING_PARAMETERS, STALL_FAILURE, endpoint_path,
                             rate_limit_reset, retry_after)

# The accepted answers, all SSE streams, an adapter must have seen before a
# stall cap may apply to it (issue #1857, ``Adapter.streams_reliably``); the
# startup benchmark alone gives six.
STREAM_EVIDENCE = 3
# The worker/verifier broker allows the gateway timeout + 30 s (bounded at 600).
UPSTREAM_SECONDS_MAX = 570
# The startup benchmark derives timeouts of at least 30 s.
UPSTREAM_SECONDS_MIN = 30
# Explicit RFC 1918 / ULA ranges; ipaddress.is_private also admits
# documentation and other special ranges.
PRIVATE_NETWORKS = tuple(ipaddress.ip_network(n) for n in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"))
MODEL_ALIAS = re.compile(r"[A-Za-z0-9._:/-]{1,128}\Z")
# Some models emit an inline reasoning block even with thinking disabled.
THINK = re.compile(r"\A\s*<think>.*?</think>\s*", re.S)
MAX_CREDENTIAL_BYTES = 4096
# The installation's private CA bundle (tools/install_model_upstream_ca.py
# validates it at install with the same bounds).
UPSTREAM_CA_ENV = "AI_SDLC_MODEL_UPSTREAM_CA_FILE"
MAX_CA_BUNDLE_BYTES = 65536
MAX_CA_CERTIFICATES = 16
CA_BLOCK = re.compile(r"-----BEGIN CERTIFICATE-----[A-Za-z0-9+/=\s]+?-----END CERTIFICATE-----")
# The upstream's largest request body, declared by the installation (optional;
# issue #1015). Without it the gateway's own ceiling applies
# (MAX_UPSTREAM_REQUEST_BYTES); a larger declaration is bounded by it. Below
# the minimum the system prompt and tool definitions alone may not fit.
UPSTREAM_MAX_REQUEST_ENV = "AI_SDLC_MODEL_UPSTREAM_MAX_REQUEST_BYTES"
# The installation's omitSamplingParameters (issue #1603; optional, default
# false): "true" never sends upstream_policy.SAMPLING_PARAMETERS.
OMIT_SAMPLING_ENV = "AI_SDLC_MODEL_UPSTREAM_OMIT_SAMPLING"
UPSTREAM_MAX_REQUEST_MIN = 32 * 1024
UPSTREAM_MAX_REQUEST_MAX = 16 * 1024 * 1024
# One more attempt after an upstream refusal on size, with the body compacted
# to SIZE_RETRY_FRACTION of the refused size, only when at least this much of
# the call budget remains (a size refusal comes back at once).
SIZE_RETRIES = 1
SIZE_RETRY_FRACTION = 0.75
SIZE_RETRY_MIN_SECONDS = 30
# An upstream 400 is a size refusal when its first bytes say so, or when the
# body was larger than MAX_REQUEST_BYTES: the remote model bridge kit before
# #1015 (Caddy ``request_body max_size 128KiB``) refuses such a body with a
# bare 400.
SIZE_ERROR_BYTES = 512
SIZE_REFUSAL = re.compile(rb"too large|too big|max_size|maximum size|size limit|body limit|request entity", re.I)
# Hunk-count repair (``recount_edit_patches``). The tool-argument bound of
# ``assistant_message`` is 32 KiB, so this never skips a call it admitted.
EDIT_TOOL = "edit_file"
MAX_EDIT_ARGUMENT_BYTES = 32 * 1024
MAX_EDIT_HUNKS = 512
# SCC's own header check; starts and counts are bounded to nine digits.
HUNK_HEADER = re.compile(r"@@ -(\d{1,9})(?:,(\d{1,9}))? \+(\d{1,9})(?:,(\d{1,9}))? @@((?: .*)?)\Z", re.A | re.S)
FILE_HEADER = re.compile(r"(?:---|\+\+\+)\s")
NO_NEWLINE = "\\ No newline at end of file"
# Streaming (``openai`` adapter). Each SSE event carries one token or so with
# its JSON envelope (about 300 bytes against llama.cpp), so the raw stream of a
# 8,192-token answer is about 2.5 MiB; the assembled message keeps the
# non-streaming bound (MAX_RESPONSE_BYTES).
MAX_STREAM_BYTES = 32 * MAX_RESPONSE_BYTES
MAX_STREAM_LINE_BYTES = MAX_RESPONSE_BYTES
MAX_STREAM_CALLS = 8
# One retry after a degenerate answer, only when at least this much of the
# call budget remains: a shorter retry could not produce a useful answer, and
# failing as ``degenerate`` names the cause better than a later ``deadline``.
DEGENERATE_RETRIES = 1
DEGENERATE_RETRY_MIN_SECONDS = 10
# Rewrite guard (``RewriteGuard``): SCC's tool names and argument keys.
READ_TOOL, WRITE_TOOL = "read_file", "write_file"
REWRITE_GUARD_ENV = "AI_SDLC_MODEL_GATEWAY_REWRITE_GUARD"
REWRITE_RETRIES = 1
REWRITE_RETRY_MIN_SECONDS = DEGENERATE_RETRY_MIN_SECONDS
MAX_GUARD_PATH_CHARS = 1024
# The path text repeated to the model in the correction.
MAX_CORRECTION_PATH_CHARS = 200
# A streamed write_file whose "path" is not among the leading scalar keys of
# its first bytes is judged on the final message instead.
REWRITE_SCAN_CHARS = 4096
_JSON_STRING = r'"(?:[^"\\]|\\.)*"'
_JSON_SCALAR = _JSON_STRING + r"|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|true|false|null"
STREAMED_PATH = re.compile(r'\s*\{\s*(?:%s\s*:\s*(?:%s)\s*,\s*)*"path"\s*:\s*(%s)\s*[,}]' % (_JSON_STRING, _JSON_SCALAR, _JSON_STRING), re.S)
# SCC reports a failed tool as "Error: ..." or "[ERROR] ...". These failures
# happen only after SCC has opened the file, so they still prove it exists.
TOOL_ERROR_PREFIXES = ("Error:", "[ERROR]")
EXISTING_FILE_ERRORS = ("Patch does not match file content", "Patch produces no changes",
                        "File too large", "exceeds file length")
CORRECTION = ("write_file on the existing file %s was refused: it would replace the whole file and drop "
              "what you do not repeat. Change it with edit_file (a unified diff), or put new code and new "
              "tests in a new file.")
# Copy guard (``_CopyWatch``). A new file's content is judged on its distinct
# non-trivial lines (whitespace runs collapsed; at least 4 letters or digits,
# so braces, blank lines and short imports such as "os" never count). Once it
# has at least COPY_MIN_LINES of them, it is a copy of one read file when that
# file holds at least COPY_MIN_MATCHED of them and at least COPY_FRACTION of
# all of them. A new test file shares its package clause, imports and a few
# table-test lines with its neighbours (about 10 to 15 distinct lines), far
# below both bounds; a copied file matches nearly every line.
COPY_MIN_LINES = 40
COPY_MIN_MATCHED = 30
COPY_FRACTION = 0.6
COPY_LINE_MIN_ALNUM = 4
COPY_LINE_MAX_CHARS = 1024
# Distinct lines tracked per streamed file; past it, the content is left alone.
COPY_MAX_LINES = 4096
HEX_DIGITS = frozenset("0123456789abcdefABCDEF")
COPY_CONTENT = re.compile(r'"content"\s*:\s*"')
# SCC's note after a read: "[N lines total]" or "[N lines shown, M total. ...]".
# SCC shortens an old tool output to its first and last 300 characters around
# this marker (pruneMessageHistory); the cut lines simply match nothing.
PRUNED_NOTE = re.compile(r"\n\n\.\.\. \[Tool output of \d+ characters truncated to save context window\] \.\.\.\n\n")
READ_NOTE = re.compile(r"\n\n\[\d+ lines (?:total|shown, \d+ total\. [^\n]*)\]\Z")
# The same note, capturing the file's total line count.
READ_TOTAL = re.compile(r"\n\n\[(?:(\d{1,9}) lines total|\d{1,9} lines shown, (\d{1,9}) total\. [^\n]*)\]\Z")
# Destructive-edit guard (``destructive``). Counted in lines of code (lines
# with at least 4 letters or digits, ``copy_line``) on every side, the model's
# edits of a read file since its latest read are destructive when they remove
# at least DELETE_MIN_LINES of them, at least DELETE_FRACTION of the file's
# (SCC's read note gives the line total even for a partial read; the share of
# code among the lines shown scales it), and at least DELETE_MIN_NET more
# than they add. Replacing a block with a block of
# similar size never qualifies, nor does moving a block within the file; a
# targeted fix removes a few lines.
DELETE_MIN_LINES = 30
DELETE_FRACTION = 0.4
DELETE_MIN_NET = 30
EDIT_PATCH = re.compile(r'"patch"\s*:\s*"')
DELETE_CORRECTION = ("edit_file on %s was refused: your edits delete %d of its %d lines of code. Keep existing code and "
                     "tests; change only the lines the issue needs, and add new code without removing what is there, "
                     "unless the issue asks you to move or remove it. To move code to another file, write it there "
                     "in the same answer.")
COPY_CORRECTION = ("write_file to %s was refused: it repeats content of %s that already exists. Write only "
                   "the new code and tests the issue asks for; never copy existing tests or code into a new file, "
                   "unless the issue asks you to move it: then also remove it from %s with edit_file in the same answer.")


@dataclass
class Completion:
    """One bounded assistant message plus what the backend reported about it."""
    message: dict
    prompt_tokens: int = 0
    completion_tokens: int = 0
    estimated: bool = True
    usage: dict = field(default_factory=dict)
    edit_patches_recounted: int = 0
    degenerate_retries: int = 0
    rewrite_retries: int = 0
    rewrite_passed: int = 0
    copy_retries: int = 0
    copy_passed: int = 0
    delete_retries: int = 0
    delete_passed: int = 0
    # The upstream HTTP status that answered this message (200 or 202, issue
    # #1829); None when no HTTP upstream did (the agent CLI).
    upstream_status: int = None


def _hunks(lines):
    """One pass over a patch's lines: each hunk's header match and its counted
    body (old, new, trailing blank lines). ``None`` when anything is ambiguous."""
    hunks, preamble_headers, current = [], 0, None
    for index, line in enumerate(lines):
        if line.startswith("@@"):
            match = HUNK_HEADER.match(line)
            if match is None or len(hunks) == MAX_EDIT_HUNKS:
                return None
            current = {"index": index, "match": match, "old": 0, "new": 0, "blank": 0}
            hunks.append(current)
        elif current is None:
            # Before the first hunk: optional metadata and one file's header.
            preamble_headers += bool(FILE_HEADER.match(line))
        elif line == "":
            current["blank"] += 1
        elif line[0] == "\\":
            if line != NO_NEWLINE or current["blank"]:
                return None
        elif line[0] not in " +-":
            return None
        elif FILE_HEADER.match(line):
            # jsdiff starts a new file at any "--- " or "+++ " line; a removed
            # "-- x" or added "++ x" line is ambiguous with it, so leave it.
            return None
        else:
            # Blank lines followed by more body are context lines.
            current["old"] += current["blank"] + (line[0] != "+")
            current["new"] += current["blank"] + (line[0] != "-")
            current["blank"] = 0
    if not hunks or preamble_headers > 2:
        return None
    return hunks


def recount_patch(patch):
    """Returns ``patch`` with its hunk headers' counts recomputed from the hunk
    bodies, or ``None`` when nothing needs repair or anything is ambiguous.

    The counts are redundant metadata: SCC's parser (jsdiff ``parsePatch`` and
    a strict header check) reads exactly as many body lines as they declare,
    so a wrong count makes a correct edit unusable. Context lines (' ', or a
    bare empty line, a common model omission) count on both sides, '-' on the
    old side, '+' on the new side, the no-newline marker on neither. Starts,
    section text and every other line are kept byte for byte. Blank lines
    ending a hunk are counted only when the declared counts already include
    them: the parser skips them otherwise, and context after the last change
    never alters the result.

    ``None`` (leave the patch unchanged) when: the patch is over the bound or
    holds a carriage return; it has no hunk or more than one file; a line
    starting with ``@@`` is not a well-formed header; a body line has an
    unknown prefix or is an unknown backslash line; a hunk counts no line;
    the declared counts are already consistent; or a recount would change
    whether a side is empty (which changes the meaning of its start) or
    contradict a start of 0. Linear in the patch size."""
    if (not isinstance(patch, str) or len(patch.encode()) > MAX_EDIT_ARGUMENT_BYTES
            or "\r" in patch):
        return None
    lines = patch.split("\n")
    if lines[-1] == "":
        lines.pop()  # the patch's final newline, not an empty line
    hunks = _hunks(lines)
    if hunks is None:
        return None
    headers = {}
    for hunk in hunks:
        match, old, new = hunk["match"], hunk["old"], hunk["new"]
        old_start, new_start = int(match.group(1)), int(match.group(3))
        declared_old = int(match.group(2)) if match.group(2) is not None else 1
        declared_new = int(match.group(4)) if match.group(4) is not None else 1
        if old == 0 and new == 0:
            return None
        surplus = declared_old - old
        if surplus == declared_new - new and 0 <= surplus <= hunk["blank"]:
            continue  # consistent: the parser reads `surplus` trailing blanks
        if ((old == 0) != (declared_old == 0) or (new == 0) != (declared_new == 0)
                or (old_start == 0 and old != 0) or (new_start == 0 and new != 0)):
            return None
        headers[hunk["index"]] = "@@ -%d,%d +%d,%d @@%s" % (old_start, old, new_start, new, match.group(5))
    if not headers:
        return None
    for index, header in headers.items():
        lines[index] = header
    return "\n".join(lines) + ("\n" if patch.endswith("\n") else "")


def recount_edit_patches(message):
    """Repairs the hunk counts of ``edit_file`` proposals in a bounded assistant
    message, in place, and returns how many calls were repaired. Every other
    call, and every call whose patch is not repaired, keeps its exact argument
    bytes; a repaired call keeps all its other keys and values."""
    repaired = 0
    for call in message.get("tool_calls") or []:
        try:
            repaired += _recount_call(call)
        except Exception:  # a repair never fails the call; the call stays as sent
            continue
    return repaired


def _recount_call(call):
    """Repairs one call in place; 1 when repaired, else 0 with no change."""
    function = call.get("function") if isinstance(call, dict) else None
    if not isinstance(function, dict) or function.get("name") != EDIT_TOOL:
        return 0
    raw = function.get("arguments")
    if not isinstance(raw, str) or len(raw.encode()) > MAX_EDIT_ARGUMENT_BYTES:
        return 0
    try:
        arguments = json.loads(raw)
    except (ValueError, RecursionError):
        return 0
    patch = recount_patch(arguments.get("patch")) if isinstance(arguments, dict) else None
    if patch is None:
        return 0
    arguments["patch"] = patch
    encoded = json.dumps(arguments, ensure_ascii=False)
    if len(encoded.encode()) > MAX_EDIT_ARGUMENT_BYTES:
        return 0
    function["arguments"] = encoded
    return 1


class DegenerateCompletion(ValueError):
    """A generation that degenerated into one repeated character or short
    unit. ``degenerate_retries`` is how many retries were spent on it."""
    def __init__(self, retries=0):
        super().__init__("degenerate completion")
        self.degenerate_retries = retries


class DegenerateGuard:
    r"""Detects a generation that has degenerated into repetition, while it
    streams, from a bounded tail of each generated text (the content, any
    reasoning text, and each tool call's arguments, kept separately).

    Observed fault: a local GPU backend turned the content into ``?`` (and, in
    another capture, ``G``) repeated until ``max_tokens``. A text is
    degenerate when it ends with:

      * one non-whitespace character repeated: 256 times (``RUN``, e.g.
        ``?``), 512 times for an ASCII letter or digit (``ALNUM_RUN``), 1,024
        times for a separator (``SEPARATOR_RUN``); or
      * a unit of 2 to 4 characters, not only whitespace, repeated over the
        last ``WINDOW`` (1,024) characters with no line break in them.

    Code and data repeat, so the bounds are chosen above what one line of
    source plausibly holds. A line break (a raw newline, or the ``\n`` escape
    inside JSON tool arguments) clears both checks, so a separator line of any
    length followed by a newline never accumulates. Letters and digits get 512
    because one-line data literals repeat them: base64 of zero bytes
    (``AAAA``), hex of zeros or ``ff``, a ``"a" * n`` literal written out; the
    cost is that a letter loop (the observed ``G``) is stopped after 512
    single-character tokens instead of 256. Separators (``-=#*/_~.+|`` and
    the Unicode box-drawing block, e.g. ``─═│║┄┈``) get 1,024: comment rules
    and table borders. Units get 1,024 so minified literals (``0,`` repeated,
    ``|---`` table rules) up to that length pass. Runs of whitespace are never
    flagged (indentation and alignment repeat legitimately). Each check is a
    constant amount of work per streamed delta."""
    RUN = 256
    ALNUM_RUN = 512
    SEPARATOR_RUN = 1024
    WINDOW = 1024
    UNITS = (2, 3, 4)
    SEPARATORS = frozenset("-=#*/_~.+|") | frozenset(map(chr, range(0x2500, 0x2580)))
    ALNUM = frozenset("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789")
    KEEP = 1024

    def __init__(self):
        self.tails = {}

    def feed(self, channel, text):
        """Appends ``text`` to ``channel``; True when it is now degenerate."""
        if not text:
            return False
        tail = (self.tails.get(channel, "") + text)[-self.KEEP:]
        self.tails[channel] = tail
        return self.degenerate(tail)

    @classmethod
    def degenerate(cls, tail):
        last = tail[-1:]
        if not last:
            return False
        if not last.isspace():
            run = len(tail) - len(tail.rstrip(last))
            bound = cls.SEPARATOR_RUN if last in cls.SEPARATORS else cls.ALNUM_RUN if last in cls.ALNUM else cls.RUN
            if run >= bound:
                return True
        if len(tail) < cls.WINDOW:
            return False
        window = tail[-cls.WINDOW:]
        if "\n" in window or "\\n" in window:
            return False
        for size in cls.UNITS:
            unit = tail[-size:]
            if not unit.strip() or len(set(unit)) == 1:
                continue  # whitespace, or a single character (checked above)
            if window[size:] == window[:-size]:
                return True
        return False


class RewriteRefused(ValueError):
    """A proposed ``write_file`` the guard refused while it streamed: a whole
    rewrite of a pre-existing file, or a new file copying one the model read
    (``refusal``, a ``Refusal``)."""
    def __init__(self, refusal):
        super().__init__("rewrite refused")
        self.refusal = refusal
        self.path = refusal.path


# kind: "rewrite", "copy" or "delete"; source: the read file a copy repeats,
# (removed, total) lines for a destructive edit, or None.
Refusal = namedtuple("Refusal", "kind path source")


def guard_path(path):
    """The path the rewrite guard compares: "." segments (a leading "./") and
    repeated separators removed, nothing else resolved. ``None`` when the
    value is not a usable path."""
    if not isinstance(path, str) or not path or len(path) > MAX_GUARD_PATH_CHARS or "\x00" in path:
        return None
    parts = [part for part in path.split("/") if part not in ("", ".")]
    if not parts:
        return None
    return ("/" if path.startswith("/") else "") + "/".join(parts)


def _call_arguments(call):
    """(tool name, normalized path, arguments) of one OpenAI-shaped tool
    call, or (None, None, None) when it has no usable name and path."""
    function = call.get("function") if isinstance(call, dict) else None
    raw = function.get("arguments") if isinstance(function, dict) else None
    if not isinstance(raw, str) or not isinstance(function.get("name"), str):
        return None, None, None
    try:
        arguments = json.loads(raw)
    except (ValueError, RecursionError):
        return None, None, None
    path = guard_path(arguments.get("path")) if isinstance(arguments, dict) else None
    return (function["name"], path, arguments) if path is not None else (None, None, None)


def _call_target(call):
    """(tool name, normalized path) of one tool call, or (None, None)."""
    return _call_arguments(call)[:2]


def _shown(path):
    """A path bounded, its non-printable characters replaced, and quoted as a
    JSON string so it reads as data, never as instructions."""
    shown = "".join(c if c.isprintable() else "?" for c in path[:MAX_CORRECTION_PATH_CHARS])
    shown += "..." if len(path) > MAX_CORRECTION_PATH_CHARS else ""
    return json.dumps(shown, ensure_ascii=False)


def correction_text(path):
    """The fixed correction for a refused rewrite of ``path``."""
    return CORRECTION % _shown(path)


def copy_correction_text(path, source):
    """The fixed correction for a new file ``path`` that copies ``source``."""
    return COPY_CORRECTION % (_shown(path), _shown(source), _shown(source))


def delete_correction_text(path, removed, total):
    """The fixed correction for a destructive edit of ``path``."""
    return DELETE_CORRECTION % (_shown(path), removed, total)


class PatchLines:
    """Classifies a unified diff's lines in order. Before the first hunk
    header ("@@") every line is preamble, so the "---"/"+++" file headers
    are never counted. Inside hunks every line starting with "-" is a removed
    line, including "-- x" and "--- x" (a removed line that itself starts
    with "-- "), and every line starting with "+" an added one. A multi-file
    patch (which SCC refuses) is counted as one: its later headers are
    indistinguishable from such lines. ``meaningful_removed`` and
    ``meaningful`` count the removed and added lines that are not trivial
    (``copy_line``): the destructive-edit bounds count lines of code on both
    sides, so neither braces nor blank-line padding tip them. ``feed`` returns True when a line starts a hunk after an
    earlier one: the earlier hunk is complete."""
    def __init__(self):
        self.in_hunk, self.removed, self.added, self.meaningful = False, 0, 0, 0
        self.meaningful_removed = 0
        self.removed_lines, self.added_lines = [], []

    def close(self):
        """Ends the patch (nothing is pending)."""

    def feed(self, line):
        if line.startswith("@@"):
            completed, self.in_hunk = self.in_hunk, True
            return completed
        if not self.in_hunk:
            return False
        if line.startswith("-"):
            self.removed += 1
            if copy_line(line[1:]) is not None:
                self.meaningful_removed += 1
            if len(self.removed_lines) < COPY_MAX_LINES:
                self.removed_lines.append(line[1:])
        elif line.startswith("+"):
            self.added += 1
            if copy_line(line[1:]) is not None:
                self.meaningful += 1
            if len(self.added_lines) < COPY_MAX_LINES:
                self.added_lines.append(line[1:])
        return False


def moved_within(removed_lines, added_lines):
    """How many removed lines come back as added lines (a block moved within
    the same file), matched one for one as the copy guard compares lines.
    Trivial lines (braces, blank lines) never match: any edit moves those."""
    added = {}
    for line in filter(None, map(copy_line, added_lines)):
        added[line] = added.get(line, 0) + 1
    matched = 0
    for line in removed_lines:
        key = copy_line(line)
        if key is not None and added.get(key):
            added[key] -= 1
            matched += 1
    return matched


def net_removed(removed_lines, added_lines):
    """The removed lines that do not come back as added lines of the same
    file, matched one for one as ``moved_within`` matches them."""
    added = {}
    for line in filter(None, map(copy_line, added_lines)):
        added[line] = added.get(line, 0) + 1
    remaining = []
    for line in removed_lines:
        key = copy_line(line)
        if key is not None and added.get(key):
            added[key] -= 1
        else:
            remaining.append(line)
    return remaining


def patch_counts(patches, lines=None):
    """(removed, added) lines of code of ``patches`` taken together, after
    discounting removed lines that come back as added ones (a block moved
    within the file). ``lines``, when given, collects the removed lines that
    remain after that discount."""
    removed, added = [], []
    removed_count = added_count = 0
    for patch in patches:
        parsed = PatchLines()
        for line in patch.split("\n"):
            parsed.feed(line)
        removed += parsed.removed_lines
        added += parsed.added_lines
        removed_count, added_count = removed_count + parsed.meaningful_removed, added_count + parsed.meaningful
    if lines is not None:
        lines.extend(net_removed(removed, added))
    moved = moved_within(removed, added)
    return removed_count - moved, added_count - moved


def destructive(removed, added, total):
    """The ``DELETE_*`` bounds on removed and added lines of code, against
    the file's ``total`` lines of code."""
    return (removed >= DELETE_MIN_LINES and removed >= DELETE_FRACTION * total
            and removed - added >= DELETE_MIN_NET)


class _DeleteWatch:
    """Judges one streamed ``edit_file`` patch on a file of ``total`` known
    lines, on top of ``base`` (removed, added) lines of the model's other
    edits of the file since its latest read and earlier in this answer.

    ``line`` returns (removed, total) at a completed hunk only while the
    patch has added no meaningful line and the next hunk's header declares
    fewer new lines than old ones: a pure deletion cannot be a move, so it is
    stopped early. Otherwise the judgment waits for ``end``, which
    discounts removed lines that come back as added ones (``moved_within``),
    as the final message does. Hunks are judged whole because a hunk's added
    lines follow its removed ones. Only an answer that makes the file's edits
    destructive is refused; once they already are, later answers are not."""
    def __init__(self, target, total, base=(0, 0)):
        # ``base`` may be a callable, read each time a hunk or the end is
        # judged, so edits completed meanwhile in the same stream count.
        self.target, self.total, self._base, self.patch = target, total, base, PatchLines()

    @property
    def base(self):
        return self._base() if callable(self._base) else self._base

    def counts(self, moved=0):
        """The patch's (removed, added) lines of code, less ``moved``."""
        return self.patch.meaningful_removed - moved, self.patch.meaningful - moved

    def verdict(self, counts):
        removed, added = self.base[0] + counts[0], self.base[1] + counts[1]
        if destructive(removed, added, self.total) and not destructive(*self.base, self.total):
            return removed, self.total
        return None

    def line(self, line):
        if self.patch.feed(line) and self.patch.meaningful == 0 and not self.may_add(line):
            return self.verdict(self.counts())
        return None

    @staticmethod
    def may_add(header):
        """Whether the hunk ``header`` starts may add lines (it declares at
        least as many new lines as old ones, or cannot be read): the removed
        block may come back there, so the judgment waits for the end."""
        match = HUNK_HEADER.match(header)
        if match is None:
            return True
        old = int(match.group(2)) if match.group(2) is not None else 1
        new = int(match.group(4)) if match.group(4) is not None else 1
        return new >= old

    def end(self):
        if not self.patch.in_hunk:
            return None
        return self.verdict(self.counts(moved_within(self.patch.removed_lines, self.patch.added_lines)))


def copy_line(line):
    """A line as the copy guard compares it: whitespace runs collapsed and the
    ends stripped. ``None`` for a trivial line (fewer than
    ``COPY_LINE_MIN_ALNUM`` letters or digits: braces, blank lines, ``"os"``)."""
    line = " ".join(line[:COPY_LINE_MAX_CHARS].split())
    return line if sum(c.isalnum() for c in line) >= COPY_LINE_MIN_ALNUM else None


def copy_lines(text):
    """The distinct non-trivial lines of ``text``."""
    return {line for line in map(copy_line, text.split("\n")) if line is not None}


class _CopyWatch:
    """Counts, over the distinct non-trivial lines of a new file's content,
    how many each read file already holds. ``add`` returns the source a copy
    repeats as soon as the content qualifies (see ``COPY_*``)."""
    def __init__(self, target, sources):
        self.target, self.sources = target, sources
        self.seen = set()
        self.matched = dict.fromkeys(sources, 0)
        self.lines = {source: set() for source in sources}  # the matched lines themselves

    def add(self, line):
        line = copy_line(line)
        if line is None or line in self.seen or len(self.seen) >= COPY_MAX_LINES:
            return None
        self.seen.add(line)
        for source, lines in self.sources.items():
            if line in lines:
                self.matched[source] += 1
                self.lines[source].add(line)
        if len(self.seen) < COPY_MIN_LINES:
            return None
        for source in sorted(self.sources):
            matched = self.matched[source]
            if matched >= COPY_MIN_MATCHED and matched >= COPY_FRACTION * len(self.seen):
                return source
        return None


class _StreamedString:
    """Decodes a JSON string value incrementally from the raw arguments of a
    streamed call, from ``pos`` on, and returns each completed line. An
    escape split across deltas waits for its remaining characters."""
    ESCAPES = {'"': '"', "\\": "\\", "/": "/", "b": "\b", "f": "\f", "n": "\n", "r": "\r", "t": "\t"}

    def __init__(self, pos):
        self.pos, self.line, self.done = pos, [], False

    def feed(self, raw):
        lines, i, end = [], self.pos, len(raw)
        while i < end and not self.done:
            char = raw[i]
            if char == '"':
                self.done = True
                lines.append("".join(self.line))
                break
            if char == "\\":
                if i + 1 >= end:
                    break
                escape = raw[i + 1]
                if escape == "u":
                    if i + 6 > end:
                        break
                    digits = raw[i + 2:i + 6]
                    if not all(c in HEX_DIGITS for c in digits):
                        self.done = True
                        break
                    code, i = int(digits, 16), i + 6
                    if 0xD800 <= code < 0xDC00:
                        # A high surrogate pairs with a following low one.
                        if i + 6 > end and raw.startswith("\\u"[:end - i], i):
                            i -= 6
                            break
                        low = raw[i + 2:i + 6] if raw.startswith("\\u", i) else ""
                        if len(low) == 4 and all(c in HEX_DIGITS for c in low) and 0xDC00 <= int(low, 16) < 0xE000:
                            code, i = 0x10000 + ((code - 0xD800) << 10) + (int(low, 16) - 0xDC00), i + 6
                    char = chr(code)
                elif escape in self.ESCAPES:
                    char, i = self.ESCAPES[escape], i + 2
                else:
                    self.done = True
                    break
            else:
                i += 1
            if char == "\n":
                lines.append("".join(self.line))
                self.line = []
            elif len(self.line) < COPY_LINE_MAX_CHARS:
                self.line.append(char)
        self.pos = i
        return lines


class _Call:
    """What one ``complete`` shares across its upstream attempts: one deadline,
    one degenerate-retry allowance, and the rewrite guard while it may still
    stop a stream."""
    def __init__(self, deadline):
        self.deadline = deadline
        self.degenerate_retries = 0
        self.rewrite = None
        # The last upstream body sent (bytes), how many tool results it had
        # compacted to fit, and the size retries spent (``Adapter.send``).
        self.request_bytes = None
        self.compacted = 0
        self.size_retries = 0
        # The HTTP status of the answer to the last upstream post, when it
        # was accepted (``_exchange``: one of ``COMPLETION_STATUSES``), else
        # None; and whether that answer was a stream (``post_completion``).
        # Both are reset at the start of every post, so neither ever names
        # an earlier attempt's answer.
        self.upstream_status = None
        self.upstream_streamed = False
        # Whether that answer's headers named a buffered (non-SSE) body,
        # known before the body is read (``_read_completion``).
        self.upstream_buffered = False
        # The completion events that answer's stream delivered (``_Stream``).
        self.upstream_events = 0
        # The caller's stall admission (issue #1857,
        # ``upstream_policy.stall_admitted`` bound to its call): ``stall(now)``
        # is the cap in seconds for a streamed post starting at ``now``, or
        # None. None for every call that passes no cap.
        self.stall = None
        # The payload whose compaction ``compacted`` counts, and the ids of
        # its tool result holders compacted so far.
        self.fitted = None
        self.compacted_holders = set()


class RewriteGuard:
    """Refuses, once per call, a ``write_file`` that either replaces a whole
    file which existed before the conversation (a rewrite) or creates a new
    file that copies a file the model read (a copy).

    Observed faults: a local model rewrote an 834-line test file in about 100
    lines with ``write_file``, dropping most of its tests and a helper; every
    candidate for those issues then failed verification. Told to put new tests
    in a new file, the same model then copied every existing test into it
    (about 6,000 tokens, until the call's ceiling); duplicate test functions
    do not even compile in one package.

    The gateway reads no workspace, so the guard decides only from the
    request's own conversation. A path existed before it when an earlier
    assistant ``read_file`` or ``edit_file`` on it succeeded (or failed only
    after SCC opened the file) before any ``write_file`` of the model created
    it. A ``write_file`` to a new path, or to a path the model itself created
    earlier, is never refused as a rewrite. It is refused as a copy when its
    content repeats a successful ``read_file`` result of another path (all
    reads of one path together, partial reads included) by the ``COPY_*``
    bounds. Paths are compared after ``guard_path``."""

    def __init__(self, request, messages, deadline, can_retry=True, copies=True):
        self.request, self.deadline, self.can_retry = request, deadline, can_retry
        self.existing = self.preexisting(messages)
        self.reads = self.read_lines(messages) if copies else {}
        self.totals = self.read_totals(messages) if copies else {}
        self.edits = self.edits_since_read(messages) if copies else {}
        self.stream_edits = {}
        self.streams = {}
        self.retries = {}

    def begin_stream(self):
        """Forgets what was decided per call index in an earlier stream, and
        the edits that stream proposed."""
        self.streams, self.stream_edits = {}, {}

    def base(self, path, *more):
        """(removed, added) lines of the model's earlier edits of ``path``
        since its latest read, plus ``more`` such pairs."""
        removed, added = self.edits.get(path, (0, 0))
        for extra_removed, extra_added in more:
            removed, added = removed + extra_removed, added + extra_added
        return removed, added

    @staticmethod
    def _results(messages):
        results = {}
        for message in messages:
            if message.get("role") == "tool" and isinstance(message.get("tool_call_id"), str):
                results[message["tool_call_id"]] = message.get("content") or ""
        return results

    @staticmethod
    def _calls(messages, results):
        """Each assistant tool call in order: (name, path, arguments, result)."""
        for message in messages:
            calls = message.get("tool_calls") if message.get("role") == "assistant" else None
            for call in calls if isinstance(calls, list) else []:
                name, path, arguments = _call_arguments(call)
                call_id = call.get("id") if name is not None else None
                yield name, path, arguments, results.get(call_id) if isinstance(call_id, str) else None

    @staticmethod
    def preexisting(messages):
        existing, created = set(), set()
        for name, path, _, result in RewriteGuard._calls(messages, RewriteGuard._results(messages)):
            if name in (READ_TOOL, EDIT_TOOL) and path not in created and RewriteGuard.opened(result):
                existing.add(path)
            elif name == WRITE_TOOL and path not in existing:
                created.add(path)
        return frozenset(existing)

    @staticmethod
    def _reads(messages):
        """(path, result) of each successful ``read_file`` in order, except of
        a file the model created (``write_file`` before any read or edit
        proved it existed)."""
        existing, created = set(), set()
        for name, path, _, result in RewriteGuard._calls(messages, RewriteGuard._results(messages)):
            if name in (READ_TOOL, EDIT_TOOL) and path not in created and RewriteGuard.opened(result):
                existing.add(path)
            elif name == WRITE_TOOL and path not in existing:
                created.add(path)
            if (name == READ_TOOL and path not in created and isinstance(result, str)
                    and not result.startswith(TOOL_ERROR_PREFIXES)):
                yield path, result

    @staticmethod
    def read_lines(messages):
        """The distinct non-trivial lines each path's successful reads hold.
        SCC's trailing "[N lines ...]" note, and the marker SCC puts in an old
        output it shortened, are not file content. A file the model created
        is never a source."""
        reads = {}
        for path, result in RewriteGuard._reads(messages):
            text = PRUNED_NOTE.sub("\n", READ_NOTE.sub("", result))
            reads.setdefault(path, set()).update(copy_lines(text))
        return {path: frozenset(lines) for path, lines in reads.items() if lines}

    @staticmethod
    def edits_since_read(messages):
        """(removed, meaningful added) lines of each read file's successful
        ``edit_file`` calls since its latest read with a total, matched to their results by
        call id. A removed line that comes back as an added line of the same
        patch (a block moved within the file) is not counted on either side.
        A call without a result, or with an error result, changed nothing. The
        removal half of a move out of the file (``moves_out``, against the
        successful ``write_file`` calls of the same answer) is not counted."""
        results = RewriteGuard._results(messages)
        edits, read = {}, set()
        for message in messages:
            calls = list(RewriteGuard._calls([message], results))
            written = [(name, target, arguments) for name, target, arguments, result in calls
                       if name == WRITE_TOOL and RewriteGuard._succeeded(result)]
            for name, path, arguments, result in calls:
                if name == READ_TOOL and RewriteGuard._succeeded(result) and READ_TOTAL.search(result):
                    # Only a read that gives the total restarts the count against it.
                    read.add(path)
                    edits[path] = (0, 0)
                elif (name == EDIT_TOOL and RewriteGuard._succeeded(result) and path in read
                        and isinstance(arguments.get("patch"), str)):
                    removed_lines = []
                    removed, added = patch_counts([arguments["patch"]], removed_lines)
                    if RewriteGuard.moves_out(written, path, removed_lines):
                        removed = 0
                    before = edits[path]
                    edits[path] = (before[0] + removed, before[1] + added)
        return {path: counts for path, counts in edits.items() if counts != (0, 0)}

    @staticmethod
    def _succeeded(result):
        return isinstance(result, str) and not result.startswith(TOOL_ERROR_PREFIXES)

    @staticmethod
    def read_totals(messages):
        """Each read file's lines of code (non-trivial lines, ``copy_line``),
        from its latest read with SCC's note. The note gives the whole file's
        line count even for a partial read; the share of lines of code among
        the lines shown scales it, so a partial read estimates the same
        quantity a whole read counts exactly. When the latest read has no
        note, the file is not judged."""
        totals = {}
        for path, result in RewriteGuard._reads(messages):
            totals.pop(path, None)  # the latest read decides, with or without a note
            match = READ_TOTAL.search(result)
            if match is None:
                continue
            lines = int(match.group(1) or match.group(2))
            shown = PRUNED_NOTE.sub("\n", READ_NOTE.sub("", result)).split("\n")
            code = sum(copy_line(line) is not None for line in shown)
            total = lines if not shown or code == len(shown) else round(lines * code / len(shown))
            if total > 0:
                totals[path] = total
        return totals

    @staticmethod
    def opened(result):
        """Whether SCC's result for a read or edit shows the file existed."""
        if not isinstance(result, str):
            return False  # no result in the conversation: nothing is known
        if not result.startswith(TOOL_ERROR_PREFIXES):
            return True
        return any(marker in result for marker in EXISTING_FILE_ERRORS)

    def watch(self, path, moved=()):
        """A copy watch for a new file at ``path``, or ``None`` when no other
        read file could be its source. A source in ``moved`` (edited in the
        same answer: the removal half of a move or split) is skipped."""
        sources = {source: lines for source, lines in self.reads.items() if source != path and source not in moved}
        return _CopyWatch(path, sources) if sources else None

    @staticmethod
    def moved(source, calls):
        """Whether one of ``calls`` ((name, raw arguments), possibly still
        streaming) is an ``edit_file`` on ``source``."""
        for name, arguments in calls:
            match = STREAMED_PATH.match(arguments[:REWRITE_SCAN_CHARS]) if name == EDIT_TOOL else None
            try:
                if match is not None and guard_path(json.loads(match.group(1))) == source:
                    return True
            except (ValueError, RecursionError):
                continue
        return False

    def refused(self, message):
        """The first refusal a final message holds, or ``None``."""
        calls = [_call_arguments(call) for call in message.get("tool_calls") or []]
        refusal = self.destructive_edits(calls)
        if refusal is not None:
            return refusal
        for name, path, arguments in calls:
            if name != WRITE_TOOL:
                continue
            if path in self.existing:
                return Refusal("rewrite", path, None)
            content = arguments.get("content")
            moved = set()
            while isinstance(content, str):
                watch = self.watch(path, moved)
                source = self.copied(watch, content) if watch is not None else None
                if source is None:
                    break
                if not self.removes(calls, source, watch.lines[source]):
                    return Refusal("copy", path, source)
                moved.add(source)  # a move or split: judge the other sources
        return None

    @staticmethod
    def copied(watch, content):
        """The source ``content`` copies, judged on its lines in order and
        refused at the first prefix that qualifies, as while streaming."""
        for line in content.split("\n"):
            source = watch.add(line)
            if source is not None:
                return source
        return None

    def destructive_edits(self, calls):
        """The first read file whose ``edit_file`` calls in this answer, taken
        whole and together, on top of the model's earlier edits since its
        latest read, make its edits destructive; the removal half of a move
        out of the file is exempt."""
        patches = {}
        for name, path, arguments in calls:
            if name == EDIT_TOOL and path in self.totals and isinstance(arguments.get("patch"), str):
                patches.setdefault(path, []).append(arguments["patch"])
        for path, texts in patches.items():
            removed_lines = []
            counts = patch_counts(texts, removed_lines)
            base, total = self.base(path), self.totals[path]
            removed, added = self.base(path, counts)
            if (destructive(removed, added, total) and not destructive(*base, total)
                    and not self.moves_out(calls, path, removed_lines)):
                return Refusal("delete", path, (removed, total))
        return None

    @staticmethod
    def moves_out(calls, source, removed):
        """Whether a ``write_file`` to another path among ``calls`` holds at
        least half of the distinct non-trivial ``removed`` lines: the patch on
        ``source`` is then the removal half of a move or split."""
        removed = set(filter(None, map(copy_line, removed)))
        for name, path, arguments in calls:
            content = arguments.get("content") if name == WRITE_TOOL and path != source else None
            if isinstance(content, str) and removed and 2 * len(removed & copy_lines(content)) >= len(removed):
                return True
        return False

    @staticmethod
    def removes(calls, source, copied):
        """Whether an ``edit_file`` on ``source`` among ``calls`` removes the
        copied lines: the removal half of a move or split. Its removed lines
        (inside hunks, see ``PatchLines``) must cover at least
        ``COPY_MIN_MATCHED`` of the copied lines, or half of them."""
        removed = set()
        for name, path, arguments in calls:
            patch = arguments.get("patch") if name == EDIT_TOOL and path == source else None
            if not isinstance(patch, str):
                continue
            lines = PatchLines()
            for line in patch.split("\n"):
                lines.feed(line)
            removed.update(filter(None, map(copy_line, lines.removed_lines)))
        covered = len(removed & copied)
        return covered > 0 and (covered >= COPY_MIN_MATCHED or 2 * covered >= len(copied))

    def retry(self, refusal):
        """The validated retry request for ``refusal``, or ``None`` when the
        corrected request leaves the contract (too many messages or bytes)
        or too little of the call budget remains, or the adapter cannot keep
        a retry inside the deadline."""
        if not self.can_retry or self.deadline - time.monotonic() < REWRITE_RETRY_MIN_SECONDS:
            return None
        if refusal not in self.retries:
            if refusal.kind == "rewrite":
                text = correction_text(refusal.path)
            elif refusal.kind == "copy":
                text = copy_correction_text(refusal.path, refusal.source)
            else:
                text = delete_correction_text(refusal.path, *refusal.source)
            request = dict(self.request, messages=list(self.request["messages"]) + [{"role": "user", "content": text}])
            try:
                validate_request(request)
            except ValueError:
                request = None
            self.retries[refusal] = request
        return self.retries[refusal]

    def _stop(self, index, refusal):
        """Decides call ``index``; stops it only when a retry is ready."""
        self.streams[index] = None
        return refusal if self.retry(refusal) is not None else None

    def streamed(self, index, name, arguments):
        """The refusal to stop the stream for, as soon as it is known and a
        retry is possible; otherwise ``None``. A rewrite is known when a
        streamed ``write_file`` call's complete ``path`` value is a
        pre-existing file: its content is never waited for. A copy is known
        when the content streamed so far qualifies. Each call is decided
        once; what streaming cannot decide is left to the final message."""
        if name not in (WRITE_TOOL, EDIT_TOOL) or (index in self.streams and self.streams[index] is None):
            return None
        state = self.streams.get(index)
        if name == EDIT_TOOL:
            return self._streamed_edit(index, arguments, state)
        if state is None:
            match = STREAMED_PATH.match(arguments[:REWRITE_SCAN_CHARS])
            if match is None:
                if len(arguments) >= REWRITE_SCAN_CHARS:
                    self.streams[index] = None  # left to the final message
                return None
            try:
                path = guard_path(json.loads(match.group(1)))
            except (ValueError, RecursionError):
                path = None
            if path in self.existing:
                return self._stop(index, Refusal("rewrite", path, None))
            watch = self.watch(path) if path is not None else None
            if watch is None:
                self.streams[index] = None
                return None
            state = self.streams[index] = [watch, None]
        watch, content = state
        if content is None:
            start = COPY_CONTENT.search(arguments, 0, REWRITE_SCAN_CHARS)
            if start is None:
                if len(arguments) >= REWRITE_SCAN_CHARS:
                    self.streams[index] = None
                return None
            content = state[1] = _StreamedString(start.end())
        for line in content.feed(arguments):
            source = watch.add(line)
            if source is not None:
                return self._stop(index, Refusal("copy", watch.target, source))
        if content.done:
            self.streams[index] = None
        return None

    def _streamed_edit(self, index, arguments, state):
        """A streamed ``edit_file``: its patch is judged at each completed
        hunk, once its path is a read file of known length, on top of the
        model's earlier edits of the file since its latest read and the
        completed edits of it earlier in this stream. A pure deletion is
        stopped at its hunk; a patch that also adds code is judged at its end
        (see ``_DeleteWatch``)."""
        if state is None:
            match = STREAMED_PATH.match(arguments[:REWRITE_SCAN_CHARS])
            if match is None:
                if len(arguments) >= REWRITE_SCAN_CHARS:
                    self.streams[index] = None
                return None
            try:
                path = guard_path(json.loads(match.group(1)))
            except (ValueError, RecursionError):
                path = None
            if path not in self.totals:
                self.streams[index] = None
                return None
            # Completed edits earlier in this stream, read when each hunk is
            # judged; the current patch is added only once it completes.
            base = lambda path=path: self.base(path, self.stream_edits.get(path, (0, 0)))
            state = self.streams[index] = [_DeleteWatch(path, self.totals[path], base), None]
        watch, patch = state
        if patch is None:
            start = EDIT_PATCH.search(arguments, 0, REWRITE_SCAN_CHARS)
            if start is None:
                if len(arguments) >= REWRITE_SCAN_CHARS:
                    self.streams[index] = None
                return None
            patch = state[1] = _StreamedString(start.end())
        for line in patch.feed(arguments):
            verdict = watch.line(line)
            if verdict is not None:
                return self._stop(index, Refusal("delete", watch.target, verdict))
        if patch.done:
            verdict = watch.end()
            if verdict is not None:
                return self._stop(index, Refusal("delete", watch.target, verdict))
            self.streams[index] = None
            done = self.stream_edits.get(watch.target, (0, 0))
            counts = watch.counts(moved_within(watch.patch.removed_lines, watch.patch.added_lines))
            self.stream_edits[watch.target] = (done[0] + counts[0], done[1] + counts[1])
        return None


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def validate_parameters(request, names):
    """Optional sampling controls are typed and bounded before any backend sees them."""
    temperature = request.get("temperature")
    if temperature is not None and (type(temperature) not in (int, float) or not 0 <= temperature <= 2):
        raise ValueError("invalid temperature")
    choice = request.get("tool_choice")
    if choice is None or choice in ("auto", "none", "required"):
        return
    if (isinstance(choice, dict) and set(choice) == {"type", "function"} and choice["type"] == "function"
            and isinstance(choice["function"], dict) and set(choice["function"]) == {"name"}
            and choice["function"]["name"] in names):
        return
    raise ValueError("invalid tool choice")


def fixed_url(url, suffix):
    """One installation URL: https anywhere, or plain http only to a literal
    private address (a local bridge), never a hostname DNS could redirect.
    Its path is any clean path ending in the adapter's ``suffix``
    (``upstream_policy.endpoint_path``), so a provider serving under a
    prefix such as ``/oai/v1/chat/completions`` is accepted (#1603)."""
    parts = urlsplit(url or "")
    if (not url or len(url) > 512 or not endpoint_path(parts.path, suffix) or parts.query or parts.fragment
            or parts.username or parts.password or parts.scheme not in ("http", "https") or not parts.hostname):
        raise RuntimeError("model upstream unavailable")
    if parts.scheme == "http":
        try:
            address = ipaddress.ip_address(parts.hostname)
        except ValueError:
            raise RuntimeError("model upstream unavailable") from None
        if not any(address in network for network in PRIVATE_NETWORKS):
            raise RuntimeError("model upstream unavailable")
    return url


def read_credential(path):
    if not path:
        return ""
    try:
        with open(path, "rb") as handle:
            raw = handle.read(MAX_CREDENTIAL_BYTES + 1)
    except OSError:
        raise RuntimeError("model upstream credential unavailable") from None
    value = raw.decode("ascii", errors="strict").strip() if len(raw) <= MAX_CREDENTIAL_BYTES else ""
    if not value or any(c.isspace() or not c.isprintable() for c in value):
        raise RuntimeError("model upstream credential unavailable")
    return value


def upstream_tls_context(path):
    """The upstream connection's TLS context for a declared private CA
    bundle: only the bundle's certificates are trusted (the system store is
    never loaded), each one a trust anchor, so the root or the issuing
    intermediate may be declared. The certificate must still be valid for
    the URL's host. ``None`` (no bundle) keeps the default system trust. A
    bundle that is unreadable, oversized, holds no certificate, holds a
    certificate OpenSSL does not count as a CA, or holds anything but
    certificates refuses to start; the error never carries its content."""
    if not path:
        return None
    unavailable = RuntimeError("model upstream CA bundle unavailable")
    try:
        with open(path, "rb") as handle:
            raw = handle.read(MAX_CA_BUNDLE_BYTES + 1)
    except OSError:
        raise unavailable from None
    try:
        text = raw.decode("ascii")
    except UnicodeDecodeError:
        raise unavailable from None
    labels = re.findall(r"-----BEGIN ([A-Z0-9 ]+)-----", text)
    if len(raw) > MAX_CA_BUNDLE_BYTES or not labels or set(labels) != {"CERTIFICATE"}:
        raise unavailable
    # Only CERTIFICATE blocks and whitespace between them: OpenSSL would
    # silently skip any other text, so it is refused here.
    if CA_BLOCK.sub("", text).strip(" \t\r\n"):
        raise unavailable
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)  # hostname check and CERT_REQUIRED
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    try:
        context.load_verify_locations(cadata=text)
    except (ssl.SSLError, ValueError):
        raise unavailable from None
    stats = context.cert_store_stats()
    if not 1 <= stats["x509"] <= MAX_CA_CERTIFICATES or stats["x509"] != len(labels) or stats["x509_ca"] != stats["x509"]:
        raise unavailable
    context.verify_flags |= ssl.VERIFY_X509_PARTIAL_CHAIN
    return context


class _Deadline:
    """Shuts down the upstream socket at one total deadline, covering connect,
    TLS, headers and a slowly dripped body.

    With ``stall`` (seconds, issue #1857), it also shuts the socket down when
    no response headers arrived within that many seconds (``stalled``).
    ``headers`` disarms it; the two decide under one lock, so exactly one of
    them wins."""
    def __init__(self, seconds, stall=None):
        self.expired = threading.Event()
        self.stalled = threading.Event()
        self.answered = False
        self.sockets = []
        self.lock = threading.Lock()
        self.timer = threading.Timer(seconds, self.fire)
        self.timer.daemon = True
        self.stall_timer, self.stall, self.started = None, stall, None
        if stall is not None:
            self.stall_timer = threading.Timer(stall, self.fire_stall)
            self.stall_timer.daemon = True

    def track(self, sock):
        with self.lock:
            self.sockets.append(sock)
            if self.expired.is_set() or self.stalled.is_set():
                self._close(sock)

    def start(self):
        self.started = time.monotonic()
        self.timer.start()
        if self.stall_timer is not None:
            self.stall_timer.start()

    def cancel(self):
        self.timer.cancel()
        if self.stall_timer is not None:
            self.stall_timer.cancel()

    def fire_stall(self):
        """The stall cap passed: disconnects unless the headers came first
        or the total deadline already fired."""
        with self.lock:
            if self.answered or self.expired.is_set():
                return
            self.stalled.set()
            for sock in self.sockets:
                self._close(sock)

    def connect_seconds(self, timeout):
        """The socket timeout for connecting and the TLS handshake: ``timeout``,
        cut to what is left of the stall cap. A socket is tracked only once
        it is connected, so the cap bounds those phases through this timeout
        (CodeRabbit on #1859)."""
        if self.stall is None or self.started is None:
            return timeout
        left = max(0.001, self.started + self.stall - time.monotonic())
        return left if type(timeout) not in (int, float) else min(timeout, left)

    def connect_timed_out(self):
        """A connect or handshake ran out of its timeout: a stall when the
        cap applied and neither the headers nor the deadline came first."""
        with self.lock:
            if self.stall is not None and not self.answered and not self.expired.is_set():
                self.stalled.set()

    def headers(self):
        """The response headers arrived: disarms the stall cap. False when
        the cap fired first (the attempt is then a stall)."""
        with self.lock:
            if self.stalled.is_set():
                return False
            self.answered = True
        if self.stall_timer is not None:
            self.stall_timer.cancel()
        return True

    @staticmethod
    def _close(sock):
        try:
            sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass

    def fire(self):
        with self.lock:
            self.expired.set()
            for sock in self.sockets:
                self._close(sock)

    def abort(self):
        """Disconnects now (a degenerate answer) without marking expiry."""
        with self.lock:
            for sock in self.sockets:
                self._close(sock)


def _tracked(base, deadline):
    class Connection(base):
        def connect(self):
            # The stall cap also bounds connecting and the TLS handshake;
            # the connected socket then gets the call's own timeout back.
            timeout = self.timeout
            self.timeout = deadline.connect_seconds(timeout)
            try:
                super().connect()
            except (TimeoutError, socket.timeout):
                deadline.connect_timed_out()
                raise
            finally:
                self.timeout = timeout
            self.sock.settimeout(timeout if type(timeout) in (int, float) else socket.getdefaulttimeout())
            deadline.track(self.sock)
    return Connection


class _HTTP(urllib.request.HTTPHandler):
    def __init__(self, deadline):
        super().__init__()
        self.deadline = deadline

    def http_open(self, req):
        return self.do_open(_tracked(http.client.HTTPConnection, self.deadline), req)


class _HTTPS(urllib.request.HTTPSHandler):
    def __init__(self, deadline, context=None):
        super().__init__(context=context)
        self.deadline = deadline

    def https_open(self, req):
        return self.do_open(_tracked(http.client.HTTPSConnection, self.deadline), req,
                            context=self._context)


class _Stop(Exception):
    """Ends reading a response early with ``error``, which is raised as is."""
    def __init__(self, error):
        super().__init__()
        self.error = error


def encode_payload(payload):
    """The upstream body: compact UTF-8 JSON, never larger than the validated
    request's own measure (``encoded_size``) for the same values. Python's
    default (ASCII escapes and spaced separators) grew a 123,943-byte request
    past a 128 KiB upstream bound (#1015): every non-ASCII character became a
    6- or 12-byte escape."""
    try:
        return json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode()
    except UnicodeEncodeError:
        raise ValueError("invalid completion request") from None


def compacted_tool_result(size, limit):
    """The text that replaces an earlier tool result in an upstream body that
    does not fit: only sizes, never the removed content, as the mailbox's
    marker (modelmailbox.CompactRequest)."""
    return ("[ai-sdlc: this earlier tool result (%d bytes) was removed to keep the model request under %d bytes. "
            "Call the tool again, for a smaller part, if you still need it.]" % (size, limit))


def fit_payload(payload, results, limit, done=None):
    """The encoded ``payload`` in at most ``limit`` bytes, and how many tool
    results it compacted. ``results`` lists the ``(holder, key)`` of each tool
    result's text, oldest first; the caller owns those holders (they are
    replaced in place). While the body is over ``limit``, each result except
    the newest is replaced by ``compacted_tool_result`` when that shrinks it.
    The newest result (the one the model is about to act on, issue #1015),
    the system and user prompts, assistant turns, tool calls and their ids
    keep their bytes, so the conversation stays well formed. Unlike the
    mailbox (modelmailbox.CompactRequest), which may compact every result
    to keep its own bound, the gateway never compacts the newest. Deterministic:
    the same payload and limit always give the same bytes. A body that does
    not fit even then is refused (``UpstreamRequestTooLarge``) and nothing is
    sent; the broker then salvages the generation. ``done`` (a set of holder
    ids, updated in place) names results already compacted for this payload:
    they are never compacted or counted again, so a second fit of the same
    payload counts only the results it newly compacts."""
    done = set() if done is None else done
    raw = encode_payload(payload)
    if len(raw) <= limit:
        return raw, 0
    size, compacted = len(raw), 0
    for holder, key in results[:-1]:
        if size <= limit:
            break
        content = holder.get(key)
        if id(holder) in done or not isinstance(content, str):
            continue
        marker = compacted_tool_result(len(content.encode()), limit)
        saved = encoded_size(content) - encoded_size(marker)
        if saved <= 0:
            continue
        holder[key] = marker
        done.add(id(holder))
        size -= saved
        compacted += 1
    if compacted:
        raw = encode_payload(payload)
    if len(raw) > limit:
        refused = UpstreamRequestTooLarge()
        refused.size = len(raw)  # the smallest body it could send
        raise refused
    return raw, compacted


def size_refusal(failure, sent):
    """Whether an upstream HTTP error refuses the request on its size: a 413,
    or a 400 whose first bytes name a size bound or whose request was larger
    than the pre-#1015 bridge kit's 128 KiB bound."""
    if failure.code == 413:
        return True
    if failure.code != 400:
        return False
    if sent > MAX_REQUEST_BYTES:
        return True
    try:
        head = failure.read(SIZE_ERROR_BYTES) or b""
    except Exception:
        return False
    return isinstance(head, bytes) and SIZE_REFUSAL.search(head) is not None


def _stall_error(seconds):
    """The failure of a post abandoned by its stall cap (issue #1857): a
    transient failure without an HTTP status (``upstream_policy``'s
    ``stall`` class), carrying the cap for the call's event."""
    error = RuntimeError(STALL_FAILURE)
    error.stall_seconds = seconds
    return error


def _exchange(url, payload, headers, seconds, read, context=None, seen=None, stall=None):
    """POST once with no proxy and no redirects, then ``read(response,
    deadline)`` when the answer's status is in ``COMPLETION_STATUSES`` (200,
    or 202 from providers that answer a complete completion with it; issue
    #1829); ``read``'s caller validates the body the same way for both. Any
    other status is refused before its body is read (``upstream status``,
    with ``upstream_status`` set; never transient). The accepted status is
    recorded as ``seen.upstream_status`` when ``seen`` (the ``_Call``) is
    given; it is reset first, so a post that fails before an answer is
    accepted leaves None. One total deadline covers the whole call: a watchdog armed
    before connecting shuts the socket down. ``read`` ends early by raising
    ``_Stop``; the connection is then shut down before the error is raised.
    ``payload`` is the encoded body (``fit_payload``) or a value to encode; a
    body over ``MAX_UPSTREAM_REQUEST_BYTES`` is never sent. ``context`` is the
    installation's private CA context (``upstream_tls_context``), or ``None``
    for the system trust store. ``stall`` (seconds, below ``seconds``; issue
    #1857) abandons the post as a stall (``_stall_error``) when no response
    headers arrived within it; an HTTP error status that did arrive is
    reported as that status, and the total deadline keeps precedence."""
    if seen is not None:
        seen.upstream_status, seen.upstream_streamed, seen.upstream_events = None, False, 0
        seen.upstream_buffered = False
    raw = payload if isinstance(payload, bytes) else encode_payload(payload)
    if len(raw) > MAX_UPSTREAM_REQUEST_BYTES:
        raise UpstreamRequestTooLarge()
    call = urllib.request.Request(url, data=raw, method="POST", headers=dict(headers, **{"Content-Type": "application/json"}))
    stall = stall if type(stall) in (int, float) and 0 < stall < seconds else None
    deadline = _Deadline(seconds, stall)
    opener = urllib.request.build_opener(_NoRedirect(), urllib.request.ProxyHandler({}), _HTTP(deadline), _HTTPS(deadline, context))
    deadline.start()
    try:
        with opener.open(call, timeout=seconds) as response:
            answered = deadline.headers()
            # A status outside COMPLETION_STATUSES is refused as itself, also
            # when the cap fired as it arrived (CodeRabbit on #1859).
            if type(response.status) is not int or response.status not in COMPLETION_STATUSES:
                refused = RuntimeError("upstream status")
                refused.upstream_status = response.status if type(response.status) is int else 0
                raise refused
            if not answered:
                # Both timers may have fired before the headers were read:
                # the deadline keeps precedence (CodeRabbit on #1859).
                if deadline.expired.is_set():
                    raise RuntimeError("completion deadline exceeded")
                # The cap fired as the headers arrived. A 202 may be an
                # asynchronous job: never posted again (#1830), so it is
                # refused like an accepted 202 without events.
                if response.status == ACCEPTED_STATUS:
                    if seen is not None:
                        seen.upstream_status = response.status
                    raise RuntimeError("upstream status: incomplete 202 answer")
                raise _stall_error(stall)
            if seen is not None:
                seen.upstream_status = response.status
            result = read(response, deadline)
    except _Stop as stop:
        deadline.abort()
        if deadline.expired.is_set():  # a body cut short by the deadline
            raise RuntimeError("completion deadline exceeded") from None
        raise stop.error from None
    except urllib.error.HTTPError as failure:
        # Same message (and log class) as any other backend failure; the
        # status (and Retry-After) lets the gateway retry only a transient one.
        # Its headers arrived: the stall cap never cuts the body read below
        # (a size refusal), only the deadline does (CodeRabbit on #1859).
        deadline.headers()
        if deadline.expired.is_set():
            raise RuntimeError("completion deadline exceeded") from None
        if type(failure.code) is int and size_refusal(failure, len(raw)):
            failure.close()
            raise UpstreamRequestTooLarge() from None
        error = RuntimeError("completion backend failed")
        error.upstream_status = failure.code if type(failure.code) is int else 0
        # The pacing hints never change the failure: a hint that cannot be
        # read is no hint (issue #1816). Retry-After, then a soft target for
        # the wait that the caller clamps.
        try:
            error.retry_after = retry_after(failure.headers)
        except Exception:
            error.retry_after = None
        try:
            error.reset_after = rate_limit_reset(failure.headers)
        except Exception:
            error.reset_after = None
        failure.close()
        raise error from None
    except (urllib.error.URLError, OSError, TimeoutError, ValueError, http.client.HTTPException, AttributeError):
        if deadline.expired.is_set():
            raise RuntimeError("completion deadline exceeded") from None
        if deadline.stalled.is_set():
            raise _stall_error(stall) from None
        raise RuntimeError("completion backend failed") from None
    finally:
        deadline.cancel()
    if deadline.expired.is_set():
        raise RuntimeError("completion deadline exceeded")
    return result


def _read_body(response, deadline):
    body = b""
    while len(body) <= MAX_RESPONSE_BYTES and not deadline.expired.is_set():
        chunk = response.read1(16384)
        if not chunk:
            break
        body += chunk
    if len(body) > MAX_RESPONSE_BYTES:
        raise _Stop(ValueError("completion response exceeded bound"))
    return body


def post_json(url, payload, headers, seconds, context=None, seen=None):
    """POST once and return the bounded JSON answer (see ``_exchange``)."""
    return json.loads(_exchange(url, payload, headers, seconds, _read_body, context, seen))


class _Stream:
    """Assembles one streamed Chat Completions answer (``chat.completion.chunk``
    events) into what the non-streaming answer holds: the content, the tool
    calls (by ``index``; string fields concatenate, as the OpenAI SDKs
    accumulate them), the last finish reason and the last usage object.
    Every delta is fed to the guard before it is kept. With a ``rewrite``
    guard, a tool call is also checked as its arguments arrive."""
    def __init__(self, guard, rewrite=None):
        self.guard, self.rewrite, self.content, self.calls = guard, rewrite, [], {}
        if rewrite is not None:
            # A new upstream attempt (a degenerate retry reuses the guard):
            # the call indices of an earlier stream mean nothing here.
            try:
                rewrite.begin_stream()
            except Exception:
                self.rewrite = None
        self.finish, self.usage, self.done, self.size = None, None, False, 0
        # The completion events dispatched, mirrored on ``seen`` (a
        # ``_Call``) when given, so a stream that fails still tells
        # whether it had delivered any (``Adapter._accepted_failure``).
        self.events, self.seen = 0, None
        self.data, self.data_size = [], 0  # the current event's data lines

    def keep(self, channel, text):
        # A lone surrogate (a JSON "\ud800" escape) is counted, not refused
        # here: assistant_message judges it exactly as for a JSON answer.
        self.size += len(text.encode("utf-8", "surrogatepass"))
        if self.size > MAX_RESPONSE_BYTES:
            raise _Stop(ValueError("completion response exceeded bound"))
        if self.guard.feed(channel, text):
            raise _Stop(DegenerateCompletion())

    def line(self, line):
        """One SSE line (its LF removed; a CR before it is removed here).
        ``data:`` fields accumulate until a blank line ends the event, as the
        SSE format defines: several ``data:`` lines join with a line feed, and
        one leading space is removed from each value. Comments (``:``, such
        as keep-alive pings) and other fields are skipped; an event without
        data is not dispatched. Lines ended by a bare CR alone are not split,
        so such a stream fails closed (``invalid``, or ``oversized`` past the
        line bound)."""
        line = line[:-1] if line.endswith(b"\r") else line
        if not line:
            self.dispatch()
            return
        field, _, value = line.partition(b":")
        if field != b"data":
            return  # a comment (empty field name) or a field the chunks do not use
        value = value[1:] if value.startswith(b" ") else value
        self.data_size += len(value) + 1
        if self.data_size > MAX_STREAM_LINE_BYTES:
            raise _Stop(ValueError("completion response exceeded bound"))
        self.data.append(value)

    def dispatch(self):
        """Parses the accumulated event; ``[DONE]`` ends the stream."""
        if not self.data:
            return
        data = b"\n".join(self.data)
        self.data, self.data_size = [], 0
        if not data.strip():
            return  # empty data: nothing to dispatch
        if data.strip() == b"[DONE]":
            self.done = True
            return
        try:
            chunk = json.loads(data)
        except (ValueError, RecursionError):
            raise _Stop(ValueError("invalid completion")) from None
        try:
            self.chunk(chunk)
        except (AttributeError, TypeError):
            raise _Stop(ValueError("invalid completion")) from None
        self.events += 1
        if self.seen is not None:
            self.seen.upstream_events = self.events

    def chunk(self, chunk):
        if not isinstance(chunk, dict):
            raise _Stop(ValueError("invalid completion"))
        if "error" in chunk:  # an upstream failure reported mid-stream
            raise _Stop(RuntimeError("completion backend failed"))
        if isinstance(chunk.get("usage"), dict):
            self.usage = chunk["usage"]
        choices = chunk.get("choices") or []
        if not isinstance(choices, list) or len(choices) > 1:
            raise _Stop(ValueError("invalid completion"))
        for choice in choices:
            delta = choice.get("delta") or {}
            if choice.get("index", 0) != 0 or not isinstance(delta, dict) or delta.get("role", "assistant") not in ("assistant", None):
                raise _Stop(ValueError("invalid completion"))
            # Reasoning text (llama.cpp ``reasoning_content``, vLLM ``reasoning``)
            # is watched, never kept.
            for key, channel in (("content", "content"), ("reasoning_content", "reasoning"), ("reasoning", "reasoning")):
                text = delta.get(key)
                if text is not None and not isinstance(text, str):
                    raise _Stop(ValueError("invalid completion"))
                if key == "content" and text:
                    self.keep(channel, text)
                    self.content.append(text)
                elif text and self.guard.feed(channel, text):
                    raise _Stop(DegenerateCompletion())
            for call in delta.get("tool_calls") or []:
                self.call(call)
            if choice.get("finish_reason") is not None:
                self.finish = choice["finish_reason"]

    def call(self, call):
        function = call.get("function") or {} if isinstance(call, dict) else None
        index = call.get("index") if isinstance(call, dict) else None
        if index is None and isinstance(call, dict):
            # Servers that omit the index: a new id starts the next call.
            new = call.get("id") and all(c["id"] != call["id"] for c in self.calls.values())
            index = len(self.calls) if new or not self.calls else max(self.calls)
        if (not isinstance(function, dict) or type(index) is not int or not 0 <= index < MAX_STREAM_CALLS
                or call.get("type", "function") not in ("function", None)):
            raise _Stop(ValueError("invalid proposed tool"))
        entry = self.calls.setdefault(index, {"id": "", "name": "", "arguments": ""})
        for key, value in (("id", call.get("id")), ("name", function.get("name")), ("arguments", function.get("arguments"))):
            if value is None:
                continue
            if not isinstance(value, str):
                raise _Stop(ValueError("invalid proposed tool"))
            if key == "id":
                entry["id"] = entry["id"] or value
            elif key == "name":
                self.keep(("name", index), value)
                entry["name"] += value
            else:
                self.keep(("arguments", index), value)
                entry["arguments"] += value
        if self.rewrite is not None:
            try:
                path = self.rewrite.streamed(index, entry["name"], entry["arguments"])
            except Exception:
                path, self.rewrite = None, None  # the guard never fails a stream
            if path is not None and path.kind == "copy" and self.rewrite.moved(path.source, (
                    (c["name"], c["arguments"]) for i, c in self.calls.items() if i != index)):
                path = None  # a move: left to the final message, which sees the whole answer
            if path is not None and path.kind == "delete" and any(
                    c["name"] == WRITE_TOOL for i, c in self.calls.items() if i != index):
                path = None  # possibly a move: the final message judges the whole answer
            if path is not None:
                raise _Stop(RewriteRefused(path))

    def read(self, response, deadline):
        buffer, total = b"", 0
        while not self.done and not deadline.expired.is_set():
            chunk = response.read1(16384)
            if not chunk:
                break
            total += len(chunk)
            if total > MAX_STREAM_BYTES:
                raise _Stop(ValueError("completion response exceeded bound"))
            *lines, buffer = (buffer + chunk).split(b"\n")
            if len(buffer) > MAX_STREAM_LINE_BYTES:
                raise _Stop(ValueError("completion response exceeded bound"))
            for line in lines:
                self.line(line)
                if self.done:
                    break
        if not self.done:
            # The end of the stream ends the last line and event.
            if buffer:
                self.line(buffer)
            self.dispatch()
        return self

    def answer(self):
        """The assembled answer in the non-streaming shape. Every finished
        stream reports a finish reason; one without it (even after ``[DONE]``)
        was cut off or is malformed, and is never taken as complete."""
        if self.finish is None:
            raise RuntimeError("completion backend failed")
        message = {"role": "assistant", "content": "".join(self.content)}
        if self.calls:
            message["tool_calls"] = [{"id": c["id"], "type": "function", "function": {"name": c["name"] or None, "arguments": c["arguments"]}}
                                     for _, c in sorted(self.calls.items())]
        answer = {"choices": [{"index": 0, "message": message, "finish_reason": self.finish}]}
        if self.usage is not None:
            answer["usage"] = self.usage
        return answer


def _read_completion(response, deadline, rewrite=None, seen=None):
    """An SSE stream is assembled while it is guarded; any other answer (a
    server that ignored ``stream``) is read as the bounded JSON body."""
    media = (response.headers.get("Content-Type") or "").split(";")[0].strip().lower()
    if media != "text/event-stream":
        if seen is not None:
            # Known from the headers: a body that then fails still counts
            # as a buffered answer (CodeRabbit on #1859).
            seen.upstream_buffered = True
        body = _read_body(response, deadline)
        try:
            return json.loads(body)
        except (ValueError, RecursionError):
            raise _Stop(ValueError("invalid completion")) from None
    stream = _Stream(DegenerateGuard(), rewrite)
    stream.seen = seen
    return stream.read(response, deadline)


def post_completion(url, payload, headers, seconds, rewrite=None, context=None, seen=None):
    """POST once and return the answer in the non-streaming shape, streamed
    and guarded when the upstream streams (see ``_exchange``). The request
    asks for a stream, so its response headers come before the answer: a
    caller's stall admission (``seen.stall``, issue #1857) may cap the time
    to them, and only here."""
    admitted = getattr(seen, "stall", None)
    stall = admitted(time.monotonic()) if admitted is not None else None
    answer = _exchange(url, payload, headers, seconds,
                       lambda response, deadline: _read_completion(response, deadline, rewrite, seen), context, seen,
                       stall)
    if seen is not None:
        seen.upstream_streamed = isinstance(answer, _Stream)
    return answer.answer() if isinstance(answer, _Stream) else answer


def _count(value):
    return value if type(value) is int and 0 <= value <= 10_000_000 else None


def _estimate(text):
    return max(1, len(text) // 4)


class Adapter:
    """Base adapter: ``complete`` takes a raw request, validates it with the
    shared contract and returns a bounded ``Completion``."""
    name = ""

    def __init__(self, url="", model="", seconds=300, credential="", direct_answers=False, rewrite_guard=True,
                 upstream_limit=MAX_UPSTREAM_REQUEST_BYTES, tls_context=None, omit_sampling=False):
        self.url, self.model, self.seconds, self.credential = url, model, seconds, credential
        # The installation's omitSamplingParameters (#1603): the request's
        # SAMPLING_PARAMETERS are never sent upstream, for real calls and the
        # startup benchmark alike.
        self.omit_sampling = omit_sampling
        # The installation's private CA trust (upstream_tls_context), or None.
        self.tls_context = tls_context
        self.direct_answers, self.rewrite_guard = direct_answers, rewrite_guard
        self.upstream_limit = min(upstream_limit, MAX_UPSTREAM_REQUEST_BYTES)

    def send(self, post, payload, results, seconds, call):
        """``post(body, seconds)`` once with ``payload`` fitted to the
        upstream's limit (``fit_payload``), recording the body's size on
        ``call``. An upstream refusal on size (``UpstreamRequestTooLarge``) is
        retried once per call, with the body compacted to
        ``SIZE_RETRY_FRACTION`` of the refused one, when at least
        ``SIZE_RETRY_MIN_SECONDS`` remain; the retry ends at the same
        deadline. A body that cannot fit is refused before anything is sent."""
        deadline = time.monotonic() + seconds
        # The results compacted in this payload, each counted once: a payload
        # sent again (a degenerate retry) or fitted again (a size retry)
        # keeps them; a new payload starts over.
        if call.fitted is not payload:
            call.fitted, call.compacted_holders = payload, set()
        raw, _ = self._fit(payload, results, self.upstream_limit, call)
        call.request_bytes, call.compacted = len(raw), len(call.compacted_holders)
        try:
            return post(raw, max(deadline - time.monotonic(), 0.001))
        except UpstreamRequestTooLarge:
            if call.size_retries >= SIZE_RETRIES or deadline - time.monotonic() < SIZE_RETRY_MIN_SECONDS:
                raise
            # A second body that cannot fit (the newest result stays
            # verbatim) is refused without a second post: no retry spent.
            raw, _ = self._fit(payload, results, int(len(raw) * SIZE_RETRY_FRACTION), call)
            call.request_bytes, call.compacted = len(raw), len(call.compacted_holders)
            call.size_retries += 1
            return post(raw, max(deadline - time.monotonic(), 0.001))

    @staticmethod
    def _fit(payload, results, limit, call):
        """``fit_payload``, recording a refused body's size on ``call``."""
        try:
            return fit_payload(payload, results, limit, call.compacted_holders)
        except UpstreamRequestTooLarge as refused:
            call.request_bytes = getattr(refused, "size", None)
            call.compacted = len(call.compacted_holders)
            raise

    def complete(self, request, seconds=None, probe=False, stall=None):
        """``probe`` is used only by the startup benchmark, whose prefill and
        generation probes are truncated on purpose; SCC traffic never is.
        ``stall`` is the gateway's stall admission (issue #1857,
        ``upstream_policy.stall_admitted`` bound to the call), applied to the
        streamed posts of this attempt only.

        When the guard refuses an answer (``RewriteGuard``: a rewrite or a
        copy, one retry per call for both together), the same
        request is repeated once with one correction appended, inside the same
        ``seconds``: the streaming adapter stops the first answer as soon as
        the refused path is known, the others judge the final message. A
        retry that rewrites again is returned unchanged (fail open) and
        counted in ``rewrite_passed``, as is a refused answer when no retry
        fits. When a refused final message was complete and its retry fails,
        that first answer is returned the same way; a stream stopped early
        has no complete answer, so there the retry's failure is the call's.
        A guard that cannot judge the request is disabled for the call. One
        degenerate retry is shared by all attempts."""
        messages, tools, names, tokens = validate_request(request)
        validate_parameters(request, names)
        call = _Call(time.monotonic() + (seconds or self.seconds))
        call.stall = stall
        guard = None
        # Inert when write_file is not offered (a narrowed review gateway).
        if self.rewrite_guard and not probe and WRITE_TOOL in names:
            try:
                guard = RewriteGuard(request, messages, call.deadline, can_retry=self.honors_deadline)
            except Exception:
                guard = None  # never fail a call because the guard could not judge it
        retried = passed = None  # the kind ("rewrite" or "copy") of a retry spent / a refusal returned
        kept = None  # a complete answer refused on its final message, and its refusal
        self.truncation_ok, self._call = probe, call
        try:
            while True:
                call.rewrite = guard if retried is None else None
                # Only this attempt's own posts may name an accepted answer
                # in a failure (``_accepted_failure``).
                call.upstream_status, call.upstream_events = None, 0
                try:
                    completion = self.backend(request, messages, tools, names, tokens,
                                              max(call.deadline - time.monotonic(), 0.001))
                except RewriteRefused as refused:
                    # A stream is stopped only once its retry request is ready.
                    request, retried = guard.retries[refused.refusal], refused.refusal.kind
                    messages, tools, names, tokens = validate_request(request)
                    continue
                except Exception as failure:
                    failure = self._accepted_failure(failure, call)
                    if kept is None:
                        raise failure
                    (completion, refusal), retry = kept, None  # fail open: no worse than without the guard
                else:
                    try:
                        refusal = guard.refused(completion.message) if guard is not None else None
                        retry = guard.retry(refusal) if refusal is not None and retried is None else None
                    except Exception:
                        guard, refusal, retry = None, None, None
                if retry is None:
                    passed = refusal.kind if refusal is not None else None
                    break
                kept, request, retried = (completion, refusal), retry, refusal.kind
                messages, tools, names, tokens = validate_request(request)
        except Exception as error:
            error.degenerate_retries = call.degenerate_retries
            error.rewrite_retries, error.copy_retries = int(retried == "rewrite"), int(retried == "copy")
            error.delete_retries = int(retried == "delete")
            error.request_bytes, error.tool_results_compacted = call.request_bytes, call.compacted
            error.size_retries = call.size_retries
            raise error
        finally:
            self.truncation_ok, self._call = False, None
        completion.degenerate_retries = call.degenerate_retries
        completion.rewrite_retries, completion.rewrite_passed = int(retried == "rewrite"), int(passed == "rewrite")
        completion.copy_retries, completion.copy_passed = int(retried == "copy"), int(passed == "copy")
        completion.delete_retries, completion.delete_passed = int(retried == "delete"), int(passed == "delete")
        completion.request_bytes, completion.tool_results_compacted = call.request_bytes, call.compacted
        completion.size_retries = call.size_retries
        # Every adapter's message is normalized here, before the gateway
        # returns it and so before the broker records or digests anything.
        completion.edit_patches_recounted = recount_edit_patches(completion.message)
        return completion

    @staticmethod
    def _accepted_failure(error, call):
        """A failure of one ``backend`` attempt (``complete`` resets the
        call's status before each, so an error after it, such as a refused
        retry request, is never named) with the status of an answer that
        was accepted before it failed (``answered_status``, for the call's
        event only: the retry and pacing policy read ``upstream_status``,
        which stays unset). A 202 that failed as a backend failure before it
        delivered any stream event (an empty stream, a stream of comments
        only, or a buffered body interrupted by the connection; an empty or
        malformed buffered body is already ``invalid``) is refused as
        ``upstream status`` instead,
        so it is never retried as a connection failure: such a 202 may come
        from an asynchronous provider whose body is a job, and posting
        again would start the generation again. A 202 stream that had
        delivered at least one event and then dropped is retried exactly
        like the same 200 stream (audit of #1830)."""
        status = call.upstream_status
        if status is None or getattr(error, "upstream_status", None) is not None:
            return error
        if (status == ACCEPTED_STATUS and not call.upstream_events
                and str(error).startswith("completion backend failed")):
            error = RuntimeError("upstream status: incomplete 202 answer")
        try:
            error.answered_status = status
        except AttributeError:
            pass
        return error

    truncation_ok = False
    _call = None
    # The answers this adapter's upstream gave, by shape (issue #1857): how
    # many were SSE streams, and whether any was not (``streams_reliably``).
    streamed_answers = 0
    unstreamed_answer = False

    def record_shape(self, streamed):
        """Keeps the shape of one accepted answer."""
        if streamed:
            self.streamed_answers = min(self.streamed_answers + 1, STREAM_EVIDENCE)
        else:
            self.unstreamed_answer = True

    @property
    def streams_reliably(self):
        """Whether every answer so far, and at least ``STREAM_EVIDENCE`` of
        them, was an SSE stream: only then do the response headers mean the
        answer is starting, and a stall cap may apply (issue #1857). One
        buffered answer turns it off for the life of the process."""
        return self.streamed_answers >= STREAM_EVIDENCE and not self.unstreamed_answer
    # Whether ``backend`` keeps to the ``seconds`` it is given. An adapter
    # that does not could overrun the call's deadline on a rewrite retry, so
    # its refused rewrites are passed through instead of retried.
    honors_deadline = True

    def backend(self, request, messages, tools, names, tokens, seconds):
        raise NotImplementedError

    def finished(self, reason, final, truncated):
        """Refuses a buffered 202 answer whose final reason is not in
        ``final`` (``upstream_policy.FINISHED_202_OPENAI`` or
        ``FINISHED_202_ANTHROPIC``): it may be a job still running (audit of
        #1830). The ``truncated`` reason passes only where truncation does
        (the startup benchmark's probes)."""
        if isinstance(reason, str) and (reason in final or (reason == truncated and self.truncation_ok)):
            return
        raise ValueError("invalid completion: unfinished 202 answer")


class AgentCLIAdapter(Adapter):
    """A local agent CLI acting only as a completion model (no tool execution)."""
    name = "agent-cli"
    reports_usage = False
    # The CLI backend runs on its own fixed timeout (24 s), not ``seconds``.
    honors_deadline = False

    def backend(self, request, messages, tools, names, tokens, seconds):
        from codexcli_openai_wrapper import complete
        message = complete(request)
        text = json.dumps(messages)
        return Completion(message, _estimate(text), _estimate(message.get("content") or ""), True)


class OpenAIAdapter(Adapter):
    """OpenAI-compatible Chat Completions (``/v1/chat/completions``, or the
    same under a path prefix)."""
    name = "openai"
    path = "/v1/chat/completions"
    path_suffix = COMPLETIONS_SUFFIX
    reports_usage = True

    def backend(self, request, messages, tools, names, tokens, seconds):
        """Streams the answer and retries once, inside the same ``seconds``
        budget, when the guard stops a degenerate generation. A rewrite the
        rewrite guard stops (``RewriteRefused``) is retried by ``complete``,
        which shares that one degenerate retry across its attempts. Any other
        failure is returned at once: retrying it is the broker's decision."""
        # Tool result messages are copied: fitting the body may compact them,
        # and the caller's request (and the rewrite guard) keep the originals.
        messages = [dict(m) if m.get("role") == "tool" else m for m in messages]
        results = [(m, "content") for m in messages if m.get("role") == "tool"]
        payload = {"model": self.model, "messages": messages, "max_tokens": tokens,
                   "stream": True, "stream_options": {"include_usage": True}}
        if self.direct_answers:
            # Direct answers: reasoning traces are not part of the contract.
            # Only for servers that template thinking (llama.cpp, vLLM).
            payload["chat_template_kwargs"] = {"enable_thinking": False}
        if tools:
            payload["tools"] = tools
        for key in ("temperature", "tool_choice"):
            if key in request and not (self.omit_sampling and key in SAMPLING_PARAMETERS):
                payload[key] = request[key]
        headers = {"Authorization": "Bearer " + self.credential} if self.credential else {}
        deadline = time.monotonic() + seconds
        # ``complete`` shares one degenerate retry across rewrite retries.
        call = self._call or _Call(deadline)
        while True:
            try:
                answer = self.send(lambda body, left: post_completion(self.url, body, headers, left, call.rewrite,
                                                                         self.tls_context, call),
                                   payload, results, max(deadline - time.monotonic(), 0.001), call)
            except DegenerateCompletion:
                if call.degenerate_retries < DEGENERATE_RETRIES and deadline - time.monotonic() >= DEGENERATE_RETRY_MIN_SECONDS:
                    call.degenerate_retries += 1
                    continue
                raise
            except Exception:
                # A buffered answer whose body failed (malformed, cut) still
                # shows the upstream does not always stream.
                if call.upstream_buffered:
                    self.record_shape(False)
                raise
            self.record_shape(call.upstream_streamed)
            completion = self.parse(answer, messages, names)
            if call.upstream_status == ACCEPTED_STATUS:
                reason = answer["choices"][0].get("finish_reason")
                if not call.upstream_streamed:
                    self.finished(reason, FINISHED_202_OPENAI, "length")
                elif not isinstance(reason, str):
                    # A 202 stream needs a reason, any reason, but a string:
                    # a list or object is no reason (review of #1830).
                    raise ValueError("invalid completion: unfinished 202 answer")
            completion.upstream_status = call.upstream_status  # this answer's own (see _Call)
            return completion

    def parse(self, answer, messages, names):
        """The bounded completion from one answer in the non-streaming shape."""
        choices = answer.get("choices") if isinstance(answer, dict) else None
        if not isinstance(choices, list) or len(choices) != 1 or not isinstance(choices[0], dict):
            raise ValueError("invalid completion")
        if choices[0].get("finish_reason") == "length" and not self.truncation_ok:
            raise ValueError("truncated completion")
        message = choices[0].get("message")
        if not isinstance(message, dict) or message.get("role", "assistant") != "assistant":
            raise ValueError("invalid completion")
        content = message.get("content") or ""
        if not isinstance(content, str):
            raise ValueError("invalid completion")
        proposed = []
        for item in message.get("tool_calls") or []:
            function = item.get("function") if isinstance(item, dict) else None
            if not isinstance(function, dict) or item.get("type", "function") != "function":
                raise ValueError("invalid proposed tool")
            proposed.append({"name": function.get("name"), "arguments": function.get("arguments")})
        result = assistant_message(THINK.sub("", content), proposed, names)
        usage = answer.get("usage") if isinstance(answer.get("usage"), dict) else {}
        prompt, completion = _count(usage.get("prompt_tokens")), _count(usage.get("completion_tokens"))
        if prompt is None or completion is None:
            return Completion(result, _estimate(json.dumps(messages)), _estimate(content), True)
        return Completion(result, prompt, completion, False)


class AnthropicAdapter(Adapter):
    """Anthropic Messages API (``/v1/messages``, or the same under a path
    prefix)."""
    name = "anthropic"
    path = "/v1/messages"
    path_suffix = MESSAGES_SUFFIX
    version = "2023-06-01"
    reports_usage = True

    @staticmethod
    def translate(messages, tools, request):
        system, turns = [], []

        def add(role, blocks):
            if turns and turns[-1]["role"] == role:
                turns[-1]["content"].extend(blocks)
            else:
                turns.append({"role": role, "content": list(blocks)})

        for message in messages:
            role, content = message["role"], message.get("content") or ""
            if role in ("system", "developer"):
                system.append(content)
            elif role == "user":
                add("user", [{"type": "text", "text": content}] if content else [])
            elif role == "assistant":
                blocks = [{"type": "text", "text": content}] if content else []
                calls = message.get("tool_calls") or []
                if not isinstance(calls, list) or len(calls) > 8:
                    raise ValueError("invalid assistant tool calls")
                for call in calls:
                    function = call.get("function") if isinstance(call, dict) else None
                    if (not isinstance(function, dict) or not isinstance(call.get("id"), str)
                            or not isinstance(function.get("name"), str) or not isinstance(function.get("arguments"), str)):
                        raise ValueError("invalid assistant tool call")
                    arguments = json.loads(function["arguments"])
                    if not isinstance(arguments, dict):
                        raise ValueError("invalid assistant tool call")
                    blocks.append({"type": "tool_use", "id": call["id"], "name": function["name"], "input": arguments})
                add("assistant", blocks)
            else:  # tool result
                if not isinstance(message.get("tool_call_id"), str):
                    raise ValueError("tool result without call id")
                add("user", [{"type": "tool_result", "tool_use_id": message["tool_call_id"], "content": content}])
        turns = [turn for turn in turns if turn["content"]]
        if not turns or turns[0]["role"] != "user":
            turns.insert(0, {"role": "user", "content": [{"type": "text", "text": "Continue."}]})
        payload = {"messages": turns}
        if system:
            payload["system"] = "\n\n".join(system)
        if tools:
            payload["tools"] = [{"name": t["function"]["name"], "description": t["function"].get("description", ""),
                                 "input_schema": t["function"].get("parameters") or {"type": "object"}} for t in tools]
        choice = request.get("tool_choice")
        if choice == "none" and tools:
            # Keep tools: history may hold tool_use/tool_result blocks.
            payload["tool_choice"] = {"type": "none"}
        elif choice == "required":
            payload["tool_choice"] = {"type": "any"}
        elif isinstance(choice, dict):
            payload["tool_choice"] = {"type": "tool", "name": choice["function"]["name"]}
        if "temperature" in request:
            payload["temperature"] = min(float(request["temperature"]), 1.0)
        return payload

    def sampling(self, payload):
        """``payload`` without the sampling parameters when the installation
        omits them."""
        return {k: v for k, v in payload.items() if k not in SAMPLING_PARAMETERS} if self.omit_sampling else payload

    def backend(self, request, messages, tools, names, tokens, seconds):
        payload = dict(self.sampling(self.translate(messages, tools, request)), model=self.model, max_tokens=tokens)
        # translate builds fresh blocks, so fitting may compact them in place.
        results = [(block, "content") for turn in payload["messages"] for block in turn["content"]
                   if block.get("type") == "tool_result"]
        headers = {"x-api-key": self.credential, "anthropic-version": self.version}
        call = self._call or _Call(time.monotonic() + seconds)
        answer = self.send(lambda body, left: post_json(self.url, body, headers, left, self.tls_context, call),
                           payload, results, seconds, call)
        status = call.upstream_status
        if not isinstance(answer, dict) or answer.get("role") != "assistant" or not isinstance(answer.get("content"), list):
            raise ValueError("invalid completion")
        if answer.get("stop_reason") == "max_tokens" and not self.truncation_ok:
            raise ValueError("truncated completion")
        if status == ACCEPTED_STATUS:
            self.finished(answer.get("stop_reason"), FINISHED_202_ANTHROPIC, "max_tokens")
        text, proposed = [], []
        for block in answer["content"]:
            kind = block.get("type") if isinstance(block, dict) else None
            if kind == "text" and isinstance(block.get("text"), str):
                text.append(block["text"])
            elif kind == "tool_use" and isinstance(block.get("input"), dict):
                proposed.append({"name": block.get("name"), "arguments": json.dumps(block["input"])})
            elif kind not in ("thinking", "redacted_thinking"):
                raise ValueError("invalid completion block")
        content = "".join(text)
        result = assistant_message(THINK.sub("", content), proposed, names)
        usage = answer.get("usage") if isinstance(answer.get("usage"), dict) else {}
        prompt, completion = _count(usage.get("input_tokens")), _count(usage.get("output_tokens"))
        if prompt is None or completion is None:
            return Completion(result, _estimate(json.dumps(messages)), _estimate(content), True, upstream_status=status)
        return Completion(result, prompt, completion, False, upstream_status=status)


ADAPTERS = {adapter.name: adapter for adapter in (AgentCLIAdapter, OpenAIAdapter, AnthropicAdapter)}


def adapter_from_environ(environ=os.environ):
    """Builds the single installation-selected adapter or refuses to start."""
    name = environ.get("AI_SDLC_MODEL_ADAPTER", "openai")
    cls = ADAPTERS.get(name)
    if cls is None:
        raise RuntimeError("model adapter unavailable")
    seconds = environ.get("AI_SDLC_MODEL_UPSTREAM_SECONDS", "300")
    if not seconds.isdigit() or not UPSTREAM_SECONDS_MIN <= int(seconds) <= UPSTREAM_SECONDS_MAX:
        raise RuntimeError("model upstream unavailable")
    # On unless the installation turns it off (the chart does so on the
    # independent review gateway: the reviewer never writes files).
    guard = environ.get(REWRITE_GUARD_ENV, "true")
    if guard not in ("true", "false"):
        raise RuntimeError("model gateway rewrite guard invalid")
    if cls is AgentCLIAdapter:
        return cls(seconds=int(seconds), rewrite_guard=guard == "true")
    url = fixed_url(environ.get("AI_SDLC_MODEL_UPSTREAM_URL", ""), cls.path_suffix)
    model = environ.get("AI_SDLC_MODEL_UPSTREAM_MODEL", "")
    if not MODEL_ALIAS.fullmatch(model):
        raise RuntimeError("model upstream unavailable")
    credential = read_credential(environ.get("AI_SDLC_MODEL_UPSTREAM_CREDENTIAL_FILE", ""))
    if cls is AnthropicAdapter and not credential:
        raise RuntimeError("model upstream credential unavailable")
    direct = environ.get("AI_SDLC_MODEL_UPSTREAM_DIRECT_ANSWERS", "false")
    if direct not in ("true", "false"):
        raise RuntimeError("model upstream unavailable")
    omit = environ.get(OMIT_SAMPLING_ENV, "false")
    if omit not in ("true", "false"):
        raise RuntimeError("model upstream sampling setting invalid")
    # A private CA bundle only ever narrows HTTPS trust: with plain HTTP it
    # would protect nothing, so that combination refuses to start.
    ca_file = environ.get(UPSTREAM_CA_ENV, "")
    if ca_file and urlsplit(url).scheme != "https":
        raise RuntimeError("model upstream CA bundle unavailable")
    return cls(url, model, int(seconds), credential, direct == "true", guard == "true", upstream_limit(environ),
               upstream_tls_context(ca_file), omit == "true")


def upstream_limit(environ=os.environ):
    """The installation's declared upstream request limit (optional), bounded
    by the gateway's own ceiling; unset or empty keeps that ceiling. A value
    that is not a plain integer within the bounds refuses to start."""
    value = environ.get(UPSTREAM_MAX_REQUEST_ENV, "")
    if value == "":
        return MAX_UPSTREAM_REQUEST_BYTES
    if (not value.isascii() or not value.isdigit() or value != str(int(value))
            or not UPSTREAM_MAX_REQUEST_MIN <= int(value) <= UPSTREAM_MAX_REQUEST_MAX):
        raise RuntimeError("model upstream request limit invalid")
    return min(int(value), MAX_UPSTREAM_REQUEST_BYTES)
