# Publication-to-merge controller

`internal/mergeflow` is an inactive component controller with no public route or
installer activation. It accepts only identifiers selected from the publication
journal. Eligible issues remain the product's only external workflow input.

CI waiting has no active merge lease. The controller reads the immutable
publication fact, verifies original generation/verification/publication signatures
at the database publication time, and binds the original behavior and independent
review proofs. Separately, it requires the current issue, low-risk admission,
configuration, review profile and authority revision to remain valid. Expired
historical leases are never renewed or treated as present authorization.

A ready authenticated gate permits a fresh signed command lasting at most 25
seconds from the observed gate. The exclusive journal further bounds every
operation to that command. Immediately before committing a write intention, the
controller collects the native gate again and requires unchanged PR/head/base/tree,
protection, checks and review digests. The trusted transport sends a single
head-conditioned merge and verifies its returned commit. Policy, configuration,
publication-fact, gate and journal fences precede acknowledgement and immutable
terminal completion.

The current-issue check is part of every fence up to the moment the merge request
is sent: an issue closed, edited or relabelled before then still stops the run
without a write. After the request may have been sent (the transport's
post-response check, the acknowledgement and the finish), the fences check
everything except issue currency. For a repository governed by a project manifest
the generated pull request says `Closes #N`, so the merge itself closes the issue
and the intake records the closure as a new generation. That observation follows
from the effect being recorded; it cannot undo the merge, so it must not report
the merge as uncertain or leave an unacknowledged effect that quarantines every
later merge. The claim, lease, signed authority, publication record digest,
expected PR/head/base/tree, request digest and merge receipt are still checked,
as other post-effect stages bind only to their own durable request and receipt.
The built-in references keep `Refs #N`, so their issues stay open after the merge.

## Selecting a publication

Each poll selects one published publication that has no merge attempt (or
only bounded `not-sent` ones). The release manager remembers, in memory only,
which publication the previous poll selected, and selection takes the next
eligible one after it in publication order (publication time, then ID),
wrapping around to the oldest. So a publication whose gate stays unready, for
example one held by a review thread, is observed in turn with the others and
no longer holds every later merge, however many publications wait. After a
restart, selection starts again from the oldest. The release manager also
keeps, for at most 256 publications and for a day, which ones are parked and
their latest wait; this never changes the order except by parking.

