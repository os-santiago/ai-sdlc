# One lane per repository

The intake runs one lane per repository at a time. When a second issue of a
repository becomes eligible while another issue's lane is not terminal, the
intake holds the second issue instead of recording it for work. Once the
earlier lane ends, a later scan reads the issue and `main` again and records
it, with no operator action (issue
[#1267](https://github.com/os-santiago/ai-sdlc/issues/1267)).

Admission does not wait for the lane (issue
[#1355](https://github.com/os-santiago/ai-sdlc/issues/1355)): the scan that
holds an issue records it once as an *admission-only* revision, so admission
decides it at once. A refused issue gets its decision and comment within one
intake scan and never takes or waits for the lane; an accepted issue waits,
admitted, until the lane ends (see
[Admission before the lane](#admission-before-the-lane)).

## Why

A candidate is built on the source commit intake read from `main`.
Publication, the merge (which expects that commit as the merge commit's first
parent) and external review all pin that source. When two lanes of one
repository overlap, the first merge moves `main` and the second candidate can
no longer merge as is: publication stops it as `base-moved`
([main moved since the source](publication-controller.md#main-moved-since-the-source)),
or the merge gate refuses it. Either way the second issue needed an operator
to re-label it. Holding the second issue before it is recorded keeps every
base assumption valid: when it is recorded, its source is the `main` that the
earlier lane left behind.

## Where the hold happens

The hold is decided in the intake, in the same transaction that would record
the issue's new eligible revision, under a transaction-scoped lock keyed by
the repository. The intake is the only component that reads `main`, so a held
issue is never dispatched against a stale source: it has only an
admission-only revision, which no stage generates for, and its source is read
again on the scan that records it for dispatch.

Only a new eligible revision is checked. These are never held:

- an issue whose recorded content is unchanged (it is only observed again);
- a withdrawal (the issue was closed, or its label or authorization was
  removed), so withdrawing work still fences its lane at once;
- a new revision of an issue whose own lane is not terminal: it supersedes
  that lane, exactly as before, even when another issue's lane is active too
  (lanes started before the upgrade or with concurrent lanes on);
- issues of other repositories.

Issues are scanned in creation order, so when two issues become eligible
together the older one takes the lane.

## Admission before the lane

The lane is a dispatch-time gate: it protects the source a generation starts
from, not the admission decision. So a held issue is recorded once, in the
scan that holds it, as an admission-only revision (`admissionOnly` in the
signed snapshot, issue #1355), and handed to admission like any revision:

- admission evaluates it with every admission-time rule (the admission rules,
  readiness rules #1340 and scope fit #1338) and journals the feedback
  comment of a refusal in the same transaction, without waiting for the lane;
- planning records the decision but never plans an admission-only revision
  into work or dispatches it (`waitingForLane` in its result), and the
  execution evidence check refuses one;
- an admission-only revision never keeps the repository busy (it is excluded
  from the *Admission or planning pending* condition below).

On later scans the issue's content is unchanged, so the intake only renews
the hold. When admission refused the admission-only revision, the next scan
releases the hold (`intake released issue #N: admission refused it`) and the
issue is never recorded again for the same content, labels and authority: a
refused issue never takes or waits for the lane. An edit or a new
authorization is new content and is decided again.

When the lane ends, the intake records an accepted (or still undecided)
issue again, from the current `main`, as a dispatchable revision: only that
revision goes on to generation, after the repository readiness gate, which
stays a dispatch-time gate. Accepted issues therefore still take the lane one
at a time, in creation order. A readiness hold records the admission-only
revision the same way.

The flow console shows a lane hold whose held revision admission accepted
(matched by exact revision and generation, so an acceptance of the revision
before an edit never counts; issue #1384) as `intake · held` with the diagnostic `admitted-waiting-for-lane`
(attribute `decision=accepted`), and the delivery funnel counts such flows in
`waitingForLane` (in progress, never a stop).

## When a lane is terminal

Another issue's lane keeps the repository busy while any of these holds
(`store.RepositoryLaneBlocker`). Every condition but the quarantine ends
either on a terminal fact or after a time limit, so a signal the check misses
degrades to concurrent lanes (the behaviour before #1267), never to a
repository held forever. The quarantine is deliberately not time-bounded: it
ends when reconciliation resolves the effect or an operator withdraws the
issue (see below).

| Condition | Busy while | Bound |
| --- | --- | --- |
| **Admission or planning pending** | Its newest revision is eligible and not admission-only, under the current authority, under any intake configuration of the repository, and planning has not processed it. | Admission decided against it, or the signed hand-off to admission or from admission to planning is exhausted and its last attempt's lease has ended (the relay marks a hand-off exhausted when it reserves that attempt, before sending it), or `store.LanePlanningHorizon` (40 minutes: two hand-offs of `store.OutboxRetryHorizon`, 20 minutes each) passed since it was recorded. |
| **Work pending** | One of its live (`ready` or `running`) work items that has not merged has a request queued at any stage, or a claimed one, or an external review round of its pull request is still planned. | A queued request until it expires; a claimed generation until its command expires (plus the settle window); another claimed stage request until its lease lapsed `store.LaneMaxIdle` ago; an external review round until its deadline. |
| **Waiting for the next stage** | One of those work items has no generation yet, a captured candidate without a verification, a passed verification without a review, a passed review without a publication, a forwarded review or verification repair not derived yet, or a derived repair whose generation request does not exist yet. | `store.LaneMaxIdle` (30 minutes) after the lane's last activity. |
| **Awaiting the merge** | One of those work items has a published pull request the merge loop may still select: the work item is `running`, the generation ran under the current authority, its review passed with complete cleanup, the publication has no merge, no terminal merge stop and fewer than the allowed merge attempts, and the release manager has not recorded it [stranded](merge-controller.md#stranded-publications). | `store.LaneMergeWait` (4 hours) after the lane's last activity. An authority rotation, a recorded withdrawal, a terminal merge stop or a recorded stranding ends this condition at once; the lane's recent activity can still hold the repository for up to `store.LaneSettle` after it. |
| **Stopped recently** | One of those work items had any activity. | `store.LaneSettle` (5 minutes). |
| **Merged recently** | One of its work items merged. | `store.LaneSettle`. `main` has moved, but a scan that read `main` just before that merge must not record against it. |
| **Delivering** | A delivery run of the issue is queued or claimed (building, releasing, deploying or verifying production, including the soak). | `store.LaneDeliveryMax` (1 hour) after the run's last update. A run awaiting an approval never holds. |
| **Quarantined** | One of its work items that has not merged has an uncertain publication or merge effect (begun, neither acknowledged nor known unsent), whatever the work item's status. | Reconciliation resolves the effect, or the issue is withdrawn (its newest intake revision is ineligible). |

Activity is the latest of the work item's update, each generation's last
change, each request's creation, the lease of a verification, review,
publication or merge (renewed while the stage works), the publication and the
merge, and each repair hand-off or derivation. A generation's claim is not activity: it is sized to the whole
generation and outlives a stop.

`store.LaneMaxIdle` covers a whole signed hand-off (for example `execute-work`
while a worker restarts) and the merge loop's retry waits, so a slow hand-off
or a review that waits for capacity is not mistaken for a stop. A lane that
truly stopped (nothing pending, nothing waiting, no pull request awaiting the
merge) frees the repository after the shorter settle window.

So a lane is terminal when it merged and its delivery finished, stopped
working or awaits an approval; when it stopped, was refused or failed before
the merge and its settle window passed; when it was withdrawn or superseded
(its work item is `blocked` or `failed`) with no uncertain effect and no
working delivery; or when it stopped moving for longer than its bound.

### Why the merge-loop check is partial

The merge loop also requires the issue's current intake generation, the
current intake configuration, execution profile, review profile and
configuration, and verification recipe revision. The intake cannot read
those without the signed payloads, which it is not granted. The release
manager, which evaluates them, records each published pull request that
matches on everything but those (an upgrade changed the images, a profile or
the recipe while it was published) in `merge_strandings` (issue #1508), and
the intake reads only that record's publication, issue, generation and
state. The record removes only the awaiting-merge condition: a stranded
lane with recent activity still holds the repository for `store.LaneSettle`
like any stopped lane, and so does any other non-terminal condition (a
quarantine, a pending repair hand-off). Once the release manager supersedes
the pull request the issue is recorded again as a new generation, exactly
once, and only while all of these hold at the next scan: the superseded
publication's generation is still the issue's current one, the issue is
still eligible (open, labelled, unchanged), its work item still runs, and
none of its work merged. Otherwise nothing is delivered again: a withdrawn
or merged lane, a closed or relabelled issue, or a newer generation already
recorded ([stranded publications](merge-controller.md#stranded-publications)).
A pull request a person closed is still never selected again, and the intake
cannot tell it apart from one whose merge gate waits. While the gate waits (required checks, a required review,
an external review round) the merge loop keeps its state in memory and
writes nothing, so a short bound would free the repository while the pull
request may still merge, and the next issue would end `base-moved`: the
original bug. The awaiting-merge bound is therefore `store.LaneMergeWait`
(4 hours). The trade-off: a pull request a person closed holds the
repository for up to 4 hours. Release it sooner by withdrawing its
issue (see below).

### Why a delivery holds only while it works

Once the merge is recorded, `main` has moved, so holding the repository
during delivery does nothing for `base-moved`. A working delivery still holds
it, for two reasons: each issue keeps its own delivery visible in the flow
console and metrics, and the delivery controller's enqueue supersedes an
older run of the same module when a newer merge arrives, so the earlier
issue would otherwise not be delivered on its own. A run awaiting an approval
can wait up to 7 days for a person and holds nothing; a run that stopped
changing frees the repository after `store.LaneDeliveryMax`.

### Quarantine holds the repository

An uncertain publication or merge effect means the forge may hold a pull
request, or even a merge, that nobody has confirmed. Recording another issue
then could build it on a `main` that is about to move, or race the
reconciliation of that effect. The quarantine therefore holds the repository
until [publication reconciliation](publication-reconciliation.md) or
[merge reconciliation](merge-reconciliation.md) resolves the effect, or an
operator withdraws the quarantined issue (remove its trigger label, or close
it). Withdrawing is the operator's decision to accept the uncertain effect;
re-labeling does not release a quarantine. A quarantined delivery run does
not hold the repository: the merge already moved `main`, and the delivery
controller itself claims no further run of that module until the quarantine
is cleared ([delivery controller](delivery-controller.md)).

A second kind of intake hold, reason `repository-not-ready`, holds an
issue while the repository's base revision is not ready; it uses the same
`intake_lane_holds` row with a cause and base revision instead of a blocking
issue. See [repository readiness](repository-readiness.md).

## Observing a hold

- **Log.** The intake logs one line when a hold begins (a renewed hold is not
  logged again). It names issue numbers and the fixed reason only:

  ```text
  intake held issue #65: repository-busy (lane of issue #64 is not terminal)
  ```

  When the lane check cannot run (role provisioning has not granted the
  intake its lane columns since the upgrade, or the query failed or timed
  out), the issue is recorded as before and the intake logs a warning:
  `warning: intake repository lane check unavailable, one lane per repository not enforced; recorded N issue transitions without it`.
- **Flow console.** An active hold is an `intake` event of kind `waiting`,
  step `held`, diagnostic `repository-busy`, dated at the hold's latest
  renewal, with `waitedMs` (how long it has waited until then; the hold began
  `waitedMs` before the event's time). Dating it at the renewal keeps a hold
  longer than the console window on screen while it is active. The console
  revises the event in place on each poll, and a released hold becomes the
  same event of kind `completed`, dated at its release
  ([flow console](flow-console.md)).
- **Metrics.** `ai_sdlc_intake_held{reason="repository-busy"}` is the number
  of issues held after the intake's latest complete scan, and
  `ai_sdlc_intake_lane_check_unavailable_total` counts revisions recorded
  without the check ([metrics](metrics.md#intake-holds)). Alert on any
  increase of the counter: one lane per repository is silently off while it
  grows. When a complete scan cannot release the holds it no longer renews,
  the intake logs
  `warning: intake could not release repository lane holds it no longer renews; the next complete scan retries`,
  counts it in `ai_sdlc_intake_hold_release_failures_total` and leaves the
  gauge at its previous value. When the same scan also renewed or began a
  hold, the scan is incomplete instead: the intake logs
  `intake scan incomplete at lane-holds; cursor retained`, backs off, and
  neither the warning nor the counter is emitted
  ([intake backoff](intake-backoff.md)).
- **Database.** `intake_lane_holds` (migration 0072) keeps one row per held
  issue: the blocking issue, when the hold began, when the intake last renewed
  it and when it released it. A hold that a complete scan does not renew (the
  issue was closed, unlabeled or edited back to its recorded content) is
  released at the end of that scan.

## Releasing a repository by hand

Every condition but a quarantine ends on its own, at the latest after its
bound (up to 4 hours for a pull request awaiting the merge). To release a
repository sooner, withdraw the blocking issue (remove its trigger label, or
close it): intake records the withdrawal, planning blocks its work item, and
the next scan records the held issue. This is the only way to release a
quarantine before reconciliation resolves it. Re-labeling the blocking issue
does not release the repository: intake records a new eligible revision of
it, which keeps the repository busy while it waits for planning and can
start a new lane of that issue.

A delivery is the exception. While the blocking issue has a delivery run
that is queued or claimed, neither withdrawing nor re-labeling it releases
the repository: the delivery check does not depend on the issue's labels,
because the merge already happened and the run delivers it. That run must
finish (delivered, stopped or awaiting an approval) or stop changing for
`store.LaneDeliveryMax` (1 hour since its last update).

## Turning it off

One lane per repository is on by default. Setting the intake's environment
variable `AI_SDLC_INTAKE_CONCURRENT_LANES=true` records every eligible issue at
once, as before #1267; the intake logs
`intake records concurrent lanes: one lane per repository is off` at start.
Each complete scan then releases any hold left from before, and the gauge
reads 0.
Concurrent lanes of one repository then stop with `base-moved` or at the merge
gate once another lane merges, and need an operator re-label.

## Upgrade

Migration 0072 creates `intake_lane_holds` empty and adds SELECT-only policies
that admit the intake role to the later stages' rows, including external
review rounds and repair hand-offs and derivations. It also adds
`public.intake_plan_admission_exhausted(event)`, a `SECURITY DEFINER` helper
that tells the intake only whether the admission controller's
`plan-admission` hand-off of one event is exhausted; the intake reads no row
of another producer's outbox. Role provisioning revokes the helper from
every role and grants `EXECUTE` to the intake only. Role
provisioning grants the intake only the state, lineage and time columns the
check reads, plus a generation's authority revision (the public digest of the
signed policy it ran under): no payload, receipt, proof, content digest or
token column of a stage. Until role provisioning runs again, the check cannot
read those columns and the intake records issues as before, logging the
warning above and counting it. The configuration upgrade fence admits a
source without 0072 (`store.IntakeLaneMigrations`): a hold is not work, and
the next scan after the upgrade decides again.

## Residual risks

- A hand-off gap longer than its bound (a controller down for more than
  `store.LaneMaxIdle`, planning slower than `store.LanePlanningHorizon`, a
  delivery that does not update for `store.LaneDeliveryMax`) frees the
  repository: the next issue then runs concurrently, as before #1267.
- A stage that failed and hands over to a repair (a new generation derived
  from a review or verification verdict) counts as waiting once its repair
  hand-off is recorded; if recording the hand-off itself takes longer than the
  settle window after the verdict, the next issue runs concurrently.
- A pull request the merge loop will never select again for a reason other
  than a stranding (a person closed it) holds the repository for up to
  `store.LaneMergeWait` (4 hours); a stranding stops counting as awaiting
  the merge once the release manager records it (its next merge poll), but
  the lane may still hold the repository for `store.LaneSettle` after recent
  activity or for another non-terminal condition; a merge gate that waits longer
  than that frees the repository and the next issue may end `base-moved`. A
  lane that stopped holds it for up to `store.LaneSettle`.
- A quarantine holds, with no time bound, until it is resolved or the issue
  is withdrawn.
- A merge holds the repository for `store.LaneSettle` and a working delivery
  run for `store.LaneDeliveryMax`, but nothing counts a merge whose delivery
  run the delivery controller has not recorded yet. If that controller is
  away longer than the settle window, the next issue may be recorded, merge,
  and have its delivery run supersede the earlier issue's for the same module.
  This does not risk `base-moved` (the next issue's source is read after the
  earlier merge moved `main`), and the newer run delivers both changes; only
  the earlier issue's own delivery run is lost from view.
- The check fails open when it cannot run; watch
  `ai_sdlc_intake_lane_check_unavailable_total`.
