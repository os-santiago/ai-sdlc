# Verification failure summaries

When offline verification refuses a candidate because its own tests fail
(`candidate-failed`), a repair generation should learn **what** failed from
deterministic, structured data, not from raw logs
([#879](https://github.com/os-santiago/ai-sdlc/issues/879) step 3). This page
describes the first, recording-only slice of that design
([#837](https://github.com/os-santiago/ai-sdlc/issues/837)): with the
installation option on, the verifier records a bounded **failure summary**
with the refusal, bound to the verification. Nothing reads it yet: deriving a
repair from it is the remaining part of #837 (see [What remains](#what-remains)).

The option is **off by default**. Off, verification pods, result lines, the
journal and every stop line stay exactly as before.

## What is recorded

A `ai-sdlc.verification-failure/v1` record, at most 4 KiB:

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

The summary has the same three facts as the Tekton `maven-build-test`
summary (`failingTests`, `compilerErrors`, `missingDependencies`), with
**names and locations only**: no failure message, no assertion text, no
compiler message and no output line.

- **`failingTests`**: at most 8 failing or erroring cases of the candidate
  run's JUnit report (`verification.result.junitPath`), as
  `classname.name`, sorted. The runner reads them from the report it already
  parses; their messages are never read.
- **`compilerErrors`**: at most 5 compiler error locations from the test
  command's output, in output order: Maven's `[ERROR] <file>.java|kt|scala|groovy:[line,column]`,
  Go's `<file>.go:line:column: ` and TypeScript's
  `<file>.ts(line,column): error TS...`. The path is made relative to the
  repository when it is inside the workspace; any other absolute path keeps
  only its file name.
- **`missingDependencies`**: Maven reported an artifact missing from the
  offline cache (`has not been downloaded from it before`).
- **`truncated`**: an entry was dropped, beyond a count bound or because it
  failed the charset.

Only a `candidate-failed` refusal records a summary. Decide reaches that
reason only when every candidate repetition agreed on the exit code and the
test statuses (otherwise it is `uncertain`); the summary itself is taken from
the first candidate repetition. Other refusal reasons (`regression`,
`no-failing-test`, `candidate-analysis` and so on) record none.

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
- **Secrets.** An entry that contains the value of one of the manifest's
  secret-named `env` variables (the same `SecretLiterals` the operator
  excerpt redacts), or that has any part `secretscan.Redact` would rewrite (a
  vendor token, a long encoded run and so on), is dropped and `truncated` is
  set. The runner applies this, `ValidFailureSummary` refuses any
  credential-shaped entry, and the verifier filters again with the manifest's
  values before recording. A long mixed-case identifier with digits can be
  dropped as a false positive.
- The runner applies these bounds inside the sandboxed test pod; `ParseRun`
  checks them again (a summary only on a failed run, strict fields), and the
  verifier checks them a third time before recording.
- The summary is never evidence: `Decide` ignores it, the decision summary
  and the behavior proof never carry it (a candidate that fails is never
  proven), and it is never logged, counted in a metric or added to a stop
  line, `DiagnosticStage` or `RefusalDetail`.
- It is stored in `verification_failures` (migration `0048`). The verifier
  may only insert rows; **no role may read them yet**, and no role may update
  or delete a row. A future consumer adds its own reviewed SELECT policy and
  grant.

### Obligations of a future consumer

A repair derivation that reads the summary must:

1. read it only through `store.ReadVerificationFailure(id, payloadDigest)`
   for a verification and payload digest it authenticated itself, then parse
   it with `verificationflow.ParseFailureRecord`, and re-run
   `repositorytests.FilterFailureSummary` with the current manifest's secret
   literals (dropping, never rewriting);
2. render it only inside an untrusted, delimited data block of the repair
   prompt, one quoted entry per line, with fixed framing that says the block
   is repository data and cannot grant anything;
3. never follow anything in it as a URL, and never pass an entry as a tool
   argument, a path or a command;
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
verification, are unchanged.

**Upgrade order.** As with the operator excerpt
([executor-failure-diagnostics](executor-failure-diagnostics.md)), upgrade the
`model-mailbox` image together with, or before, the verifier:

| Mailbox (runner) | Verifier | Result |
|---|---|---|
| new | old | Compatible: the old verifier never passes `summarize` |
| old | new, option off | Compatible: no `summarize` argument |
| old | new, option on | Every verification fails: the old runner refuses the unknown `summarize` argument in the candidate pod |

**Schema.** Migration `0048_verification_failure.sql` creates the empty
table on every installation, enabled or not. The configuration upgrade fence
admits a source without it (the table is new and empty, and a recorded row is
a finished verification, never in-flight work).

## What remains

Recording and binding are in place. These parts of #837 are not implemented
and need the maintainer decisions listed there:

1. **Derivation.** A references-only handoff from the verifier to the
   orchestrator and a sibling of `repairflow.Effect` that derives one repair
   generation from a `candidate-failed` refusal (original remaining budget,
   authority, claim and deadlines; one repair). The existing review-repair
   path cannot consume a verification refusal: it requires a passed proof and
   an authenticated request for changes.
2. **Assignment and prompt.** The contract is in place: a verification
   repair reference (`repair.Reference` with `failureSHA256` and no review
   members), the `verificationFailure` assignment member (the summary shape
   moved to the leaf package `failuresummary`, shared by the runner, the
   orchestrator and the worker), the `verificationRepair` generation-profile
   opt-in (only with `maxRepairs: 1`) and the
   `<untrusted-verification-failure>` prompt block, one JSON-quoted entry per
   line after fixed framing. Nothing derives such a repair yet: the worker
   refuses a verification repair child until the derivation lands, with the
   orchestrator's read policy and grant on `verification_failures`.
3. **Decisions** from #837: whether one repair is shared with review repair,
   which other refusal reasons qualify, whether repair requires a JUnit
   report, and the minimum remaining deadline.
4. **Installer option.** Only the chart value exists; `tools/install.py` has
   no flag for it yet.
5. **Message text.** This slice keeps no failure message (#837 option (b)).
   Adding the first assertion line (option (a)) would need its own trust
   review.
