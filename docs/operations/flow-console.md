# Flow console

The flow console is a read-only web page that shows the autonomous flow as a
live timeline. It is meant for administrators who need to see how the flow
behaves: which stages ran, which stopped and why, where work waits, how long
each stage and model call takes, and what is blocked or quarantined.

It is read-only: it writes nothing, sends nothing to any component and grants
no workflow authority. It is off by default.

![Flow console with the evaluation-battery fixture](flow-console.png)

The [factory view](#factory-view) shows the same events as a factory: yield,
failures by origin and cause, stations, bottleneck, delivered lots and
incidents.

In Spanish, with the detail panel: [flow-console-es.png](flow-console-es.png); light theme at 1280×800: [English](flow-console-1280.png), [Spanish](flow-console-es-1280.png).

## What it shows

- **One swimlane per issue.** Each lane holds that issue's stage bars in flow
  order: intake → admission → planning → generation (execution, with its
  model calls) → verification → review → publication → merge. A retried
  attempt continues on the same lane. Only lanes with activity in the visible
  time window are listed, most recent activity first, or *problems first*
  (blocked, then failed, then in flight, then delivered).
- **A label column with a summary line**: issue, attempt count and status
  (the repository is named once next to the title when every lane shares it,
  and per lane, truncated with the full name on hover, when they do not), and under it where the work is
  now (`verifying · 3 min`, `queued for review · 40 s`) or why it ended. The
  final stop of a failed or blocked lane always shows its stage and
  diagnostic there (`generate · worker-exit-22`) and next to its last bar.
- **Stage and outcome are encoded separately.** The stage is the bar's hue,
  one fixed hue per stage (generate blue, verify orange, review green, publish
  amber, merge magenta; intake, admission and planning grey), with its name
  inside the bar when it fits and its initial (G, V, R, P, M) otherwise. The
  work-now strip above the timeline is also the stage colour key. The outcome is the bar's form: solid
  with ✓ for completed, striped with an open end for running, a dashed outline
  for waiting (and a dashed lead-in for the queue time before a claim), a hatch
  for blocked or quarantined, and an end badge for failed (✕), stopped safely
  (■), blocked (⏸) and quarantined (⛔). A run too short to see at the
  current zoom (often publish and merge) keeps its true width (at least 2 px)
  and gets a small chip with its initial above it; neighbouring chips line up
  to the right with a hairline to their run, so the time axis is never
  stretched. A dashed rule labelled `#2`, `#3`, ... marks where a later attempt
  begins inside a lane.
- **What is wrong now**: a box above the timeline, shown only when there is
  something to show, lists current problems newest first: blocked or
  quarantined work items with their reason, diagnostic and age; lanes in a
  stage (or its queue) longer than that stage's p90 over the visible window
  (`#226 generating 10 min · p90 6 min`, only once three runs of that stage
  are visible); and degradation bursts. Click a work item to open it, or a
  burst to zoom to it. Four items show by default; *show all* expands.
- **Agent and automation**: a strip under the tiles splits the flow's work
  into *generative* steps (the AI agent: model calls of generation and
  review, and the captured model output) and *automated* steps (pre-built,
  deterministic automation: intake, admission, planning, pods, verification
  runs, Tekton tool and CI runs, publication, external review rounds and
  replies, merge, cleanup), so the agent's share is visible at a glance:
  `47% of working time generative`, then `72 model calls, 29 min 23 s · 118
  automated steps, 33 min 29 s incl. 9 Tekton builds`, and a two-part bar
  (solid for generative, hatched for automated) with the same sentence as
  its text alternative. The detail panel shows the same line and bar for one
  work item. The server computes the split over its retained history and
  serves it at `/api/work`; it measures time on intervals and never sums
  event durations:
  - A stage works from its first working event (its claim, or the start of
    a progressed or terminal event's duration) to its last working event.
    Queue waits, blocks, quarantines, lapsed leases, degradations and a stage
    still waiting for a person after its last working event are not working
    time. Overlapping stages count once. Intake, admission and planning
    count as steps without time (an admission row's age spans every revision
    of the issue). An external review round's life (planned to pushed or
    expired) is not working time: its child attempt's stages count as
    themselves, and only the round's own steps (child derivation, each
    reply's forge call, each resolution) count. A failed or stopped
    publication or merge ends at its verdict: an effect that reconciliation
    resolved after the claim settled (often hours later, once the
    quarantine was resolved) counts as a step, but its span is cut at the
    verdict. A retry of that stage in the same attempt (a merge retried
    after its effect was sealed not sent) counts from its own claim, so the
    wait between the refusal and the retry is not working time. The verdict
    itself is placed at the last live effect, before any such
    reconciliation.
  - Generative time is the union of the model call intervals
    `[time − latencyMs, time]`. A generator call's latency runs from the
    previous hand-off (the first call from the model allocation, recorded
    once the source is ready), so it also holds the executor's local work
    and proxy queueing between calls, and any Tekton tool run of the same
    attempt. Only the overlap of each tool run with each call is removed: a
    run after the last call (for example when the agent exited) removes
    nothing. Reviewer call latency is exact. The generative share is
    therefore an upper bound for generator work. Refusals bias it the same
    way: verification and review record no finish time, so a refusal or
    stop without a stop record ends at its last effect acknowledgement or
    model call, before its pods finished (in a live journal a verification's
    tests ran for about a minute after it). That automated time is missing,
    and the generative share of refusal-heavy flows reads higher.
    Verification refusals and stops recorded since migration 0050 end at
    their stop time and are not affected; review refusals, verification
    expiries and refusals recorded before 0050 are.
  - Automated time is working time minus generative time.
  - The captured candidate is a generative event, but its duration (claim to
    capture) spans automated work. It only bounds the stage and is never
    counted as generative time. Do not sum the durations of generative
    events to compute the split.
  - Steps count finished events (`progressed`, `completed`, `failed`,
    `stopped-safely`).
  [flow-console-work.png](flow-console-work.png) shows it on events derived
  from a read-only export of a live evaluation journal (public fork
  `os-santiago/quarkus-super-heroes`, 2026-11-30: 9 Tekton tool runs, one
  expired external review round), with issue #2's panel open;
  [flow-console-work-es.png](flow-console-work-es.png) shows the same data in
  Spanish with the *Generative* filter and the live events.
- **Work filter**: *All work*, *Automated* (⚙) or *Generative* (✦) next to
  the status filter, or `?work=automated|generative` in a link. It filters
  the detail panel's events and the live events; on the timeline,
  *Generative* dims the stages without model work and *Automated* hides the
  model-call ticks. Every row in the detail panel and the live events starts
  with the ✦ or ⚙ glyph, named for screen readers and on hover.
- **The blocked tile names what blocks**, for example `1 publication
  quarantined · 1 needs clarification · 1 lease lapsed`.
- **Work now**: a strip above the timeline counts the work items currently
  queued, generating, verifying, reviewing, publishing, repairing an external
  review, merging and blocked or quarantined. Click a cell to show only those lanes; click it again to
  clear the filter.
- **Trends**: sparklines in the tiles over the visible window (24 buckets):
  model call latency p50 and p90, stops and refusals per hour, and
  deliveries (merges) per hour; hover a bucket for its values, or open
  *Trend values (table)* under the tiles for the same buckets as a table.
- **Degradation periods**: a red band across the lanes wherever stops,
  degradations, retries, blocks or quarantines cluster within about 15
  minutes: at least three of them, and at least twice the visible window's
  own average for 15 minutes, so a busy day is not shaded everywhere. The
  count is shown above the axis. No band does not mean no problems: the
  markers and the failed and blocked lanes still show every one.
- **Live events**: the *Live events* button opens a side panel with the
  newest activity across all work items, filterable by text and by kind
  (problems only, or stage starts and ends). By default the model calls and
  effect steps of one stage of one attempt fold into one updating row
  (`#213 generate · 14 model calls · p50 20 s · last 01:16:54`); stage
  transitions, waits, retries, stops, failures, quarantine and degradation
  keep their own rows, problems highlighted. *every model call* shows each
  event on its own row (newest 300). It refreshes on its own while *Follow now* is on;
  otherwise it offers the count of new events and keeps your position. Click
  or press Enter on an event to open its work item.
- **Markers on their own row** above the bars for retries, stale waits,
  degradations (a failed or uncertain model call, a cleanup retry), blocks and
  quarantine. Markers closer than about 15 px merge into one badge with a
  count; its tooltip lists each of them.
- **Model calls** (generative) as ticks along the bottom edge of the
  generation and review bars, and **Tekton tool runs** (automated, a
  `maven-build-test` run the generator asked for) as short spans along the
  top edge of the generation bar, from the run's start to its end.
- **External review rounds** as their own stage (cyan, initial E) on the
  lane of the published candidate they repair: from the round's planning to
  its push (completed), expiry or stop (stopped safely), or blocked once its
  deadline passed. The child generation, its verification, review and
  republication appear as the next attempt's bars; replies and resolutions
  are steps of the round.
- **Issue closed after merge**: after each merge, up to the first accepted
  admission or new work item, the server-labelled `issue-closed` and
  `after-issue-closed` admission steps and the intake revisions leading to
  them fold into one small neutral flag just after that merge (legend:
  *Issue closed after merge*). Its tooltip lists each of those events, and
  the detail panel keeps them in order. They are not counted as failures or
  stops in the tiles, the stops-and-refusals trend, the degradation bands,
  *What is wrong now* or the problem rows and filter of the live events
  panel, so a delivered lane never reads as failed. Any other refusal or
  block after a merge (a reopened issue) stays a visible problem, and the
  lane's status comes from the work after its most recent merge: a reopened
  issue that is refused shows as failed, one that is blocked as blocked.
- **Rejection after the work stopped**: when an issue's work was refused or
  stopped (for example verification `comparison-failed`) and admission then
  rejects later revisions for ineligibility (the trigger label was removed,
  or the issue was closed), the server labels each of those rejections step
  `after-work-stopped`. A rejection at risk `critical` (destructive or
  secret-disclosing work) is never relabelled. Each labelled rejection
  keeps its admission bar and its place in the detail panel, but it is never
  the lane's final stage and is not counted as a failure, stop or problem, so
  the lane's summary names the stage and reason that ended the work
  (`verify · comparison-failed`), not `admission · rejected`.
- **Hover** on a bar or marker for its outcome, diagnostic, wait, start, end,
  duration, model call count and latency (median and maximum), and bounded
  attributes such as the lifecycle phase or exit code.
- **Zoom and scroll**: the 1 h, 6 h, 24 h and Fit buttons, Ctrl or ⌘ with the
  mouse wheel to zoom around the pointer, and drag (or a horizontal wheel) to
  pan. *Follow now* keeps the dashed "now" line in view as events arrive.
  Times are in the browser's local time zone, named above the label column;
  axis ticks, bars and panel times show UTC on hover.
- **Filters** by lane status (in flight, delivered, failed, blocked), by
  component (lanes that component touched; its bars stay at full opacity),
  and by issue number or repository.
- **Detail panel**: click a lane for its ordered events, grouped by attempt,
  with consecutive model calls folded into one row.
- **Summary tiles**: work in flight (running and waiting stages), delivered
  (first attempt or after a retry), failed, blocked or quarantined (with
  quarantine and stale-wait counts), median time from intake to merge, and the
  model call latency median and 90th percentile.
- **Text legend** for every colour, texture and marker.
- **Language**: English and Spanish (*ES*/*EN* button), remembered in the
  browser and defaulting to its language; `?lang=es` or `?lang=en` selects
  one in a link. Every UI string is in `internal/flowconsole/ui/i18n.js`.
  Contract values (event kinds, diagnostics, steps, components) are shown
  as they are; their human labels (kinds, outcomes, stages) are translated.
- **Issue links**: issue numbers in the lanes and the detail panel title
  link to `https://github.com/<repository>/issues/<n>`, built only from a
  repository matching the contract's pattern and the integer issue number,
  opened with `rel="noopener noreferrer"`. Clicking the number opens the
  issue; clicking the rest of the row opens the details.
- **Light theme and printing**: the ☀/☾ button switches between the dark
  and a light theme (remembered; the default follows the operating system,
  `?theme=light` in a link). Both keep text at WCAG AA. Printing (or saving
  as PDF) uses the light colours, hides the controls and panels, and draws
  every lane, not only those scrolled into view.
- **Time per stage**: the detail panel shows the latest attempt as one bar,
  each stage's queue wait (hatched) and run (solid) in order and to scale,
  with the longest part named, for example `Longest: generate 6 min 43 s
  (51% of 13 min 17 s)`.
- **Contrast**: all text meets WCAG AA (4.5:1) against every surface it sits
  on; the muted grey (`#9c9b93`) measures 6.2:1 on the panels and 4.9:1 on the
  hovered or pressed controls.
- **Keyboard**: the lane list is one tab stop; the arrow keys, Page Up/Down,
  Home and End move between lanes (scrolling as needed) and Enter or Space
  opens the details. Live updates keep the focused lane or event focused. In the detail panel and the live-events list the arrow
  keys move between events; Escape closes the panel. Every control shows a
  focus ring.
- **Reduce motion**: the button stops the running-bar animation. It follows
  the operating system's reduced-motion setting until you choose, and the
  choice is remembered in the browser.
- **Source state**: the badge at the top right shows whether the stream is
  live, when the journal was last read, and whether the journal is unavailable
  (the page then keeps the last known events). Until the console first
  reaches the journal database after starting, it says the journal is not
  reachable yet and that it is waiting for the database.

The view is shareable: `?range=<hours>`, `?status=inflight|delivered|failed|blocked`,
`?issue=<text>`, `?sort=problems`, `?lang=es|en`, `?theme=light|dark`, `?now=queued|execution|verification|review|publication|external-review|merge|blocked`, `?work=automated|generative`, `?feed=1` and `?open=<owner>/<repository>%23<issue>` set the initial
window, filters and detail panel.

## Factory view

The **Factory** button in the header (or `?view=factory` in a link) shows
the flow as a factory, the way a production line is monitored: how many work
items come out delivered, why the others stopped and where, the stations
and their queues, the bottleneck, the delivered lots and the incidents. It
presents AI-SDLC as an autonomous trusted development factory, but every
figure is derived on the server from the same retained events as the
timeline and served at `/api/factory` (`ai-sdlc.flow-factory/v1`). Nothing
is estimated or sampled, and no new data is read: the view adds no journal
column, role, grant or policy.

![Factory view on the synthetic load fixture](flow-console-factory.png)

In Spanish: [flow-console-factory-es.png](flow-console-factory-es.png);
light theme at 1280 px: [English](flow-console-factory-1280.png),
[Spanish](flow-console-factory-es-1280.png). The screenshots use
`-fixture-synthetic 160` (generated events, not a real journal).

The page states the window and every definition below (tile and column
tooltips and the *Definitions* panel).

### Definitions

- **Window.** The figures cover the events the console retains: in journal
  mode, the work started within the journal window (`-window`, default 24 h)
  as read at the source's last observation. The page shows the first and
  newest event time, the event count, the journal window and the read time.
  A flow that started before the window is only partly visible, so its lead
  time is shorter than the real one.
- **Flow.** One work item: a `repository#issue` lane across its work items,
  attempts and repair children (verification, review and external review
  repair).
- **Outcome.** Exactly one per flow:
  - **delivered**: its merge verdict completed (a reopened issue whose work
    started again is in progress again until its next merge). *Delivered*
    means merged: it does not say the change reached production. With the
    outer loop, the flow's `production` state says that (below);
  - **failed**: its newest stop (a `failed` or `stopped-safely` event) is not
    followed by more work (a queued, claimed or retried stage, an accepted
    admission, a planned work item, a forwarded repair or an external
    review round or child) and no other work item of the flow is still
    running. A newer work item of the flow (a new revision admitted again)
    replaces the older ones from its first start (its planning event or a
    queued, claimed or retried stage): an older work item no longer counts
    as running even if its stop never arrives, and its late stop or
    quarantine, for example an authority revocation, interrupts the flow but
    does not end it. A work item whose first retained event is a stop or a
    quarantine (its start was evicted from the history) never replaces
    another, and while another work item was seen starting its stop only
    interrupts the flow. An admission decision that waits for the issue's
    author to edit it (`needs-clarification` or `requires-decomposition`,
    the readiness and scope-fit refusals included; issue #1356) is such a
    stop although its event is `blocked`: the admission controller posts
    its feedback comment and starts nothing until a new revision arrives.
    It ends the flow only when no work of the flow is running (otherwise
    it blocks the flow, as before), the flow was not delivered (a merged
    issue's later revision changes nothing) and no work stop (generation or
    later) already ended the cycle: like a rejection after stopped work
    (`after-work-stopped`), it never replaces that late stop, which keeps
    its class, cause and cost, so an edit after a late refusal never turns
    it into an early one, whatever blocked decisions follow. A new revision that admission
    accepts resumes the flow, like any accepted admission; a newer
    revision's other blocked decision (`needs-human`) replaces the author
    stop (only an author stop, never a work stop), and the flow is blocked
    in progress on it. These stops are terminal, so they also lower the
    factory's `successRate` and `firstPassYield`, which share the
    `terminal` denominator;
  - **in progress**: anything else, with its current station and state
    (`queued`, `working` or `blocked`, the latter for a lapsed lease, a
    passed deadline, a person the installation names needed at admission
    (`needs-human`: an authorized actor or a security review), an admission
    awaiting the author while work still runs, or a work item planned with
    `status=blocked` until its work is queued). In-progress flows are
    never counted as failures; blocked ones are also counted apart
    (`yield.blocked`).

  Admission labels after the work ended (`issue-closed`,
  `after-issue-closed`, `after-work-stopped`) neither decide nor resume a
  flow.
- **Category and cause.** A failed flow's category is its origin station and
  the kind of its deciding event: `<station>-refused` (a verdict against the
  work, kind `failed`) or `<station>-stopped` (`stopped-safely`), for
  example `verification-refused`, `review-refused` (shown as *Review
  requested changes*), `repair-stopped`, `external-review-stopped`,
  `admission-refused`, `generation-stopped`, `publication-refused` or
  `merge-stopped`. An admission decision awaiting the author reads
  `admission-refused` with the decision as its cause (`needs-clarification`
  or `requires-decomposition`), its progress bar stops at *Admitted* with
  that cause, and it counts as a refusal of the admission station
  (`stations[].refused`). The derived event is unchanged (kind `blocked`,
  diagnostic and attribute `decision` the decision); only the factory reads
  it as a stop. The console reads the decision only, not the reason codes
  the feedback comment names (for example `criteria-not-observable` or
  `needs-split`). A verification refused with decision `already-satisfied`
  (the candidate only added tests that already pass on the base code, issue
  #1100) is the one decision refusal shown as stopped: its verdict is
  `stopped-safely`, so the flow reads `verification-stopped` with cause
  `already-satisfied`, and it raises no andon incident. Since issue #1337
  the verifier records that decision only on the independent reviewer's
  explicit confirmation (issue #1102), which needs verification repair to
  be enabled; any other answer, or no reviewer, records the
  `no-failing-test` refusal instead: the flow reads `verification-refused`
  with cause `no-failing-test`, unresolved. Stops recorded before the
  verifier's `decide/v12` rules carried no confirmation: an
  `already-satisfied` stop from that time, confirmed or not, still reads
  as resolved in any window that contains it, because the record does not
  say which ones were confirmed. An infrastructure stop (uncertain, decision
  `candidate-dependencies-unavailable`, migration 0069, issue #1092) reads
  `verification-stopped` with that cause instead of `uncertain`; like every
  uncertain stop it raises the andon, since an operator must complete the
  dependency overlay before a retry. A run the runner observed being killed
  (decision `verification-timeout` or `verification-out-of-memory`,
  migration 0074, issue #1303) reads the same way, with that cause: the
  operator raises `timeoutSeconds` or `verification.memory`, or retries once
  the cluster's load eases, and no repair is spent on it. Runs the
  verification command's window ended (decision `verification-window`,
  migration 0108, issue #1852) read the same way, with that cause. An initial
  generation whose generator finished without proposing a change (SCC exit
  10, issue #1327) reads `generation-stopped` with cause
  `generation-no-change` instead of `worker-exit-10`
  ([no-change exit 10](executor-failure-diagnostics.md#no-change-exit-10)); a
  verification repair that did reads `repair-no-change`. A generation the
  controller stopped after a model call failed
  ([model-failure exit 27](executor-failure-diagnostics.md#model-failure-exit-27))
  reads the model call stop recorded with it (migration 0091, issue #1634)
  instead of `worker-exit-27`: `model-provider-rate-limited` when the model
  provider kept answering HTTP 429 past the gateway's retry window,
  `model-provider`, `model-provider-request-too-large`, `model-gateway` (a
  call the model gateway refused before forwarding it, or never received;
  migration 0096, issue #1747), `model-answer-truncated` (a model answer was cut
  at the answer token limit and no truncated turn was available: the
  generation's were spent, or their count could not be read; migration 0107,
  issue #1846) or `model-deadline`;
  an observation without one (an older worker, or a role provisioned before
  the column grant) keeps `worker-exit-27`. When the stop
  recorded its operator-only [no-change diagnostic](executor-failure-diagnostics.md#no-change-diagnostic)
  (migration 0076, issue #1331), the flow carries `noChange` (`cause`, one of
  `step-or-call-budget-exhausted`, `baseline-tests-pass`, `writes-refused-by-policy-or-scope`,
  `no-repository-reads`, `model-gave-up` or `other`; `counts`; and a one-line
  `summary`), and its generating milestone's `trace` reads
  `no change, <summary>`. The failure group stays
  `generation-stopped`/`generation-no-change`: the cause does not split it.
  A flow refused at review (`review-refused`) whose review recorded
  [enumerated findings](independent-review-controller.md#enumerated-findings)
  (migration 0086, issue #1504) carries `reviewFindings`: `criteria`, the
  failed acceptance criterion indexes, `findings`, each distinct `category`
  and `severity`, and `more` when the verdict's attribute was cut; never
  the reviewer's text. The failure group stays
  `review-refused`/`request-changes` (or `criterion-conflict`).
  A flow whose attempts carry an [engine self-report](engine-telemetry.md)
  (migration 0094, issue #1670) carries `engine`, with one block per attempt
  in event order. Each block is marked `"selfReported": true` and holds:
  - `workItem` and `attempt` (a lane spans every work item of its issue,
    and each work item numbers its attempts from 1), `status`, `reason`
    and `revision`;
  - `exitKind`, `budgetKind`, and the authoritative `launcherBudget` with
    their `budgetAgreement`;
  - `counts` (including `mcpCalls`), `usage` and `time`.

  The document's `engine` totals the window's attempts by status and
  agreement, with their model, tool and MCP calls, usage and time. It is
  also marked `"selfReported": true`. Neither changes any outcome,
  category, station or figure. A quarantine (`cleanup-uncertain`, `unresolved-effect`)
  that no later reconciliation or work followed, while no other work item of
  the flow runs, makes the flow failed with category `quarantined`, with the
  stop before it as its trigger. A stop at a step
  that is not a stage's terminal step is `unclassified`. The cause is taken
  only from the deciding event: for a verification refusal or stop its decide
  reason (attribute `decision`, for example `candidate-failed`,
  `no-test-change`, `already-satisfied`, `module-mismatch`,
  `candidate-dependencies-unavailable`, `verification-timeout`,
  `verification-out-of-memory` or `verification-window`), else
  `reason-not-recorded` when the event carries only `reason=comparison-failed`; otherwise its diagnostic, `reason` or `status`
  attribute, else `unknown`. A failed repair names the refusal it was
  repairing (its trigger), for example *Repair refused ·
  terminal-rejection*, repairing *Verification refused · candidate-failed*.
  Each flow keeps its station path and the deciding event (time, stage,
  step, kind, diagnostic and attempt); the page opens it as a drill-down.
- **Rates.** *Finished* = delivered + failed.
  - success rate = delivered / finished;
  - first-pass yield = flows delivered without any repair child / finished;
  - repair recovery = flows with a repair child that were delivered /
    finished flows with a repair child. A flow has a repair child once a
    child attempt started (its `execution` events); a forwarded repair
    decision whose child never started does not count.

  A rate whose denominator is zero is shown as a dash (`null` in the API).
- **Production state** (issue #1580). With the outer loop configured, every
  delivered flow carries `production`, derived from its progress bar's
  outer milestones (the newest delivery run of its merge):
  - `delivered-to-production`: every planned module reached
    `production-verified`;
  - `delivery-stopped`: a module stopped after the merge (a `failed` or
    `stopped-safely` outer verdict other than `superseded`, or an ended
    rollback), for example `image-push-failed` at built. The merged change
    is not in production, and the stop raises an andon incident (below);
  - `delivery-in-progress`: neither yet. The run has not shown, is under
    way or blocked (a quarantine hold, an approval, a quarantine), its plan
    is unknown, or it was superseded and the carrying run has not shown.

  `yield.inProduction`, `yield.deliveryInProgress` and
  `yield.deliveryStopped` count the delivered flows by production state and
  add up to `yield.delivered`. Without the outer loop, `production` is
  absent and the three counts are 0. The rates above keep their meaning
  (delivered = merged), so earlier consumers read the same figures; the
  page adds an *In production* tile, and a delivered flow's chip reads *in
  production*, *merged · delivering* or *merged · delivery stopped*.
- **Stations.** Intake; admission (with planning, the work item it
  creates); generation (execution); verification (the deterministic
  Tekton runs); independent review; publication; external review; repair
  (verification repair decisions and the start of every repair child); merge.
  For each:
  - *Work*: generative when the station holds a generative step of the
    event contract (`/api/contract` `generative`: generation and review),
    otherwise automated;
  - *Completed*: units finished: observed revisions, accepted admissions,
    captured candidates, passed verdicts, pushed rounds, repair children
    started, merges;
  - *WIP*: flows in progress whose current station it is;
  - *Queue p50 / p90*: finished waits, from the `queued` event to the claim
    of the same work item, attempt and stage (attribute `waitedMs` when the
    event has it). A wait that ended in a stop without a claim lasts until
    the stop. Waits still open in flows in progress are counted apart
    (*waiting*); their age counts in the queue total, not in the
    percentiles, with its whole age, so a stuck queue shows in the totals
    and the bottleneck. Past the stale-wait threshold (the collector's, from
    its `stale-wait` marker, else the console's `-stale-wait`, default
    10 min) it is also flagged *stale*, on the station and on the
    bottleneck line. An open wait of a work item that a newer one replaced
    ends when it was replaced; an open wait of a flow that ended has no
    recorded end and is not counted;
  - *Processing p50 / p90*: claim to the run's terminal event (candidate,
    verdict or stop), cut at the first block or quarantine inside the run,
    so waiting and blocked time are never processing time. It is not
    measured for intake, admission and repair (decisions without a run) nor
    for an external review round, whose span is the child attempt's own
    stages plus waiting;
  - *Refused / stopped*: the station's `failed` and `stopped-safely` events.

  Percentiles are nearest-rank: p50 and p90 are the ⌈0.5·n⌉-th and
  ⌈0.9·n⌉-th smallest of n values.
- **Bottleneck.** The station with the largest share of all queue plus
  processing time in the window (`load-share`, shown with its share and
  total). When no station has any, the station with the largest WIP
  (`wip`). Ties keep the earlier station in flow order. It is the
  station where the window's time went, not a measured capacity
  constraint: a station can lead because it is slow, because work queues
  for it, or simply because most work passes through it.
- **Delivered lots.** Merges per hour, or per day when the window spans more
  than 48 hours (at most 400 buckets, up to the read time), and each
  delivery's lead time to the merge, with its p50 and p90, from the
  earlier of: the first event of its flow (for an issue delivered again,
  the first event after the previous delivery that starts or resumes work,
  such as the new admission, not the new intake observation), or its own
  work item's first event.
- **Delivery to production (DORA).** The `dora` block of `/api/factory`
  and the second row of tiles, computed only from the delivery
  controller's outer-loop events in the window (stages `deploy` and
  `production-verify`; see [Progress bar](#progress-bar)). No model, no
  sampling and no journal column beyond what the timeline reads. A
  *production change* is one module of one revision (repository, attributes
  `module` and `revision`, the 12-hex merge commit; events without a valid
  revision are ignored) whose production patch was sent: its `patch` step
  progressed or failed (an API rejection was sent), or a later step
  (`rollout`, `smoke`, `soak`, `rollback`, any `production-verify` event)
  followed. A patch intent alone, and a patch the controller refused before
  sending it (`patch-precondition`, for example a Deployment already on the
  image), are not production changes. A superseded run's lane repeats the
  events of the run that carries it; a change is counted once.
  - *Deployment frequency* (`deploymentFrequency`, per day) = production
    changes whose `production-verify` verdict completed (`deployments`) /
    the window's days from its first event to the read time
    (`windowDays`), at least one, so a short window is never extrapolated.
    `null` (and `windowDays` 0) when the window holds no outer-loop event
    at all (the outer loop is not delivering, or not readable).
  - *Change failure rate* (`changeFailureRate`) = `changeFailures` /
    `productionChanges`. A change failure is a production change with a
    `failed` or `quarantined` event or a `rollback` step after its patch: a
    failed patch, rollout, smoke or soak verdict (`soak-smoke-failed`,
    `soak-restart`, `soak-unready`), a rollback (`rolled-back`,
    `rollback-uncertain`, `recovery-failed`) or a quarantined run.
    `productionChanges` counts the changes that ended (verified or failed);
    changes still running are `pendingChanges` and in neither. A run
    stopped safely at deploy (`deployment-unavailable`, `expired`) never
    sent its patch (the store quarantines a run whose patch may have been
    sent), so it is no production change. `null` when no change ended.
  - *Time to restore* (`mttrP50Seconds`, `mttrP90Seconds`): for each change
    failure, from its first failure event to the next `production-verify`
    verdict completed of the same repository and module (any revision).
    `restored` counts these samples. A failure with no later verification
    in the window is *open* (`openFailures`): it is left out of the
    percentiles and stated next to them, so the median is never shortened
    by a failure that is still unresolved. `null` without a restored
    failure; the tile says whether nothing failed or nothing was restored.
  - *Lead time to production* (`leadTimeForChangesP50Seconds`,
    `leadTimeForChangesP90Seconds`), per merged issue (lane) and revision:
    from the lane's newest merge verdict completed at or before the
    revision's first event on the lane to the moment every module of the
    revision (its run-start plan, else the modules seen) passed
    `production-verify`, none failing. A superseded issue's change is
    measured from its own merge to the carrying run's verification.
    `leadChanges` counts the samples; `leadUnmeasured` the verified
    revisions whose merge is not in the window. This differs from the
    *Lead time* tile, which ends at the merge.

  - *Failure drills* (`drills`, `drillsRolledBack`): a production change
    with an event of an operator's
    [failure drill](delivery-controller.md#failure-drill) (step `drill`,
    the `production-verify` verdict failed `drill-smoke-failed`, or a
    rollback with attribute `reason` `drill-smoke-failed`) is **excluded**
    from deployment frequency, the change failure rate (numerator and
    denominator), `pendingChanges` and the time to restore: its real smoke
    checks passed and the injected failure is not a failure of the change.
    `drills` counts those changes and `drillsRolledBack` the ones whose
    rollback completed `rolled-back`. Both are absent when zero; the change
    failure rate tile says how many drills it left out. A drill whose
    rollback **failed** (the rollback step `quarantined`:
    `rollback-uncertain`, `recovery-failed`) is a real production incident:
    it is not excluded, it counts as a change failure from that failed
    rollback, and it is restored or open like any other failure. The same
    holds when another run of the same module and revision (attribute
    `run`), such as a later delivery of the same commit, fails: that failure
    is real, and the change counts as a change failure from the earlier of
    it and a failed drill rollback.

  Percentiles are nearest-rank, in whole seconds (rounded down).

  Two deliberate deviations from the DORA definitions: the change failure
  rate's denominator is the changes that *ended* (not every deployment,
  so running changes neither dilute nor inflate it), and time to restore
  ends at the next production-verified release of the module (which
  includes its smoke checks and soak window), not at the rollback's
  completion.

  ![Delivery tiles on the DORA fixture](flow-console-factory-dora.png)

  The DORA fixture (`components/flow-console/fixtures/delivery-dora.jsonl`,
  replayed with `-fixture ... -outer-loop`), light theme at 1280 px; in
  Spanish: [flow-console-factory-dora-es.png](flow-console-factory-dora-es.png).
  When there is not enough data, each tile shows a dash and says why (no
  outer-loop event, no change ended, nothing failed, no failure restored
  yet, or no verified change whose merge is in the window).
- **Incidents (andon).** Events of an abnormal situation: quarantines,
  blocks (lapsed lease, passed deadline, a person needed, an admission
  awaiting the author: the console cannot see whether admission feedback
  reached the author, so the operator keeps the alert), `stopped-safely`
  stops whose diagnostic is uncertain, the execution capture stops that point
  at a fault (`capture-internal`, `capture-store`, `capture-prepared-input`,
  `capture-proof-phase`, `capture-bundle`; see
  [capture stops](executor-failure-diagnostics.md#candidate-capture-stops)),
  `tool-error`, `tool-abandoned` and `tool-timeout`,
  `reply-uncertain` and `resolve-uncertain`, stale waits, `model-status-5xx`
  and uncertain or ambiguous model calls, and **delivery stops after the
  merge** (`deliveryStop: true`, issue #1580): the first `failed` or
  `stopped-safely` outer verdict of a delivery run other than `superseded`
  (for example `image-push-failed`, `build-failed`, a rollback after a
  failed smoke check, `approval-expired`, `no-changed-paths`), at the outer
  stage as station and with its `module`. A run that ended quarantined is
  already an incident and adds none, an operator's failure drill keeps its
  own labelled incident, and a run shown on a superseded flow's lane counts
  once, on the flow whose merge it delivers. Each is listed with its time,
  station, flow and attempt. It is *resolved* once a later event of the same
  flow shows work moving again (started, progressed or completed outside
  intake and admission labels) or a retained merge of the flow came at or
  after it (even if the issue was reopened since); *Open incidents*
  counts the others. The list shows open incidents first, newest first
  within each group, and is bounded after that order (at most 500); the
  total and open counts cover every incident. A delivery stop is resolved
  differently, since a sibling module's progress is no recovery. Only valid
  outer events count (component `delivery-controller`, a 12-hex `revision`
  and a `module`), and the stop is resolved by the earliest of:
  - the retry that restarts it, as the progress bar clears a stop: a later
    event of the same module and revision with kind `retried`, or a
    `pipeline` `started` at `build` with an attempt above every earlier
    event of that module and revision, at the stopped stage or an earlier
    one (a start of the same attempt, another revision or a sibling module
    is none);
  - a passed production verification of the same repository and module, on
    any flow, whose attempt started (valid `pipeline` `started` or
    `retried`) after the stop and at or before the verification (the
    controller claims a module's runs oldest first and a newer merge
    supersedes older queued runs, so that run carries the stopped change);
    while a newer revision on the flow is still on its way, the bar reads
    `delivery-in-progress` but the incident stays open;
  - a merge of the flow strictly after the stop.

  Each attempt is its own unit: events of one run are split at each such
  retry (recordings without the `run` attribute share their change's key),
  so a retried attempt that stops again is a second, open incident, and an
  earlier attempt's quarantine or drill never hides or labels a later one.
  When a stop is resolved by a verification on another flow, the flow's
  own `production` stays `delivery-stopped`: its merge's run did not reach
  production. Resolution says the flow recovered, not that, for
  example, an uncertain cleanup was cleaned up. Cleanup retries and other
  degradations the stage absorbed are not incidents.
- **Held delivery modules.** A delivery quarantine holds its module: the
  delivery controller claims no new run of it until an operator clears the
  quarantine ([quarantine hold](delivery-controller.md#quarantine-hold)).
  An outer-loop incident carries `module`; a quarantine that still holds its
  module is `blocking: true`, and `incidents.blocked` lists each held module
  (repository, module, `since`, the blocking `incident` and its lane and
  issue; absent when none is held). A quarantine stops holding its module
  once a later event of that module, on any lane, shows the clear
  (`quarantine` progressed `quarantine-cleared`) or a passed production
  verification, as the journal decides (a later run that only started or
  failed does not end it). A queued run the
  quarantine holds is itself an incident on its own lane (`blocked`,
  `module-quarantined`) while it is held; its claim ends it. The page shows
  the held modules above the incident list and marks the blocking
  quarantine.
- **Failure drills.** An operator's
  [failure drill](delivery-controller.md#failure-drill) is an incident on
  its lane by design: the `drill` step (kind `progressed`, diagnostic
  `drill-smoke-failed`, stage `production-verify`, with its `module`) is
  listed with `drill: true` and is resolved by the rollback that starts
  right after it, and the page labels it as a failure drill. A drill whose
  real rollback failed (the rollback's `quarantined` incident,
  `rollback-uncertain` or `recovery-failed`, with attribute `reason`
  `drill-smoke-failed`) is a real production incident: its incidents carry
  `drillRollbackFailed: true` instead of `drill`, the page says it is a real
  failed rollback during a drill, and it blocks its module like any
  quarantine. Both labels apply only to the incidents of the drilled run
  (its attribute `run`): a later run of the same module and revision that
  fails is a real incident and carries neither. A real failure is never
  labelled as injected.
- **Runs awaiting a production approval.** With the delivery controller's
  optional [approval gate](delivery-controller.md#approval-gate), a run
  that released its image waits before its patch for an operator's approval:
  it is an incident on its lane (`blocked`, `awaiting-approval`, stage
  `deploy`, with its `module`) until the approval (`approval` progressed
  `approved`) or its deadline (`approval` progressed `approval-expired`)
  moves it. `incidents.awaitingApproval` lists each module with an open hold
  (repository, module, `since` the hold start, the `incident` and its lane
  and issue; absent when none waits), and the page names them above the
  incident list. Deployed reads blocked (`awaiting-approval`) on the bar
  meanwhile. The wait **counts in the lead time to production**, which ends
  at the passed production verification; a held or expired run sent no
  patch, so it is no production change for deployment frequency or the
  change failure rate.

### Delivery funnel

The **Delivery funnel** card (issue #1341) answers where dispatched issues
stop, how much each stop costs, and whether the refusal came early, before
generation started, or late. It is served in `/api/factory` as `funnel`
(`total`, and `repositories`, one per repository, sorted) and per flow as
`flows[].funnel`, and for any window or repository at `/api/funnel`. Like the
rest of the view, it is derived from the retained events and from each
flow's own classification, never from model text, and it reads no new journal
column.

- **Dispatched.** Every flow of the window (a flow without a repository
  counts only in the total). Its dispatch time is the first event of its
  current dispatch: after the newest merge before the deciding event (a
  reopened issue), or at the newest admission decision with the intake
  events right before it (a revision dispatched again after an earlier
  attempt stopped), whichever is newer. An earlier attempt's start, stages
  and cost never count for the new dispatch.
  `/api/funnel` selects flows by dispatch time, `from` inclusive and `to`
  exclusive.
- **Stages.** `admitted` (an admission decision or planning completed),
  `probed` (a criteria probe completed; optional, so it is never inferred and
  stays 0 until probes exist, #1337), `generated` (an execution candidate
  completed), `verified`, `reviewed` and `merged` (that stage's verdict
  completed) and `delivered` (the factory outcome delivered, which is the
  merge today, so `merged` and `delivered` are equal; the console labels it
  *Delivered (merged)* until the outer loop feeds real delivery). Every stage except
  `probed` also counts as reached once a later stage is. `flows[].funnel.reached`
  is the furthest stage.
- **Stop classes.** A failed flow falls in exactly one class. The class comes
  from its category, origin station and cause, and the deciding event's
  no-change diagnostic:

  | Class | Mapping | Phase |
  |---|---|---|
  | `already-satisfied` (resolved) | cause `already-satisfied` at a station of `satisfiedStations` (today only verification: the decision of issue #1100; the same string at review, admission, publication, repair or generation is no signal; a criteria probe, #1337, joins by adding its station to the table) | either |
  | `admission-refused` | station intake or admission (admission and planning stops; readiness and scope refusals made there; an admission awaiting the author, cause `needs-clarification` or `requires-decomposition`, #1356) | early |
  | `probe-refused` | station `probe` (reserved for #1337) | early |
  | `not-started` | a generation stop with no generation started in the cycle (for example a queued execution that expired unclaimed): see *Early and late* | early |
  | `generation-no-change` | cause `generation-no-change`, any other or no diagnostic (kept as the cause's `detail`) | late |
  | `baseline-passes-unconfirmed` | a generation `generation-no-change` stop whose `noChange` attribute is `baseline-tests-pass` (#1331): the existing baseline tests pass at the source revision. That does not show the requirement is met (a new feature the tests do not exercise looks the same), so it is unresolved, kept apart for an operator to review | late |
  | `generation-stopped` | any other generation stop, `repair-no-change` included | late |
  | `verification-refused` | station verification, refused or stopped; also a test-only candidate whose already-satisfied decision the independent reviewer did not explicitly confirm (disagreed, uncertain or not asked; cause `no-failing-test`, issue #1337): unconfirmed, so never resolved; and a candidate that changes only modules other than the one its issue declares (cause `module-mismatch`, issue #1353) | late |
  | `repair-stopped` | station repair (a verification repair that ended the flow) | late |
  | `review-rejected` | station review, any cause other than `criterion-conflict` and the provider stops of `review-provider-stopped` | late |
  | `review-provider-stopped` | review cause `model-provider`, `model-provider-rate-limited` or `model-provider-request-too-large` (#1650): the review stopped without a verdict because its model provider failed ([model provider stops](review-model-guard.md#model-provider-stops)), never a rejection of the work | late |
  | `criterion-conflict` | review cause `criterion-conflict` (#1022) | late |
  | `publication-refused` | station publication | late |
  | `merge-refused` | station external review or merge | late |
  | `quarantined` | category quarantined | either |
  | `repository-not-ready` | an issue the intake holds because the repository is not ready at its base revision (#1339): station intake with cause `repository-not-ready`; never a stop while held | early |
  | `other` | category unclassified, or a station the table does not name; never dropped | either |

- **Early and late.** A stop is early when its station comes before
  generation (intake, admission, probe), or when it stopped generation before
  generation started. Generation counts as started when an execution of the
  cycle was claimed, progressed or completed; when the deciding stop's own
  event shows it ran (model calls above zero, an exit code, a
  `worker-exit-*` diagnostic, a capture refusal, a no-change stop or a
  candidate), even if its claim fell out of the window; and whenever the
  cycle's first retained event is not intake, admission or planning (the
  cycle began before the window, so early is never inferred). Stations after
  generation act on a generated candidate, so their stops are late even when
  the window no longer holds the execution. Already-satisfied counts as resolved, not as a
  refusal, and only on the verification decision. A generation stop counts
  as started when its own work item was claimed at any point since the
  newest merge, even when a newer admission decision opened the cycle after
  the claim. A revision dispatched again through planning only, without a
  new admission decision, stays in the same cycle as the earlier attempt
  (its dispatch, stages and cost include it: the funnel errs toward late
  and costlier).
- **Held (issue #1339).** A flow in progress whose newest event is an active
  [readiness hold](repository-readiness.md) at intake (step `held`,
  diagnostic `repository-not-ready`, attribute `reason` = the readiness
  cause, `checking` while the base revision is being checked) is counted in
  the funnel's `held` and in the early class `repository-not-ready`'s
  `held` (its cause in `causes`), and stays in `inProgress`: it is not a
  stop, not decided, not in a class's `count` and not in `earlyStops`, so
  the unresolved classes' counts sum to `stopped`. A class's `causes` count
  its stopped and held flows. Its `flows[].funnel` has `held: true`, `class`,
  `phase` early and the cause as `detail`. It leaves `held` when the
  repository is ready and the issue is recorded.
- **Admitted, waiting for the lane (issue #1355).** A held issue is decided
  by admission while it waits ([admission before the
  lane](repository-lanes.md#admission-before-the-lane)). A lane hold whose
  held revision admission accepted reads as step `held` with the diagnostic
  `admitted-waiting-for-lane` and attribute `decision=accepted`. The held
  revision is the issue's newest admission-only revision, matched to its
  admission by exact revision and generation (migration 0085, issue
  #1384): an acceptance of an earlier revision, even one decided after an
  edit was recorded, leaves a plain hold until admission decides the edit. A flow in progress whose newest event is such an
  active hold has `flows[].funnel.waitingForLane: true` (reached at least
  `admitted`) and is counted in the funnel's `waitingForLane` (omitted when
  zero), part of `inProgress`: never a stop and no class. A refused held
  issue is released at once and counts as its admission refusal (an early
  `admission-refused` stop costing the time to the decision, see *Awaiting
  the author*). Once the lane ends, the accepted issue's dispatch revision
  and its second admission decision continue the same cycle: a decision
  preceded only by intake events, among them a hold, and an earlier
  accepted decision does not open a new cycle, so the flow is dispatched
  once, when it was first recorded, and its wait counts in its cost.
- **Awaiting the author (issue #1356).** An admission decision in
  `authorDecisions` (`needs-clarification`, `requires-decomposition`; the
  readiness and scope-fit refusals, for example `criteria-not-observable`,
  `needs-split` or `scope-out-of-bounds`, are recorded as one of them) is a
  stop of class `admission-refused`, phase early, unresolved, with the
  decision as its cause. It is decided: it counts in `stopped`,
  `earlyStops` and `earlyCostMs` (from dispatch to the decision) and in the
  denominators of `rate` and `decidedRate`. It can be resumed: once the
  author edits the issue and admission accepts the new revision, a new
  cycle starts at that revision's intake and the flow is in progress again,
  so the stop no longer counts. `needs-human` is not in the list: it waits
  for a person the installation names, and the flow stays in progress
  (blocked). Only the verification decision `already-satisfied` is
  resolved; an admission refusal never is.
- **Future work.** An explicit operator confirmation could later promote a
  `baseline-passes-unconfirmed` stop to resolved; no such signal exists
  today, so none does.
- **Time cost.** The wall time from dispatch to the event that decided the
  flow (`flows[].funnel.costMs`). Each class reports its total and its
  nearest-rank p50 and p90, and the funnel totals the cost of early and late
  refusals (`earlyCostMs`, `lateCostMs`).
- **Headline.** `rate` = (`delivered` + `alreadySatisfied`) / `dispatched`;
  `decidedRate` is the same over decided flows (in progress excluded);
  `earlyShare` = `earlyStops` / (`earlyStops` + `lateStops`), over the stops
  that are not resolved. Rates are null when their denominator is zero.

The stages, classes, early stations, already-satisfied signals and author
decisions are shared with the evaluation tooling in `tools/evaluation/funnel_classes.json`.
The console's `TestFunnelClassTableParity` and the Python
`test_funnel.py` both run its examples, so a battery report
(`eval_report.py`, *Delivery funnel*) uses the same classes.

### Engine efficiency panel

The factory view's *Engine efficiency (self-reported)* panel (issue #1672,
epic #1658) rates the per-attempt [engine self-reports](engine-telemetry.md)
that `/api/factory` already carries in `flows[].engine`. It reads no other
data and adds no journal column, event or attribute. Like those blocks,
every figure is an unauthenticated self-report of the coding engine, except
budget exhaustion, which is the launcher's own inference. The panel is shown
for evaluation only: no outcome, category, station, incident, funnel or work
figure reads it, and no budget, retry, admission, verdict or score decision
does either.

![Engine efficiency panel on the live fixture with engine events](flow-console-engine-efficiency.png)

The screenshot uses `-fixture components/flow-console/fixtures/factory-live-2026-12-01-engine.jsonl`
(the 2026-12-01 live snapshot with one hand-written engine self-report per
attempt).

It is served as `engine.efficiency` in `/api/factory`, inside
`ai-sdlc.flow-factory/v1`, with its own version
`ai-sdlc.flow-factory.engine-efficiency/v1`. Both web pages show the panel
only in a version they know; otherwise they say it is not available. The
fields are:

- `version` and `selfReported` (always `true`);
- `metrics`, over every flow of the window, counted before the flow list is
  bounded, like the funnel;
- `byRevision`, the same metrics per revision group, each `{revision,
  metrics}`.

A flow's revision group is the one 12-hex `revision` its blocks report.
It is `mixed` when they report several, `unknown` when none reports one, and
`none` when the flow has no block. Named revisions are listed by flow count,
then name, and at most 16 are listed. The rest are merged into `other`,
followed by `mixed`, `unknown` and `none`. A group is listed only when it
holds a flow, so a window without flows has an empty `byRevision`.

`metrics` holds `flows`, `delivered`, `attempts` (the engine blocks) and
`withoutTelemetry`: the attempts without a valid run, including those
stopped before their worker exited (#1702). They are counted there and in
each rate's `unavailable`, never as zeros, and both pages add "N of them
without telemetry" to the panel's note. Each
rate is `{unit, numerator, denominator, value, unavailable}`, where `value`
is `numerator / denominator` and null when the denominator is 0.
`unavailable` counts the units that could not be counted.

- `toolCallEfficiency` (unit `tool call`): successful tool calls over all
  tool calls of the attempts whose counts are consistent, as the engine
  writes them. Calls must equal ok + errors + refused, with the engine's
  saturation at 2^53-1. Valid runs may not exceed runs, and failed model
  calls may not exceed model calls. `unavailable` counts the attempts
  without consistent counts, and those without a valid run (whose zeros,
  usage and time are not counted anywhere).
- `budgetExhaustionRate` (unit `attempt`): attempts whose
  `launcherBudget` is `steps` or `seconds`, over the attempts with a
  launcher budget. `byKind.steps` and `byKind.seconds` split it over the
  same denominator. It is the launcher's inference from the worker exit,
  never the self-reported budget kind.
- `noChangeRate` (unit `attempt`): attempts whose `exitKind` is
  `no_changes`, over the attempts that report an exit kind.
- `usagePerDeliveredChange` (unit `input+output units per delivered
  flow`): the provider's input and output units of every attempt, delivered
  or not, over the delivered flows. The UI labels it "tokens per delivered
  change". `unavailable` counts flows (not attempts) that started an
  execution but carry no block, flows without a block whose path is empty
  (whether they ran is unknown), and flows with an attempt whose usage is
  absent or covers only some of its runs. A flow started an execution when
  its path holds any station at or past `generation` (`generation`,
  `verification`, `review`, `publication`, `external-review`, `repair` or
  `merge`): the hub may have evicted a long lane's generation events (#1702).
  Only a flow whose path shows it never ran the engine (refused at
  admission, already satisfied, still in intake) is not counted (#1698). With any, the value is a lower
  bound. `value` is null when no attempt reported
  usage.
- `modelWaitShare` is `{unit, median, samples, unavailable}`. Its `median`
  is the nearest-rank median (the lower middle value for an even count) of
  `modelWaitMs / runMs` over the attempts whose time split has `runMs > 0`
  and `modelWaitMs <= runMs`. It is null without such an attempt.

These definitions match the eval report's engine rates
([evaluation tools](../../tools/evaluation/README.md#joined-evaluation-report),
#1671), except that the report scopes them to a battery's triggered issues.
Over the committed live fixture with engine events, both give the same tool,
no-change, budget and usage figures.

The panel shows only aggregates. Per-run summaries, per-step series,
per-tool outcomes and rewrite buckets are not in the `execution/engine`
event, which is at its contract's eight-attribute limit, so the panel cannot
show them. Exposing per-tool outcomes would take an event contract change
(a separate bounded event per attempt, with its own attribute patterns and
a console read of the `tools` and `rewrites` columns). It is a proposed
follow-up and not part of this panel.

### Limits of the factory view

- A flow still in progress can briefly show as failed:
  - a verification refusal whose repair decision is not recorded yet counts
    as a failed flow until the decision arrives (a forwarded repair resumes
    it); the console cannot tell from the events whether a repair route is
    enabled;
  - a `failed` or `stopped-safely` event at a step that is not a stage's
    terminal step (`unclassified`) decides the flow until a later start (a
    queued, claimed or retried stage, an accepted admission, a planned work
    item, a forwarded repair or an external review round or child), even if
    other progress of the same run follows it.
- Verification refusals carry the decide reason only when the journal
  records it (a stop record, migration 0050); refusals recorded earlier, and
  the committed live fixture, show `reason-not-recorded`.
- An outbox whose delivery attempts were exhausted has no flow event, so it
  is not an incident here.
- The delivery figures cover the window only: a failure restored after the
  window ends stays open, a change merged before the window has no lead
  time, and the window's first event (often a planning event) sets the
  deployment frequency's denominator. A change failure that only failed its
  production verification while the previous release kept serving is still
  a change failure (the change did not reach production verified).
- The document lists at most 1,000 flows, 500 incidents and 1,000 deliveries
  (newest first); every count, rate and percentile covers all retained
  events.

## Progress bar

Every flow also has a **progress bar** from issue to production, computed on
the server with the factory document (`flows[].milestones` and
`flows[].progress` of `/api/factory`). It shows under each Timeline lane,
under each row of the Factory view's flow list, and, larger, in the
per-flow view `#/flow/<owner>/<repo>/<n>` (the *Open the flow view* link in
the detail panel and in each factory flow; the address can be shared).

![Per-flow view of a repaired delivery on the synthetic load fixture](flow-console-progress-flow.png)

In Spanish: [flow-console-progress-flow-es.png](flow-console-progress-flow-es.png).
The Timeline lanes and the Factory flow rows with their bars:
[English](flow-console-progress.png), [Spanish](flow-console-progress-es.png);
[Factory, English](flow-console-progress-factory.png),
[Factory, Spanish](flow-console-progress-factory-es.png). With
`-outer-loop`, a flow refused at verification shows eleven milestones:
[flow-console-progress-flow-outer.png](flow-console-progress-flow-outer.png).
The screenshots use `-fixture-synthetic 160` (generated events, not a real
journal) and `-production-url https://heroes.example.test/`.

### Milestones

Each milestone is reached only by a retained flow event, in this order:

| # | Milestone | Reached by |
|---|---|---|
| 1 | `issue-received` | the first `intake` event of the flow (for a reopened issue, the newest intake event up to the event that restarted its work) |
| 2 | `admitted` | the `admission/decision` completed that admitted the lineage head (the newest one before it was planned) |
| 3 | `generating` | an `execution` started (claim) of the lineage head: its newest attempt's, else its first. Its `trace` is the [step trace](generation-step-trace.md) summary line of the head's newest captured candidate, when it has one (for example *35 steps: 22 read, 6 search, 5 edit (0 test files), 0 build_test, 2 errors*); the per-flow stepper and the segment tooltip show it |
| 4 | `verified` | `verification/verdict` completed |
| 5 | `reviewed` | `review/verdict` completed |
| 6 | `pr-published` | `publication/verdict` completed |
| 7 | `merged` | `merge/verdict` completed, or the merge that delivered the flow; an external review round is its sub-state (*external review round*) |
| 8 | `built` | an event completed of stage `build` |
| 9 | `released` | an event completed of stage `release` |
| 10 | `deployed` | an event completed of stage `deploy` |
| 11 | `production-verified` | an event completed of stage `production-verify` |

Milestones 8 to 11 belong to the outer loop: flow-event v3 stages `build`,
`release`, `deploy` and `production-verify`, owned by `delivery-controller`.
The journal collector derives them from the delivery journal (migration
0052, [delivery controller](delivery-controller.md#flow-events)). Until the
outer loop is configured (`-outer-loop`, `AI_SDLC_FLOW_CONSOLE_OUTER_LOOP=true`,
Helm `console.outerLoop: true`, which the installer sets with `--delivery`
and `--flow-console` together) they are `not-configured` and the bar counts 7
milestones; with it, 11. The flag only changes how the bars count (and
whether a delivered flow carries its [production state](#definitions)). Outer-loop events follow a delivery: they never
change a flow's outcome, category, station or path (*delivered* keeps
meaning merged; `production` says whether the merge reached production).

#### Outer-loop event contract (flow-event v3, for `delivery-controller`)

This section is the single source the delivery controller follows. The
console implements it in `internal/flowconsole/factory.go` (the constants
`OuterStep*`, `Attribute*` and `Diagnostic*`).

**Fields of every outer event**

| Field | Rule |
|---|---|
| `component` | `delivery-controller`. An outer-stage event from any other component is ignored. |
| `stage` | `build`, `release`, `deploy` or `production-verify` (milestones 8 to 11). |
| `attributes.revision` | **Required.** The merge commit as exactly 12 lowercase hex characters. It names the delivery run. An event without a valid revision is ignored. |
| `attributes.module` | **Required**, except on the run-start event. The deployed module as a flow-event name (for example `rest-villains`). An event without a valid module is ignored. |
| `attempt` | The module's delivery attempt within the revision: 1 for the first, plus 1 for each new pipeline. It is unrelated to the work item's attempt, and it never moves the bar's lineage head or the flow's attempt count. |
| `workItem`, `repository`, `issue` | The flow's lane. The work item is the delivered one, or absent. A carried run on another flow's lane carries no work item. |

**Events**

| Event | Meaning |
|---|---|
| step `plan`, kind `started`, stage `build` | **Run start (module plan), required**, emitted once per revision before any module event. It needs no `module`, and it carries:<br>- `revision`;<br>- `attributes.modules`: the selected module names, sorted, unique and joined by `:` (for example `rest-heroes:rest-villains`). A comma cannot be used: attribute values match `^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`. A list longer than 64 characters is therefore an error, and the controller must not emit it;<br>- `attributes.moduleCount`: the number of names in the list.<br>The console expects exactly these modules: a module that has not emitted yet keeps every outer milestone from being reached. **There is no fallback.** If the plan is missing, empty or invalid (a bad name, a trailing `:`, an unsorted or repeated name), its count is missing or does not match, or it is dropped by the component filter, the plan is unknown: no outer milestone is reached, Built shows blocked with diagnostic `module-plan-unknown`, and the bar reads *module plan unknown* (`progress.planUnknown`). A real stop of a module still shows. |
| step `verdict`, kind `completed` | The module reached the stage's milestone. Only a verdict reaches a milestone. While the module is stopped or blocked, a completed verdict changes nothing (a later stage's, or a late one of an earlier stage). Only a named retry since the stop, at its stage or an earlier one, lets verdicts count again. |
| step `verdict`, kind `failed` or `stopped-safely` | The module stopped at the stage. The cause is the diagnostic, else the `reason` or `status` attribute. Only a verdict stops a milestone. |
| progress steps: `pipeline`, `push` (build), `patch`, `rollout` (deploy), `smoke`, `soak` and `drill` (production-verify), and `approval` (deploy) other than its block | Progress only. A progress step never reaches, stops or clears a milestone, even when it failed or waits. |
| **Retry**: kind `retried` at a stage, or step `pipeline` kind `started` at `build` with an `attempt` above all the module's earlier events | Restarts that stage and the stages after it. It clears a stop or block only when it is at or before the stopped stage. No other `started` or `waiting` event clears a stop or a block: a smoke wait, a build cleanup or a rollout during a rollback changes nothing. |
| step `rollback` (stage `deploy`) | A rollback of the module's deploy. While it runs (`started`, `progressed`, `waiting`), deployed is `blocked` with diagnostic `rollback`. Once ended, it stops at deployed, with cause `rolled-back` for kind `completed` or `stopped-safely` or diagnostic `rolled-back`, or with the event's own diagnostic (`rollback-uncertain`, `recovery-failed`, ...) for kind `failed` or `quarantined` or diagnostic `rollback-uncertain`. Deployed and production-verified are then not reached, even after full production. |
| kind `stopped-safely`, diagnostic `superseded` | Ends a run that a newer revision replaced. It is **neither a stop nor progress**. A real failure or stop of another module in the same run wins: the bar shows that stop, not *superseded*. |
| kind `blocked` or `quarantined` (other than a rollback) | Blocks the module at the stage, with its diagnostic. A run held by a quarantine of its module is step `hold`, kind `blocked`, diagnostic `module-quarantined` at `build`; the console derives it only while the run is held, and the run's later `pipeline` `started` ends that block (only that one), so a consumer that kept the event still sees the module move. |
| step `approval` (stage `deploy`) | The optional approval gate. Kind `blocked`, diagnostic `awaiting-approval`: deployed is blocked while the run waits for an operator's approval (nothing is patched). Kind `progressed`, diagnostic `approved`, ends that block (only that one); `approval-expired` keeps it until the run's stopped-safely deploy verdict `approval-expired`. An approval step never counts as a sent patch. |
| step `quarantine`, kind `progressed`, diagnostic `quarantine-cleared` | An operator cleared the quarantined run. Progress only: the module stays stopped at its stage on the bar, while the quarantine's andon incident is resolved and no longer holds the module. |

**Superseded runs.** When revision B replaces revision A's run, the
controller emits B's run on A's lane too, without a work item, since B
includes A's change. There is no `carries` attribute: any newer valid
revision on the lane decides.

On a lane whose newest run is superseded and no newer revision has shown
yet, the outer milestones are all pending. The bar reads *superseded,
waiting for the carrying run* (`progress.superseded`). Once the carrying
revision's run shows on the lane, it decides like any newer run.

**Ordering**

- Outer events count only at or after the flow's merge instant (its
  deciding event's time), and only with the lineage head's work item or
  none.
- Events are ordered by time, then event id; outer stages share one stage
  rank. Revisions are ordered by their first valid event the same way:
  time, then event id. The newest revision is the run that counts.
- Same-instant rule: within a module, the controller gives every event a
  strictly later time than the previous one, and the verdict is the
  newest event of its stage. Events at the same instant are ordered by
  their id, which is a hash, so the order is arbitrary. The console only
  guarantees that a retry at the same instant as its stage's verdict or
  stop undoes neither.

How the console reads a run:

- **Modules.** Each module of the newest run (the run-start event's list,
  plus any other module that emitted) is followed on its own, and the flow
  shows the worst one:
  - a milestone is reached only once every module reached it, at the latest
    module's verdict;
  - a failed or stopped module stops the bar at its milestone, for example
    *stopped at Deployed: rollout-failed (rest-villains)*
    (`progress.stoppedAt`, `progress.cause`, `progress.module`);
  - otherwise a blocked module blocks it;
  - otherwise the bar is at the earliest module's first unreached milestone.
- **Per-module detail.** `flows[].modules` lists each module's state,
  milestone and active diagnostic, and the per-flow view shows them.
  `progress.revision` is the run's revision.
- **No inference.** The run lies after the merge, inside the window, so an
  outer milestone it skipped is never inferred. For example, after a build
  and a deploy start without a release, Released is current and Deployed is
  pending.

**Lineage head.** The bar follows the flow's newest work item and its newest
attempt. After a repair (verification, review or external review) or another
attempt, the milestones from `verified` on count only that attempt's events
(and the external review, merge and outer-loop events after it started), so
they return to `pending`, and the bar carries a badge such as *verification
repair, attempt 2*. A reopened issue whose work started again begins a new
cycle.

**States.** Each milestone is one of:

- `reached`, with the time of its event (and its attempt). A milestone
  before a reached one is `inferred` (reached, without a time) only when the
  window holds no event of its stages at all. Inference stops at the first
  milestone the lineage head started but did not reach: that milestone is
  the bar's current one (pending if the bar stopped or is blocked), so
  there is never more than one current milestone, and the unreached
  milestones after it are pending. A milestone whose events all belong to a
  replaced work item stays `pending`;
- `current`: the milestone the flow works towards (the one after the highest
  reached);
- `blocked`: a current milestone held by a lapsed lease, a passed deadline or
  a person needed, with the block's diagnostic. A block of a stage whose
  milestone was reached at its start (generating) blocks that milestone;
- `failed` or `stopped`: where a terminal flow ended (its deciding event's
  stage: execution stops at generating, verification and its repair
  decisions at verified, external review and merge at merged), with the
  flow's cause; `failed` for a refusal, `stopped` for a stop without a
  verdict or a quarantine. A flow in progress never has a failed or stopped
  milestone;
- `pending`, or `not-configured` (outer loop off).

`progress` summarizes it: `reached` of `total`, the `current` milestone, or
`stoppedAt` and `cause`, plus the head's `attempt` and `repair` when it is not
the first attempt.

### Reading it

- The bar never shows a time-based percentage: it reads *k of N* and the
  milestone's name (*3 of 7 · Verified*), or for a terminal failure *stopped
  at Verified: terminal-rejection*; a block reads *2 of 7 · blocked at
  Generating: lease-lapsed*.
- Segments are coloured by state and also textured (blocked hatched, failed
  and stopped notched); every segment has a tooltip and the bar an
  accessible label with its reading.
- The per-flow view lists every milestone with its time, the time since the
  previous milestone, its attempt and diagnostic; what the flow does now (its
  station and state, as in the Factory view); links to the issue, to the pull
  requests of the issue (a forge search for the factory's branches
  `ai-sdlc/issue-<n>-…`: flow events carry no pull request number) once a
  publication happened (GitHub's `head:` qualifier matches branch-name
  prefixes; `head:ai-sdlc/issue-1-` does not match issue 14's branches), and
  to production when the console has `-production-url`
  (`AI_SDLC_FLOW_CONSOLE_PRODUCTION_URL`, Helm `console.productionUrl`, installer
  `--production-url`, derived on kind with `--delivery` from the manifest's
  `nodePort`; see [production link](delivery-controller.md#production-link)).
  Without it no production link is shown. The URL grammar
  (`flowconsole.ProductionURLPattern`) is shared verbatim by the console,
  the chart's values schema and the page, so a value the chart admits never
  stops the console: a lowercase `http` or `https` scheme, an ASCII host
  name or IPv4 address (no IPv6 literal, no credentials), an optional port
  1 to 65535, an optional path and query of URL characters and percent
  escapes, at most 512 bytes. A fragment is refused, even an empty `#`, and
  so are backslashes, quotes, angle brackets, spaces, control and non-ASCII
  characters.
- The Timeline and Factory bars come from the `/api/factory` list, which
  holds at most 1,000 flows (newest first). An older lane in the Timeline
  shows no bar; its detail panel still links to its flow view, which reads
  the flow through `?lane=`.
- Live updates: after each live `flows` message the page refetches
  `/api/factory` (or `?lane=` in the per-flow view), batched to at most one
  request per 1.5 s. Reads are numbered, so a read that started earlier
  never replaces a later one in the Timeline, the Factory view or the flow
  view.

## Event contract: `ai-sdlc.flow-event/v3`

Version 3 adds the outer loop. The stages `build`, `release`, `deploy` and
`production-verify` are owned by component `delivery-controller`, and the
attributes are `module`, `revision`, `run`, `image`, `rollout` and
`rollback`. The
console derives these events from the delivery journal (migrations 0052,
0064, 0065 and 0066). Their
steps, kinds and diagnostics are pinned in
[delivery-controller.md](delivery-controller.md#flow-events).

Version 3 also adds the attribute `trace` on an `execution/candidate` event:
the candidate's [generation step trace](generation-step-trace.md) as
enumerated counts, for example `n35.r22.l0.s6.q0.e5t0.b0.h0.o2.x2` (migration
0056). It never carries a path, argument, result or model text. The same
event carries `generationEnded` when the generation did not exit cleanly but
its workspace was still exported: `step-budget` (exit 25), `time-budget`
(exit 26), `livelock` (SCC's exit 23), `model-failure` (exit 27, a worker the
controller stopped after a failed model call) or `unbuilt-final-edit` (exit 28,
a clean generation whose last edit no passing `build_test` run covered,
[build check](verification-repair.md#build-before-finishing-build-check)), derived from the retained
worker-exit observation ([executor failure diagnostics](executor-failure-diagnostics.md#livelock-exit-23),
[model-failure exit 27](executor-failure-diagnostics.md#model-failure-exit-27)).
`generationEnded` is a v3 attribute added by #1028: a console that predates
it rejects a line carrying it as an unknown attribute, and a recorded v2 or v1
line carrying it does not decode, because those versions admit only their own
attributes.

Version 3 also adds the `execution/engine` event (kind `progressed`), one
per execution attempt that carries an [engine telemetry](engine-telemetry.md)
row (migration 0094, issue #1670). It is the coding engine's
unauthenticated self-report: it is shown and counted, and it never
classifies, stops or ranks a flow. Its attributes are:

- `status` and `reason`: the attempt's validation status (`valid`,
  `partial`, `tampered` or `unavailable`) and why it is not valid;
- `revision`: the engine commit's first 12 hex characters;
- `engineExit`: the last run's exit kind, with `-` for `_`, for example
  `budget-exceeded`;
- `engineBudget`: `<reported>.<launcher>.<agreement>`, for example
  `seconds.steps.disagree`. This is the engine's budget kind (or
  `unreported`), beside the launcher's own authoritative inference;
- `engineCounts`: runs, valid runs, iterations, model calls, failed model
  calls, tool calls, ok, error, refused, MCP calls, refused writes and files
  written, as `u1.v1.i4.m4.f0.t5.o4.e0.r1.c0.w0.n1`;
- `engineUsage`: provider input, output and cached units and the largest
  request in bytes, as `p10700.c120.x0.b38890`;
- `engineTime`: model wait, run and total milliseconds, as `w500.r840.t853`;
- `generationEnded`, only for an attempt without a valid run: how the
  launcher itself ended the generation when it was not a clean exit
  (`step-budget`, `time-budget`, `livelock`, `model-failure` or
  `unbuilt-final-edit`), from the worker's exit code (#1702).

A value longer than 64 characters is omitted. An attempt without a valid run
has nothing counted (#1702): `engineUsage` and `engineTime` are omitted and
`engineCounts` is only `u<runs>.v0` (a recorded full form with `v0` reads
the same way, its zeros ignored). An attempt stopped before its worker
exited (`reason` `stopped-before-exit`) carries only `status` and `reason`. These events
feed only the engine blocks of `/api/factory`: the factory, work and funnel
documents derive every other figure without them. `engineExit`, `engineBudget`,
`engineCounts`, `engineUsage` and `engineTime` are v3 attributes added by
#1670, so a console that predates them rejects a line carrying them.

A recorded v2 line still decodes as the same fact, with the same id, in v3
form. It must use v2 stages and attributes only, and carry `work`. The
contract document's `accepts` lists v3, v2 and v1. The description of v2
below still holds for v3, except that `version` is `ai-sdlc.flow-event/v3`
when served.

## Event contract: `ai-sdlc.flow-event/v2`

The console consumes and serves events in one bounded format, defined by
[`spec/flow-event.schema.json`](../../spec/flow-event.schema.json) and enforced
by `runtime/k8s/internal/flowevent`. Version 2 adds the required `work`
field, the `external-review` stage and the attributes `round`,
`childAttempt` and `reply`. Because v1 rejected unknown fields, stages and
attributes, these additions are a new version rather than optional v1
fields. A recorded v1 line (no `work`, v1 stages and attributes only) still
decodes: it is returned as the same fact, with the same id, in v2 form, with
`work` derived from its stage and step. The committed battery fixture is such
a v1 recording; the derived fixtures are v2. The snapshot document is
`ai-sdlc.flow-snapshot/v2` because it carries v2 events; its own fields are
unchanged.

| Field | Meaning |
|---|---|
| `version` | Always `ai-sdlc.flow-event/v3` when served; a fixture may also hold `ai-sdlc.flow-event/v2` and `ai-sdlc.flow-event/v1` lines. |
| `id` | 24 hex characters derived from the journal identity of the fact (table, key, kind). The same fact always has the same id, so consumers de-duplicate by id. |
| `time` | When the fact happened (RFC 3339, UTC), not when it was observed. |
| `component` | The component that owns `stage`: `intake`, `admission-controller`, `orchestrator`, `worker`, `verifier` (verification and review), `release-manager` (publication, external review and merge) or `delivery-controller` (build, release, deploy and production-verify). |
| `repository`, `issue` | The issue the work belongs to; `issue` or `workItem` is always present. |
| `workItem`, `attempt` | The work item UUID and attempt number, when the stage has one. |
| `stage` | `intake`, `admission`, `planning`, `execution`, `verification`, `review`, `publication`, `external-review`, `merge`, or (v3, the outer loop) `build`, `release`, `deploy` or `production-verify`. |
| `step` | A bounded name inside the stage: an effect kind (`config`, `pod`, `tests`, `pull-request`, ...), `model-call`, `tool-call`, `queued`, `claim`, `verdict`, `stop`, `cleanup`, `lease`, `repair` (a verification repair decision), and for external review `round`, `child`, `reply`, `resolve`. |
| `kind` | `started`, `progressed`, `completed`, `failed` (a verdict against the work), `stopped-safely` (stopped without a verdict), `waiting`, `retried`, `quarantined`, `degraded` or `blocked`. |
| `work` | `generative` or `automated`, a pure function of `stage` and `step`: `generative` exactly for `execution`/`model-call`, `review`/`model-call` and `execution`/`candidate` (the captured model output), `automated` for every other event. An external review round's child generation is an execution attempt, so its model calls are `execution`/`model-call`. A consumer can recompute it; an event whose `work` disagrees is rejected. |
| `diagnostic` | A bounded name (`^[a-z0-9][a-z0-9.-]{0,79}$`), for example `worker-exit-22`, `comparison-failed`, `stale-wait`, `model-status-503`, `cleanup-uncertain`, `unresolved-effect`, `lease-lapsed`, `tool-error`, `reply-uncertain`. |
| `durationMs`, `latencyMs` | Duration of the stage or step, and latency of a model call, when known. |
| `attributes` | At most eight values from a closed key set (`phase`, `exitCode`, `reason`, `decision`, `risk`, `status`, `changes`, `modelCalls`, `sequence`, `inputBytes`, `outputBytes`, `responseStatus`, `cleanup`, `cleanupAttempts`, `generation`, `previousAttempt`, `waitedMs`, `effects`, `source`, `effect`, `round`, `childAttempt`, `reply`, `repair`), each a short name or number. |

An event never carries source code, diffs, prompts, model output, issue text,
review text, tokens, digests, Kubernetes object names or credentials. Unknown
fields are rejected. A journal value outside the contract (for example a new
state name) is dropped from the attributes, never passed through.

## Where the events come from

The producer is a collector inside the console. Components already record
durable, timestamped state in the PostgreSQL journal; logs are not a reliable
correlated source. Every few seconds the collector reads a bounded window of
the journal in one read-only snapshot, derives the events and publishes only
ids it has not published before.

| Journal | Events |
|---|---|
| `intake_revisions` | intake `completed` for every observed revision (step `observed`, attribute `generation`); only the repository, issue, generation and time are readable, never the payload |
| `intake_lane_holds` | intake `waiting`, step `held`, diagnostic `repository-busy`, for each issue the intake holds while another issue's lane of the repository is not terminal ([one lane per repository](repository-lanes.md), migration 0072), dated at the hold's latest renewal (so a hold longer than the window stays shown while active), with attribute `waitedMs` since the hold began. The collector revises the event in place on each poll; a hold released inside the window becomes the same event of kind `completed`, dated at its release. The blocking issue is not readable. Each hold also carries the admission decision of its held revision, through the `flow_console_held_decision` helper (migration 0085): it returns only the decision, never the revision, payload or digest it matches by; a console without its `EXECUTE` grant shows plain holds and reports the journal partial. Optional: read only when the console holds its column grant |
| `admissions` | admission `completed` (`accepted`), `failed` (`rejected`) or `blocked` (`needs-clarification`, `needs-human`, `requires-decomposition`); the first rejection after each merge is the closed issue's revision and becomes a `completed` step `issue-closed`; a rejection that follows that `issue-closed` within 10 minutes, at the same risk and with no other decision in between, is the closed issue's next revision and stays `failed` with step `after-issue-closed`; a rejection that follows the issue's stopped work stays `failed` with step `after-work-stopped`. This applies when its risk is not `critical`, the latest work transition before it is a `failed` or `stopped-safely` event strictly earlier than it, nothing was queued or claimed since, and no admission decision other than a rejection came after that stop. Every rejection in a row after the stop is labelled. Risk tells the two causes of a rejection apart. An ineligible revision (issue closed, or trigger label or authorized actor withdrawn) keeps the evaluation's risk, never `critical`; it usually comes after an operator or the evaluation runner (which removes the label after each refused attempt) withdrew it, and it did not refuse the work itself. Destructive or secret-disclosing work is rejected at risk `critical`, and that rejection stays a plain refusal. The label keeps the plain refusal's event id, and the hub and the page accept an id only once (only events a partial read could leave incomplete are ever revised, on the first complete read: a verification refusal or stop read before its stop record was readable, a failed review verdict read before its findings were, and a failed repair decision read before the repair lineage was), so the first read that sees the rejection decides its label. A rejection read while its work was still running stays `decision` even when that work later stops, and work rows leaving the window do not relabel or duplicate it. After a console restart the history is derived again from the journal alone. A review refusal, or a verification refusal without a stop record (recorded before migration 0050), then carries its last recorded effect time, earlier than its verdict, which the journal does not record, so a rejection in the final seconds before such a verdict is labelled `after-work-stopped`; every other rejection (for example of a reopened issue) stays a plain refusal (step `decision`). The revision content that would tell them apart is not readable, so the window and risk are a heuristic: a reopen refused at the same risk within 10 minutes of the closure would fold into the closure |
| `work_items`, `plans` | planning `completed`; they also map work items to issues |
| `execution_requests` | `waiting` (queued), `stale-wait`, `retried` (attempt > 1), `completed` (candidate captured), `stopped-safely` (stop reason, or `worker-exit-<code>` with an observed exit code; `repair-no-change` for a verification repair child that exited 10, SCC's no-change code, and `generation-no-change` for an initial generation, attempt 1, that exited 10: [no-change exit 10](executor-failure-diagnostics.md#no-change-exit-10)), `blocked` (`lease-lapsed`). A refused candidate capture (migration 0059) shows its stop reason `capture-<reason>` instead of `uncertain`, even after a step-budget exit: `repair-no-change` for a repair whose net tree is unchanged (`capture-repair-unchanged-tree`), `failed` for a refusal of the exported work (`capture-export-size`, `capture-external-review-declaration`, `capture-external-review-scope`, `capture-delta-build`), and `stopped-safely` for every other reason ([capture stops](executor-failure-diagnostics.md#candidate-capture-stops)) |
| `execution_lifecycles` | `started` (claim), lifecycle `phase` on stops, `quarantined` (`cleanup-uncertain`), `degraded` (`cleanup-retried`) |
| `execution_effects` | `progressed` for each acknowledged effect, with its duration |
| `execution_failures` | the exit code of a stop (`worker-exit-22`, `worker-exit-25`), and on a `generation-no-change` stop the attributes `noChange` and `noChangeCounts`, its [no-change diagnostic](executor-failure-diagnostics.md#no-change-diagnostic) (columns `no_change_cause` and `no_change_counts`, migration 0076; a console role provisioned before their grant reads the stop without them), and on a model-failure exit 27 its model call stop, as the diagnostic `model-<stop>` (column `model_stop`, migration 0091), and on a syntax-invalid exit 29 the `failed` diagnostic `generation-syntax` with the attributes `syntaxFile` (base name) and `syntaxLine` ([syntax gate](executor-failure-diagnostics.md#syntax-invalid-exit-29); columns `syntax_path` and `syntax_line`, migration 0106), and on a launcher budget's syntax-refused exit 30 or 31 the `stopped-safely` diagnostic `engine-budget-seconds` or `engine-budget-steps` with the same attributes ([engine budget exits](executor-failure-diagnostics.md#engine-budget-exits-30-and-31), migration 0110) |
| `execution_candidates` | `changes` and `modelCalls` of the candidate, and `trace`, the counts of its [generation step trace](generation-step-trace.md) when it has one (column `generation_trace`, migration 0056) |
| `execution_models`, `model_calls` | generator model calls: `progressed` with latency, `degraded` for a non-200 status or an `ambiguous` or `stopped` call |
| `verification_requests`, `verification_effects` | verification `waiting`, `started`, `progressed`, `completed`, `failed` (`comparison-failed`, `rejected`) or `stopped-safely` (`expired`, `revoked`, `uncertain`), `quarantined` (`cleanup-uncertain`) |
| `verification_stops` | the verifier's stop record of a verification (migration 0050): the stop's database time, used as the `failed` or `stopped-safely` verdict time, and, for a decision refusal (`comparison-failed`), the attribute `decision` naming the repository-tests or candidate rule that refused it: `candidate-failed`, `no-test-change`, `regression`, `test-deleted`, `harness-changed`, `invalid-delta`, `no-failing-test`, `baseline-failing`, `no-cross-report`, `incomplete-evidence`, `candidate-analysis`, `candidate-secret`, `out-of-publication-scope`, `delta-too-large` (the candidate is outside the manifest's publication scope, refused before any pod; migration 0058), `already-satisfied` (a test-only candidate whose new tests already pass on the base code, migration 0067; its verdict is `stopped-safely`, not `failed`) or `uncertain` (the rules' own uncertain decision, distinct from an uncertain stop); and, for an uncertain stop, only `candidate-dependencies-unavailable` (an infrastructure stop: the offline cache lacks an artifact the candidate's dependency update needs, migration 0069), `verification-timeout` or `verification-out-of-memory` (infrastructure stops: the runner observed a run being killed by its timeout or by the out-of-memory killer, migration 0074) or `verification-window` (an infrastructure stop: the signed command's window ended while the runs were going, migration 0108; the reader keeps a decision only on the stop reason that may carry it). Optional: read only when the console holds its column grant; a refusal recorded before 0050, an expiry and a rejection have no stop record and keep the times below |
| `review_runs`, `review_effects`, `review_model_calls` | the same for review (`request-changes` is a verdict, and so is `criterion-conflict`: the review found the acceptance criteria contradictory or unsatisfiable under verification and stopped without a repair, so the factory reads `review-refused` with that cause; see [criterion conflicts](independent-review-controller.md#criterion-conflicts)), with reviewer model call latency. A review that reached its step budget without a verdict stops `stopped-safely` with reason `review-budget-exhausted` ([forced verdict](review-model-guard.md#step-budget-forced-verdict)), so the bar reads *stopped at reviewed: review-budget-exhausted* instead of *uncertain*. A review stopped by its model provider stops `stopped-safely` with its model stop as the reason (`model-provider-rate-limited`, `model-provider`, ...; [model provider stops](review-model-guard.md#model-provider-stops), migration 0093, issue #1650), the same diagnostic a generation's model-failure stop shows, so the factory reads `review-stopped` with that cause and the funnel `review-provider-stopped`. A review whose model answer the response policy refused stops `stopped-safely` with the rule as the reason (`response-policy-verdict-last-line`, `response-policy-tool-arguments`, ...; [response-policy stops](review-model-guard.md#response-policy-stops), migration 0109, issue #1856), so the factory reads `review-stopped` with that cause and the funnel `review-rejected`, as for `uncertain` |
| `publication_requests`, `publication_effects`, `published_records` | publication. A request refused at once before its claim ([terminal refusals](publication-controller.md#terminal-refusals-before-the-claim), migration 0058) is a `failed` verdict with reason `out-of-publication-scope`, `delta-too-large` or `tree-plan-refused`, so the bar reads *stopped at pr-published: out-of-publication-scope* instead of `expired`; `source-unavailable` (the pinned source stayed unreadable within the bounded attempts) and `base-moved` (`main` moved after the candidate's source was read, migration 0071, [main moved since the source](publication-controller.md#main-moved-since-the-source)) are `stopped-safely` like an expiry. Also `quarantined` (`unresolved-effect`) when a failed publication has an effect that was neither acknowledged nor sealed as not sent: the same condition that blocks the release manager. An effect of a failed publication that was resolved more than 120 s after its claim ended was resolved by [reconciliation](publication-reconciliation.md). It is shown as `progressed`, step `reconciled`, diagnostic `completed` or `not-sent`, with attributes `effect` and `reason`. A reconciliation that keeps the quarantine changes no row, so it stays the `quarantined` event. |
| `merge_requests`, `merge_effects` | merge, with the same quarantine rule, and step `reconciled` (attribute `effect=merge`) for an effect resolved by [merge reconciliation](merge-reconciliation.md) more than 120 s after its claim ended. A merge stopped because a required check on the pull request's head concluded as failed is a `failed` verdict (`required-check-failed`, [merge controller](merge-controller.md#a-required-check-failed)), so the bar reads *stopped at merged: required-check-failed*. Its request is inserted already failed, never queued, so it has no `queued` event (one dated at the verdict's own time could sort after the verdict and show the flow as in progress, issue #1299). [CI-failure repair](ci-failure-repair.md) in its current stage only decides and records no round, so it adds no event and the bar still reads *stopped at merged: required-check-failed*; `expired`, `revoked`, `uncertain` and `not-sent` stay `stopped-safely`. The [infrastructure retry](merge-controller.md#infrastructure-retry) record of a head (`required-check-infra-retry`) is step `infra-retry`, kind `retried`, with no verdict, so the flow stays in progress. A re-run that fails again is refused as `required-check-failed`, the `failed` verdict above, so a candidate defect is never hidden as a platform stop. Under `strictChecks`, a stop because checks that are not required failed for good ([merge controller](merge-controller.md#a-check-that-is-not-required-failed)) is inserted already failed too, with no `queued` event: `non-required-check-failed` (a real finding past the bounded wait) is a `failed` verdict, *stopped at merged: non-required-check-failed*, and `non-required-check-infra-failure` (infrastructure the head's one re-run could not clear) is `stopped-safely` |
| `merge_strandings` | merge `blocked`, step `stranded`, diagnostic `merge-stranded`, attribute `reason` (`authority`, `intake`, `execution-profile`, `review-profile`, `review-configuration` or `recipe`), dated at the first observation, for a published pull request an upgrade stranded ([stranded publications](merge-controller.md#stranded-publications), migration 0084); once the release manager superseded it, merge `stopped-safely`, step `superseded`, diagnostic `merge-superseded` (or `merge-supersession-uncertain`), dated at the outcome, a terminal step of the Factory merge station (`merge-stopped`); or merge `completed`, step `merged-outside`, diagnostic `merge-merged-outside`, when the supersession found the pull request merged outside. The blocked event keeps its ID and is refreshed in place when the recorded reason changes. A publication recorded with reason `retried` ([retried publications](merge-controller.md#retried-publications), migration 0089) has no blocked event, only its outcome. The pull request, branch and comment ID are not readable. Optional: read only when the console holds its column grant |
| `execution_engine_metrics` | one `execution/engine` event per listed execution with an [engine self-report](engine-telemetry.md) row (migration 0094, issue #1670), dated at its `observed_at`: the attempt's status and reason, the engine revision and exit kind, the reported and launcher budgets with their agreement, and the bounded counts, usage and time split. `pod_uid` and the stored record are not readable. Optional: read only when the console holds its column grant |
| `review_findings` | on a failed review verdict (`request-changes` or `criterion-conflict`), the attributes `criteria` (the failed acceptance criterion indexes, ascending, joined by `:`) and `findings` (each distinct `category.severity` pair from closed sets, most severe first, joined by `:`, ending in `:more` when the 64-character bound cuts it), from the reviewer's enumerated finding lines ([enumerated findings](independent-review-controller.md#enumerated-findings), migration 0086, issue #1504); every finding of each listed review is read (at most eight per review), independent of the row limit, so a review never shows part of its findings; `/api/factory` shows them on a flow refused at review as `reviewFindings`, and the web console's flow detail lists the failed criteria and the category and severity chips. The reviewer's text (`review_feedback`) is not readable. Optional: read only when the console holds its column grant; a complete read after a partial one revises the published verdict with its findings |
| `tool_calls` (through `execution_models`) | each finished generator tool run (a catalog Tekton pipeline the generator requested): execution `progressed`, step `tool-call`, with its run time as `durationMs` and attributes `sequence` and `status` (`passed`, `failed`, `error`, `timeout`, `abandoned`). Failed builds or tests are a result the generator reads, not a stage failure; an `error`, `timeout` or `abandoned` run is also `degraded` (`tool-error`, `tool-timeout`, `tool-abandoned`). `timeout` (migration 0070, #1194) is a run the controller cancelled because its deadline passed (the tool window, or the generation's remaining time) before the PipelineRun finished; repeated timeouts mean the window is too short for the platform ([generator tools](candidate-runtime.md#generator-tools)). Before 0070 such a run is journaled as `error`. A started run has no event until it finishes. The journal keeps no target module or test counts (the run summary is stored by digest only), and since migration 0076 it keeps the catalog pipeline only for the [no-change diagnostic](executor-failure-diagnostics.md#no-change-diagnostic), so none are shown; today `maven-build-test` is the only offered tool |
| `external_review_rounds`, `external_repair_executions` | external review `started` (step `round`, attribute `round`) when a round is planned; `progressed` (step `child`, attribute `childAttempt`) when the orchestrator derives its child generation; `completed` when pushed, `stopped-safely` (`expired`, `stopped`) or `blocked` (`deadline-passed`) for a round still planned past its deadline, with attribute `status`. On the lane and attempt of the published candidate the round repairs |
| `execution_repairs`, `verification_repair_handoffs` | the attribute `repair` (`verification` or `review`) on a repair child's `execution` `retried` event; a verification repair decision as `verification` step `repair` on the refused attempt: `progressed` when forwarded, `failed` for `terminal-rejection`, `stopped-safely` for any other outcome (diagnostic and attribute `status` name it), with attribute `repair` ([verification-repair](verification-repair.md)). A `terminal-rejection` of a repair child's candidate is the spent [repair budget](verification-repair.md#repair-budgets): diagnostic `repair-budget-spent`, attribute `spent` (the repairs that spent it in attempt order: `verification`, `review`, `verification:review` or `review:verification`). Optional: read only when the console holds their column grants |
| `review_repair_handoffs` | a review refusal whose [repair budget](verification-repair.md#repair-budgets) was spent (`terminal-rejection` of a repair child's candidate) as `review` step `repair`, `failed`, diagnostic `repair-budget-spent` with attributes `repair` (`review`), `status` and `spent`; every other review repair decision stays unshown (a forwarded one shows as the child attempt). The flow ends at the repair station with that cause, triggered by the review verdict, and keeps the verdict's findings. Optional (migration 0112 grants the console a SELECT policy; provisioning grants columns `review_id`, `work_item_uuid`, `outcome`, `created_at`) |
| `external_review_replies` | external review `progressed` (step `reply`, attributes `reply` = `addressed` or `not-applicable`, `reason` = its code, `round` when addressed by a round) for each sent reply and (step `resolve`) each resolved thread, `degraded` (`reply-uncertain`, `resolve-uncertain`) for an unknown outcome; an intent has no event yet. The opaque thread ID only keys the event id and is never shown; thread content, comment and reply body are never read |

The journal records state, not a log, so a few timings are derived:

- A stage starts at its claim (the lifecycle row, or its first effect or
  model call); before that it is waiting.
- Verification and review record no finish time, and their effects are
  Kubernetes object creations acknowledged long before the pods finish (in
  a real journal, verification's last effect came about 55 s before its
  verdict). A passed verification or review therefore ends when the next
  stage's row for the same candidate was created (review, publication),
  which happens from the passed verdict. That is the next stage's queue
  start, so the bar never reaches into the next stage, and it never passes
  the row's expiry. (The claim lease is not used as a bound: on a live
  journal it ended right after the effect acknowledgements.) A verification
  refusal or stop with a stop record (`verification_stops`) ends at the
  verifier's stop time: the refusal is recorded after the pods ran and were
  cleaned up, minutes after the last effect acknowledgement. Otherwise, and
  for any other refusal or stop, at its last observed effect or model call.
- Generator model calls record only their hand-off, so their latency is the
  interval since the previous hand-off (or the model allocation): it includes
  the executor's tool time between calls. Reviewer calls record their own
  start, so their latency is exact.
- A stale wait is a queued stage that has waited longer than
  `console.staleWaitMinutes` (default 10).

## HTTP interface

The console accepts only `GET` and `HEAD`:

| Path | Response |
|---|---|
| `/` | The embedded legacy UI (HTML, CSS and vanilla JavaScript; no external requests). |
| `/pf/` | The experimental PatternFly preview (React, built into the image at image-build time). It uses the same read-only APIs and hash-based views; its Timeline view ports the legacy swimlane chart (stage-coloured spans with the outcome encodings, clustered markers, axis, range and follow controls, filters, funnel, problems list, detail panel, live events feed, work split and legend) onto Server-Sent Events; drag pan/zoom, the per-flow stepper drill-down and the lane progress bars remain legacy-only for now. |
| `/events` | Server-Sent Events. First a replay of the most recent history (up to 5,000 events, `-replay` to change it), then a `ready` event with the cursor, then live events. Events travel in `flows` messages: a JSON array of up to 250 `{cursor, event}` elements (the snapshot's element shape), whose SSE `id` is the cursor of its last element. Browsers dispatch every SSE message as a separate task, so batching keeps a 20,000-event replay under a second; a reconnecting client sends `Last-Event-ID` (or `?since=<cursor>`) and receives only later events. A `gap` event says events after the cursor were already evicted (also on a live stream that fell behind), and the page then keeps a warning that its view is incomplete; `status` events report the source state. Each write batch has a 10-second deadline, so a client that stops reading frees its slot. A resumed stream replays its backlog in batches of at most 1,000 events. At most 32 concurrent streams; a refused page reconnects with a growing delay from its last cursor. |
| `/api/snapshot` | JSON (`ai-sdlc.flow-snapshot/v2`): one page of retained events after `?since=<cursor>` (from the oldest without it), at most `?limit=` events (default 1,000, maximum 5,000), with `next` (the cursor for the following page), `more`, the newest `cursor` and the source status. At most four snapshot requests run at once; further ones get 503. |
| `/api/contract` | The contract `version`, the versions a fixture may use (`accepts`), `stages`, `kinds`, `work` classes, the attribute keys, the `generative` stage/step pairs (every other event is automated) and `workSplit`, how the split is computed. |
| `/api/work` | JSON (`ai-sdlc.flow-work/v1`): the generative and automated split of the retained history, `overall` and per lane (`lanes`, keyed `<repository>#<issue>` or `work-item/<uuid>`): `modelCalls`, `generativeMs`, `automatedSteps`, `automatedMs`, `toolRuns`, `activeMs` (see [What it shows](#what-it-shows)). It shares the snapshot concurrency bound. |
| `/api/factory` | JSON (`ai-sdlc.flow-factory/v1`): the [factory view](#factory-view) of the retained history, read at the source's last observation: `window`, `yield` (counts, the success, first-pass and repair recovery rates, and the delivered flows by production state `inProduction`, `deliveryInProgress` and `deliveryStopped`), `failures` (failed flows grouped by `category`, `station` and `cause`), `flows` (at most 1,000, newest first, each with its outcome, category, cause, trigger, state, attempts, repair origins, station `path` and the `decided` event), `stations` (completed, refused, stopped, WIP, queue and processing p50/p90 and totals, work class), `bottleneck`, `lots` (buckets, deliveries with their merge event id and lead time, lead p50/p90) and `incidents` (total, open, at most 500 items, the held modules `blocked` and the runs `awaitingApproval`, each absent when empty). `funnel` is the [delivery funnel](#delivery-funnel) of every retained flow (`total` and per repository `repositories`), counted before the flow list is bounded; each flow also carries its own `funnel` (`dispatched`, `reached`, and once decided `costMs`, `resolved`, and for a failed flow `class`, `phase` and the no-change `detail`). Each flow carries its [progress bar](#progress-bar) (`milestones`, `progress`), a delivered flow with the outer loop its `production` state, an incident of a delivery stopped after the merge `deliveryStop: true`, and a flow that failed as `generation-no-change` its `noChange` diagnostic when the stop recorded one, and a flow refused at review its `reviewFindings` when the review recorded any, and a flow whose attempts carry an engine self-report its `engine` blocks (each `"selfReported": true`; the document's `engine` totals them, and `engine.efficiency` is the [engine efficiency panel](#engine-efficiency-panel)); `outerLoop` says whether the bars count the outer loop and `productionUrl` is the configured production link (absent when not set). `?lane=<lane>` (a flow lane, for example `os-santiago/quarkus-super-heroes#14`, URL-encoded) returns one flow instead: `{version, window, outerLoop, productionUrl, flow}`, the window covering that lane's events; an invalid lane is 400 and a lane without retained events 404. Only enumerated values, counts, durations, times and the lane, issue and event ids the events already carry. It shares the snapshot concurrency bound. |
| `/api/funnel` | JSON (`ai-sdlc.flow-funnel/v1`): the [delivery funnel](#delivery-funnel) of the retained flows: `{version, window, filter, funnel}`. Optional parameters, each at most once: `repository` (`owner/name`, lowercase, as in a lane), `from` and `to` (RFC 3339; flows dispatched at or after `from` and before `to`; `from` must be before `to`). An invalid or unknown parameter is 400. `funnel` has the counts (`dispatched`, `delivered`, `alreadySatisfied`, `stopped`, `inProgress`, `held`, `decided`), the rates (`rate`, `decidedRate`, `earlyShare`), `earlyStops`, `lateStops`, `earlyCostMs`, `lateCostMs`, `stages` (each with `reached`) and `stops` (every class, in order, with `count`, `early`, `late`, `costTotalMs`, `costP50Ms`, `costP90Ms` and `causes`). It shares the snapshot concurrency bound. |
| `/healthz`, `/readyz` | Liveness, which answers as soon as the process listens, including while it waits for the database; readiness after the first successful journal read. While the journal database has never been reached, `/readyz` returns 503 `journal database not reachable yet; retrying`; once connected and until the first successful read, `source not ready`. |

Every response carries a strict Content-Security-Policy (`default-src 'none'`;
scripts, styles, fonts and connections only from the console itself, images from
the console itself or embedded data), `nosniff`, `no-referrer` and frame denial.
PatternFly entry points are uncached; an existing content-hashed file under
`/pf/assets/` is immutable, while a missing file or asset directory is an
uncached 404. Embedded directories without an `index.html` never produce a
listing. The UI inserts event text only as text, never as HTML.

## Security model

- **Dedicated read-only role.** The console connects as `aisdlc_flow_console`.
  At startup and in every read it checks that it is exactly that role, with no
  inherited role and no superuser, role-creation or row-security bypass; it
  refuses the bootstrap owner and every component credential.
- **Least privilege by column.** The role holds `USAGE` on the schema and
  column `SELECT` on timeline fields only (`store.flowConsoleColumns`):
  identifiers, states, bounded reasons, counts and timestamps. It cannot read
  payloads, receipts, proofs, digests, claim tokens, deltas, model
  observations, pod identities, issue text, review feedback, the outbox or the
  inbox, and it holds no `INSERT`, `UPDATE`, `DELETE`, `TRUNCATE` or `CREATE`
  privilege.
- **Forced row security.** Journal tables force row security per role.
  Migrations `0039_flow_console_reader.sql` and
  `0047_flow_console_work_reader.sql` (tool calls and external review) add
  one `SELECT`-only policy for the console role on each such table it reads; tables without row security
  need only the column grant. A policy grants nothing by itself.
- **Why columns and policies, not views.** The upgrade fence and the initial
  installation inspection accept a closed inventory of ordinary tables only
  (`bootstrapTables`, `upgradeFenceInventory`): a view would make every later
  upgrade and bootstrap fail closed. Column grants plus policies give the same
  exposure without adding a relation.
- **Optional, and withdrawn when off.** The migrator provisions the role only
  when its credential document holds a `flow-console` entry. Removing the
  entry and running the migrator again sets the role `NOLOGIN` and revokes
  every privilege.
- **Network.** The chart refuses `console.enabled` without
  `networkPolicy.enabled`, because no policy would then select the console
  pod and any pod could reach it. The console pod accepts traffic only from
  `console.accessFrom` peers on its port (none by default) and reaches only
  DNS and the database. The internal component policy excludes
  it, so it never reaches a component port.
- **Pod.** Non-root (UID and GID 65532, the distroless `nonroot` user; on OpenShift the platform assigns the UID), `RuntimeDefault` seccomp, no privilege escalation, every
  capability dropped, read-only root filesystem, no volumes and no service
  account token. The image is distroless with the UI embedded in the binary.

## Enable it

### With the installer

1. Install with the flag and `--images auto`. The installer resolves the
   image lock of its checkout from the signed `containers` run on `main`,
   with the console included and its signature verified with the others
   (see [automatic image lock](../installation.md#automatic-image-lock)):

   ```bash
   ./install.sh local --images auto --flow-console ...
   ```

   To pin a lock you resolved yourself, pass its path instead. Resolve it
   with `python3 tools/install_images_auto.py --include-console` (or by hand
   with `python3 tools/install_images.py --run RUN_ID --revision
   FULL_COMMIT_SHA --include-console --output DIR`). Besides the unchanged
   `images.lock.json` this writes `console-images.json`
   (`ai-sdlc.console-images/v1`: the revision and the console digest). The
   installer reads `console-images.json` beside the image lock (or
   `--console-images PATH`) and refuses a pin from a different revision:

   ```bash
   ./install.sh local --images /tmp/reviewed-ai-sdlc-images/images.lock.json --flow-console ...
   ```

   It generates the console's database password with the same generator and
   custody as the component passwords, adds the `flow-console` entry to the
   migrator's `passwords.json`, creates `ai-sdlc-flow-console-database`
   (`uri`, plus `password` for its own consistency checks), and sets
   `console.enabled` and `console.digest` in the Helm values. No credential
   reaches the values, a command line or the output. At the end it prints a
   one-line `kubectl port-forward` hint (see [Reach it](#reach-it)).
2. Running a later install **without** `--flow-console` disables the
   console: the entry leaves `passwords.json`, the migrator sets the role
   `NOLOGIN` and revokes its privileges, and the installer then deletes the
   console's Secret.

The bootstrap `install.sh` forwards the same options, so a remote or
versioned bootstrap accepts `--flow-console` too. The Konflux platform does
not support it yet.

### Manually (Helm only)

1. Add a password for the console to the migrator's credential document
   (`migrator.credentialsSecret`, default `ai-sdlc-database-roles`, key
   `passwords.json`): a `flow-console` entry with 32 to 128 characters of
   `[A-Za-z0-9_-]`, distinct from every component password. Keep every other
   entry unchanged.
2. Create the console's database Secret (`console.databaseSecret`, default
   `ai-sdlc-flow-console-database`) with key `uri`, for example:

   ```bash
   password="$(openssl rand -base64 48 | tr '+/' '-_' | tr -d '=\n')"
   # Add "flow-console": "$password" to passwords.json in ai-sdlc-database-roles, then:
   kubectl -n ai-sdlc-runtime create secret generic ai-sdlc-flow-console-database \
     --from-literal=uri="postgresql://aisdlc_flow_console:${password}@ai-sdlc-postgres:5432/ai_sdlc?sslmode=disable"
   ```

   Never put these values in Git, Helm values, `--set` arguments or CI logs.
3. Enable the console in the installation's chart values and upgrade the
   release. The migrator Job applies migration 0039 (if it is missing) and
   provisions the role:

   ```yaml
   console:
     enabled: true
     digest: sha256:...      # recommended: the flow-console image digest; empty uses :flow-console-<image.tag>
     accessFrom: []          # NetworkPolicy peers allowed to reach it; empty: port-forward only
     pollSeconds: 3
     windowHours: 24
     staleWaitMinutes: 10
     outerLoop: false        # progress bars count built..production-verified (needs delivery-controller)
     productionUrl: ""       # production link of the per-flow view; empty shows none
   ```

With `console.enabled: false` (the default) nothing renders and recorded
installations render byte-identically.

Pin `console.digest` to the digest of a `flow-console` image published by the
`containers` workflow on `main` (its identity artifact is
`console-image-flow-console`). The tag fallback exists for local development;
a tag is mutable, and the installer's image lock does not cover the console
(the installer pins it from `console-images.json`).

### Disable or roll back

To turn the console off with the installer, run the next install without
`--flow-console`. By hand: set `console.enabled: false`, remove the
`flow-console` entry from `passwords.json` and upgrade: the migrator sets the
role `NOLOGIN` and revokes its privileges. Then delete the console's database
Secret.

A migrator image older than this change does not know the observer role, so
restoring one neither disables nor removes it. Before or after such a
rollback, withdraw the role by hand as the bootstrap owner:

```sql
ALTER ROLE aisdlc_flow_console NOLOGIN;
REVOKE ALL ON ALL TABLES IN SCHEMA public FROM aisdlc_flow_console;
REVOKE USAGE ON SCHEMA public FROM aisdlc_flow_console;
```

`NOLOGIN` stops new sessions; the revokes withdraw the privileges. In
PostgreSQL, revoking a table privilege also revokes the matching column
privileges granted by the same grantor (the bootstrap owner, who ran the
migrator), so no column grant remains. Check with
`SELECT count(*) FROM information_schema.column_privileges WHERE grantee='aisdlc_flow_console'`
(expect 0). Leave the role and the
migration 0039 and 0047 policies in place (migrations are not reverted): the policies
admit nothing to a role that cannot log in and holds no grants.

## Reach it

The Service is `ClusterIP` only. From a workstation with access to the cluster:

```bash
kubectl -n ai-sdlc-runtime port-forward svc/ai-sdlc-flow-console 8080:8091
# open http://127.0.0.1:8080/
```

To expose it further, add explicit `console.accessFrom` peers (for example an
authenticating proxy's namespace) and put authentication in front of it. The
console itself has no login: anyone who reaches it can read the timeline.

The port-forward reaches the console container itself, on port 8091, so it
needs no login also when `console.route` is set: the Route and its
oauth-proxy sit in front of the proxy port only (`console.route.proxyPort`,
default 8443), and the console port never
answers 401. If a request through the forward returns
`401 {"error": {"message": "authentication required"}}`, it did not reach
the console: another process on your workstation already listens on that
local port (for example a local model service), and `kubectl port-forward`
reports `address already in use`. Choose a free local port, and check
that kubectl prints `Forwarding from 127.0.0.1:<port> -> 8091`.

On OpenShift, `console.route` exposes it through a Route behind the
OpenShift oauth-proxy sidecar, restricted to one group, and `./install.sh
console` then prints the Route URL
([openshift.md](openshift.md#flow-console-route)). Only members of the
group named in `console.route.group` (required, no default) and cluster administrators
pass the proxy; anyone else who logs in gets 403. `./install.sh openshift up`
creates that group with no members unless `console.route.members` lists
them, so nobody can sign in through the Route until a cluster administrator
adds a user:

```bash
oc adm groups add-users <console.route.group> <user>
```

The access review runs at login only: a user who got 403 before being added
signs in again, and a removed user keeps access until the session
cookie expires (`console.route.cookieExpireHours`).

## Development and demo mode

The same binary replays a recorded fixture of `ai-sdlc.flow-event/v1` JSON
lines instead of reading the journal, so the UI can be developed and
screenshotted without a cluster:

```bash
cd runtime/k8s
go run ./components/flow-console/cmd \
  -fixture components/flow-console/fixtures/evaluation-batteries-29-30.jsonl \
  -fixture-live 10m -listen 127.0.0.1:8091
```

`-fixture-live` shifts the recording to end that long after start and releases
the rest as wall time reaches it, so the "now" line, open bars and live updates
behave as in production. Without it, the fixture is shown at its recorded
times.

For load testing, `-fixture-synthetic N` generates N work items over the last
day instead of reading a file (deterministic, with the batteries' outcome mix,
verification refusals with their decide reason, verification repairs that
deliver or end in a terminal rejection, review change requests, and
`source=synthetic` on terminal events), and `-replay` raises how many
events a new page receives:

```bash
go run ./components/flow-console/cmd -fixture-synthetic 500 -replay 50000 -listen 127.0.0.1:8091
# open http://127.0.0.1:8091/?perf=1 for a timing readout under the timeline
```

For offline classification, `-fixture-documents` replays a fixture exactly
as fixture mode does and writes the console's `/api/factory` and `/api/work`
answers as one JSON object (`{"factory": ..., "work": ...}`) to standard
output, then exits without listening. The documents are read at the newest
fixture event, or at `-fixture-now <RFC 3339 time>`, so the same fixture
always gives the same bytes. The [flow archive](flow-archive.md) uses it to
classify archived flows with this code instead of a copy of it:

```bash
go run ./components/flow-console/cmd \
  -fixture components/flow-console/fixtures/reopened-issue.jsonl -fixture-documents
```

Measured on the reference laptop with headless Chrome at 1600×1000
(software rendering): 500 work items and 23,452 events load in about 0.1 s
after navigation, the first full render takes about 45 ms (60 ms with the
live-events panel open), and scrolling the lane list renders a frame in
about 27 ms on average. Only the lanes in view (plus a small margin) are
drawn, and during the replay the page updates a counter instead of
rendering.

The committed fixture is generated by `tools/flow_console_fixture.py` from the
[battery 29](../evidence/2026-11-25-evaluation-battery-29.json) and
[battery 30](../evidence/2026-11-25-evaluation-battery-30.json) reports. Each
attempt keeps its documented start, total time, model call count, the stage it
reached, and its stop or refusal; the timing inside an attempt is synthesised
deterministically, and stops are named the way the journal collector names
them (for example a log's `model-provider` stop appears as `uncertain` at phase
`start-ready` with a `model-status-502` degradation). Lanes with the attribute
`source=illustrative` (issues 223–228) add states the batteries did not reach:
a quarantined publication, a stale queue wait with uncertain cleanup, an
admission awaiting its author (`needs-clarification`, read as an
`admission-refused` stop since issue #1356) and in-flight work.

The fixture `components/flow-console/fixtures/factory-live-2026-12-01.jsonl`
is the live console's snapshot of the evaluation cluster on 2026-12-01: 182
events for issues 1, 2 and 14 of the public fork
`os-santiago/quarkus-super-heroes`, with only the contract's fields.
`TestFactoryLiveFixture` checks its factory view: #14 delivered; #2
published, its external review repair child refused at verification and the
verification repair ended in `terminal-rejection` (category
`repair-refused`, trigger the verification refusal); #1 refused at
verification. Both refusals carry only `reason=comparison-failed`, so their
cause is `reason-not-recorded`; `TestFactoryVerificationDecision` shows the
same flows with the decide reason (`candidate-failed`, `no-test-change`) once
events carry it.

The fixture `components/flow-console/fixtures/live-battery-35.jsonl` is the
live console's own snapshot (`/api/snapshot?limit=5000`) during evaluation
battery 35 on 2026-11-26: 103 events for issues 276 and 277 of the public
sample repository, with only issue numbers, the repository name, stage times
and counts. Its two verification verdicts are re-derived with the current
rule (verdict at the review's creation, about 53 s after the claim); the
console that recorded it ended them at the claim lease, a third of a second
after the claim. `TestLiveFixturePatterns` checks the patterns it holds: a
delivered lane with a post-merge `issue-closed` step followed by a refusal,
and verification spanning claim to verdict. The screenshots
[flow-console-live-1280.png](flow-console-live-1280.png) (English, light) and
[flow-console-live-es-1280.png](flow-console-live-es-1280.png) (Spanish,
dark) show it at 1280×800.

The fixture `components/flow-console/fixtures/reopened-issue.jsonl` is
derived by `TestReopenedIssueFixture` from a synthetic journal (regenerate it
with `-update-fixtures`): one issue merged, closed (`issue-closed` and one
`after-issue-closed` refusal), reopened and refused at high risk, reopened
and accepted, and merged again with its own closure. The screenshots
[flow-console-reopened-1280.png](flow-console-reopened-1280.png) and
[flow-console-reopened-es-1280.png](flow-console-reopened-es-1280.png) show
one closed flag per merge and the reopen's refusal as a visible failure.

The fixture `components/flow-console/fixtures/refused-then-withdrawn.jsonl`
is derived by `TestRefusedThenWithdrawnFixture` (regenerate it with
`-update-fixtures`) from a journal shaped like issue 46 of a live evaluation
run on 2026-11-27: two attempts, each refused by verification
(`comparison-failed`); after each refusal the evaluation runner removed the
trigger label and admission rejected the new revision, and between them it
re-added the label and admission accepted again. The live console showed the
lane as `admission · rejected`, because the newest event, the second
rejection, was taken as the end of the work. Both rejections now derive as
`after-work-stopped`, and the lane reads `verify · comparison-failed`.

## Real data

![Flow console on a restored evaluation journal](flow-console-real.png)

The screenshots `flow-console-real.png` (1600×1000, live-events panel open)
and `flow-console-real-1280.png` (1280×800) show the console in journal mode
on a local copy of a real evaluation journal: battery 34 on 2026-11-26, nine
issues of the public sample repository `os-santiago/ai-sdlc-sample`
(258–266), eight delivered and the ninth stopped in generation when the
journal was copied. The copy was taken read-only (`pg_dump`, roles without
passwords), restored into a disposable PostgreSQL, brought to this schema by
the migrator with throwaway local credentials, and read as the
`aisdlc_flow_console` role; the copy was deleted afterwards. They contain
only issue numbers, the public repository name, stage times and counts.

Checked against the battery log: every merge time is within 18 s of the
battery's measured end, and the generator model-call counts match exactly
(5 or 6 per issue). The battery log's pull request numbers are not in the
journal's readable columns, so the console does not show them. The ninth
lane appears as `generating` beyond its stage's p90 in *What is wrong now*,
because the copy froze it mid-run.

Three derivation issues were visible only on real data and are fixed:
the post-merge `issue-closed` admission had shown as a refusal on every
delivered lane, intake showed only the closing revision, and a passed
verification looked like a 6-second step (see
[Where the events come from](#where-the-events-come-from)).

## Limits

- The console shows work that started within `console.windowHours` (default
  24 h), at most 5,000 rows per journal table per read; the source badge says
  when a read was truncated. It retains at most 50,000 events in memory and
  rebuilds its history from the journal after a restart. Cursors are local to
  one console process. An open page keeps at most 60,000 events and, for the
  journal source, nothing older than the window plus two hours.
- Stops are named from the journal: the stop reason, the lifecycle phase and an
  observed exit code. The richer names in component logs (for example
  `model-provider` or `export`) are not in the journal and are not shown.
- Pauses that are installation settings (`runtime.paused`, an intake pause or
  a policy freeze) are not journal rows and are not shown as events.
- The status line names an unbound installation (issue #1757). The chart
  passes `AI_SDLC_FLOW_CONSOLE_BOUND_REPOSITORY` (`-bound-repository`): the
  authority policy's repository (any name the policy admits, such as
  `example/.github`), or empty when `runtime.unbound` is set, and then also
  `AI_SDLC_FLOW_CONSOLE_UNBOUND=true` (`-unbound`). In journal mode only that
  explicit signal is shown as "no bound repository"; an empty repository
  without it (an older chart) is an unknown binding and shows nothing. The
  status carries them as `boundRepository` and `unbound`; an unbound console
  naming a repository refuses to start. The console does not filter or scope
  anything by it; that is #1647.
- Repair, build, provenance, promotion and deployment stages are not derived
  yet; their journals can be added to the contract as new stages.
- Tool runs show state and run time only: the tool kind, its target module
  and test or failure counts are not journaled (the summary is kept by
  digest). An external review round shows its replies, but not its item
  count, because the round's items are sanitized review text that the
  console never reads.
- Generator model call latency is an interval between hand-offs (see above).
- The console has no authentication of its own; rely on port-forward or an
  authenticating proxy admitted by `console.accessFrom`.
- Each poll re-reads the whole window. That is cheap at the runtime's current
  scale (tens of work items per day); a much larger installation would need
  narrower windows or an incremental cursor per table.

## Startup

In journal mode the console starts its HTTP listener at once and then
connects to the database. It does not exit while the database is not ready.
It retries with a bounded backoff (1 s, doubling to at most 30 s) and
classifies each failure without reading the driver's text:

| Failure | Behaviour | Log line (once per change) |
|---|---|---|
| No answer (connection refused or timed out, PostgreSQL starting), or a role check that cannot be read | Retried until it succeeds | `flow journal database unavailable; retrying every 1s to 30s until it is reachable` |
| Login refused (wrong password, unknown role, missing database) | Retried for 10 minutes, then the console exits with `flow journal database refused the console's login` | `flow journal database refused the console's login; retrying for up to 10m0s in case its role is not provisioned yet` |
| Database URL that cannot be parsed | Exits at once with `flow console database URL is invalid` | none |
| Connected as any identity other than the dedicated read-only role | Exits at once with `flow console requires its dedicated read-only database role` | none |

A refused login is not fatal at once because PostgreSQL reports a role that
does not exist exactly like a wrong password. On a fresh install the migrator
creates the console's role only after PostgreSQL is up, so failing at once
would bring back the crash loop. After 10 minutes, a credential that is still
refused ends in a visible restart. Once connected the console logs
`flow journal database reachable after N attempts`. While it waits, liveness
answers, readiness is false with the reason above, and the page's source
badge says it is waiting for the database. Earlier images exited with `journal database unavailable`,
so on a fresh install the pod restarted a few times before PostgreSQL was
ready.

## Upgrade and configuration impact

- **Migration `0039_flow_console_reader.sql`** adds only `SELECT` policies that
  name the console role: no table, column, role, grant or row. Like the 0038
  constraint relaxation, it is listed in `store.RelaxationMigrations`, so the
  configuration upgrade fence admits a source catalog without it and the
  upgrade's own migrator Job applies it. Every bridge that admits a fixed
  historical catalog is unchanged.
- **Migration `0047_flow_console_work_reader.sql`** adds only the console's
  `SELECT` policies on `tool_calls`, `external_review_rounds`,
  `external_review_replies` and `external_repair_executions`, and is listed in
  `store.RelaxationMigrations` like 0039. Role provisioning grants the new
  timeline columns (states, round numbers, lineage identifiers, times; never
  digests, object names, review items, comment IDs or payloads; the opaque
  thread ID only keys reply event ids).
  A console reading a database whose roles were provisioned before these
  grants skips those journals, shows every other stage and says so in the
  source badge (`journal-partial`: *some journals not granted yet (tool
  runs, external review, repairs or verification stops)*) until the migrator
  runs again. A truncated window takes
  precedence in the badge (`window-truncated`), so a missing
  `journal-partial` notice during truncation does not prove every journal
  was read.
- **Migration `0050_verification_stops.sql`** adds the empty
  `verification_stops` table (the verifier's stop time and the enumerated
  decide reason of a decision refusal, issue #898), its insert-only verifier
  policy and the console's `SELECT` policy. It adds a table, so it is not a
  relaxation: the configuration upgrade fence admits a source without it by
  its own reviewed list (`store.VerificationStopMigrations`). Role
  provisioning grants the verifier `INSERT (verification_id, decision)` (the
  time is the database clock's) and the console the three columns. A console
  whose roles predate the grant reads a `journal-partial` journal in which
  refusals keep their last-effect time and carry no `decision`. Once the
  grants arrive, the first complete read revises each verification refusal
  or stop published from a partial read (a read that is still partial never
  revises, so it never downgrades a copy from a complete read): it is sent again under the same id, with
  a new cursor, at its stop time and with its `decision`, and the page
  replaces its copy (no console restart needed). The same first complete
  read also revises a failed review verdict published without its findings
  (`review_findings`, issue #1504) and a failed repair decision published
  without the repair lineage (`execution_repairs`, so without its spent
  [repair budget](verification-repair.md#repair-budgets), issue #1876). No
  other event is revised.
  A verifier without the grant still records its stop (the record is
  written under a savepoint and never blocks the stop).
- **Migration `0051_verification_stop_writer.sql`** narrows the verifier's
  `INSERT` policy on `verification_stops` to the transaction that wrote the
  request's failed state, which is the stop itself (issue #902): a stop
  record can no longer be added later, with a fresh time, to a refusal
  recorded earlier (for example before 0050). It also requires a claimed
  request (a claim token). It adds no table, column, grant or row and is
  admitted by the same reviewed list as 0050
  (`store.VerificationStopMigrations`).
- **Migration `0064_delivery_quarantine_clears.sql`** adds the empty
  `delivery_quarantine_clears` table (an operator's clear of a quarantined
  delivery run, issue #1069) and the console's `SELECT` policy on it. Role
  provisioning grants the console only `run_id` and `cleared_at` (never the
  actor or the note). A console whose roles predate the grant reads a
  `journal-partial` journal without clears and without held runs (no `hold`
  event, no `quarantine-cleared` event); the factory andon then still shows
  each quarantine, but cannot see a clear. `/api/factory` stays
  `ai-sdlc.flow-factory/v1` and only gains optional fields
  (`incidents.blocked`, `incidents.items[].module` and `.blocking`), so the
  eval-report fixtures are unchanged.
- **Migration `0065_delivery_approvals.sql`** adds the delivery controller's
  optional approval gate (issue #1077): the run state `awaiting-approval`,
  the effect kind `approval` and the empty `delivery_approvals` table. The
  console needs no new grant: it reads the hold from the approval effect in
  `delivery_effects` (never the approval's actor, note or image), and is
  granted nothing on `delivery_approvals`. `/api/factory` only gains the
  optional `incidents.awaitingApproval`. With the gate off (the default)
  nothing changes.
- **Migration `0066_delivery_drills.sql`** adds the delivery controller's
  failure drills (issue #1094): the effect kind `drill`, the diagnostic and
  rollback cause `drill-smoke-failed`, and the empty `delivery_drills` and
  `delivery_drill_uses` tables. The console needs no new grant: it reads a
  drill from the `drill` effect and the run's cause (never who armed it or
  why), and is granted nothing on the drill tables. `/api/factory` only
  gains the optional `incidents.items[].drill` and `.drillRollbackFailed`,
  `dora.drills` and
  `dora.drillsRolledBack`, so the eval-report fixtures are unchanged. Until
  an operator arms a drill nothing changes.
- **Migration `0067_already_satisfied_decision.sql`** admits the
  verification decision `already-satisfied` in `verification_stops` (issue
  #1100). It only relaxes a check: the console needs no new grant. Such a
  verdict is derived as `stopped-safely` (category `verification-stopped`,
  cause `already-satisfied`); every other decision refusal stays `failed`.
  `/api/factory` is unchanged in shape.
- **Migration `0076_no_change_diagnostic.sql`** adds the nullable
  `no_change_cause` and `no_change_counts` columns to `execution_failures`
  (issue #1331, the [no-change diagnostic](executor-failure-diagnostics.md#no-change-diagnostic)),
  and a `pipeline` column (default empty) to `tool_calls`. That column is the
  run's catalog pipeline, which only the diagnostic reads; the console does
  not show it. It adds no table, role or policy. Role provisioning extends
  the worker's column insert grant on `execution_failures` and its column
  update grant on `tool_calls`, and grants the console the two diagnostic
  columns. The
  configuration upgrade fence admits a source without it by its own reviewed
  list (`store.NoChangeDiagnosticMigrations`). A console whose role predates
  the grant reads every stop as before, without the `noChange` and
  `noChangeCounts` attributes. The event contract stays v3 and only gains
  those two optional attributes; `/api/factory` stays
  `ai-sdlc.flow-factory/v1` and only gains the optional `flows[].noChange`,
  so the eval-report fixtures are unchanged.
- **Migration `0086_review_findings.sql`** adds the `review_findings`
  record (issue #1504, [enumerated findings](independent-review-controller.md#enumerated-findings))
  with a `flow_console_reader` policy; role provisioning grants the console
  its five enumerated columns. The configuration upgrade fence admits a
  source without it by its own reviewed list
  (`store.ReviewFindingMigrations`). A console whose role predates the grant
  reads the journal as partial and every review verdict as before. The
  event contract stays v3 and only gains the optional `criteria` and
  `findings` attributes; `/api/factory` stays `ai-sdlc.flow-factory/v1` and
  only gains the optional `flows[].reviewFindings`, so the eval-report
  fixtures are unchanged.
- **Migration `0094_execution_engine_metrics.sql`** adds the
  `execution_engine_metrics` record ([engine telemetry](engine-telemetry.md),
  issue #1670). It has a `flow_console_reader` policy, and role provisioning
  grants the console every column except `pod_uid` and `record`. The
  configuration upgrade fence admits a source without it through its own
  reviewed list (`store.EngineMetricsMigrations`). A console whose role
  predates the grant reads the journal as partial and shows no engine
  events. The event contract stays v3 and only gains the optional
  `execution/engine` event and its attributes. `/api/factory` stays
  `ai-sdlc.flow-factory/v1` and gains the optional `flows[].engine` and the
  document's `engine` totals. The eval-report factory fixtures and the
  input digests of their golden reports changed only by that block.
- **Engine efficiency panel (issue #1672)** adds `engine.efficiency`
  (`ai-sdlc.flow-factory.engine-efficiency/v1`) to `/api/factory`, derived
  from the same engine blocks. It adds no migration, role, grant, event or
  attribute. `/api/factory` stays `ai-sdlc.flow-factory/v1`. The
  eval-report factory fixtures, regenerated by the console, and the input
  digests of their golden reports changed only by that block.
- **Migration `0091_model_stop_diagnostic.sql`** adds the nullable
  `model_stop` column to `execution_failures` (issue #1634): the model call
  stop a [model-failure exit 27](executor-failure-diagnostics.md#model-failure-exit-27)
  followed, from a fixed set. It adds no table, role or policy. Role
  provisioning extends the worker's column insert grant and grants the
  console and the release manager the column. The configuration upgrade
  fence admits a source without it by its own reviewed list
  (`store.ModelStopDiagnosticMigrations`). A console whose role predates the
  grant reads every stop as before (`worker-exit-27`). The event contract
  stays v3 and `/api/factory` stays `ai-sdlc.flow-factory/v1`: only the
  diagnostic and cause of such a stop change, to `model-<stop>`, so the
  eval-report fixtures are unchanged.
- **Event contract v2**: events now carry `ai-sdlc.flow-event/v2` and the
  `/api/snapshot` document is `ai-sdlc.flow-snapshot/v2`; v1 fixtures still
  replay.
- **Role provisioning** accepts the optional `flow-console` credential; with
  it absent nothing changes for existing installations.
- **Upgrade order**: a console image that reads new columns reports the
  journal as unavailable (the source badge, `journal-unavailable`) until the
  upgrade's migrator Job has re-provisioned the roles and granted them; it
  recovers on the next poll without a restart.
- **Images**: the `containers` workflow builds `flow-console` with the other
  components and publishes its identity as a separate `console-image-`
  artifact class, which `tools/install_images.py` never selects, so installer
  image locks are unchanged.
- **Progress bar** (issue #933): `console.outerLoop` (default `false`) and
  `console.productionUrl` (default empty) are optional; with their defaults
  the chart renders exactly as before. No migration, role, grant, policy or
  event changes: the milestones are derived from the events the console
  already serves. `/api/factory` stays `ai-sdlc.flow-factory/v1` and only
  gains fields (`flows[].milestones`, `flows[].progress`, `outerLoop`,
  `productionUrl`) and the `?lane=` query; the eval-report fixtures were
  regenerated for the new fields. Timeline lanes are 4 px taller to fit the
  bar.
- **Delivery funnel (issue #1341).** `/api/factory` gains the additive
  `funnel` field and `flows[].funnel`; `/api/funnel` is new. Both read only
  the retained events: no migration, journal column, role, grant or policy.
  The class table is fixed; an older client ignores the new fields. The
  no-change cause (#1331) and the criterion-conflict verdict (#1022) are
  read from events once their changes are deployed; before that, those
  stops fall in `generation-no-change` (without detail) and
  `review-rejected`.
