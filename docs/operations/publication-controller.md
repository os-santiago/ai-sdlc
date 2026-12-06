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
refusal's reason class appended, see below), `claim`, `proof`, `commit-proof`,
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

Every class leaves the effect uncertain, exactly as before; the class only tells
an operator where to look.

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

Verification applies the same scope check before any pod runs, so a candidate
outside the publication policy is normally refused there
([verification repair](verification-repair.md#publication-scope-refusals)),
and the generator prompt states the scope from the reviewed manifest. The merge loop logs
`merge reconciliation stopped safely: <state>`, for example `merge-quarantined`
while an unacknowledged merge effect blocks every later merge, and counts the
same state as the stop `stage`. It logs `merge reconciliation: merge-reconciled`
when [merge reconciliation](merge-reconciliation.md) lifts the quarantine. A merge
quarantine does not make the release manager unready.
