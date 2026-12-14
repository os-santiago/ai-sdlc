# One lane per repository

The intake runs one lane per repository at a time. When a second issue of a
repository becomes eligible while another issue's lane is not terminal, the
intake holds the second issue instead of recording it. Once the earlier lane
ends, a later scan reads the issue and `main` again and records it, with no
operator action (issue
[#1267](https://github.com/os-santiago/ai-sdlc/issues/1267)).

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
issue is never admitted against a stale source: it has no intake revision,
no stage can act on it, and its source is read again on the scan that records
it.

Only a new eligible revision is checked. These are never held:

- an issue whose recorded content is unchanged (it is only observed again);
- a withdrawal (the issue was closed, or its label or authorization was
  removed), so withdrawing work still fences its lane at once;
- a new revision of the issue whose own lane is running: it supersedes that
  lane, exactly as before;
- issues of other repositories.

Issues are scanned in creation order, so when two issues become eligible
together the older one takes the lane.

## When a lane is terminal

Another issue's lane keeps the repository busy while any of these holds
(`store.RepositoryLaneBlocker`). Every condition ends either on a terminal
fact or after a time limit, so a signal the check misses degrades to
concurrent lanes (the behaviour before #1267), never to a repository held
forever:

| Condition | Busy while | Bound |
| --- | --- | --- |
| **Admission or planning pending** | Its newest revision is eligible under the current authority, under any intake configuration of the repository, and planning has not processed it. | Admission decided against it, or the signed hand-off to admission or from admission to planning is exhausted, or `store.LanePlanningHorizon` (40 minutes: two hand-offs of `store.OutboxRetryHorizon`, 20 minutes each) passed since it was recorded. |
| **Work pending** | One of its live (`ready` or `running`) work items that has not merged has a request queued at any stage, or a claimed one. | A queued request until it expires; a claimed generation until its command expires (plus the settle window); another claimed stage request until its lease lapsed `store.LaneMaxIdle` ago. |
| **Waiting for the next stage** | One of those work items has no generation yet, a captured candidate without a verification, a passed verification without a review, or a passed review without a publication. | `store.LaneMaxIdle` (30 minutes) after the lane's last activity. |
| **Awaiting the merge** | One of those work items has a published pull request the merge loop may still select: the work item is `running`, the generation ran under the current authority, its review passed with complete cleanup, and the publication has no merge, no terminal merge stop and fewer than the allowed merge attempts. | `store.LaneMaxIdle` after the lane's last activity. |
| **Stopped recently** | One of those work items had any activity. | `store.LaneSettle` (5 minutes). |
| **Merged recently** | One of its work items merged. | `store.LaneSettle`. `main` has moved, but a scan that read `main` just before that merge must not record against it. |
| **Delivering** | A delivery run of the issue is queued or claimed (building, releasing, deploying or verifying production, including the soak). | `store.LaneDeliveryMax` (1 hour) after the run's last update. A run awaiting an approval never holds. |
| **Quarantined** | One of its work items that has not merged has an uncertain publication or merge effect (begun, neither acknowledged nor known unsent), whatever the work item's status. | Reconciliation resolves the effect, or the issue is withdrawn (its newest intake revision is ineligible). |

Activity is the latest of the work item's update, each generation's last
change, each request's creation, the lease of a verification, review,
publication or merge (renewed while the stage works), the publication and the
merge. A generation's claim is not activity: it is sized to the whole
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
those without the signed payloads, which it is not granted. A pull request
that matches only on what the intake can read (for example after an upgrade
changed the recipe while it was published, or after a person closed it) is
never selected again; it holds the repository for at most `store.LaneMaxIdle`.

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
  step `held`, diagnostic `repository-busy`, at the time the hold began, with
  `waitedMs` (how long it has waited until the latest scan). Once the issue is
  recorded its normal intake event follows and the hold no longer shows
  ([flow console](flow-console.md)).
- **Metrics.** `ai_sdlc_intake_held{reason="repository-busy"}` is the number
  of issues held after the intake's latest complete scan, and
  `ai_sdlc_intake_lane_check_unavailable_total` counts revisions recorded
  without the check ([metrics](metrics.md#intake-holds)). Alert on any
  increase of the counter: one lane per repository is silently off while it
  grows.
- **Database.** `intake_lane_holds` (migration 0072) keeps one row per held
  issue: the blocking issue, when the hold began, when the intake last renewed
  it and when it released it. A hold that a complete scan does not renew (the
  issue was closed, unlabeled or edited back to its recorded content) is
  released at the end of that scan.

## Releasing a repository by hand

Every condition ends on its own, at the latest after its bound. To release a
repository sooner, withdraw the blocking issue (remove its trigger label, or
close it): intake records the withdrawal, planning blocks its work item, and
the next scan records the held issue. This is the only way to release a
quarantine before reconciliation resolves it. Re-labeling the blocking issue
also works for the other conditions: its new revision supersedes its own
lane.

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
that admit the intake role to the later stages' rows, and to the admission
controller's `plan-admission` outbox rows (the admission decision over the
intake's own snapshot; every producer already reads the outbox table). Role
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
  from a review or verification verdict) shows nothing pending or waiting
  until the repair's request exists; a repair that takes longer than the
  settle window to begin runs concurrently with the next issue.
- A pull request the merge loop will never select again holds the repository
  for up to `store.LaneMaxIdle`; a lane that stopped, for up to
  `store.LaneSettle`.
- A quarantine holds until it is resolved or the issue is withdrawn.
- The check fails open when it cannot run; watch
  `ai_sdlc_intake_lane_check_unavailable_total`.
