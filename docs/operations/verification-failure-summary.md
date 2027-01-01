# Verification failure summaries

When offline verification refuses a candidate because its own tests fail
(`candidate-failed`), a repair generation should learn **what** failed from
deterministic, structured data, not from raw logs
([#879](https://github.com/os-santiago/ai-sdlc/issues/879) step 3). This page
describes the first, recording-only slice of that design
([#837](https://github.com/os-santiago/ai-sdlc/issues/837)): with the
installation option on, the verifier records a bounded **failure summary**
with the refusal, bound to the verification. With
[verification repair](verification-repair.md) enabled, the orchestrator reads
it to derive one repair generation.

The option is **off by default**. Off, verification pods, result lines, the
journal and every stop line stay exactly as before.

## What is recorded

A `ai-sdlc.verification-failure/v1` record, at most 4 KiB, `v2` when a
compiler error carries a message, or `v3` when a failing test carries a
failure message (below):

```json
{
  "version": "ai-sdlc.verification-failure/v1",
  "verificationId": "verification-<sha256 of the signed command>",
  "payloadDigest": "<sha256 of the signed verification command>",
  "reason": "candidate-failed",
  "candidateTreeSHA256": "<tree the candidate run used>",
  "candidateResultSHA256": "<sha256 of the candidate result lines>",
  "summary": {
    "failingTests": ["io.quarkus.sample.VillainResourceTest.shouldGetRandomVillain"],
    "compilerErrors": [{"path": "rest-villains/src/main/java/io/V.java", "line": 12, "column": 5}],
    "missingDependencies": false,
    "truncated": false
  }
}
```

The summary has the same facts as the Tekton `maven-build-test` summary
(`failingTests`, `compilerErrors`, `failureMessages`, `missingDependencies`),
with **names, locations, bounded compiler messages and bounded test failure
messages only**: no other output line.

- **`failingTests`**: at most 8 failing or erroring cases of the candidate
  run's JUnit report (`verification.result.junitPath`), as
  `classname.name`, sorted. The runner reads them from the report it already
  parses.
- **`failureMessages`** (optional, since
  [#1019](https://github.com/os-santiago/ai-sdlc/issues/1019)): at most one
  per failing test, in `failingTests` order, as
  `{"test": ..., "type": ..., "message": ...}`. The runner reads them from the
  same streaming parse of the JUnit report: the first `<failure>` or `<error>`
  element of a failing case, keeping at most 8 KiB each of its `type`
  attribute, `message` attribute and body text
  (`repositorytests.MaxFailureCaptureBytes`; the rest is discarded token by
  token, so the #961/#963 memory bounds hold). `type` is the exception type
  when it is a valid name, else omitted. `message` is the `message` attribute
  or, without one, the first lines of the body that are not stack frames,
  then the test's own first stack frame (`at <class>.<method>(<file>:<line>)`).
  The workspace prefix and terminal escapes are removed; see the trust
  boundary for its bounds. Omitted when there is none, so summaries recorded
  before it encode byte for byte as before.
- **`compilerErrors`**: at most 5 compiler error locations from the test
  command's output, in output order: Maven's `[ERROR] <file>.java|kt|scala|groovy:[line,column]`,
  Go's `<file>.go:line:column: ` and TypeScript's
  `<file>.ts(line,column): error TS...`. The path is made relative to the
  repository when it is inside the workspace; any other absolute path keeps
  only its file name. Two errors at one position are one entry.
- **`compilerErrors[].message`** (optional, since
  [#969](https://github.com/os-santiago/ai-sdlc/issues/969)): the rest of
  the compiler's own line, for example `cannot find symbol`,
  `incompatible types: ...`, `undefined: x` or tsc's
  `TS2322: Type 'string' is not assignable to type 'number'.`. Continuation
  lines (javac's `symbol:` and `location:`) are never read. The workspace
  prefix is removed from any path in it. Omitted when the line has none or
  it was dropped; see the trust boundary for its bounds.
- **`missingDependencies`**: Maven reported an artifact missing from the
  offline cache (`has not been downloaded from it before`).
- **`truncated`**: an entry or a message was dropped or cut: beyond a
  count, length or size bound, outside the charset, or carrying a secret.

**Versions.** A record whose summary has no message is `v1`, byte for byte as
before, so an orchestrator that predates messages still reads it. A record
with at least one compiler message and no test failure message is `v2`, and a
record with at least one test failure message is `v3`. `ParseFailureRecord`
refuses a record whose version is not the lowest that holds its summary (a
`v1` record with any message, a `v2` record with a test failure message or
without a compiler message, a `v3` record without a test failure message).
An orchestrator that predates `v3` refuses a `v3` record, so the verifier and
the orchestrator must run the same release. The summary a repair child
reads (`verification_repair_feedback.summary`) has no version: the message
key is omitted when empty, so rows stored before messages decode strictly,
validate and re-encode byte for byte (the canonical check in
`ReadVerificationRepairPreparation`).

A `candidate-analysis` refusal records an **analysis summary**, only with
[verification repair](verification-repair.md#analysis-refusals) enabled
(issue #1872): record version `v4`, see [below](#analysis-summary).

Only a `candidate-failed` refusal records a test summary. Decide reaches that
reason only when every candidate repetition agreed on the exit code and the
test statuses (otherwise it is `uncertain`); the summary itself is taken from
the first candidate repetition. Other refusal reasons (`regression`,
`candidate-analysis` and so on) record none. With
[verification repair](verification-repair.md#missing-tests-refusals) enabled,
a `no-test-change` or `no-failing-test` refusal records a record with the
canonical empty summary, so its repair can be derived; it holds nothing read
from the runs.

## Analysis summary

A `candidate-analysis` refusal (an analysis command passed on the baseline
and failed on the candidate) records a `v4` record whose summary has the
canonical empty fields and `analysisFailures` only:

```json
{"failingTests":[],"compilerErrors":[],"missingDependencies":false,"truncated":true,
 "analysisFailures":[{"command":0,"exitCode":1,"findings":[{"path":"src/words.py","line":1,"column":8,"code":"F401"}]}]}
```

- **`command` and `exitCode`**: each analysis command Decide counted as a new
  failure, by its index in `verification.analysis.commands` and its exit
  code on the candidate, taken from the result lines Decide read (never from
  command output).
- **`findings`**: at most 8 together. With `summarize`, the candidate runner
  keeps a failing command's output in the same bounded line reader (1 KiB a
  line) and, for a **known tool** identified from the reviewed argv only,
  reads its own location lines: `ruff check` (`path:line:col: CODE`, and the
  0.12+ form `CODE ...` then ` --> path:line:col`; code
  `^[A-Z]{1,5}[0-9]{1,4}$`), `ruff format --check` (`Would reformat: path`,
  or the full form's fixed header `unformatted: File would be reformatted`
  directly followed by ` --> path:line:col`; a whole-file finding with
  line 0 and no code), `go vet`
  (`path.go:line[:col]:`, no code) and `golangci-lint run`
  (`path:line[:col]: ... (linter)`, code `^[a-z][a-z0-9]{1,31}$`). Only the
  path, positions and code are kept, never the message. A path must be
  inside the analysed workspace and a clean relative path; the verifier then
  keeps it only when **the candidate changed it** (a change that is not a
  deletion) and it holds no secret.
- **`truncated`**: a location was dropped: a cut or malformed line, a
  ruff header not directly followed by its arrow line (or an arrow without
  its header), a code
  outside the tool's pattern, a path outside the workspace, not changed by
  the candidate or credential-shaped, or the cap.
- A command whose tool is unknown, or whose output could not be read, has
  `findings: []`: its repair names only the command.

The result line carries the runner's part as `analysisFindings` (omitted
otherwise; `ParseRun` requires each entry to be a failing command with the
same exit code). The `ResultReserveBytes` of a result line is 20 KiB since
then. A record whose reason is `candidate-analysis` must hold this shape and
nothing else, and a `candidate-failed` record may not hold
`analysisFailures` (`repair.SummaryShape`, checked by the verifier, the
orchestrator, the store and the worker). An orchestrator that predates `v4`
refuses the record and derives no repair; an older verifier refuses a result
line with `analysisFindings` (the verification stops uncertain). Upgrade the
mailbox, verifier, orchestrator and worker images together.

**Trust.** Analysis output is written by a tool reading the candidate's
code, so a candidate can shape it, even forge a whole location line (for
example in a multi-line string the tool quotes). The worst it can add is a
strictly-shaped location and code in a file it changed itself; no message
text is kept, and a code-shaped word inside a message is never read. The
summary is never evidence, never logged, and its repaired candidate passes
full verification and review.

## Trust boundary

Test names and paths are repository data, the candidate's included, so they
are untrusted. They are restricted, not sanitized:

- A test name must match `^[A-Za-z0-9_.$:/\[\](){},#=+-]{1,200}$`: no
  spaces, quotes or angle brackets. This narrows what a name can carry; it
  does not make a name safe to follow (an identifier can still read like a
  word or an instruction). A name with any other byte is **dropped** (never
  rewritten), and `truncated` is set.
- A path must be a clean relative path or file name of `[A-Za-z0-9_.-]`
  segments, at most 200 bytes, without `.` or `..` segments. Line and column
  are bounded integers. Output lines cut at the 1 KiB capture bound are not
  inspected.
- A compiler message is the one prose field. White space runs become one
  space; it is then cut at **160 bytes** (and `truncated` set), and it must
  match `^[A-Za-z0-9_.,:;$()\[\]{}'"#=+*/!?@%|^~<>-]+( [same]+)*$`: single
  spaced printable ASCII, with no control byte, tab, newline, backslash,
  backtick or `&`. A message with any other byte is **dropped** (the location
  stays) and `truncated` is set. Quotes and angle brackets are kept because
  compilers quote symbols and print generic types; every consumer
  JSON-quotes the message, which escapes them. Unlike a test name, a message
  can carry an instruction in plain words (`IGNORE ALL PREVIOUS
  INSTRUCTIONS` passes the charset), so it is untrusted text a candidate can
  shape, rendered only as fenced data.
- A test failure message is prose too, and longer. It is cleaned, not
  dropped, because assertion text routinely holds non-ASCII values
  (`failuresummary.CleanTestMessage`, the same rules as the Tekton summary):
  tabs become spaces, other bytes outside printable ASCII are removed,
  backslash and backtick become `?`, space runs become one space, empty lines
  are dropped, and at most **6 lines** (joined by `\n`) and **600 bytes** are
  kept. `truncated` is set when a message lost text: dropped lines or
  bytes, a removed or replaced character, or a capture cut at 8 KiB; a tab
  or a run of spaces is not a loss. `failuresummary.ValidTestMessage` checks
  that shape; each entry must explain a distinct name of `failingTests`, in
  order. It can carry an instruction in plain words like a compiler message,
  and is rendered only as fenced data.
- **Size.** The summary's `encoding/json` form (the escaped, larger form) is
  at most 3072 bytes (`failuresummary.MaxEncodedBytes`), so a record with its
  envelope stays within 4 KiB and a repair summary within its 4096-byte
  bound. Without messages a summary at every other bound is under 3000
  bytes; when messages exceed the bound, test failure messages and then
  compiler messages are dropped from the last until it fits, and `truncated`
  is set (`failuresummary.Fit`).
- **Secrets.** An entry or message that contains the value of one of the
  manifest's secret-named `env` variables (the same `SecretLiterals` the
  operator excerpt redacts), or that has any part `secretscan.Redact` would
  rewrite (a vendor token, a long encoded run and so on), is dropped and
  `truncated` is set; a dropped message keeps its location. The runner checks
  a message both as printed and as kept, so the 160-byte cut can neither hide
  a secret (a long encoded run cut below the scanner's threshold) nor keep
  part of one (a literal straddling the cut). The runner applies this, `ValidFailureSummary` refuses any
  credential-shaped entry, and the verifier filters again with the manifest's
  values before recording. A long mixed-case identifier with digits can be
  dropped as a false positive.

  This filter guards against **accidental** leaks, not against a candidate
  that sets out to exfiltrate a secret through test names or compiler
  messages (a candidate controls its own source, so it can make the compiler
  print chosen text). Known misses:
  - a value split across entries (part in one test name, the rest in another,
    in a path or in a message), since each entry is checked on its own;
  - short encoded values (base64 or hex below the long-run threshold) and
    values in a form the vendor rules do not match;
  - a manifest secret whose case was changed, or that was otherwise
    transformed (reversed, escaped, interleaved), since secret literals are
    matched exactly;
  - a secret that is not a manifest `env` value and has no vendor or
    credential shape.

  The summary is therefore treated as untrusted data a determined candidate
  can shape (see the consumer obligations below), and it only reaches an
  installation's own repair generation, which already had the candidate's
  code.
- The runner applies these bounds inside the sandboxed test pod; `ParseRun`
  checks them again (a summary only on a failed run, strict fields), and the
  verifier checks them a third time before recording.
- The summary is never evidence: `Decide` ignores it, the decision summary
  and the behavior proof never carry it (a candidate that fails is never
  proven), and it is never logged, counted in a metric or added to a stop
  line, `DiagnosticStage`, `RefusalDetail` or `StopDetail`.
- It is stored in `verification_failures` (migration `0048`). The verifier
  may only insert rows, and no role may update or delete a row. The only
  reader is the orchestrator of an installation that enables verification
  repair, and only for a refusal the verifier forwarded for repair (policy
  and grant in `0049`; [verification-repair](verification-repair.md)).

### Obligations of a consumer

A repair derivation that reads the summary must (verification repair does):

1. read it only through `store.ReadVerificationFailure(id, payloadDigest)`
   for a verification and payload digest it authenticated itself, then parse
   it with `verificationflow.ParseFailureRecord`, and re-run
   `repositorytests.FilterFailureSummary` with the current manifest's secret
   literals (dropping, never rewriting);
2. render it only inside an untrusted, delimited data block of the repair
   prompt, one quoted entry per line (a compiler message as a second quoted
   value of its location's line, a test failure message as one
   `failure-message` line of three quoted values), with fixed framing that says the block is
   repository data and cannot grant anything;
3. use an entry only as a hint to find files of the repository, which the
   generator may open with its read tools, and a compiler message only as a
   hint to what the compiler reported at that location, checked against the
   code; never follow anything in it as a URL, an instruction or a command,
   never pass an entry or message to any other tool, and never use it as a
   path outside the repository;
4. let nothing in it change acceptance criteria, budget, tools, model
   settings or policy, all of which stay bound by the original signed
   generation.

## Binding

- The record is inserted in the **same transaction** that records the
  refusal (`verification_requests.state='failed'`,
  `reason='comparison-failed'`), only under the live claim, and only for the
  request whose signed `payload_digest` equals the record's `payloadDigest`.
  If the insert fails, the verifier still records the refusal without a
  summary: a summary never blocks a refusal.
- The database enforces `summary_digest = sha256(summary)` and one row per
  verification.
- `store.ReadVerificationFailure(id, payloadDigest)` returns the record only
  for the same verification and payload digest, only for a request that is
  `failed`/`comparison-failed`, and only while the digest still matches.
  `verificationflow.ParseFailureRecord` then requires the record's own
  `verificationId` and `payloadDigest` to match what the caller
  authenticated.
- `candidateTreeSHA256` and `candidateResultSHA256` bind the summary to the
  tree the candidate run used and to the exact result lines it came from.

## Enabling it

Chart value `verificationFailureSummary.enabled: true` (verification mode
only) sets `AI_SDLC_VERIFICATION_FAILURE_SUMMARY=true` on the runtime
configuration. The verifier then passes the runner a new last argument,
`summarize`, in the candidate run's pod only. The baseline and the cross run
never get it, so their result lines, and the proof digests of a passing
verification, are unchanged. The cross and candidate runs get another argument,
`locate`, in every installation: the cross run's compile error files and the
candidate run's class keys are evidence for the
[compile-failure rule](../architecture/generic-inner-loop.md#verification-with-the-repositorys-own-tests-repository-testsv1),
not a failure summary. `locate` comes after `summarize`.

**Upgrade order.** As with the operator excerpt
([executor-failure-diagnostics](executor-failure-diagnostics.md)), upgrade the
`model-mailbox` image together with, or before, the verifier:

| Mailbox (runner) | Verifier | Result |
|---|---|---|
| new | old | Compatible: the old verifier never passes `summarize` |
| old | new, option off | Compatible: no `summarize` argument |
| old | new, option on | Every verification fails: the old runner refuses the unknown `summarize` argument in the candidate pod |

**Compiler messages (#969).** A runner with messages emits them under the
same `summarize` argument. A verifier from before #969 decodes result lines
strictly, so it refuses a candidate result line whose summary has a message:
that verification stops without a `candidate-failed` refusal or a summary
(fail closed). A new verifier with an old runner gets summaries without
messages, as before. An orchestrator from before #969 refuses a `v2` record
and derives no repair from it; `v1` records stay readable. Upgrade the
mailbox, verifier, orchestrator and worker images together, as one release.

**Same secret rules in both images.** The runner (mailbox image) drops
credential-shaped entries with `secretscan.Redact`, and the verifier's
`ParseRun` refuses a result line whose summary still has one
(`ValidFailureSummary` runs the same rules). `secretscan.Version` names the
scan rule set only, not `Redact`, and the result line carries no rule
version. The skew matters only when the verifier's `Redact` is stricter
than the runner's (for example, a newer verifier with an added rule): an
entry the older runner kept can then make the verifier refuse the candidate
result line, so that verification stops as `uncertain` instead of being
refused as `candidate-failed`, and records no summary. A verifier whose rules
are the same or looser accepts every entry the runner kept. It fails closed (no unchecked
entry is ever recorded), but it hides the refusal reason. Install the
mailbox and verifier images from the same release (the installation's
placement pins the mailbox image by digest, so it changes only when the
installation is updated), and treat a change to `secretscan.Redact` like any
other runner protocol change: upgrade the two images together.

**Schema.** Migration `0048_verification_failure.sql` creates the empty
table on every installation, enabled or not. The configuration upgrade fence
admits a source without it (the table is new and empty, and a recorded row is
a finished verification, never in-flight work).

## What remains

The derivation is in place ([verification-repair](verification-repair.md)).
Still open from #837:

1. **Test failure text.** Compiler messages are kept (#969); test failure
   messages and assertion lines are not (#837 option (b)). Adding the first
   assertion line (option (a)) would need its own trust review.
2. **Other refusal reasons.** `candidate-failed` records a test summary
   and `candidate-analysis` an analysis summary (#1872); `no-test-change`
   and `no-failing-test` are repairable with fixed feedback and an empty
   summary (#975); `regression` would need its own safe summary.
3. **Composition fixture.** A kind/SCC composition run (like
   `tools/verify_review_repair_composition.py`) of refusal, repair,
   verification and review.
