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

  This filter guards against **accidental** leaks, not against a candidate
  that sets out to exfiltrate a secret through test names. Known misses:
  - a value split across entries (part in one test name, the rest in another
    or in a path), since each entry is checked on its own;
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
   prompt, one quoted entry per line, with fixed framing that says the block
   is repository data and cannot grant anything;
3. use an entry only as a hint to find files of the repository, which the
   generator may open with its read tools; never follow anything in it as a
   URL, an instruction or a command, never pass an entry to any other tool,
   and never use it as a path outside the repository;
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

1. **Message text.** This slice keeps no failure message (#837 option (b)).
   Adding the first assertion line (option (a)) would need its own trust
   review.
2. **Other refusal reasons.** Only `candidate-failed` records a summary and
   can be repaired; `no-failing-test`, `regression` and `candidate-analysis`
   would each need their own safe summary.
3. **Composition fixture.** A kind/SCC composition run (like
   `tools/verify_review_repair_composition.py`) of refusal, repair,
   verification and review.
