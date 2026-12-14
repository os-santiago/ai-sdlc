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
(`store.RepositoryLaneBlocker`):

- **Admission or planning pending.** Its newest revision is eligible under the
  current authority and configuration and planning has not processed it yet,
  unless admission already decided against it or the signed delivery to
  admission is exhausted.
- **Work pending.** One of its live (`ready` or `running`) work items that has
  not merged has a pending request at any stage: generation, verification,
  review, publication or merge, queued and unexpired or claimed (including a
  lapsed claim waiting for recovery).
- **Awaiting the merge.** One of those work items has a published pull request
  the merge loop may still merge under the current authority (no merge yet,
  no terminal merge stop, fewer than the allowed merge attempts).
- **Recent activity.** One of those work items changed within the last
  5 minutes (`store.LaneSettle`). Stages hand work to each other through
  separate controllers, so between one stage's verdict and the next stage's
  request nothing is pending for a moment; the settle window covers it. A
  lane that stopped therefore frees the repository about 5 minutes after its
  last activity.
- **Merged recently.** One of its work items merged within the settle window.
  `main` has moved, but a scan that read `main` just before that merge must
  not record against it.
- **Delivering.** A delivery run of the issue has not finished (building,
  releasing, deploying, verifying production or awaiting an approval).
- **Quarantined.** One of its work items that has not merged has an uncertain
  publication or merge effect (begun, neither acknowledged nor known unsent),
  whatever the work item's status.

So a lane is terminal when it merged and its delivery finished (delivered or
stopped), or when it stopped, was refused or failed before the merge and its
settle window passed, or when it was withdrawn or superseded (its work item
is `blocked` or `failed`) with no uncertain effect and no running delivery.

### Quarantine holds the repository

An uncertain publication or merge effect means the forge may hold a pull
request, or even a merge, that nobody has confirmed. Recording another issue
then could build it on a `main` that is about to move, or race the
reconciliation of that effect. The quarantine therefore holds the repository
until [publication reconciliation](publication-reconciliation.md) or
[merge reconciliation](merge-reconciliation.md) resolves the effect, or an
operator withdraws the quarantined issue (see below). A quarantined delivery
run does not hold the repository: the merge already moved `main`, and the
delivery controller itself claims no further run of that module until the
quarantine is cleared
([delivery controller](delivery-controller.md)).

## Observing a hold

- **Log.** The intake logs one line when a hold begins (a renewed hold is not
  logged again). It names issue numbers and the fixed reason only:

  ```text
  intake held issue #65: repository-busy (lane of issue #64 is not terminal)
  ```

  When the lane check cannot run, for example because role provisioning has
  not granted the intake its lane columns since the upgrade, the issue is
  recorded as before and the intake logs
  `intake repository lane check unavailable; recorded N issue transitions without it`.
- **Flow console.** An active hold is an `intake` event of kind `waiting`,
  step `held`, diagnostic `repository-busy`, at the time the hold began, with
  `waitedMs` (how long it has waited until the latest scan). Once the issue is
  recorded its normal intake event follows and the hold no longer shows
  ([flow console](flow-console.md)).
- **Metric.** `ai_sdlc_intake_held{reason="repository-busy"}` is the number of
  issues held after the intake's latest complete scan
  ([metrics](metrics.md#intake-holds)).
- **Database.** `intake_lane_holds` (migration 0072) keeps one row per held
  issue: the blocking issue, when the hold began, when the intake last renewed
  it and when it released it. A hold that a complete scan does not renew (the
  issue was closed, unlabeled or edited back to its recorded content) is
  released at the end of that scan.

## Releasing a repository by hand

A lane that can never end on its own holds the repository until an operator
acts, as a quarantine does: for example a published pull request that a
person closed, or a quarantine that reconciliation cannot resolve. Withdraw the
blocking issue (remove its trigger label, or close it): intake records the
withdrawal, planning blocks its work item, and the next scan records the held
issue. Re-labeling the blocking issue also works: its new revision supersedes
its own lane.

## Turning it off

One lane per repository is on by default. Setting the intake's environment
variable `AI_SDLC_INTAKE_CONCURRENT_LANES=true` records every eligible issue at
once, as before #1267; the intake logs
`intake records concurrent lanes: one lane per repository is off` at start.
Concurrent lanes of one repository then stop with `base-moved` or at the merge
gate once another lane merges, and need an operator re-label.

## Upgrade

Migration 0072 creates `intake_lane_holds` empty and adds SELECT-only policies
that admit the intake role to the later stages' rows. Role provisioning grants
the intake only the state, lineage and time columns the check reads: no
payload, receipt, proof, digest or token column. Until role provisioning runs
again, the check cannot read those columns and the intake records issues as
before, logging that the check was unavailable. The configuration upgrade
fence admits a source without 0072 (`store.IntakeLaneMigrations`): a hold is
not work, and the next scan after the upgrade decides again.