When the gate observes the expected pull request (same number, branch and
head) closed, the release manager logs `merge reconciliation:
merge-pull-request-closed` (or `merge-pull-request-merged-outside` when
something else merged it) instead of stopping with
`merge-observation-unavailable`, and parks the publication: it is not
selected for 30 minutes, and each further consecutive closed observation
doubles that, up to 16 hours, after which it is parked for a week (or until
the release manager restarts). Any other observation ends the backoff, so a
reopened pull request resumes. Nothing is written. Parked publications are
counted in `ai_sdlc_merge_parked{reason}` (`closed`, `merged-outside`, and
`refusal-denied` from [a required check failed](#a-required-check-failed); see
[metrics](metrics.md#merge-waits)). To deliver the issue again, delete the
branch and re-label the issue (the
[re-delivery procedure](publication-reconciliation.md#re-delivery-is-an-operator-action-decision-can-be-changed-later));
the new generation's publication replaces the parked one.

## Stranded publications

Selection also requires the publication's generation, passed review and
verification to have been recorded under the release manager's current
configuration: the authority, the intake configuration, the execution
profile, the review profile, the review configuration (which includes the
worker and model mailbox images) and the verification recipe. An upgrade that
changes any of them, including an image-only `openshift up`, leaves every
published, unmerged pull request **stranded**: the merge loop never selects
it again (issue #1508).

Each merge poll compares the published, unmerged publications of running work
items (the issue's current generation, a passed and cleaned-up review, no
merge and no terminal merge stop) with the current selection, and records
every stranded one in `merge_strandings` with the first unmet part as its
reason, in this order: `authority`, `intake`, `execution-profile`,
`review-profile`, `review-configuration`, `recipe`. A newly stranded
publication, or one stranded for a new reason, is reported once, not on every
poll (at most 16 per poll, oldest first; the rest on the next polls):

```text
merge reconciliation: merge-stranded pull_request=7 reason=review-configuration
```

It is counted in `ai_sdlc_merge_stranded_total{reason}`, and the flow console
shows it as a blocked merge with diagnostic `merge-stranded`. A record that
never reached a supersession is removed when its publication is selectable
again (a rollback) or leaves the merge loop's reach (merged, withdrawn, or a
newer generation of the issue).

A stranded publication no longer keeps its repository busy for the intake
(see [repository lanes](repository-lanes.md#when-a-lane-is-terminal)). After
`store.StrandingSettle` (30 minutes, time to roll back an accidental upgrade)
the release manager supersedes its pull request: it reads the pull request,
which must come from the publication branch of the same repository, still
have the head the journal proved (the published commit, or the last external
review round's pushed result) and target `main`, then posts one fixed comment
naming the reason and closes it. A pull request whose head someone moved is
not the proven work and is left open. The comment is
rendered only from the reason and the issue number. The record goes through
`intent` before the first write and the write fence checks that the
publication is still stranded. A pull request merged outside is recorded
`merged` and gets nothing; one a person already closed is recorded
`superseded` without a comment; a close the forge answers as merged is
recorded `merged`, and one that does not say it was not merged is
`uncertain`. A failure before the first write returns the record to
`stranded` and it is tried again after `store.SupersessionRetry` (10
minutes), so it never holds up the other stranded publications; a failure
after it is recorded `uncertain` and never sent again. A frozen authority records and reports, but never writes. The
release manager logs `merge reconciliation: stranding-superseded` (or
`stranding-merged-outside`, `stranding-supersession-not-sent`,
`stranding-supersession-uncertain`), and the flow console shows a
stopped-safely merge with diagnostic `merge-superseded` (or
`merge-supersession-uncertain`).

Once its pull request is superseded, the intake records the unchanged issue
again as a new generation under the current configuration, once (the record
carries the publication's intake generation, and only that generation, while
it is the issue's current one, is delivered again), and
planning withdraws the old work item. The new generation publishes on its own
branch, so it never collides with the closed pull request. An issue whose work
merged is not delivered again. To keep a stranded pull request instead, merge
it by hand before the settle period ends, or roll back the upgrade.

### Orphaned publication pull requests

The merge controller strands and supersedes only the publications of running
work items, and retried publications whose replacement has been published.
An open pull request on a publication branch (`ai-sdlc/issue-N-…`) can also
be out of its reach. For example:

- the issue was closed, or its work item was withdrawn or blocked (the work
  item is no longer `running`);
- a newer generation of the issue was recorded but has not published (the
  pull request is no longer the current generation and has no replacement
  yet);
- its merge stopped terminally (for example `required-check-failed`) and the
  issue was not retried;
- it belongs to another repository after a repository rotation.

Nothing merges, strands or closes such a pull request, and an upgrade changes
nothing for it. `openshift up` reports these as "orphaned publications, not
affected by this upgrade" and does not block on them
([upgrading with published pull requests](openshift.md#upgrading-with-published-pull-requests),
issue #1674). To clean them up, close each one by hand once you have checked
that it is not wanted:

```bash
gh pr close N --repo OWNER/REPO --delete-branch \
  --comment "Closed by the operator: orphaned ai-sdlc publication (no running work item)."
```

To deliver the issue again instead, retry it: remove the trigger label, wait
one intake poll and add the label again. Once the new generation publishes,
the release manager supersedes the old pull request itself
([retried publications](#retried-publications)).

### Retried publications

A retry records the issue as a new intake generation (remove the trigger
label, wait one intake poll, add it again; see
[when it stops](../try-it-detailed.md#when-it-stops)). The new generation is
generated, verified and reviewed again and publishes its own pull request on
its own branch (publication branches are per candidate). The earlier
generation's pull request, for example one whose merge stopped with
`required-check-failed`, is no longer the issue's current generation: the
merge loop never selects it, and it is not stranded for a configuration
reason either (issue #1587).

Each merge poll therefore also records, with reason `retried`, every
published publication that is not its issue's current generation while a
newer generation of the same repository and issue has published its own pull
request (the replacement). Nothing is recorded while the retry has not
published yet, so the earlier pull request stays open until a replacement
exists. Once the supersession completes (outcome `superseded`), the issue
has one open ai-sdlc pull request. It does not complete when the earlier
pull request's head was moved by someone (it is left open, retried after
`store.SupersessionRetry`), when the replacement is no longer open or
merged, or when its outcome is `uncertain` (never sent again): check the
issue's pull requests by hand in those cases. A publication is never recorded `retried` while it is merged,
while a merge request for it is queued or claimed, or while its merge outcome
is unknown (an `uncertain` request or a merge effect neither acknowledged nor
proven not sent): closing it then could race the merge or
[merge reconciliation](merge-reconciliation.md).

A retried publication is superseded on the same journal, write fence and forge
checks as a stranded one, but without `store.StrandingSettle`: the
replacement is already published and no rollback makes the earlier pull
request selectable again. The release manager reads the pull request, which
must still come from the publication branch the journal recorded, have the
proven head and target `main`, so a pull request a person opened or pushed to
is not written to. It also reads the replacement, which must still be open
or merged from a publication branch of the same repository: a replacement a
person closed without merging can no longer continue, so the earlier pull
request is left open (tried again after `store.SupersessionRetry`). It then
posts one fixed comment that links the replacement, reads the pull request
and the replacement again (everything the first read checked: open and
unmerged, the publication branch of the same repository at the proven head,
base `main`, a live replacement), checks the write fence once more with no
forge read after it, and closes the pull request. Any change seen there, or
a freeze or stale journal at that fence, stops before the close as
`uncertain` (the comment is posted). The write fence is bound to the intent:
a configuration intent whose publication became `retried`, or a `retried`
intent whose replacement changed (a newer generation published), is no
longer live, sends nothing and is re-evaluated. The forge's close takes no
head or base precondition, so the final re-read narrows, but cannot remove,
the window in which a change lands between that read and the close:

```text
ai-sdlc superseded this pull request: issue #15 was delivered again, and pull request #17 (https://github.com/<owner>/<repo>/pull/17) replaces it (reason `retried`). This pull request is closed without merging; its ai-sdlc branch is deleted next unless it changed.
```

The log line is `merge reconciliation: merge-stranded pull_request=16
reason=retried`, then `merge reconciliation: stranding-superseded`; the
counter is `ai_sdlc_merge_stranded_total{reason="retried"}`. The flow console
shows no blocked event for a retried publication (its lane already stopped),
only the stopped-safely `merge-superseded` outcome with reason `retried`. A
retried supersession never makes the intake deliver the issue again: its
record carries the earlier generation, which is not the issue's current one.

Then, on a later poll (one per poll), the release manager deletes that
attempt's publication branch (issue #1360), but only when it closed the pull
request itself: a pull request a person had already closed keeps its branch.
It reads the pull request again, which must still be closed without a merge
and come from that branch (one opened again or merged is left alone), then
the branch: already gone is recorded `absent`, and a branch whose head is no
longer the proven head is recorded `kept`. Otherwise it sends one GraphQL
`updateRefs` that deletes the ref only if it still points at the proven head
(a compare-and-swap checked by the forge in the same write, so a commit
pushed meanwhile is never lost) and confirms the deletion by reading the
branch again (`deleted`). Any failure (a read, the write fence, a refused or
unconfirmed deletion) leaves the deletion `pending` and it is tried again
after `store.RetiredBranchRetryAfter` (10 minutes); trying it again can never
delete anything but that ref at that head. It never blocks a merge or a
delivery. The log line is `merge reconciliation: retired-branch-deleted` (or
`retired-branch-absent`, `retired-branch-kept`, `retired-branch-retry`); a
frozen authority deletes nothing.

The comment and the close are the same two forge requests (a comment on the
pull request and a state change to closed), sent with the same merge
credential, as a stranded supersession. The branch deletion is a ref update
with the same credential, which already needs repository contents write to
merge. No permission is added, and the publication writer still never
closes, edits or deletes anything on the forge. Migration 0089 admits the `retried` reason and adds the branch deletion
columns (`branch_state`, `branch_retry_at`); role provisioning grants the
release manager UPDATE on them. A schema without it refuses the new reason
and columns: the stranding observation then stops safely each poll (`merge
stranding reconciliation stopped safely`) and nothing is sent, so apply the
migration and re-provision roles with the release.

A pull request whose merge stopped for good and that is never retried
(`required-check-failed` with no newer generation) is not closed here: a
[CI-failure repair](#a-required-check-failed) round, an infrastructure
re-run or a person may still act on it. Closing such refused pull requests
is tracked in issue #1590.

`openshift up` refuses before any change while published pull requests of
running work items are still open, unless `--accept-stranding` acknowledges
that they will be stranded. It lists the open publication pull requests with
the operator's `gh` credential, read-only, and asks the release manager which
of them this selection covers (`inspect-stranding-candidates`, issue #1674).
[Orphaned ones](#orphaned-publication-pull-requests) are reported but never
block. See [OpenShift](openshift.md#upgrading-with-published-pull-requests).

### Repository scope

The stranding journal reads and writes only the signed policy's repository
(issue #1641). An audited repository rotation (epic #1639) keeps the database,
so publications, stranded records and pending branch deletions of another
repository stay in `merge_strandings` while the installation serves a
different one. Their authority revision differs from the current one, but they
are not stranded: they are out of scope. The observation, the supersession
(`intent`, the write fence and its outcome), the report and the branch
deletion select only rows whose generation, or record, belongs to the policy
repository. Rows of every other repository are left as they were: they are
not recorded, reported, swept, removed, superseded or deleted, and the forge
client, which targets the policy repository, never receives one of their pull
request numbers or branches. A selection without a valid repository reads
nothing. Both write fences (supersession and branch deletion) also stop when
the policy's repository changed during the send.

### Repository quiescence and drain

A repository is quiescent when none of its work can still produce an effect
(issue #1642). One definition, `store.RepositoryQuiescence`, counts every
class for one repository; the drain polls it and `store.DisconnectRepository`
refuses on it, so they never disagree about what "busy" means:

| Class | Counted rows of the repository |
|---|---|
| `outbox` | plain outbox rows not yet published whose payload, aggregate or work item names it |
| `authorizedOutbox` | signed messages neither delivered nor exhausted |
| `executions` | generations `queued` or `claimed` |
| `verifications`, `reviews`, `publications` | requests `queued` or `claimed` |
| `merges` | merge requests `queued` or `claimed` |
| `deliveryRuns` | delivery runs `queued` or `claimed` |
| `deliveryRequests` | build, provenance, promotion and deployment requests `queued` or `claimed` |
| `terminalRequests` | terminal requests `queued` or `claimed` |
| `strandingIntents` | supersession intents younger than `store.SupersessionIntentAge` (10 minutes): a supersession may be mid-send; an older one is only ever recorded `uncertain` |
| `retiredBranchDeletions` | retired branches whose deletion is still `pending` and was recorded less than `store.RetiredBranchAge` (1 hour) ago; an older one is abandoned and never sent |
| `uncertainEffects` | merge and publication effects begun and neither acknowledged nor known unsent |
| `externalReviewRounds` | external review rounds still `planned` and before their deadline; no repair is derived or pushed for a round past it |
| `externalReviewReplies` | external review replies or resolutions in `intent` and younger than `store.ExternalReviewIntentAge` (10 minutes); an older one is only ever recorded `uncertain` |
| `feedbackIntents` | stop comments, superseding notes, admission and readiness feedback comments in `intent` and younger than their intent age (`store.StopFeedbackIntentAge`, `store.AdmissionFeedbackIntentAge`, `store.ReadinessFeedbackIntentAge`, 10 minutes each), or `pending` and younger than their pending age (`store.StopFeedbackPendingAge`, `store.AdmissionFeedbackPendingAge`, `store.ReadinessFeedbackPendingAge`). An older pending comment is only ever superseded and an older intent is only ever recorded `uncertain`, so a sender that is turned off or gone holds a drain at most that long (see [feedback intent age](#feedback-intent-age)) |
| `verificationHandoffs` | verification handoffs `sent` with no verification request yet, while the generation is unexpired (a request can still appear) |
| `pendingHandoffs` | unexpired results a stage reconciler can still hand on: a captured candidate with no verification handoff, a passed verification with no review, a passed review of a running work item with no publication handoff, a publication handoff with no publication request yet |
| `cleanups` | ended generations, verifications and reviews whose pods and configuration are still to be cleaned up (`pending`); a failed or built build that holds a slot with no build cleanup (`NextBuildRecovery`); a sent deployment browser pod with no evidence and no browser cleanup (`NextBrowserCleanup`) |
| `pendingRepairs` | repairs the verifier still has to act on: a `request-changes` review with no review repair handoff and a `comparison-failed` verification refusal with no verification repair handoff (also after the original expired: the reader then records an `expired` decision); a review or verification repair decision with no stop and, when `forwarded`, no child execution request yet (the derivation or the rejected-stop reader still acts) |
| `releaseHandoffs` | release steps still to take for a running work item whose issue intake observation is at most 300 s old (the widest issue age a release selector admits): merged with no build request, built with no provenance request, verified with no promotion request, planned with no deployment request, deployed with no terminal request; and a completed terminal request with no production handoff |
| `awaitingMerge` | work items with an open publication that has not merged, was not superseded, has no terminal merge failure and still has merge attempts left, as the intake lanes count it (separate class) |

Every class but `awaitingMerge` is work in flight. The report holds counts
only: no payload, identifier, branch or pull request number.

#### Feedback intent age

One rule decides how old a feedback intent may be and still count as work in
flight (issue #1756): a stop comment or superseding note send in `intent`
counts while it started less than `store.StopFeedbackIntentAge` ago, an
admission feedback send less than `store.AdmissionFeedbackIntentAge` ago and a
readiness feedback send less than `store.ReadinessFeedbackIntentAge` ago (10
minutes each). An intent that has reached its age no longer counts. That is
the same instant its release manager sweep records it `uncertain`, and the
same bound the configuration upgrade fence applies.

The age is applied in the quiescence definition, not by having the disconnect
age the rows, for three reasons:

- **Safety.** A send runs inside its sender's 30-second step context, and the
  forge client times out sooner. After 10 minutes, no forge request of that
  send can still be in flight. Whether the comment was posted is unknown for
  good, which is what `uncertain` records. A send begins only from
  `pending`. Every write fence (`StopFeedbackLive`, `StopFeedbackNoteLive`,
  `AdmissionFeedbackLive`, `ReadinessFeedbackLive`), and every release of an
  intent back to `pending` when its fence could not be evaluated
  (`ReleaseStopFeedback`, `ReleaseStopFeedbackNote`,
  `ReleaseReadinessFeedback`), admits an intent only while it is younger than
  its intent age less `store.FeedbackSendWindow` (1 minute, well over the
  forge writer's 15-second timeout). A send that passed its fence is
  therefore still counted until its forge write has ended. A stale intent is
  never fenced live or released to be sent again, so it can produce no
  further effect. One case is left: a process frozen between a passed fence
  and its forge write (for example a suspended VM), which no database fence
  can stop.
- **Liveness.** The drain polls this same read-only report before any
  disconnect runs. If only `store.DisconnectRepository` aged the rows, a drain
  would wait forever once the release manager is gone or its feedback option
  is off (`Sender.Step` returns before its sweep).
- **Ownership.** The feedback journals stay written by the release manager's
  sweep alone. The drain, the disconnect and any later unbind only read the
  rule. A stale row stays in `intent` until a release manager for that
  repository sweeps it.

#### Age bounds of every class

Issue #1761 applies the same rule to the release manager's other forge
journals, and checks every other class for a row that no running component
would ever end. Each bounded class uses the age its sweep uses. Every path
that could still send for a row (a write fence, a selection, a release back
to a sendable state) admits it only while it is younger than that age less
`store.FeedbackSendWindow`.

| Class | Bound | Paths that refuse an aged row |
|---|---|---|
| `feedbackIntents` | `*FeedbackIntentAge` (intent) and `*FeedbackPendingAge` (pending), shared with the `Sweep*Feedback` sweeps | the four feedback fences and three releases ([feedback intent age](#feedback-intent-age)) |
| `strandingIntents` | `store.SupersessionIntentAge`, shared with `ObserveMergeStrandings` and `DisconnectRepository`, which record an older intent `uncertain` | `MergeSupersessionLive`; `FinishMergeSupersession` with `not-sent` (an aged intent is not returned to `stranded`) |
| `externalReviewReplies` | `store.ExternalReviewIntentAge` from `created_at` (reply) or `resolve_started_at` (resolution), shared with `SweepExternalReviewIntents` | `ExternalReviewIntentLive`, checked last in the planner's write fence before every reply and resolution |
| `retiredBranchDeletions` | `store.RetiredBranchAge` (1 hour, about six attempts at `store.RetiredBranchRetryAfter`) from the supersession (`finished_at`). There is no sweep: migration 0089's branch states have no "abandoned" value, so an older deletion stays `pending` as history and is told apart by its age. Its branch stays on the forge | `NextRetiredBranch`, `RetiredBranchLive` |
| `externalReviewRounds` | the round's `deadline_at`, shared with `ExpireExternalReviewRounds` | the derivation and push gates already require the deadline. A push already begun is an uncertain effect (`uncertainEffects`), so republish recovery past the deadline creates no new effect |

Every other class needs no age:

- **Work, not an intent.** `executions`, `verifications`, `reviews`, `publications`, `merges`, `deliveryRuns`, `deliveryRequests`, `terminalRequests`, `cleanups` and `pendingRepairs` are queued or claimed work, pods to clean up, or repair decisions. The stage that owns each one ends it, and a drain keeps every stage but intake running. Aging them would drop real work, so a stage turned off with work still queued holds the drain, and the timeout names the count. The disconnect stops queued generations itself.
- **Expiry already in the predicate.** `verificationHandoffs` and `pendingHandoffs` count only while their generation or result is unexpired. `releaseHandoffs` before the terminal step (merged, built, verified, planned or deployed with no next request) count only while the issue's intake observation is at most 300 s old, so a paused intake ends them within that time. The last one, a completed terminal request with no production handoff, has no such bound: it counts until the production handoff is recorded or its work item is no longer `running` or `blocked`. The disconnect ends it, and every other release handoff, when it fails the work item.
- **Not work in flight.** `awaitingMerge` is a separate class that the drain parks or waits for.
- **Needs an operator, by design.** `uncertainEffects` is an effect the forge may hold: it is resolved from a read-only observation and never aged, because aging it would drop an effect that may exist. `outbox` and `authorizedOutbox` are messages a relay must deliver or exhaust; dropping one would lose work. A drain that times out names them.

The repair readers (`store.NextRepairFeedback`, `store.NextVerificationRefusal`)
and the rejected-stop readers (`store.NextRejectedStop`,
`store.NextVerificationRejectedStop`) read only the policy repository's generations, so after a rotation another
repository's repair is never decided, or stopped, under
this policy: it waits, counted as `pendingRepairs`, until the installation
serves its repository again.

The migrator reports it without changing anything:

```bash
printf '%s' '{"databaseURL":"<private>","repository":"owner/name"}' | migrator inspect-repository-quiescence
```

The connection travels only on stdin, never in an argument or the
environment. It runs as the maintenance identity (the migrator's database
owner) in a read-only transaction with the maintenance advisory lock held
shared, so it is refused, not blocked, while a migration, upgrade fence or
disconnect runs. Every refusal is the message `repository quiescence
inspection denied` ending with a fixed reason class (#1686), never a driver
error or input: `: maintenance-lock-busy` (advisory lock 73421019 is held
exclusively by a migration, upgrade fence or repository connection change),
`: statement-timeout`, `: connection-failed`, `: invalid-request`,
`: query-failed`, and `: maintenance-identity` for a connection as an
identity that can never inspect (not the maintenance identity, or a
standby), so a drain stops at once instead of polling. The
report is versioned
`ai-sdlc.repository-quiescence/v1`, with `counts`, `busy` (work in flight)
and `quiescent` (nothing in flight and nothing awaiting merge).

The drain (`tools/install_repository_drain.py`, the shared base for every
install mode) upgrades the runtime release with `runtime.intakePaused=true`
(every other stage keeps running, so in-flight work can finish) and polls the
report until the repository is quiescent, within a bounded timeout (at most
one hour). Publications awaiting merge block it unless they are parked
explicitly (`--park-awaiting-merge` on `repository rotate`, #1643): parking
writes nothing, the pull requests stay open and resume when the installation
serves the repository again, and the drain records how many it parked. A
drain that times out or fails changes nothing: when it paused the intake
itself, it restores the original values before it reports the counts that
still block; if that restore fails it raises `IntakeRestoreFailed`, which
says the intake stays paused. A permanent refusal (`InspectionDenied`:
`identity-refused` or `invalid-request`) stops the drain at once. An
unavailable inspection keeps it polling, and a timeout names the reason
classes it saw with their counts, for example `the quiescence inspection was
unavailable (port-forward-failed(forbidden) x180)`. The host side adds
`port-forward-failed` (with kubectl's error class: `forbidden`,
`unauthorized`, `not-found`, `timeout`, `pod-changed`, `error`),
`migrator-unavailable`, `invalid-output` and `unknown` (a migrator older than
#1686). `repository rotate --plan`, and `--confirm` before any effect, run one
read-only inspection and refuse with its reason, so intake is never paused
for an inspection that cannot work. A drain that succeeds leaves the intake
paused for the rebind.
Each front door supplies only how to upgrade its release and how to run the
migrator.

### Disconnecting a repository

When an installation stops serving a repository for good,
`store.DisconnectRepository` ends that repository's work in one maintenance
transaction (the migrator's database owner, under the same advisory lock as
migrations and upgrade fences):

- every work item of the repository that is not `completed` or `failed`
  becomes `failed`;
- every queued generation stops with reason `repository-disconnected`;
- its `stranded` records are dropped, and its supersession intents older than
  `store.SupersessionIntentAge` are recorded `uncertain`, as an observation
  would. Finished supersessions and their branch deletions stay as history.

It refuses, and changes nothing:

- with `store.ErrRepositoryServed` unless the newest `connected` record in
  `repository_connections` names another repository. Rebind first: the
  rotation records its connection to the repository it now serves once the
  rebind is observed, and only then disconnects the departing one. An
  installation with no connection record is refused too;
- with `store.ErrRepositoryBusy` (a `store.RepositoryBusyError` that names the
  counts, for example `repository has work in flight: feedbackIntents=1`)
  while the repository is not quiescent by the definition above, read after
  the queued generations are stopped and the stale intents recorded.
  Publications awaiting merge do not refuse a disconnect: their work items
  are failed with the rest. Feedback intents that have reached their intent
  age do not refuse it either ([feedback intent age](#feedback-intent-age)),
  and the disconnect leaves them in `intent`. The same holds for external
  review intents, abandoned branch deletions and planned rounds past their
  deadline ([age bounds of every class](#age-bounds-of-every-class)).

The check and the disconnect are atomic against concurrent writers, by two
mechanisms:

- **Single-statement writers.** Before it reads anything, the disconnect
  locks every table the quiescence definition reads in `SHARE` mode (a unit
  test keeps the lock list equal to the tables the query reads). A writer at
  READ COMMITTED that already inserted or updated one of them (a handoff, a
  claim, an intent) holds `ROW EXCLUSIVE` until it commits, so the lock waits
  for it (at most the 2 s lock timeout, after which the disconnect is refused
  unchanged) and the check, a later statement with a later snapshot, sees its
  row; a writer that starts later waits until the disconnect commits.
- **Read-then-write stragglers.** A writer that read its input before the
  disconnect and writes after it commits is not caught by the lock. The
  served refusal covers it: the installation was rebound away from the
  repository first, every stage selector is bound to the current policy's
  revision or repository, and a signed message under the old policy fails
  closed at its receiver.

SERIALIZABLE would not do: its conflict detection only covers transactions
that are themselves SERIALIZABLE, and the stage writers run at READ
COMMITTED. An advisory lock would need every writer to take it.

Disconnect only after the intake is paused and the drain is done, at a quiet
moment: the locked tables are held for the whole installation, every
repository's writers included, for up to about 2 s.

Some classes do not drain by themselves and need an operator:
`uncertainEffects` (an effect the forge may hold; the reconcilers resolve it
from a read-only observation) and `outbox` (plain outbox rows, which no
deployed relay publishes today). A drain that times out names them. A branch
deletion that keeps failing no longer holds a drain: it stops counting
`store.RetiredBranchAge` after its supersession (issue #1761).

`repository rotate` (#1643) records the connection once the rebind is
observed, as the maintenance identity, with the connection on stdin only:

```bash
printf '%s' '{"databaseURL":"<private>","policyJSON":"...","intakeConfigJSON":"...","actor":"repository-rotate","reason":"..."}' | migrator record-repository-connection
```

The migrator derives the repository and every digest from the documents it
is given (the policy's revision and project digest, the intake
configuration's digest) and refuses documents that do not bind one
repository, so the row cannot disagree with them. It does not check that
those documents are the ones installed: the caller must read them from the
installation and verify them first. `repository rotate` passes the policy it
read back from the live authority ConfigMap after the upgrade and checked
against the policy digest phase 4 recorded, because `DisconnectRepository` later
trusts the newest `connected` row to know which repository is served. Any
refusal is the single message `repository connection denied`.

`repository rotate` disconnects the departing repository (never the home
one) once the target's connection is recorded, with the departing binding
the rotation recorded before it changed anything:

```bash
printf '%s' '{"databaseURL":"<private>","policyJSON":"...","intakeConfigJSON":"...","actor":"repository-rotate","reason":"..."}' | migrator disconnect-repository
```

It validates the documents as `record-repository-connection` does and runs
`DisconnectRepository`. Its refusals are `repository disconnect denied:
served`, `repository disconnect denied: busy` and, for anything else,
`repository disconnect denied`. Its report
(`ai-sdlc.repository-disconnect/v1`) names the repository, its digests and
the counts of work items failed, executions stopped, strandings dropped and
intents recorded.

A disconnect-only operation (issue #1757; the installer command is still to
come) leaves the installation bound to no repository. It freezes the policy,
renders the chart with `runtime.unbound=true` and waits for the intake and
delivery pods to terminate. It then records the unbind:

```bash
printf '%s' '{"databaseURL":"<private>","policyJSON":"...","intakeConfigJSON":"...","actor":"repository-disconnect","reason":"..."}' | migrator unbind-repository
```

It takes the input `disconnect-repository` takes, and also requires the policy
to be frozen. It runs `UnbindRepository`, which ends the repository's work
exactly as `DisconnectRepository` does. It then records one `unbound` row
that names the repository and the frozen policy revision. Its refusals are:

- `repository unbind denied: not-frozen` when the policy is not frozen;
- `repository unbind denied: not-bound` when the newest `connected` or
  `unbound` row is not a `connected` row naming the repository;
- `repository unbind denied: busy` when work is still in flight;
- `repository unbind denied` for anything else.

Its report (`ai-sdlc.repository-unbind/v1`) has the disconnect report's
fields, with state `unbound`. Once the installation is unbound it serves no
repository, so `disconnect-repository` no longer refuses with `: served`
until the next connection is recorded.

While the installation is unbound, `record-repository-connection` is refused
with `repository connection denied: unbound`: only `repository connect`
(issue #1757 S7) binds it again, under a connect plan (migration 0101,
`repository_connect_plans`, docs/architecture/installation-modes.md §6.10).
Its operations, each run as the maintenance identity:

```bash
printf '%s' '{"databaseURL":"<private>","planDigest":"<64 hex>","source":"owner/parked","target":"owner/name"}' | migrator register-connect-plan
printf '%s' '{"databaseURL":"<private>","planDigest":"<64 hex>"}' | migrator inspect-connect-plan
printf '%s' '{"databaseURL":"<private>","planDigest":"<64 hex>"}' | migrator abort-connect-plan
printf '%s' '{"databaseURL":"<private>","planDigest":"<64 hex>","frozenPolicyJSON":"...","policyJSON":"...","intakeConfigJSON":"...","manifestSHA256":"<64 hex>"}' | migrator connect-repository
printf '%s' '{"policyJSON":"..."}' | migrator policy-revision
printf '%s' '{"policyJSON":"...","intakeConfigJSON":"..."}' | migrator binding-digests
```

- `register-connect-plan` registers the plan `active` from the newest
  `unbound` row (report `ai-sdlc.repository-connect-plan/v1`);
- `inspect-connect-plan` reports the plan, the active plan, the newest
  connected-or-unbound row and whether that row is still the plan's unbound
  row (`ai-sdlc.repository-connect-inspection/v1`), read-only;
- `abort-connect-plan` moves the active plan to `aborted`; an aborted plan
  never records;
- `connect-repository` records the connected row under the active plan and
  moves it to `connected` (`ai-sdlc.repository-connect/v1`, naming the
  connection id, both policy revisions, the digests and `recovered` for a
  retry of a recorded plan). It refuses `: not-frozen-variant` unless the two
  policies are one policy frozen and unfrozen. `manifestSHA256` is the
  reviewed project manifest's digest (what an allowlist entry pins), not the
  compiled project digest the policy binds;
- `policy-revision` returns Go's revision of a policy (no database);
- `binding-digests` returns Go's policy revision and intake digest
  (`ai-sdlc.binding-digests/v1`, no database): the values a connection row
  records, which `repository connect` compares with the parked row (S7c).

Their refusals end with the store's suffix: `: not-unbound`,
`: other-active`, `: home-plan-active` (a `repository set-home` plan is
active), `: plan-unknown`, `: plan-aborted`, `: plan-connected`,
`: plan-mismatch`, `: unbound-changed`, `: binding` (another target, or a
restore of another binding than the parked one), `: not-allowed` (the
target is neither pinned to this manifest in the allowlist head, nor the
parked repository restored, nor an evaluation repository the installation
served before; once a home chain exists, only an evaluation repository of
the home's owner) and `: revoked` (no head entry, but a revision of the
allowlist chain once listed the target: a removal is sticky). Any other
refusal has no suffix.

The installation's home repository is a database record too (issue #1757
S8, migration 0105, docs/architecture/installation-modes.md §6.12): an
append-only hash chain whose epoch 1 is the genesis and each later epoch one
`repository set-home`, fenced by a set-home plan as a connect is by its
connect plan. Its operations, each run as the maintenance identity:

> **Warning.** `record-home-genesis`, `register-home-plan`, `abort-home-plan`
> and `set-repository-home` are installer-internal: use `./install.sh
> repository home --init` and `./install.sh repository set-home`
> (installation-modes.md §6.13), which hold the runtime, mark the cluster and
> keep the local cache in step. Run them by hand only under a documented
> recovery procedure. The genesis is permanent: once
> recorded, every other genesis is refused `: chain-exists` for the life of
> the database, and only a `repository set-home` moves the home. A built-in
> evaluation repository (`OWNER/ai-sdlc-eval-*`) is refused at the genesis
> (`: evaluation-home`), as at a set-home.

```bash
printf '%s' '{"databaseURL":"<private>","planDigest":""}' | migrator inspect-repository-home
printf '%s' '{"databaseURL":"<private>","repository":"owner/home","optionsDigest":"<64 hex>","connectionID":"","actor":"gh:login","reason":"..."}' | migrator record-home-genesis
printf '%s' '{"databaseURL":"<private>","planDigest":"<64 hex>","target":"owner/name","actor":"gh:login"}' | migrator register-home-plan
printf '%s' '{"databaseURL":"<private>","planDigest":"<64 hex>"}' | migrator abort-home-plan
printf '%s' '{"databaseURL":"<private>","planDigest":"<64 hex>","manifestSHA256":"<64 hex>","optionsDigest":"<64 hex>"}' | migrator set-repository-home
```

- `inspect-repository-home` reports `chain` (`none` or `present`), the
  verified head, the plan (when `planDigest` is not empty), the active
  set-home plan, whether a connect plan is active and the newest
  connected-or-unbound row (`ai-sdlc.repository-home-inspection/v1`),
  read-only. Only a migrator that knows migration 0105 answers `none`; an
  older one refuses the operation as unknown;
- `record-home-genesis` records epoch 1 (`ai-sdlc.repository-home-revision/v1`):
  with an empty `connectionID` only while `repository_connections` has no
  row, otherwise naming the newest connected-or-unbound row, which must be
  `connected` to that repository. A repeat with the same request returns the
  same revision;
- `register-home-plan` registers the set-home plan `active` from the chain
  head and the target's newest connected row
  (`ai-sdlc.repository-home-plan/v1`); `abort-home-plan` moves it to
  `aborted`, even when the head has moved since;
- `set-repository-home` appends the next epoch and moves the plan to `done`
  in one transaction, when the head is still the plan's, the target still
  the newest connected row the plan named, the allowlist head pins the
  manifest, and the departing home has no work in flight. A retry of a done
  plan returns its revision.

Their refusals end with the store's suffix: `: chain-exists`,
`: home-unverified` (the genesis evidence does not hold), `: no-chain`,
`: already-home`, `: evaluation-home` (a built-in evaluation repository is
never the home), `: not-served`, `: connect-plan-active`, `: other-active`,
`: plan-unknown`, `: plan-aborted`, `: plan-done`, `: plan-mismatch`,
`: home-changed`, `: not-allowed`, `: revoked` and `: home-work`. Any other
refusal, a broken chain included, has no suffix.

A restore and `repository status` read a repository's binding without
changing anything, as the maintenance identity in a read-only transaction:

```bash
printf '%s' '{"databaseURL":"<private>","repository":"owner/name","intakeConfigJSON":"..."}' | migrator inspect-repository-binding
```

The report (`ai-sdlc.repository-binding-inspection/v1`) has the
repository's `stranded` merge strandings by reason, whether its intake
cursor for that configuration digest exists (and has a watermark), and the
newest 20 `repository_connections` rows of the installation, newest first. It
also reports `bound`, which is installation-wide. It is `false` only when the
newest `connected` or `unbound` row is an `unbound` row. An installation with
no such row serves the repository its policy names, so it reports `bound`
true.

Every connection change is one row in `repository_connections` (migration
0092): the repository, `connected` or `disconnected`, the authority revision,
project manifest digest and intake configuration digest it names, the actor,
the reason and the time. The table is append-only for every role, the owner
included (a row trigger refuses any update or delete, and since migration 0100
a statement trigger refuses TRUNCATE). Row security is forced
and no component role has a policy or grant on it. The connect plans
(migration 0101) have the same protections, and their trigger allows only
the move from `active` to `aborted` or `connected`. The home revisions
(migration 0105) are immutable and only extend the chain head; the set-home
plans move only from `active` to `aborted` or `done`; neither table can be
truncated.

## Waiting for the gate

A publication whose gate is not ready holds no lease and queues no request; the
next poll observes it again. The gate reports each blocker as its own reason,
and the release manager logs the pull request, every reason and, for review
threads, their count:

```text
merge reconciliation: merge-waiting-for-review-threads pull_request=11 reasons=review-threads-unresolved,native-merge-not-ready unresolved_threads=1
```

| Gate reason | Wait state | Meaning |
|---|---|---|
| `native-protection-insufficient` | `merge-waiting-for-protection` | The dedicated ruleset has a bypass actor, non-strict checks, no thread resolution or a missing required check |
| `checks-not-passed` | `merge-waiting-for-checks` | A check run or commit status on the head is pending or failed. A required check that concluded as failed is not a wait: see [a required check failed](#a-required-check-failed) |
| `review-changes-requested` | `merge-waiting-for-changes-requested` | A reviewer's latest review requests changes |
| `review-threads-unresolved` | `merge-waiting-for-review-threads` | At least one review thread is unresolved (the ruleset requires resolution); `unresolved_threads` counts them |
| `native-merge-not-ready` | `merge-waiting-for-mergeability` | The forge does not report the pull request mergeable and clean |

When several reasons hold, the state names the first in table order and
`reasons=` lists all of them in that order. `native-merge-not-ready` comes last
because the forge also reports it for each of the other blockers. A reason
outside this set is dropped, and a gate with no known reason logs
`merge-waiting`. The release manager also records the blockers in
`ai_sdlc_merge_waiting{reason}` and the count in
`ai_sdlc_merge_unresolved_review_threads` (see
[metrics](metrics.md#merge-waits)).

A pull request with more than 100 review threads cannot be fully observed: it
waits in `merge-waiting-for-review-threads` with `unresolved_threads=unknown`.

ai-sdlc cannot answer or resolve a review thread today ([external review repair](external-review-repair.md) is designed for this and off by default). A third-party reviewer,
for example CodeRabbit, that opens a thread on a published pull request
therefore holds it in `merge-waiting-for-review-threads` until someone resolves
the thread on the forge. Thanks to the [selection rotation](#selecting-a-publication),
it no longer delays other publications' merges.

## A required check failed

A required check that concluded as failed on the expected head will not pass
by waiting, so the release manager stops the publication instead of observing
it until its authority expires (issue #964). The gate
(`mergegate.Observation.RequiredCheckFailed`) reports it, together with
`checks-not-passed`, when all of the following hold:

- the check runs with a required context, from the required app, on the
  expected head (the published commit, or the last pushed
  [external review](external-review-repair.md) round's result) are all
  `completed` and none succeeded. A run that is queued or in progress (for
  example a re-run) keeps the gate waiting. So does a passing run of the same
  name: the forge's latest filter keeps one run per check suite, so two
  workflows with the same job name, or one workflow fired by two events, both
  appear, and a pass from either is not a failure for good;
- the newest of those runs (by completion time, then ID) concluded
  `failure`, `timed_out`, `action_required` or `startup_failure`. A run
  without a readable completion time keeps the gate waiting;
- the observation is stable: the gate reads the head's checks twice per
  observation, and a change between the reads (for example a re-run starting)
  makes the observation unavailable, never terminal.

`cancelled` is not a failure for good: a concurrency group that cancels the
run in progress, or a re-trigger on the same commit, can show only the
cancelled run before its replacement exists, so the gate keeps waiting. Other
conclusions keep their earlier meaning: `stale` (the forge gave up on a run
that never completed), `neutral` and `skipped` are not a pass for a required
check and not a failure either, so the gate keeps waiting on them. A failed commit
status (required commit-status contexts are not judged, they only wait), a
run of the required name from another app and an unavailable observation
also keep the publication waiting (or, for a forge read error, stop the poll
safely); none of them stops the publication. A check that is not required
and failed for good is decided separately: see
[a check that is not required failed](#a-check-that-is-not-required-failed).

The release manager then signs a merge command bound to that terminal gate
observation and records it with `MergeJournal.RefuseMerge`. The journal
verifies the signature and that the gate is exactly such an observation (not
ready, `requiredCheckFailed`, `checks-not-passed` among its reasons; a merge
needs the opposite), applies the same attempt rules as a queued request, and
inserts the request already failed with reason `required-check-failed` in one
transaction. It is never claimable, has no merge effect and sends nothing, so
it quarantines nothing. Because the stop is terminal, it must bind the head the
pull request keeps: while an [external review](external-review-repair.md)
round of the publication is planned and before its deadline (it may still push
a new head), `RefuseMerge` refuses with `store.ErrMergeRoundOpen` and the
publication waits in `merge-waiting-for-checks`. Under the merge lock the
journal also reads the expected head again; a round planned later is fenced at
its push, whose write fence refuses a publication with this failed request. Like every reason other than `not-sent` it is terminal:
the publication is not selected again. The release manager logs:

```text
merge reconciliation: merge-required-check-failed pull_request=22 reasons=checks-not-passed,native-merge-not-ready
```

counts the outcome in `ai_sdlc_deliveries_total{outcome="required-check-failed"}`,
and the [flow console](flow-console.md) shows the flow *stopped at merged:
required-check-failed*. An observation that expired before signing logs `merge reconciliation stopped
safely: merge-observation-expired` and is retried on the next poll. A stop the
journal refuses to record (for example a binary running before migration 0054,
or a head that a pushed round has just replaced) logs `merge reconciliation
stopped safely: merge-refusal-denied` and parks the publication with reason
`refusal-denied`, with the same backoff as a closed pull request (30 minutes,
doubling), so the stop is not logged and counted on every poll. To deliver the issue again after fixing the cause, follow the
[re-delivery procedure](publication-reconciliation.md#re-delivery-is-an-operator-action-decision-can-be-changed-later).
Migration 0054 admits the reason. It only relaxes the reason check, so it is
listed in `store.RelaxationMigrations` and a configuration upgrade applies it.

With [CI-failure repair](ci-failure-repair.md) enabled (off by default), the
release manager first reads the failed check's structured evidence (check
names, check-run annotations and output summary, never job logs) and decides
whether one bounded repair round may start (`mergeflow.Runtime.RequiredCheckFailed`,
at most 10 seconds, before the refusal is signed). It logs, for example,
`ci failure repair: plan-ready pull_request=84 checks=1 annotations=1 summaries=0 truncated=false`.
The journal still decides: `RefuseMerge` records the stop unless a repair
round of the publication is open. With a signing identity installed the
step records and hands off the round (`ci failure repair: derived`), and
the refusal waits for it; a round journaled late — after a stop is already
recorded — is refused by `PlanCIFailureRound`. With the feature off,
nothing is read and the stop is recorded exactly as before.

### Infrastructure retry

A required check can fail without the candidate's code ever running: the
runner could not pull an image (the anonymous Docker Hub rate limit on a
shared GitHub-hosted runner IP), the runner was lost, or a build tool could
not download an artifact. Refusing such a pull request would throw away a
finished, reviewed delivery at the last station. Before it refuses, the
release manager therefore classifies the failure and re-runs the failed jobs
once (issue #1358). The step is deterministic, with no model involved:

- **Classification.** For each required check that failed for good
  (`mergegate.Client.FailedRuns`, the same read-only listing as the gate),
  the release manager reads the GitHub Actions job
  (`GET /repos/{owner}/{repo}/actions/jobs/{id}`) and its log
  (`GET .../actions/jobs/{id}/logs`; at most 8 MiB, lines cut at 4096
  bytes). The log is downloaded from the redirect target only when it is a
  documented GitHub Actions log host, without the API credential. A completed
  job and its log never change, so each is read once and cached by job ID;
  while the controller waits, a poll reads only the workflow runs. Only the
  failed step's own section is matched: every line of the step (since its
  `##[group]Run ` line) up to its first `##[error]` annotation, bounded only
  by the 8 MiB read, since a failed Quarkus step prints thousands of lines of
  Surefire stack traces after the pull that failed. An earlier step's lines
  (such as a pull step that retried and recovered) and lines after the
  failure never count; neither does a log without an error annotation. A
  pull that recovered within the same step as a later real test failure
  still matches: it costs one re-run, whose own failure is refused as
  `required-check-failed`. The section is matched
  against a versioned signature table,
  [`internal/checkretry/signatures.json`](../../runtime/k8s/internal/checkretry/signatures.json)
  (`ai-sdlc.check-infra-signatures/v3`). The job log also holds the
  candidate's own output (test logs, HTTP traces), so every pattern is
  anchored to the context of a platform tool; a status line alone (429, 401,
  5xx) never matches, and neither does a loopback or private host
  (`localhost`, `127.0.0.0/8`, `[::1]`, `host.docker.internal`, `10/8`,
  `172.16/12`, `192.168/16`: a service of the candidate's own build or
  compose file). It holds four signatures:
  - `registry-rate-limit`: the registry's `toomanyrequests` error with its
    pull rate limit text or a registry reference, or `429 Too Many Requests`
    of a registry host, a registry API path (`/v2/.../manifests/`) or the
    Docker daemon. An application's own 429 in a RestAssured trace or a test
    log does not match.
  - `registry-auth-resolve`: `failed to resolve reference` with a token or
    authorization request that failed with a 5xx, a timeout or a connection
    error. A 401, 403 or 404 (a misspelled, private or missing image) is a
    candidate defect and does not match.
  - `runner-lost`: the runner's own `##[error]` annotation of a runner that
    lost communication with the server or received a shutdown signal, only in
    a log whose step never reported its process exit (`##[error]Process
    completed with exit code N`): a test that prints the message and then
    fails reports one.
  - `artifact-transfer`: Maven's `Could not transfer artifact ... from/to
    <repository> (<url>)` or Gradle's `Could not GET '<url>'` with a
    connection error, the repository's rate limit (a 429: `status code: 429`,
    `HTTP Status: 429`, `429 Too Many Requests`, `Received status code 429`)
    or a 5xx; or a Maven wrapper script (`mvnw`, which the CodeQL autobuild
    also runs) printing `wget: Failed to fetch` or `curl: Failed to fetch`
    for the Apache Maven distribution on Maven Central
    (`https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/<version>/apache-maven-<version>-bin.zip`,
    or `repo1.maven.org`), with nothing but whitespace after the URL. A
    missing artifact (404), a refused credential, a 429 of a loopback or
    private repository, or a wrapper line that names an HTTP status after
    the URL (`(HTTP 404 Not Found)`, `(HTTP 403 Forbidden)`) does not match.
    The wrapper prints the bare line for a distribution URL that does not
    exist too; a candidate that pins one therefore costs one re-run, whose
    own failure is refused or stopped like any other.

  The table's tests hold hard negatives of each kind next to the real
  Docker Hub 429 and repository 5xx logs. Version 3 (issues #1589 and
  #1502) was built from real job logs first: Maven Central's 429 in
  otel-example-quarkus run 50723058780 (`test (21)`, PR #16), run
  50572797222 (`build`, PR #11) and run 50471720777 (`docker-build`, inside
  BuildKit), and the CodeQL autobuild's `wget` failure of
  quarkus-super-heroes run 50433473963 (PR #116); real Quarkus test failures
  of the same repository are its negatives. A differential test compares it
  with version 2 over every fixture line and generated mutations (case,
  spacing, tabs, quoting, escapes, indentation, malformed bytes, a status
  or text after the line): no line version 2 matched changes, and only the
  intended 429 and wrapper lines start matching, judged by an oracle written
  without the table's regular expressions. The failure counts as infrastructure
  only when every failed required check is a GitHub Actions job whose failed
  step matches a signature, and at most four of them failed. Anything else
  (a test failure, a compile error, a missing artifact, another app's check)
  keeps the [refusal above](#a-required-check-failed), unchanged. No log text
  is kept, logged or posted: only the signature ID. The signatures are
  heuristics, which is why a match buys only one re-run and never a
  different refusal (below).
- **Waiting before the re-run.** GitHub re-runs the failed jobs of a
  completed workflow run only, and a required job can fail while a sibling
  job of its run is still running. The release manager reads each workflow
  run (`GET .../actions/runs/{id}`) and waits (`merge-waiting-for-infra-retry`,
  outcome `run-pending`) until every one has completed. It also waits until
  60 seconds after the failed run completed (`mergeflow.InfraRetryBackoff`,
  outcome `backoff`), and it waits out a transient forge or log host error
  (`classification-unavailable` with `cause=unavailable`, `rate-limited` or
  `forge-refused`, such as a 5xx, a rate limit or a log not yet available).
  Waiting spends nothing, so these waits last for at most 60 minutes after
  the failure completed (`mergeflow.InfraRunCompleteWindow`), long enough for
  slow sibling jobs. Then the release manager keeps today's refusal, with
  `cause=run-not-completed` or the error's cause; no re-run record is
  written. A missing Actions read permission never waits.
- **One re-run per head.** The release manager signs a command bound to a
  fresh terminal gate observation and records it with
  `MergeJournal.RecordInfraRetry`, *before* the forge call. The record's
  signed gate names the workflow run attempts whose failed jobs are re-run
  (`infraRetryRuns`); the journal admits that field on this record only, and
  reads it only from a gate whose digest the record's signed command binds.
  The journal admits `store.MaxInfraRetriesPerHead` (1) such record per
  publication and head; a second record, from a restart or a concurrent
  poll, is refused. The record is inserted failed with reason
  `required-check-infra-retry`. It is never claimable, sends nothing and is
  no merge attempt, so the publication stays selectable. Then the release
  manager calls `POST /repos/{owner}/{repo}/actions/runs/{id}/rerun-failed-jobs`
  for each workflow run of the failed jobs. The poll returns
  `merge-required-check-infra-retry`, and the re-run's pending checks are an
  ordinary `merge-waiting-for-checks`. A re-run that passes merges as usual.
  If the call fails transiently (a 429, a 5xx, a 409 or another refusal
  without a permission cause, or a restart between the record and the call),
  the poll waits, and a later poll within 10 minutes of the record
  (`mergeflow.InfraRetryRegisterWindow`) sends it again, for the recorded
  workflow runs only, and only while GitHub's current attempt of every
  recorded run is still the recorded one: no re-run exists yet, so it is the
  head's one re-run, not a second. Once a newer attempt shows it is never
  sent again. If an earlier call was accepted but its response was lost, the
  resend relies on GitHub refusing a re-run of a run whose re-run is queued
  or in progress (a transient refusal, so the poll waits for the newer
  attempt to show). A missing Actions write
  permission keeps today's refusal at once, and so does a workflow run that
  GitHub cannot re-run at all (403 `This workflow run cannot be retried`,
  as for CodeQL default setup or a run too old to re-run; `cause=not-retryable`):
  waiting never changes either.
- **The re-run's failure.** The re-run's own failure is told from the run
  that was re-run by GitHub's run attempt, not by a clock: a failed job on a
  newer attempt than the recorded one. It is refused with `RefuseMerge`,
  reason `required-check-failed`, like any failure of the candidate, even
  when it matches a signature again, so [CI-failure repair](ci-failure-repair.md)
  decides on it as usual and a candidate defect is never hidden as a platform
  stop. The outcome `infra-retry-exhausted` names the signature of the failure
  it re-ran, so platform noise stays visible in the log. While the newest
  failure is still on the recorded attempt, the publication waits (outcome
  `rerun-pending`, or the resend above), and a transient forge or log host
  error waits too, for at most the 10-minute register window. A re-run that
  never showed by then is refused as `required-check-failed` with outcome
  `rerun-not-registered`.
- **Gate changes.** Every decision is bound to the evidence it was taken
  on (issue #1589). The windows count from the observation's own failure
  time (`mergegate.Observation.FailedAt`: the newest completion of the
  failed runs, from the same snapshot of the head's checks as the flag), so
  a listing or log read that fails, and carries no time, still waits
  within them. The failed runs are listed with the checks digest of the one
  snapshot they come from (`mergegate.Client.FailedRuns` and
  `FailedNonRequiredRuns`), and a classification is decided on only when
  that digest is the observation's (`checksSHA256`): a failed run replaced
  on the same head while the logs were read (same head, same flag, another
  run) is a wait, outcome `classification-unavailable` with
  `cause=evidence-changed`, and the next poll observes and classifies
  again. A refusal, a stop or a record always binds a fresh observation
  taken after the forge reads, and only while it has the classified
  observation's head, flag and checks digest; a gate that turned ready,
  pending or changed meanwhile is a wait, never a refusal. The refusal that
  follows the [CI-failure repair](ci-failure-repair.md) hook binds a fresh
  observation of the same checks digest in the same way.

Each classification logs one bounded line made only of fixed values, for
example:

```text
merge infrastructure retry: rerun-requested pull_request=98 signature=registry-rate-limit
merge infrastructure retry: not-infrastructure pull_request=22 cause=no-signature
merge infrastructure retry: rerun-failed pull_request=98 signature=registry-rate-limit cause=permission-actions-write
merge infrastructure retry: infra-retry-exhausted pull_request=98 signature=registry-rate-limit
```

A stop names the classification that decided it, with the same bounded
fields (issue #1589):

```text
merge reconciliation: merge-required-check-failed pull_request=16 reasons=checks-not-passed infra=not-infrastructure cause=no-signature
```

**Permission.** The component that needs it is the release manager, with the
publication credential (`ai-sdlc-publication-client`; the installer stores
the `gh` CLI token there). The same permissions cover checks that are
[not required](#a-check-that-is-not-required-failed).
Reading job logs needs the GitHub Actions **read** permission,
and the re-run needs Actions **write** (fine-grained: *Actions: Read and
write*; a classic token or the `gh` CLI credential needs the `repo` scope).
These permissions are new for the publication credential: the merge gate
itself reads only pull requests, check runs, commit statuses and rulesets.
Without them the forge answers 401, 403 with a permission message (`Resource
not accessible by ...`), or, on a private repository, 404 for a job whose
check run the credential can read. The release manager then keeps today's
behaviour, the `required-check-failed` refusal, and names the missing
permission in the line above (`cause=permission-actions-read` or
`cause=permission-actions-write`). A 429, or a 403 of the primary or secondary
rate limit (`X-RateLimit-Remaining: 0`, `Retry-After`, or a rate limit
message), is `cause=rate-limited`; any other 403 or 409 (such as a re-run of a
run that has not completed) is `cause=forge-refused`; neither is reported as a
missing permission, and both wait within the windows above.

The [flow console](flow-console.md) shows the head's re-run record as the
merge step `infra-retry` (kind `retried`), so the flow stays in progress
while the re-run runs.

Migration 0080 admits the `required-check-infra-retry` reason. It also
replaces the merge request uniqueness index of 0040 with one that leaves
re-run records out. That index covers fewer rows, so it admits every row set
the old one admitted. The migration is a relaxation, listed in
`store.RelaxationMigrations`, and a configuration upgrade applies it. A
release older than this one reads a re-run record as a stop of its
publication, the safe direction. To avoid the infrastructure failure itself,
configure the repository's required CI as described in
[avoiding anonymous Docker Hub pulls](../bring-your-own-repository.md#avoid-anonymous-docker-hub-pulls-in-required-ci).

## A check that is not required failed

Under the manifest's `strictChecks` the gate waits on every check reported on
the head, not only the required ones. Before issue #1502, a check that is not
required and failed for good (for example the CodeQL default-setup job
`Analyze (java-kotlin)`, whose autobuild could not download Maven) held the
publication in `merge-waiting-for-checks` forever, and the issue's
[lane](repository-lanes.md#when-a-lane-is-terminal) with it. GitHub cannot
re-run such a dynamic run through the API (403 `This workflow run cannot be
retried`).

The gate now reports `mergegate.Observation.NonRequiredCheckFailed`, with
`checks-not-passed`, when the head is held only by such checks: every
required check passed (from its required app), every commit status passed,
and every other check either passed (`success`, `neutral` or `skipped`) or
failed for good as [a required check is judged](#a-required-check-failed)
(nothing pending, nothing succeeded, the newest run concluded as a failure).
A check still pending, a re-run in progress, a newer cancelled run or a pass
of the same name keep today's plain wait. The release manager then
classifies the failed checks exactly as the
[infrastructure retry](#infrastructure-retry) does for required checks
(`mergegate.Client.FailedNonRequiredRuns`, the same job log reads and
signature table) and decides deterministically:

| Classification | Decision |
|---|---|
| Every failed check matched an infrastructure signature | The head's one re-run, recorded in the journal first (`required-check-infra-retry`, the same record, windows and backoff as a required check; a head has one re-run in total). A re-run that passes merges as usual. |
| Infrastructure that the re-run cannot clear: GitHub cannot re-run the run (`cause=not-retryable`), the credential lacks Actions write (`cause=permission-actions-write`), the re-run failed again (`infra-retry-exhausted`), it never showed (`rerun-not-registered`), or the workflow run never completed (`cause=run-not-completed`) | Stop `merge-non-required-check-infra-failure`, reason `non-required-check-infra-failure`. |
| No signature (a real finding), or a classification that cannot be read (for example `cause=permission-actions-read`, or a listing that timed out) | The check still blocks: the publication waits (`merge-waiting-for-non-required-check`) for at most 60 minutes after the newest failure completed (`mergeflow.NonRequiredCheckFailedWindow`, counted from the observation's `failedAt`), so a person can re-run or fix it, then stops `merge-non-required-check-failed`, reason `non-required-check-failed`. |
| The failed runs listed are not the observation's (another checks digest) | Nothing is decided: a wait with `cause=evidence-changed`, and the next poll classifies again (see [gate changes](#infrastructure-retry)). |

The policy never merges past a failed check: `strictChecks` declares that
every reported check must pass, and a failed CodeQL analysis means the code
was not scanned. Each stop is recorded like `required-check-failed`: the
release manager signs a command bound to a fresh terminal observation (a gate
that turned ready or pending meanwhile is a wait), and
`MergeJournal.RefuseNonRequiredMerge` inserts it already failed in one
transaction. It is never claimable, sends nothing and quarantines nothing.
The journal binds each reason to its kind of gate: a non-required reason
needs `nonRequiredCheckFailed`, `required-check-failed` needs
`requiredCheckFailed`, and no gate carries both. The stop is terminal, so
the publication is not selected again and the lane is freed at once.
[CI-failure repair](ci-failure-repair.md) is not asked: it decides on
required checks only. Each poll logs one classification line with
`checks=non-required`, and the stop names it:

```text
merge infrastructure retry: rerun-failed pull_request=116 signature=artifact-transfer cause=not-retryable checks=non-required
merge reconciliation: merge-non-required-check-infra-failure pull_request=116 reasons=checks-not-passed,native-merge-not-ready infra=rerun-failed signature=artifact-transfer cause=not-retryable checks=non-required
merge infrastructure retry: non-required-wait pull_request=118 cause=no-signature checks=non-required
```

The outcomes are counted in
`ai_sdlc_deliveries_total{outcome="non-required-check-infra-failure"}` and
`{outcome="non-required-check-failed"}`. The [flow console](flow-console.md)
shows `non-required-check-failed` as a `failed` verdict (*stopped at merged*,
class `merge-refused`) and `non-required-check-infra-failure` as
`stopped-safely` (category `merge-stopped`): nothing says the work is wrong.
To deliver the issue again, follow the
[re-delivery procedure](publication-reconciliation.md#re-delivery-is-an-operator-action-decision-can-be-changed-later);
to avoid the CodeQL case, switch the repository's CodeQL setup to advanced
(a workflow whose analysis can be re-run) or make its autobuild independent
of a live Maven download.

Migration 0090 admits both reasons. It only relaxes the reason check (the
uniqueness index of 0080 already counts them as attempts), so it is listed in
`store.RelaxationMigrations` and a configuration upgrade applies it. A
release older than this one reads either reason as a stop of its
publication, the safe direction. It cannot decode the gate of a re-run record
written for a check that is not required (`nonRequiredCheckFailed` is a field
it does not know), nor any refusal or re-run record gate of this release,
which carries `failedAt`: if a check of such a head fails under it, its poll
stops safely (`merge-observation-unavailable`) until it is upgraded again.

## Stopping before the send

A claimed run can stop before any merge request leaves: the request or claim is
refused, the publication fence fails, or the pre-send gate observation is
unavailable or differs from the queued one. The release manager then logs the
bounded stage (`mergeflow.DiagnosticStage`):

```text
merge reconciliation stopped safely: merge-stopped stage=gate-changed-checks
```

Stages that end before any send are `request`, `claim`, `publication-fence`,
`gate-policy`, `gate-manifest` (the installed merge gate's project manifest is
not the one the authorizing policy binds: another policy load's manifest, or a
cleared one; `mergegate.ErrManifest`), `gate-unavailable` (a forge read failed or a collection-internal
consistency check refused), `gate-deadline` (the claim, capped by the 25-second
gate lifetime, ended while the gate was being observed again),
`gate-queued-invalid`, `gate-not-ready`, `gate-<reason>` for a closed set of gate
reasons (`gate-native-merge-not-ready`, `gate-native-protection-insufficient`,
`gate-checks-not-passed`, `gate-review-changes-requested`,
`gate-review-threads-unresolved`; when several hold, the first in the
[wait table](#waiting-for-the-gate) order),
`gate-changed-expected`, `gate-changed-policy`, `gate-changed-checks`,
`gate-changed-reviews`, `effect-intent` and `transport-before-send`. After the
request may have been sent the stage is `transport`, `sent-fence`, `acknowledge`
or `finish`. Any other value prints as `unknown`.

The same manifest refusal when a publication is selected, before any merge
request is queued, logs `merge reconciliation stopped safely:
merge-gate-manifest` (its stage is also `gate-manifest`).

The journal, not the controller, decides whether the stop sent anything. Under
the request's row lock (which an effect intent also takes) a request with no
merge effect, or whose only effect the pre-send fence sealed not-sent, fails
with reason `not-sent`; any other stop stays `uncertain` and quarantines later
merges. The stage is diagnostic only: a `publication-fence` stop whose not-sent
seal failed, or an `effect-intent` stop whose intent commit landed, stays
`uncertain` and is never retried.

A `not-sent` request leaves its publication selectable again: the next attempt
observes the gate afresh, signs a new command and queues a new request. Each
publication receives at most three requests (`store.MergeAttempts`). The wait
grows (`store.MergeRetryWaits`): the second attempt may start 30 seconds after
the first command expired, the third 2 minutes after the second expired (a
fourth, if the limit ever grew, 5 minutes). Two signed commands for one
publication never overlap. Because the merge loop polls once a minute, the
attempts usually run about 1, then 3, minutes apart, so a forge fault lasting a
few minutes does not use them all up.

When the last allowed attempt stops before any send, the publication is never
attempted again. The release manager then logs

```text
merge reconciliation stopped safely: merge-stopped stage=gate-unavailable attempts=exhausted
```

and increments `ai_sdlc_merge_attempts_exhausted_total` (see
[metrics](metrics.md#merge-attempts-exhausted)). The pull request stays open. To
deliver the issue, close the pull request, delete its branch and re-label the
issue (the [re-delivery procedure](publication-reconciliation.md#re-delivery-is-an-operator-action-decision-can-be-changed-later)).
The flow console lists each attempt as its own merge request with reason
`not-sent`.

In battery 42 a pull request whose required check had passed was queued with a
ready gate, and its run stopped about 13 seconds later with no merge effect: the
pre-send gate observation failed or differed (the log then named no stage).
GitHub showed no change to the pull request, checks, statuses or reviews in that
window, so the likely cause was a transient forge read failure or a transient
mergeability recomputation. Because a publication then had exactly one merge
request, it could never merge and needed a full new attempt.

## Uncertain sends

A missing response or uncertain commit stops the original claim and quarantines
an unacknowledged effect. [Merge reconciliation](merge-reconciliation.md) resolves
it from a read-only observation once the claim has settled: a receipt when GitHub
shows the merge exactly as planned, a no-send when the pull request is still open
at the planned head and its head is not part of `main`, and otherwise the
quarantine stays.
Reconciliation cannot adopt that claim, repeat the write, finish the request as
merged or give the same publication a new attempt; only a `not-sent` stop does. The quarantine does not make
the release manager unready; it blocks only later merges. A terminal merge fact does not grant
artifact promotion, release or deployment authority.

The current PostgreSQL fixture uses synthetic forge observations and receipts.
It validates journal/controller transitions, not a live GitHub merge or the
issue-to-production E2E. Installation must separately enable the finite merge
grant, least-privilege columns and native strict branch protection without bypass.
