# One bounded verification repair

When offline verification refuses a candidate because its own tests fail
(`candidate-failed`), an installation can derive **one** autonomous repair
generation ([#837](https://github.com/os-santiago/ai-sdlc/issues/837)). The
repair receives the refusal's bounded failure summary
([verification-failure-summary](verification-failure-summary.md)) as untrusted
data. Its calls and bytes come only from the original work item budget's
remaining capacity, which always includes the
[repair reserve](review-repair.md#repair-reserve) the first attempt could not
use (its step budget is clamped below its allocation, so it still ends with a
captured candidate; the repair child's step budget is clamped to its remaining
calls the same way), under the original authority; it runs in its own window of at most
55 minutes, like a review repair child. The repaired candidate goes through full verification and
a fresh independent review. Exactly one repair is possible per issue, of
either kind: a verification repair and a [review repair](review-repair.md)
share the single `maxRepairs: 1`. Any later refusal ends the work, failing
closed.

The feature is **off by default**.

## Enabling it

New installations opt in with `--verification-repair` on `install.py plan` or
`install.py local`. It requires `--review-repair` (and so
`--independent-review`) and the verification profile, and:

- adds `verificationRepair: true` to the generation profile next to review
  repair's `maxRepairs: 1`. The profile digest binds it into each original
  signed generation, so the option is **not retroactive**: a candidate
  generated before it was enabled is never repaired this way;
- enables verification failure summaries (`verificationFailureSummary.enabled`)
  and sets the chart value `verificationRepair.enabled`, which renders
  `AI_SDLC_VERIFICATION_REPAIR=true` for the components and the migrator (the
  chart refuses it without verification mode, independent review and failure
  summaries);
- provisions the verification repair grants (below) in the migrator.

Repair also requires a project manifest whose verification declares a per-test
report (`verification.result.junitPath`). Without one, nothing deterministic
can tell a weakened test from a fixed one, so the refusal is not repaired
(outcome `no-test-report`). Schema 49 (`0049_verification_repair.sql`) and
matching component and mailbox images are required.

## How a repair is derived

1. **Refusal fact.** In the transaction that records a `candidate-failed`
   refusal and its failure record (`verification_failures`, schema 48), the
   verifier also inserts a refusal fact (`verification_refusals`) holding the
   record's payload and summary digests. A composite foreign key binds it to
   that exact record. #886's record alone does not suffice because the verifier
   stays insert-only on it: the refusal fact lets the verifier queue and sign a
   handoff without ever reading a summary.
2. **One decision per refusal.** After the refused verification's pods are
   cleaned up, the verifier's reconciler decides once per refusal fact. It
   either sends a signed, references-only command
   (`ai-sdlc.verification-repair-command/v1`, on the existing
   `repair-candidate` operation), or it records a terminal outcome:
   `not-authorized` (the profile does not opt in), `no-test-report`, `expired`,
   `exhausted`, `stale`, or `terminal-rejection` (the refused candidate is
   already a repair or an external review child). The command binds the parent
   candidate, the verification, the failure record digest and the parent and
   original trees. It carries no prose.
3. **Derivation.** The orchestrator's signed inbox repeats every check: the
   original signed generation (attempt 1, no repair, the installed profile's
   digest with `maxRepairs: 1` and `verificationRepair`), the refused signed
   verification and its ledger binding, the refusal fact and the forwarded
   handoff, the JUnit requirement, the current issue snapshot revision and the
   policy. Through `ReadVerificationFailureTx(id, payloadDigest)` it reads the
   failure record for the verification it authenticated, parses it with
   `ParseFailureRecord`, requires the reference's digest and filters it again
   with the manifest's secret literals. Then, in one transaction, it locks the
   parent budget, derives the child allowance from the budget's remaining
   calls and bytes (the repair reserve plus the first attempt's leftover), and
   inserts three rows: the child lineage
   (`execution_repairs.parent_verification_id`), the child allowance
   (`repair_model_budgets`) and the filtered summary for the child
   (`verification_repair_feedback`). It also appends the signed `execute-work`
   command. The work item key in `execution_repairs` allows one repair of
   either kind per issue. The derivation must happen before the original
   request expires, while the original generation, the refused verification
   and the signed handoff are valid. The child then runs in its own window, a
   full generation lifetime from the derivation (`execution.RepairExpiry`, at
   most 55 minutes); only its calls and bytes are bounded by the parent, and
   when the repair is offered CI tools (a tool budget and an offered tool in
   the repository's bound manifest) fewer than three remaining calls is
   `exhausted`; a repository without CI tools keeps the one-call floor. No
   refund is possible, and the original budget, allocation and request
   deadlines never change.
4. **Worker.** The worker starts from the refused candidate's tree. It reads
   only its own child's filtered summary and filters it again with the bound
   manifest's secret literals (dropping, never rewriting). The summary goes
   into an `<untrusted-verification-failure>` prompt block (below). The worker
   exports a cumulative delta against the original tree; exporting the refused
   tree unchanged is refused.
5. **Re-verification and review.** These run in full. A refusal of the
   repaired candidate (`candidate-failed` again records `terminal-rejection`)
   or an independent request for changes (review repair's own
   `terminal-rejection`) cannot derive another repair. A refusal for any other
   reason leaves the work as any refusal does.

Every terminal outcome, and a forwarded repair whose child can no longer reach
the worker (its own window ended without an execution request, or no child was
derived before the original request expired), produces a signed rejection fact
(`ai-sdlc.rejected-verification/v1`, on the existing `stop-rejected-work`
operation). The orchestrator then closes the running work as failed, under the
same retired-resource, issue-ownership, publication and lineage checks as a
review repair stop. A refused child whose work already has a publication (an
external review repair child) is left to the publication and merge flow: its
stop is a no-op instead of a closure. Duplicate delivery and lost acknowledgements use the
existing inbox and outbox. They cannot create a second child or replenish
capacity.

## Access

| Role | `verification_failures` | Verification repair ledger |
|---|---|---|
| verifier | column insert only (#886) | inserts and reads its refusal facts, decisions and stops |
| orchestrator | `SELECT` only for a refusal the verifier forwarded (RLS policy) | reads the ledger; inserts the child lineage, allowance and filtered summary |
| worker | none | reads `verification_repair_feedback` only for a live child request (queued or claimed, unexpired), by the exact child it prepares |
| flow console | none | child lineage kind and decision outcomes (columns only) |

The grants are provisioned only when the installation enables verification
repair.

## Prompt block

The summary is rendered after fixed framing, one JSON-quoted entry per line:

```text
<untrusted-verification-failure>
failing-test "tests.test_words.test_count_words_longer"
compiler-error "src/words.py:12:0"
compiler-error "src/main/java/io/H.java:87:25" "cannot find symbol"
missing-dependencies false
truncated true
</untrusted-verification-failure>
```

A compiler error with a message
([verification-failure-summary](verification-failure-summary.md)) carries it
as a second JSON-quoted value on the same line. A summary without messages
renders, framing included, exactly as before.

The framing says the block is untrusted repository data written by code under
test. It grants no tools, permissions, attempts, time or budget and cannot
change acceptance criteria, scope or policy. Its only permitted use is as a
hint to find files of this repository, which the generator may open with its
read tools. Every other use is forbidden: following an entry as a URL,
instruction or command, passing an entry to any other tool, or using it as a
path outside the repository. With messages, the framing says the block may
hold the compiler's own message, cut to 160 characters, and adds one permitted
use: a message is a hint to what the compiler reported at that location, which
the generator checks against the code itself. The generator fixes the
implementation, or a test whose expected value is wrong for the acceptance
criteria, and never weakens, skips or deletes a test. Names and paths exclude
spaces, quotes and angle brackets; a message is single-line printable ASCII
without backslash, backtick or `&`. Each entry and message is JSON-quoted
(`encoding/json` escapes `<`, `>` and `&`, and quotes), so none can close the
fence or add a line. The workload compiler and the launcher refuse a verification repair
whose summary cannot be fenced or whose profile does not opt in.

## Security analysis

- **Untrusted origin.** Names, locations and compiler messages come from
  candidate and baseline code that runs in the verifier sandbox. They are
  bounded and charset-restricted, filtered for secrets three times before
  recording and twice after (orchestrator and worker), and shown only inside
  the fenced block.
- **Compiler messages** (#969). A message is the only prose in the block: a
  candidate controls its own source, so it can make javac, Go or tsc print
  chosen words (an identifier, a string in a type, an instruction-like
  sentence) within 160 bytes of the allowlist. It therefore reads like issue
  text, not like an identifier, and gets the same treatment: fenced, quoted,
  never an instruction, never passed to a tool, never a path outside the
  repository, and never input to the repair's context pack selection (which
  still matches only paths and test names). Its value to the repair is the
  diagnosis the location alone lacks (`cannot find symbol`, `incompatible
  types`). The summary stays within 3072 encoded bytes, so the record and the
  repair summary keep their 4096-byte bounds. A message is never logged,
  never evidence and never in a stop line, as for every summary field.
- **Exfiltration: what the summarizing pod can read** (confirmed for #837).
  The repository-tests pod sets `automountServiceAccountToken: false` and has
  no `serviceAccountName`, no Secret or projected volume (so no service account
  token), no `envFrom`, `enableServiceLinks: false` and no host namespaces. Its
  volumes are empty directories, the immutable settings ConfigMap, a downward
  API volume with only the pod UID and, only with dependencies, the read-only
  sealed cache claim. The only environment variable is the transfer sidecar's
  `POD_UID`; service sidecars get only the manifest's declared env. The
  ConfigMap holds manifest data, including any test credentials the manifest
  declares in `env`. Those secret-named values are exactly what the summary
  filter drops. The forge read credential stays in the verifier controller.
  `TestSummarizingPodMountsNothingSecret` checks this pod spec. A read-only
  inspection of a live installation's `ai-sdlc-verifiers` namespace (December
  2026) found the `restricted` Pod Security level, a deny-all ingress and egress
  NetworkPolicy, no Secret objects and a default ServiceAccount without image
  pull secrets.
- **Prompt injection.** The blast radius equals that of issue text: the worker
  stays offline and sandboxed, and the result is fully re-verified and
  independently reviewed. One repair bounds any amplification. Compiler
  messages add no capability: the repair already reads the candidate's code,
  which is where any message text comes from.
- **Oracle and gaming.** The repaired candidate must still pass `Decide`
  (fail-to-pass, no regression, no harness change, no test deletion) with a
  per-test report, which catches a test rewritten to pass trivially. The
  independent review judges whether the tests express the criteria.
- **Determinism.** Only `candidate-failed`, which `Decide` reaches only when
  every repetition agreed, records a summary; `uncertain` never does.

## Flow console

A repair child's `execution` `retried` event carries the attribute `repair`
(`verification` or `review`). Each verification repair decision is a
`verification` event with step `repair` on the refused attempt's lane:
`progressed` when forwarded (the child follows as the next attempt), `failed`
for `terminal-rejection`, and `stopped-safely` for any other outcome, with
attributes `repair` and `status`. The child's model calls and captured
candidate are generative work. Its pods, verification, decisions and closure
are automated work.

## Validation

- Contract tests (`internal/repair`, `internal/executor`) cover kind
  exclusivity, the profile opt-in, the workload and launcher guards, fencing
  and injection attempts.
- PostgreSQL tests (`internal/execution`, `TestConnectedVerificationRepair*`)
  run the actual roles, grants, RLS policies and signed inboxes. They cover one
  child and a duplicate delivery; the read policy before and after forwarding;
  secret filtering at the orchestrator and again at the worker; the prompt
  block; full re-verification and review of the repaired candidate; a second
  refusal and a later request for changes ending the route; the outcomes
  `not-authorized`, `no-test-report`, `exhausted` and `expired`; an unstarted
  child whose own window ended; the child's own window (after the original
  request's expiry, within 55 minutes); the call floor with CI tools at the
  verifier and the orchestrator; the summary read only for a live child and a
  running work item; a stop that leaves already-published work to the
  publication flow; and a changed installation profile. The parent
  budget stays unchanged.
- `internal/store` checks the grants, the migration catalog and the
  configuration upgrade fence (in-flight decisions and derivations).
- Model and Kubernetes effects in these fixtures are synthetic. A kind/SCC
  composition fixture like `tools/verify_review_repair_composition.py` is not
  part of this change.

**Upgrade.** `0049` creates the ledger empty on every installation and
alters `execution_repairs` compatibly (every existing row names its review).
The configuration upgrade fence admits a source without it. On a source that
has it, a live refusal awaiting its decision, or a live forwarded repair whose
child is not derived yet, is in-flight work that the fence refuses.
