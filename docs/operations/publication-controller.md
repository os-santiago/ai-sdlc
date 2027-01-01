# Signed publication controller

The controller composes the verifier's signed handoff, immutable candidate,
behavior proof and independent review with current issue observations. Every
external effect repeats the complete authority check under release-manager's own
read-only evidence identity. It never borrows a verifier or worker credential.

Before acquiring a 120-second claim, it reconstructs the candidate from public
pinned source and derives the exact two-file Git tree. The plan fixes the branch,
the installation's [commit identity](publication-writer.md#commit-identity) and
the `[skip release]` marker; the plan digest the claim records binds all three.
Model output cannot supply a URL, shell command, branch, commit identity,
publication waiver or deployment target.

The writer's pre-send callback commits an intent bound to the actual serialized
HTTP body. It checks authority again before transport and after the response.
Tree, commit, branch and PR acknowledgements are ordered and non-replayable.
An ambiguous tree or commit write is first resolved within the claim by a
read of the expected, content-addressed object
([lookup](publication-reconciliation.md#resolution-within-the-claim-lookup)):
it exists, and the effect is acknowledged and publication continues; it is
proven absent, and the identical request is retried exactly once; anything
else keeps the effect uncertain. Unknown results stop publication and
quarantine subsequent work. The final proof
requires all four receipts and grants neither merge nor deployment authority.

While quarantined, each poll attempts to [reconcile](publication-reconciliation.md)
at most one eligible uncertain effect by read-only forge observation. Until the
original claim has settled, and while every eligible effect is waiting out its
retry backoff, the poll reports `publication-quarantined` without querying the
forge. Exact existence records the receipt the call would have produced; proven
absence records a known no-send. A missing branch is not proof. Anything else
keeps the quarantine. The original request is closed as failed and
never retried. The poll reports `publication-reconciled` once no uncertain effect
remains.

## Capability boundary

`AI_SDLC_PUBLICATION=true` is a trusted configuration ceiling. It requires
verification mode and independent review, and permits only `publish-candidate`
in addition to their existing operations. Other downstream grants and autonomy
levels remain rejected. This change does not install the option, routes, GitHub
credentials, database grants or a running reconciler. Those require the explicit
installation integration.

## Reproduce the isolated conformance check

Build the execution and review test drivers from the same checkout. Use the
existing `tools/verify_review_flow.py --scenario approve` procedure with
`AI_SDLC_PUBLICATION_FIXTURE=1` and `AI_SDLC_PUBLICATION_REPORT=/tmp/publication.json`.
The procedure requires the owned disposable kind cluster and loopback PostgreSQL
`ai_sdlc_test` database documented by the review fixture. Test-only private
identities never enter executor Pods.

This adds a real signed HTTP inbox and PostgreSQL publication controller after
actual SCC/Kubernetes generation, behavior verification and independent review.
Its forge is deliberately synthetic: it checks success, a lost tree response,
authority revocation and a lost PR response without creating GitHub resources.
The quality workflow runs this bounded extension for its approved scenario and
uploads separate publication evidence. It is not the autonomous issue-to-kind
production E2E.

`tools/validate_runtime.py` additionally runs build, vet, proof-binding tests and
real PostgreSQL journal/fault tests. The GitHub transport has separate bounded
real TLS HTTP tests in `internal/publication`.

## Stop log

When a poll stops, the release manager logs
`publication reconciliation stopped safely: <stage>`. The stage is bounded
controller metadata, never a response body, URL, credential or candidate text:
`authority`, `source`, `source-exhausted`, `tree-plan` (with a terminal
refusal's reason class appended, see below), `base-moved` (see
[main moved since the source](#main-moved-since-the-source)), `claim`, `proof`, `commit-proof`,
`quarantined`, `configuration`, `unknown` (a store error before any write), or a write stage (`tree`, `commit`, `branch`, `pull-request`)
with the writer's class appended, for example `tree-status-422`. Before the
claim, `authority` names which check refused:
`authority-current-<step>` (the first proof check),
`authority-revision` (the authorizing revision after the source fetch),
`authority-recheck-<step>` (the proof re-read before the claim) or
`authority-changed` (the re-read proof differs). `<step>` is the proof step
that refused (`publicationflow.ProofSteps`): `configuration`, `request`,
`policy`, `receipt`, `command`, `review-policy`, `verification`, `review`,
`proofs`, `policy-changed`, `review-changed` (also a context that ended) or
`command-expired`. The writer classes are:

- `status-<code>` (or `status-4xx`, `status-5xx`): the forge answered with that
  HTTP status and created nothing the writer accepted.
- `transport`: the connection, TLS handshake or deadline failed; the request may
  or may not have reached the forge.
- `response`: a `201` whose headers or body the writer refused.
- `mismatch`: a decoded `201` that is not the planned object.
- `fence`: current authority was lost after the response, or the caller's
  deadline expired after it arrived.
- `base-moved` (pull request only): a decoded `201` that is the planned pull
  request in every field except its base SHA, which is a valid other commit.
  See [main moved since the source](#main-moved-since-the-source).

Every class but `base-moved` leaves the effect uncertain, exactly as before;
the class only tells an operator where to look.

### Terminal refusals before the claim

A refusal that is deterministic for the queued command stops the request at
once, before any claim, plan digest or forge write, instead of leaving it
queued until it expires (issue #982, migration 0058). The request turns
`failed` with a named reason, leaves no effect and never quarantines
publication:

| Stop line | Reason | Cause |
|---|---|---|
| `tree-plan-out-of-publication-scope` | `out-of-publication-scope` | the delta changes a path the bound manifest's `publication` section does not allow (or denies, including the always-denied repository automation), deletes a file, changes a mode (in either direction), or writes an empty or binary file |
| `tree-plan-delta-too-large` | `delta-too-large` | the delta exceeds `maxChangedFiles`, `maxFileBytes` (or the writer's 512 KiB file bound) or `maxChangedBytes`, counted as each changed file's whole new content |
| `tree-plan-refused` | `tree-plan-refused` | `publication.PrepareTree` refused the plan for another reason, for example a pinned source the delta no longer applies to. A manifest the process does not have bound (`publication.ErrManifestUnbound`) is not terminal: the stop line is `tree-plan` and the request stays queued |
| `source-exhausted` | `source-unavailable` | the pinned source could not be read `publicationflow.MaxSourceAttempts` (5) times in a row over at least `publicationflow.MinSourceFailureWindow` (10 minutes), counting only failures that are not forge availability failures |
| `base-moved` | `base-moved` | `main` no longer equals the candidate's source (migration 0071); see [main moved since the source](#main-moved-since-the-source) |

The scope check needs only the delta and the manifest, so it runs before the
source is fetched; it applies the same rules as the writer
(`publication.CheckScope`, held equal to the writer's plan check by a
differential test). A source fetch failure keeps the request queued
(`source`). A forge availability failure (a rate limit or a 5xx,
`sourcefetch.Unavailable`) says nothing about the pinned commit and is never
counted, so a rate-limit window leaves every queued request queued until it
expires, as before. Other failures (for example a 404 for a commit that is
gone, a refused archive or a network failure) count; a successful fetch
forgets them, and so does a release manager restart (the request's expiry
still bounds it).

`tree-plan-refused` is a refusal of the work (a `failed` verdict in the flow
console), not a safe stop: with the manifest bound, every remaining
`PrepareTree` refusal is decided by the candidate's own delta against its
pinned source and recipe (a delta that no longer matches its digest or
candidate tree, does not apply, or breaks the reference recipe's file set),
so retrying cannot succeed. The one refusal that depends on process state, a
manifest the process does not have bound or no longer supports (`publication.ErrManifestUnbound`,
for example during a reload), keeps the request queued. When recording a refusal fails, the stop line names only its stage
(`tree-plan` or `source`) and the next poll reaches the same refusal again. A
schema without 0058 refuses the new reasons, so an older database keeps the
earlier behavior: the request stays queued until it expires.

### Main moved since the source

A candidate is built on the source commit intake read from `main`. The merge
expects that commit as the merge commit's first parent and external review pins
it, so a candidate whose source is no longer `main` can never merge as is. This
happens when two lanes on one repository overlap: another lane merged after
this candidate's source was read (issue #1265). By default the intake runs
[one lane per repository](repository-lanes.md) (issue #1267), so a second
issue of the repository is recorded, and its source read, only after the
earlier lane is terminal; the stops below remain the safety net when that is
turned off, when the lane check fails open, or when a busy lane outlived its
bound and the next issue ran concurrently.

- **Before the claim.** Right before it claims a request, the release manager
  reads `refs/heads/main` with its read-only forge view
  (`publication.Reader.MainHead`). When `main` differs from the source, the
  request is refused at once with reason `base-moved` (stop line `base-moved`),
  before any forge write: no branch or pull request is created and publication
  is never quarantined. When `main` cannot be read, publication proceeds as
  before and logs `publication base check: outcome=unavailable`.
- **Race after the check.** When `main` moves between that read and the pull
  request's creation, GitHub creates the planned pull request and reports the
  new tip of `main` as its base. A response that matches the plan in every
  field except the base SHA, which is a valid other commit, is a known effect,
  not a mismatch: the pull request effect is acknowledged with its number, the
  request stops with reason `base-moved` (stop line
  `pull-request-base-moved`) and publication is not quarantined. The request
  is never published, so the merge controller never selects its pull request.
  Reconciliation of an uncertain pull request effect applies the same rule
  ([reconciliation](publication-reconciliation.md)): such a pull request is
  outcome `base-moved`, and its receipt is recorded.
- Every other difference in the response (head SHA or branch, base ref,
  repository, state, draft, URL, number, or a base SHA that is not a valid
  commit SHA) stays a `mismatch` and quarantines, exactly as before.

`base-moved` is a safe stop, not a refusal of the work (a `stopped-safely`
verdict in the flow console). The runtime does not re-attempt the issue on
its own: there is no automatic retry from the new `main`, and re-delivery is
an operator action
([re-delivery](publication-reconciliation.md#re-delivery-is-an-operator-action-decision-can-be-changed-later)).
To deliver the issue again:

1. After a stop in the race, close the pull request the forge created (a
   short comment that it was created on a moved base) and delete its branch.
   The runtime does not close it: the request was never published, so a
   retry does not supersede it either (only a published pull request is
   superseded, see
   [retried publications](merge-controller.md#retried-publications)), and
   the runtime never deletes a branch. After a stop before the claim nothing
   was created.
2. Re-label the issue (remove and re-add the trigger label). Intake then
   records a new generation whose source is the current `main`, and the
   issue is generated, verified, reviewed and published again under the
   usual budgets.

A schema without migration 0071 refuses the new reason: a request refused
before the claim then stays queued until it expires (the stop line is
`base`), and a request stopped in the race is recorded as `uncertain` (its
pull request effect is still acknowledged, so it does not quarantine).

Verification applies the same scope check before any pod runs, so a candidate
outside the publication policy is normally refused there
([verification repair](verification-repair.md#publication-scope-refusals)),
and the generator prompt states the scope from the reviewed manifest. The merge loop logs
`merge reconciliation stopped safely: <state>`, for example `merge-quarantined`
while an unacknowledged merge effect blocks every later merge, and counts the
same state as the stop `stage`. It logs `merge reconciliation: merge-reconciled`
when [merge reconciliation](merge-reconciliation.md) lifts the quarantine. A merge
quarantine does not make the release manager unready.
