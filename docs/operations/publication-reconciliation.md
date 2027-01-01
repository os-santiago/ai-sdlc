# Publication reconciliation

A publication effect is *uncertain* when the release manager journaled its
intent (the exact request digest) and may have sent the write, but recorded
neither a receipt nor a known no-send. That happens when the forge returns a
5xx, the connection drops or a fence fails after the request left. The request
then fails with reason `uncertain`, and
[`PublicationBlocked`](publication-journal.md) quarantines all publication:
the release manager reports `publication-quarantined` and reports itself not
ready.

The release manager now resolves such an effect itself, by **read-only
observation of the forge**. It never writes to the forge while reconciling,
and it changes the journal only when the forge proves what happened.

A tree or commit write is first resolved **within its own claim**, by looking
up the expected Git object ([resolution within the claim](#resolution-within-the-claim-lookup)).
Only what that lookup cannot prove, and every branch or pull request effect,
reaches the quarantine and the reconciliation described below.

## Resolution within the claim (lookup)

Tree and commit effects create Git objects, which are addressed by their
content. The release manager computes the expected object SHA from the exact
request it journaled before the POST, so a read can show whether that write
exists without trusting the lost response.

**Expected SHA.**

- *Tree.* The writer creates the tree with `base_tree` (the pinned source
  tree) and the changed files. The release manager fetches the whole pinned
  source snapshot, so it computes both the base tree and the full created
  tree locally (`publication.GitTreeSHA`): the base tree with the request's
  entries overlaid, which is what GitHub's create-tree with `base_tree`
  produces. `CreateTree` already refuses any response whose SHA differs, so
  the lookup depends on exactly the computation the write path does.
- *Commit.* The request fixes every input of the commit object: the tree,
  the single parent, the message with its `Signed-off-by` trailer, and the
  plan's commit identity as author and committer. Both dates are the claim's
  commit time (`publication_requests.commit_time`, whole seconds, database
  time), which `ClaimPublication` journals before any effect and which the
  request sends as an explicit UTC date. GitHub keeps supplied dates, so the
  SHA (`commitSHA`, `+0000`) is deterministic. No date is taken from the
  forge or from the moment of the POST.

Both are tested against real `git` (`write-tree` after `update-index` of the
base tree and the request's entries, and `commit-tree` with fixed dates).

**When it runs.** Only for a tree or commit attempt whose intent was journaled
and whose pre-send fence passed, when the writer reports an ambiguous outcome:
a transport failure (connection reset, TLS failure or deadline after the
request may have left), a `5xx` status, or a `201` whose body could not be
read. A `4xx`, a `201` naming another object, or a lost fence after the
response keeps the quarantine without any read.

**How it decides.** The controller re-derives the expectation from the plan
and requires its request digest to equal the digest journaled for the
attempt. It checks current authority (the same fence as every write), reads
the object with `publication.Reader` (the release manager's publication
credential, `GET` only, the observation table below), and checks authority
again:

| Lookup | Effect | Publication |
| --- | --- | --- |
| the object exists with the expected SHA (for a commit also its tree, parent, message and identity) | acknowledged with that SHA, as the creation response would have been | continues: the branch and pull request use that commit |
| `404` while the parent commit stays readable before and after it | recorded not sent with an absence record naming the expected SHA (`RecordPublicationEffectAbsent`), then the identical request is sent **once** more as a fresh effect | continues if the retry succeeds or its own ambiguous outcome resolves to an existing object |
| anything else (another object, an unreadable or rate-limited read, an error) | stays uncertain | quarantined, as before; reconciliation takes over after the settle window |

A retry is never retried: if its lookup also shows absence, the retry stays
uncertain and quarantines publication. The journal enforces the bound, not
only the controller (see [publication journal](publication-journal.md)).

Each lookup logs one bounded line, with the effect kind and a closed outcome:

```text
publication lookup: effect=commit outcome=resolved-by-lookup
publication lookup: effect=commit outcome=retried-after-absent
publication lookup: effect=commit outcome=mismatch
```

The other outcomes are `unavailable` and `absent-after-retry`. The line never
holds a body, token, URL or forge message.

**An identical object that already exists.** If the same tree or commit
already exists before the write (someone pushed identical content, or it is
reachable through the fork network), the lookup acknowledges it as existing.
That has no integrity consequence: the object is fully determined by its SHA,
so it is exactly the object the request creates.

**Why an absent object can be recorded not sent inside the claim.** GitHub may
still apply a write after it answered `502`. For a tree or commit that is
harmless: a late first write creates exactly the object the retry creates,
with the same SHA, and nothing references it until the branch effect. The
not-sent record says the object was absent when read; the retry, journaled as
its own effect, supersedes it. Branch and pull request effects are not
content-addressed: they keep the single attempt and the settle window.

**Limits.**

- Only tree and commit effects. Branch, pull request and republish effects
  are unchanged; reading a ref or a pull request could resolve them later,
  as a separate change.
- One lookup per attempt and at most one retry per tree or commit, within the
  claim (120 s) and the run's budget. A slow or failing read keeps the
  quarantine.
- The computed tree covers regular and executable files only. A source with
  a symlink or a submodule never reaches a write: the source fetch refuses it
  (`sourcefetch`), and the publication stops at the `source` stage, before any
  claim, effect or lookup. Look there, not at the lookup, when diagnosing it.
- A `201` that names another object on the first attempt is not ambiguous:
  no lookup runs and the effect quarantines (`mismatch`). After an ambiguous
  first attempt and a proven absence, a retry whose `201` names another
  object is refused the same way, and the retry stays uncertain and
  quarantines.
- A release without the read-only view (no `Observer`) behaves as before.

## When it runs

Each publication poll (every 5 s) that finds the quarantine:

1. Lists up to 16 uncertain effects of failed requests, oldest first. An effect
   is offered only once its request's claim ended more than 120 s ago (database
   time). A claim lasts at most 120 s and the writer cannot send after it, so the
   original POST can no longer be in flight. The window is fixed in
   `store.PublicationReconciliations`; no caller can shorten it.
2. Takes the first effect that is not pacing. After any outcome that leaves the
   effect quarantined, the effect is observed again after 30 s, then 1, 2, 4 and
   8 min, then every 15 min. Pacing is in memory: a restart observes sooner but
   gains no authority.
3. Re-derives the planned write and observes it (see below), records the
   outcome, and logs one bounded line:

   ```text
   publication reconciliation: effect=tree outcome=not-sent
   ```

   The line holds only the journal's effect kind and a closed outcome name, never
   a body, token, URL or forge message.
4. Re-reads the quarantine. If no uncertain effect remains, the poll reports
   `publication-reconciled` and the next poll selects queued work as usual.

## Re-deriving the planned write

The reconciler trusts no forge content to say what was planned. From journaled
facts only (the signed command, the claim's plan digest and commit time, and the
receipts of earlier effects), it rebuilds the exact request body the writer
sends. It continues only when that body's SHA-256 equals the request digest
journaled before the POST. Otherwise the outcome is `unplanned`.

For a tree or a commit it first rebuilds the plan as the controller did: the
candidate delta applied to the pinned source, under the manifest bound by the
installed policy (`PrepareTree` with that policy's `ProjectSHA256`). The
rebuild binds only the inputs that determine the plan, not the whole policy
revision. An unrelated policy edit made after the claim, such as setting a
freeze during an incident, does not leave a tree or commit effect stranded.
This rebuild only names what to observe; it authorizes no write.

A manifest change that alters any planned byte, or no longer allows the
change, is refused. If no policy can be read, the outcome is
`unavailable`. If the installed policy names another repository, or binds a
manifest that is not the one installed, the outcome is `unplanned`. Otherwise
the rebuilt plan's digest must equal the claim's plan digest. That digest binds
the whole plan: the tree entries, the branch, the commit message and the
recorded commit identity. Such a change therefore gives `unplanned`, and a reconfigured
identity cannot change what is observed. The original `ProjectSHA256` is not
journaled, so a manifest edit that leaves every planned byte unchanged is
accepted: the observed effect is still exactly the journaled request.

| Effect | Planned from | Planned identity |
| --- | --- | --- |
| tree | candidate delta applied to the pinned source (the controller's own rebuild); its command-and-plan digest must equal the claim's plan digest | `ExpectedTreeSHA`, content-addressed |
| commit | the rebuilt plan (its tree must equal the tree receipt, its message and recorded commit identity), source SHA, claim commit time; built by the writer's own `commitBody` | Git commit object SHA computed by the writer's `commitSHA` (tested against `git commit-tree`), the SHA `CreateCommit` requires the forge to return |
| branch | `BranchName(command)` and the commit receipt | `refs/heads/<branch>` at the commit SHA |
| pull request | branch and commit receipts, the claim's plan digest | open PR from the branch at the commit whose body carries `Publication proof SHA-256: <plan digest>` |

## Observation and outcomes

The observer (`publication.Reader`) issues only `GET` requests with the
publication credential, to a closed set of paths. It does not follow redirects
and does not retry. Before it trusts any `404`, it must read the publication's
parent commit (`GET /git/commits/<source>`), and it reads that commit again
after the `404`. If the credential cannot see the repository's Git objects at
either read, the result is an error, not absence. The second read narrows the
window in which lost access could look like absence; it cannot prove access at
the instant of the `404`.

| Effect | Exists exactly → `completed` | Absent | Anything else |
| --- | --- | --- | --- |
| tree | `GET /git/trees/<sha>` is 200, same SHA, not truncated | 404: `not-sent` | `mismatch` or `unavailable` |
| commit | `GET /git/commits/<sha>` is 200 with the planned tree, single parent, message, and the plan's identity as author and committer | 404: `not-sent` | `mismatch` or `unavailable` |
| branch | `GET /git/ref/heads/<branch>` is 200: a commit ref at exactly the planned SHA | 404: `unproven` (stays quarantined) | at another SHA: `mismatch` |
| pull request | `GET /pulls?state=all&head=<owner>:<branch>` lists exactly one PR: open, not draft, head is the branch at the planned SHA in this repository, base `main` at the planned source SHA (the check the writer applies to the creation response), body carries the plan digest. The same PR with any other valid commit SHA as its base is `base-moved` | the list is empty and `GET /git/ref/heads/<branch>` still shows the branch at the planned SHA: `not-sent` | several PRs; a closed, edited, retargeted one; a base SHA that is not a valid commit SHA; or an empty list while the branch is gone or moved: `mismatch` |

Outcome names are closed:

- `completed`: the receipt the original call would have produced is recorded.
  It is marked `"observed": true`.
- `not-sent`: the forge proves that the planned object is absent, so the effect
  is recorded as not sent (`not_sent_at`). This is a statement about the forge's
  current state, not about the network. A request may have left and been rejected
  or never applied; what matters is that the planned object does not exist and,
  after the settle window, cannot appear.
- `base-moved` (pull request only, issue #1265): the planned pull request
  exists, on a base that moved after the source was read. GitHub records the
  tip of `main` at creation as the base, so a PR opened after another lane
  merged has a newer base; its head is still the planned commit, whose only
  parent is the source. The effect is known: its receipt is recorded as for
  `completed`. The request stays failed and is never merged; close the PR
  before re-delivering the issue ([main moved since the source](publication-controller.md#main-moved-since-the-source)).
- `mismatch`: something exists that is not the planned effect. The publication stays quarantined.
- `unavailable`: the forge, the source or the journal could not be read or
  written, including any non-200, non-404 status. The publication stays quarantined.
- `unplanned`: the journaled facts do not re-derive the journaled request. The publication stays quarantined.
- `unproven`: the planned branch does not exist, but that does not prove it was
  never created: a maintainer may have deleted it after a lost reply. The
  publication stays quarantined, and the journal itself refuses a branch no-send.

The durable journal of a resolution is the effect row itself: an observed
receipt, or `not_sent_at` set after the claim ended. Outcomes that leave the
effect quarantined change no row.

**Attempt records (decision, can be changed later).** No per-attempt table is
kept. Every attempt is visible in two places: the bounded log line, and the
counter `ai_sdlc_publication_reconciliations_total{effect,outcome}` (see
[metrics](metrics.md#publication-reconciliations)), whose labels come only from
the closed effect and outcome sets. A durable per-attempt table would add a
table to the schema. Configuration upgrades admit only constraint relaxations,
so that table would need its own upgrade bridge.

## Principle exception: an observed receipt

Elsewhere the runtime holds that an observation never manufactures a missing
receipt. For example, deployment recovery never turns an observed image into a
missing API acknowledgement (see [deployment recovery](deployment-recovery.md)).
Publication reconciliation is one of the **narrow, named exceptions** to that
rule; another is
[merge reconciliation](merge-reconciliation.md#principle-exception-an-observed-merge-receipt),
which follows the same design, and the third is the
[lookup of a tree or commit within its claim](#principle-exception-a-content-addressed-lookup).
An observed receipt is recorded only when all of the following hold:

1. The effect is uncertain: begun, with neither a receipt nor a known no-send.
2. Its request is already `failed`. Reconciliation never touches a queued,
   claimed or published request, and never changes the request's state.
3. The settle window has passed: the claim ended more than 120 s ago (database
   time), so the original write can no longer be in flight.
4. The observation is read-only (GET only) and matches exactly the planned
   effect. The plan is re-derived from journaled facts, and its request body
   matches the journaled request digest byte for byte.
5. The receipt is marked `"observed": true`. It is never accepted where a live
   receipt is required: `AcknowledgePublicationEffect`, `FinishPublication` and
   the published-record reader all reject it. It therefore never leads to a
   publication proof, a merge or a deployment.

Every journal other than these keeps the rule without exception.

## Principle exception: a content-addressed lookup

The [lookup within the claim](#resolution-within-the-claim-lookup) records a
live receipt (not marked `observed`) for a tree or commit from a read. It is
the third narrow, named exception, and it applies only when all of these hold:

1. The effect is a tree or a commit: a Git object whose SHA is its content.
   Its existence with the expected SHA is the same fact the creation response
   reports; the writer accepts a response only when it names that SHA, and
   the read checks the same fields (for a commit: tree, single parent,
   message, author, committer and dates).
2. The expected SHA is computed from the journaled request, and the
   re-derived request digest equals the digest journaled before the POST.
3. The attempt is ambiguous (transport, `5xx` or unreadable `201`) after its
   pre-send fence passed; it is still claimed by the same live claim; and
   current authority is re-checked before and after the read and again around
   the acknowledgement.
4. The read is `GET` only, with the release manager's own credential, and
   trusts a `404` only while the parent commit stays readable.

Because a Git object cannot differ from its SHA, such a receipt is as strong
as the lost response, so it may lead to the publication proof. A branch or a
pull request is mutable and never gets this exception.

## Safety argument

- **No forge write.** Reconciliation has no write transport. `publication.Reader`
  can only `GET`. The tests fail on any other method and count zero writes.
- **No weakened fence.** Recording an outcome takes the publication claim lock
  (`pg_advisory_xact_lock(73421025)`), so it is serialized with claims. In one
  transaction it then re-checks that no publication is claimed, that the request
  is still `failed` and settled with the same plan digest and commit time, and
  that the effect is the same uncertain intent (token and request digest) with
  every predecessor acknowledged. A branch receipt must name the acknowledged
  commit and the branch the signed command plans; a pull request receipt must
  name the acknowledged commit and that same branch. An effect whose
  predecessors no longer verify is reported `unplanned` and stays quarantined,
  without stopping reconciliation of other effects.
  A resolved effect can never change again.
- **Observed receipts never authorize anything.** A live write cannot present an
  observed receipt (`AcknowledgePublicationEffect` rejects it). `FinishPublication`
  and the published-record reader reject one. An observed receipt only closes an
  uncertain effect of a failed request.
- **Absence is proven, not inferred.** Only a `404` for a tree or commit with a
  successful parent commit read before and after it, or an empty `state=all`
  pull request list while the head branch still points at the planned commit,
  counts as absence. A missing branch never does, because a ref is mutable.
  Every error keeps the quarantine.
- **Content-addressed objects.** A tree or commit is the last begun effect, so
  nothing on the forge references it. Even a wrongly computed SHA could at worst
  mark an unreferenced object not sent. Because the request is never retried, it
  is never written twice.

## State machine: the request stays failed

The original request is **closed as failed, with every effect known**. It is
never retried. Reconciliation changes only effect rows: the request keeps state
`failed` and its original reason, and `ClaimPublication` cannot select it again.

Why closing, not retrying with a fresh claim:

- The journal has no `failed → queued` or `failed → claimed` edge. Claims are
  non-renewable and non-adoptable by design.
- Effects are keyed by `(request_id, kind)`. A retry would collide with the
  journaled effects, or need them erased.
- A partially completed request (for example, the branch exists but no PR was
  sent) would need the writer to adopt an existing branch. The writer refuses to
  do that by design.
- The signed command and review have finite expiries, often already passed by the
  time the forge recovers.

### Re-delivery is an operator action (decision, can be changed later)

The runtime does not re-deliver the issue automatically. The candidate of a
reconciled request is not published. To deliver the issue again, re-label it:

1. Remove the installation's trigger label (the intake configuration's
   `triggerLabel`) from the issue.
2. Wait for one intake poll (`pollSeconds`). Intake records a new, ineligible
   generation.
3. Add the trigger label back, as one of the authorized actors
   (`authorizedActorIDs`). Intake records a new eligible generation. The
   issue is then admitted, generated, verified, reviewed and published again from
   the start, under a new claim and a new branch name.

Step 2 is not required for correctness. Each `labeled` event has its own
identity, and intake binds the newest one into the issue revision, so a label
removed and added back between two scans is still a new authorization.
Intake records it as a new eligible generation, or holds it behind another
issue's active lane ([repository lanes](repository-lanes.md)), as it would
after a slow re-label. Waiting one poll lets the flow console show the
withdrawal before the new generation.

If intake scans are failing at that time (`intake scan incomplete`, see
[intake backoff](intake-backoff.md)), the new generation's evidence can be
older than its window when the worker picks it up: the repository's intake
watermark itself is old. The request then stays queued
(`source-preflight-snapshot-stale`) until a complete scan refreshes the
evidence, within the request's expiry ([source availability](source-availability.md)).
It is not retired as `authority-revoked` (#1286). This applies only to
repository-wide staleness: when scans are healthy but the new generation's own
observation is old (for example it is held behind another issue's lane), the
request is retired as `authority-revoked` as before.

### Leftover branch or pull request (decision, can be changed later)

The runtime never deletes or closes anything on the forge, and reconciliation
only reads. If reconciliation recorded `completed` for a branch or a pull
request, that branch (and, for a pull request, that open PR) exists on the forge
without a published record. The merge controller never acts on it, and nothing
in the runtime depends on it.

The flow console shows it as `publication · reconciled · completed` with
attribute `effect=branch` or `effect=pull-request`
([flow console](flow-console.md)). To clean up:

1. Confirm, read-only, that the branch is `ai-sdlc/issue-<n>-<candidate>` at the
   commit the receipt names. For a pull request, confirm that its head is that
   branch and that its body carries the plan digest.
2. Close the pull request with a short comment that it came from a reconciled,
   unpublished attempt.
3. Delete the branch.

Do the cleanup before you re-label the issue, so that two pull requests for the
same issue are never open at the same time.

## When it stays quarantined

A `mismatch`, `unplanned`, `unproven` or persistent `unavailable` outcome needs an operator.
Inspect the forge read-only, then reconcile the effect row by hand, as before
this change. The bounded log line names the effect kind and the reason.

- **Pull request closed or edited** (`effect=pull-request outcome=mismatch`): the
  forge has a PR for the planned head, but it is closed, a draft, retargeted, or its
  body no longer carries the plan digest. A PR was sent, so the effect can never be
  recorded as not sent. Confirm read-only that it is the runtime's PR (head branch
  and head SHA). Then record its receipt by hand and leave the PR closed, or
  reopen and restore it so that the next observation completes it.
- **Pull request on another base**: a PR that matches the plan in every other
  field, on a valid other base commit, is no longer a mismatch: it is
  `effect=pull-request outcome=base-moved` and resolves itself (see the outcome
  list). Only a base that is not a valid commit SHA, or a base change together
  with any other difference, stays a `mismatch`.
- **Pull request absent but branch gone** (`effect=pull-request outcome=mismatch`):
  the list is empty, but the head branch was deleted or moved, so a PR opened
  from it may no longer match the head filter. Search the PRs for the plan digest.
- **Branch at another SHA** (`effect=branch outcome=mismatch`): something
  moved the branch. Do not delete it before you have established who moved it.
- **Branch absent** (`effect=branch outcome=unproven`): the branch does not
  exist now. Check the repository's activity or audit log for a creation and
  deletion of `ai-sdlc/issue-<n>-<candidate>`. Record the receipt by hand if it
  was created, or the no-send if the forge shows it never was.

## Configuration and migration

The lookup within the claim uses migration
`0061_publication_lookup_retry.sql`: it replaces the effect table's primary
key `(request_id, kind)` by a unique index over the rows that are not known
unsent, so a retry can be journaled next to its unsent first attempt, and it
admits a receipt-column value (the absence record) on a known-unsent row. It
is a relaxation (every row the previous constraints admitted is still
admitted), so a
configuration upgrade applies it like the other relaxations
(`store.RelaxationMigrations`). It adds no setting, column, role or privilege;
the release manager already holds the column grants it writes. Against a
schema without 0061 the update that would record the proven absence violates
`publication_effects_check1` (a receipt required an acknowledged effect), so
`RecordPublicationEffectAbsent` fails, the attempt stays uncertain and
publication quarantines until reconciliation. It still fails closed. The
runtime does not re-deliver the issue itself: an operator re-labels it, as
described in [re-delivery](#re-delivery-is-an-operator-action-decision-can-be-changed-later).

Reconciliation itself needs no new setting, migration or database privilege.
The reconciler uses
the installed publication credential (read endpoints only) and the existing
release-manager column grants on `publication_effects`. The receipt gains an
optional `observed` field. It is omitted for every live write, so existing
receipts and their digests are unchanged.
