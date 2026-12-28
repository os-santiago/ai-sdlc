# Runtime metrics

The runtime components expose a minimal set of Prometheus metrics: queue depth,
safe stops by diagnostic class, model gateway calls and delivery attempts. They
answer the first operational questions: is work piling up, which stops repeat,
and are model calls failing or slow. Traces, alert rules and dashboards are not
part of this set ([release plan](../releases/release-plan.md) item R4).

## Exposure

Every component that runs the shared HTTP service serves `GET /metrics` in the
Prometheus text format, version 0.0.4. The metrics come from a small in-tree
registry (`runtime/k8s/internal/platform/metrics`), built on the Go standard
library only, so no dependency was added.

- **Component port.** `/metrics` is served on the component's `http` port,
  next to `/healthz` and `/readyz`, in every runtime mode, maintenance
  included. It is read-only: `GET` (and `HEAD` outside maintenance mode,
  where the maintenance boundary refuses every method but `GET`). With
  `networkPolicy.enabled`, the chart's NetworkPolicy admits that port only
  from the relay, so nothing else can scrape it there; with it disabled, the
  components are not isolated and the port is reachable from any pod. Use it
  for debugging with `kubectl port-forward`.
- **Metrics listener.** With `metrics.enabled`, each component also listens
  on `metrics.port` (default 9090), and that listener serves **only**
  `GET /metrics` (Go's pattern matching also answers `HEAD`). A separate
  NetworkPolicy admits the `metrics.scrapeFrom` peers to that port alone. A
  scraper therefore never reaches a component's delivery routes
  (`/internal/...`), which a shared port would expose to it, even though
  those routes check signatures. The chart requires `networkPolicy.enabled`
  for this: NetworkPolicies are additive and only restrict pods that some
  policy selects, so without the internal policy the metrics port could not
  be limited to `scrapeFrom`. The restriction also depends on a network
  plugin that enforces NetworkPolicy, and on any other policy in the
  namespace that admits more.

Scraping needs no authentication change. The endpoints carry only the bounded
series below: no issue text, prompts, model output, repository names,
credentials or error text.

## Metrics

| Metric | Type | Labels | Source |
|---|---|---|---|
| `ai_sdlc_queue_depth` | gauge | `component`, `stage` | Waiting work, sampled from the store every 30 s |
| `ai_sdlc_stops_total` | counter | `component`, `loop`, `stage` | Each "stopped safely" log line |
| `ai_sdlc_model_calls_total` | counter | `role`, `outcome` | Each model gateway call made by the broker |
| `ai_sdlc_model_call_duration_seconds` | histogram | `role`, `outcome` | Duration of those calls |
| `ai_sdlc_deliveries_total` | counter | `outcome` | Each claimed publication or merge attempt, each `required-check-failed`, `non-required-check-infra-failure` and `non-required-check-failed` stop, and each `required-check-infra-retry` re-run (recorded without a claim) |
| `ai_sdlc_publication_reconciliations_total` | counter | `effect`, `outcome` | Each read-only reconciliation of an uncertain publication effect |
| `ai_sdlc_merge_reconciliations_total` | counter | `outcome` | Each read-only reconciliation of an uncertain merge effect |
| `ai_sdlc_merge_attempts_exhausted_total` | counter | none | Publications whose last allowed merge attempt stopped before any send (at most once each; see below) |
| `ai_sdlc_already_satisfied_reviews_total` | counter | `outcome` | Each independent reviewer confirmation of an already-satisfied verification decision (verifier; see below) |
| `ai_sdlc_verification_stop_detail_dropped_total` | counter | `decision` | Each verification stop record written without its already-satisfied review/evidence detail because the detail insert was refused (a verifier role provisioned before the 0079 grants; see below) |
| `ai_sdlc_review_findings_dropped_total` | counter | none | Each committed review rejection recorded without its [enumerated findings](independent-review-controller.md#enumerated-findings) because the findings insert was refused (a verifier role provisioned before the 0086 grants) |
| `ai_sdlc_merge_waiting` | gauge | `reason` | Published pull requests whose latest gate observation (within 30 minutes) waits on each blocker |
| `ai_sdlc_merge_unresolved_review_threads` | gauge | none | Known unresolved review threads on those pull requests |
| `ai_sdlc_merge_stranded_total` | counter | `reason` | Published pull requests the merge loop no longer selects because an upgrade changed what they were recorded under, counted once each by the first unmet part: `authority`, `intake`, `execution-profile`, `review-profile`, `review-configuration`, `recipe` ([stranded publications](merge-controller.md#stranded-publications)); or `retried` for an earlier generation's pull request a retry replaced ([retried publications](merge-controller.md#retried-publications)) |
| `ai_sdlc_merge_parked` | gauge | `reason` | Published pull requests the merge loop has parked: observed `closed`, `merged-outside` the controller, or `refusal-denied` (a required-check-failed stop the journal refused to record) |
| `ai_sdlc_quarantined` | gauge | `journal` | Whether an uncertain effect quarantines the release manager's publication or merge journal, sampled each poll |
| `ai_sdlc_intake_held` | gauge | `reason` | Eligible issues the intake holds after its latest complete scan (see below) |
| `ai_sdlc_intake_readiness_fail_open_total` | counter | `warning` | Eligible revisions the intake recorded without a ready repository: the readiness gate failed open (see below) |
| `ai_sdlc_intake_readiness_inherited_total` | counter | none | Eligible revisions the intake recorded on an earlier base revision's recent ready result while their own base revision was checked for the first time (`readiness-inherited`, see [repository readiness](repository-readiness.md#the-gate)) |
| `ai_sdlc_intake_lane_check_unavailable_total` | counter | none | Eligible revisions the intake recorded without the repository lane check because it could not run (see below) |
| `ai_sdlc_intake_hold_release_failures_total` | counter | none | Complete intake scans that could not release the holds they no longer renewed (see below) |
| `ai_sdlc_intake_authorization_unavailable_total` | counter | `reason` | Eligible dependency advisory issues a scan skipped because their authorization could not be read completely (see [intake authorization](#intake-authorization)) |
| `ai_sdlc_intake_authorization_unavailable_issues` | gauge | none | Issues whose authorization was unavailable in at least 5 scans in a row (see [intake authorization](#intake-authorization)) |
| `ai_sdlc_receiver_rejections_total` | counter | `component`, `operation`, `reason` | Each signed delivery a component's runtime boundary or inbox refused |
| `ai_sdlc_ci_failure_repair_steps_total` | counter | `state` | Each CI-failure repair decision for a failed required check (release manager; see below) |
| `ai_sdlc_candidate_format_total` | counter | `outcome`, `reason` | Each format step outcome at candidate capture (worker; see [candidate format](#candidate-format)) |

### Queue depth

`ai_sdlc_queue_depth{component,stage}` counts queued items that have not
expired. Each component reads only its own queues, with privileges its
database role already holds. Each count reads at most 10,001 rows and is
capped at 10,000. A queue that cannot be read is removed from the output
rather than left at its last value. Check each expected queue on its own:
`absent(ai_sdlc_queue_depth)` stays empty while any other queue is still
reported. For example, for the verifier with independent review:

```promql
absent(ai_sdlc_queue_depth{component="verifier",stage="verification"})
absent(ai_sdlc_queue_depth{component="verifier",stage="review"})
absent(ai_sdlc_queue_depth{component="worker",stage="execution"})
```

Add the scrape target's labels (for example `pod` or `job`) when several
installations share one Prometheus. The sampler logs
`queue depth unavailable: <component> <stage>` once when a queue starts
failing, and `queue depth restored: ...` once when it recovers.

| `stage` | Component | Counts |
|---|---|---|
| `execution` | worker (candidate and verification modes) | `execution_requests` waiting for a claim |
| `verification` | verifier | `verification_requests` waiting for a claim |
| `review` | verifier (independent review enabled) | `review_runs` waiting for a claim |
| `publication` | release manager (publication enabled) | `publication_requests` waiting for a claim |
| `outbox` | orchestrator, worker, verifier, release manager | Signed messages the component produced that the relay has not delivered yet |

### Stops

`ai_sdlc_stops_total{component,loop,stage}` goes up by one wherever a
reconciler logs a "stopped safely" line. `stage` is the same bounded value the
line names:

- worker `candidate`: `execution.DiagnosticStage`;
- worker `repository-readiness`: `unclassified` (a readiness attempt stopped
  without a result: authority lost, its lease lost or the journal
  unavailable; the lease lapses and the next claim retries, see
  [repository readiness](repository-readiness.md));
- verifier `review`: `reviewflow.DiagnosticStage`;
- verifier `verification`: `verificationflow.DiagnosticStage`, including
  `refused-<reason>` for a correct refusal of the candidate;
- release manager `merge`: the merge controller's fixed state, for example
  `merge-quarantined`, `merge-stopped`, `merge-authority-denied`,
  `merge-observation-unavailable`, `merge-observation-expired`,
  `merge-queue-denied` or `merge-gate-manifest`, and `unclassified` when it names none. The log line
  of `merge-stopped` also names the run's stage, for example
  `merge-stopped stage=gate-changed-checks` (`mergeflow.DiagnosticStage`; see
  the [merge controller](merge-controller.md#stopping-before-the-send)).

- release manager `external-review`, with merge enabled: `sweep` (the
  journal sweep of stranded intents failed; it runs whatever the policy says)
  and `policy` (an installed policy file is invalid, so whether the feature
  is enabled is unknown; counted for a pull request waiting on review
  threads; an absent file is the disabled default and counts nothing). Only
  when external review repair is enabled: `configuration` (the credential,
  manifest scope or clients are unavailable) or `unclassified` (see
  [external review repair](external-review-repair.md)).
- release manager `ci-failure-repair`, with merge enabled and a required
  check failed: `policy` (an installed policy file is invalid; an absent
  file is the disabled default and counts nothing). Only when
  [CI-failure repair](ci-failure-repair.md) is enabled: `credential`,
  `configuration` (the merge policy or gate client is unavailable) or
  `unclassified` (the journal or the check-run evidence could not be read or
  bounded). Each such stop leaves the required-check-failed stop to be
  recorded as before.
- release manager `admission-feedback`, only when admission feedback is
  enabled: `configuration` (the publication credential does not build a
  comment writer) or `unclassified` (the journal sweep, begin or finish
  failed). A forge call whose outcome is unknown is not a stop: the step
  records the send `uncertain` in the journal and logs
  `admission feedback: uncertain`, so look there rather than at this counter
  (see [admission feedback](admission-feedback.md)).
- release manager `stop-feedback`, only when admission feedback is enabled:
  `unclassified` (the stop feedback journal's sweep, candidate read, record,
  begin, release or finish failed, or the write fence could not read the
  stop's currency: that send is blocked and its row returns to pending). As for admission feedback, an unknown forge
  outcome is journaled `uncertain` and logged `stop feedback: uncertain`,
  not counted here (see
  [stop feedback](admission-feedback.md#stop-feedback)).
- release manager `readiness-feedback`, only when admission feedback is
  enabled: `unclassified` (the readiness feedback journal's sweep, candidate
  read, record, begin, release or finish failed, or the write fence could
  not be read: that send returns to pending; see
  [readiness feedback](admission-feedback.md#readiness-feedback)).

Model stages embed `modelbroker.SafeFailureStage`. The verifier's
`repair-handoff` loop names the step that stopped (`repairflow.FailureStage`,
issue #1015): `configuration`, `verification-refusal-read`,
`verification-stop-record`, `repair-allowance-unavailable` (the parent's
unused capacity could not be observed; retried next cycle), `repair-command`
or `repair-handoff-record`, and `unclassified` for any other review repair
error. The log line is `repair handoff stopped safely: <stage>`. The other
loops log no diagnostic and use `stage="unclassified"`. They are: verifier
`publication-handoff`; provenance verifier `provenance`
and `promotion-dispatch`; release manager `publication`,
`merged-source-dispatch`, `terminal`, `production-dispatch`,
`promotion` and `planned-release-dispatch`; build controller `build`; and
deployer `deployment` and `deployment-completion-dispatch`.

A refusal is counted as a stop because the log treats it as one. To separate
controller faults from verdicts, filter `stage=~"refused.*"`.

### Already-satisfied confirmations

`ai_sdlc_already_satisfied_reviews_total{outcome}` counts each time the
verifier asked the independent reviewer to confirm an `already-satisfied`
decision (issue #1102, only with verification repair enabled): `confirmed`
(the stop is `already-satisfied`), `disagreed` or `uncertain` (no usable
answer). Since issue #1337 both of the latter record the `no-failing-test`
refusal, so only `confirmed` stops count as resolved; a decision on an
installation without verification repair is never asked and not counted.
Read against `ai_sdlc_stops_total{loop="verification",stage="already-satisfied"}`
and the installed generator model, a rising share of already-satisfied stops
or of disagreements is the sign of a generator that writes passing tests
instead of doing the work.

```promql
increase(ai_sdlc_already_satisfied_reviews_total{outcome="disagreed"}[1d])
```

### Candidate format

`ai_sdlc_candidate_format_total{outcome,reason}` counts each format step
outcome at capture, for a manifest with a
[formatter](project-manifest-installation.md) (issue #1831). The outcome and
reason are the capture line's `format=<outcome>/<reason>` (`none` when an
outcome has no reason). The format evidence is not stored, so this counter is
where a formatter that cannot run on any candidate shows over time:
`skipped/formatter-unavailable` (the formatter is not on the reviewed `PATH`
or cannot execute) and `skipped/infrastructure` (the format pod failed or the
formatter was killed by a signal). Either leaves candidates unformatted;
`failed/formatter-exit` counts captures refused as `capture-format-failed`.

```promql
increase(ai_sdlc_candidate_format_total{outcome="skipped",reason=~"formatter-unavailable|infrastructure"}[1d]) > 0
```

### Model calls

`ai_sdlc_model_calls_total{role,outcome}` and
`ai_sdlc_model_call_duration_seconds{role,outcome}` record each request the
broker sends to the model gateway sidecar. `role` is `generator` (candidate
and repair generation, in the worker), `reviewer` (independent review, in
the verifier) or `reviewer-confirmation` (the reviewer's one-call
confirmation of an already-satisfied decision, below — kept apart so it
never mixes into the review calls' series). The histogram buckets are 1,
2.5, 5, 10, 20, 30, 60, 90, 120, 180, 300, 450 and 600 seconds.

| `outcome` | Meaning |
|---|---|
| `success` | A valid assistant completion |
| `timeout` | The call deadline or a transport timeout ended the call |
| `canceled` | The caller canceled the call before its deadline (for example on shutdown) |
| `transport` | Connection or transport failure |
| `status-4xx`, `status-5xx`, `status-other` | The gateway answered a non-200 status |
| `invalid-response` | A 200 answer the broker refused (media type, size, encoding or shape) |
| `rejected` | Refused before any request was sent |
| `request-too-large` | The gateway answered 413: the request does not fit the upstream's request limit even with earlier tool results compacted ([upstream request limits](model-gateway-adapters.md#upstream-request-limits)) |

The durable record of each call stays in `model_calls` and
`review_model_calls`. The gateway's own `model-call` log events add token
counts and the gateway-side reason; those are not metrics.

### Deliveries

`ai_sdlc_deliveries_total{outcome}` counts the release manager's claimed
attempts: `published` (a pull request was opened), `publication-stopped`,
`merged` and `merge-stopped`. It also counts `required-check-failed`: a
publication stopped because a required check failed for good, recorded as a
failed merge request without a claim (see the
[merge controller](merge-controller.md#a-required-check-failed)). It counts
`required-check-infra-retry` when the failed jobs of a required check that
failed on infrastructure were re-run
([infrastructure retry](merge-controller.md#infrastructure-retry)); a re-run
that fails again counts as `required-check-failed`, and its log line names
`infra-retry-exhausted` with the signature. Under `strictChecks` it counts
`non-required-check-infra-failure` and `non-required-check-failed`: a
publication stopped because checks that are not required failed for good,
on infrastructure that the head's one re-run could not clear, or with a
real finding past the bounded wait
([a check that is not required failed](merge-controller.md#a-check-that-is-not-required-failed));
the re-run of such checks counts as `required-check-infra-retry`. Idle cycles and standing quarantine are polled states, not
attempts, and are not counted.

### Publication reconciliations

`ai_sdlc_publication_reconciliations_total{effect,outcome}` counts each
[reconciliation](publication-reconciliation.md) step of an uncertain
publication effect. `effect` is `tree`, `commit`, `branch` or `pull-request`.
`outcome` is `completed`, `not-sent`, `mismatch`, `unavailable`, `unplanned`,
`unproven` or `base-moved` (the planned pull request on a moved base, a known
effect; issue #1265).
Together with the bounded log line, this counter is the record of attempts that
leave an effect quarantined. To alert on a quarantine that keeps failing
reconciliation:

```promql
increase(ai_sdlc_publication_reconciliations_total{outcome=~"mismatch|unplanned|unproven"}[1h]) > 0
```

### Merge reconciliations

`ai_sdlc_merge_reconciliations_total{outcome}` counts each
[reconciliation](merge-reconciliation.md) step of an uncertain merge effect.
`outcome` is `completed`, `not-sent`, `mismatch`, `unavailable`, `unplanned` or
`resolved` (another replica or an operator resolved the effect first).

Every outcome except `unavailable` and `resolved` needs an operator.
`mismatch` and `unplanned` keep the quarantine. `completed` and `not-sent` lift
it, but leave a work item and an issue to follow up: after `completed` the work
item stays `running` and the change has no build of its own; after `not-sent` the
pull request stays open and the issue needs re-delivery (see
[follow-up after a resolution](merge-reconciliation.md#follow-up-after-a-resolution)).
One alert covers all four:

```promql
increase(ai_sdlc_merge_reconciliations_total{outcome=~"completed|not-sent|mismatch|unplanned"}[1h]) > 0
```

A persistent `unavailable` shows as the quarantine gauge staying at `1` (below).

### CI-failure repair

`ai_sdlc_ci_failure_repair_steps_total{state}` counts each
[CI-failure repair](ci-failure-repair.md) decision of the release manager,
made only when the feature is enabled and a required check failed for good on
a published pull request's expected head. `state` is one of `disabled`,
`round-open`, `budget-exhausted`, `lineage-refused`, `plan-ready` and `derived`
(`cifailureflow.States`); any other value is recorded as `other`. A step that
stopped safely counts in `ai_sdlc_stops_total{loop="ci-failure-repair"}`
instead. With the feature off, each failed required check the merge loop sees
counts `state="disabled"` and nothing is read.

### Merge attempts exhausted

`ai_sdlc_merge_attempts_exhausted_total` counts each publication whose last
allowed merge attempt (`store.MergeAttempts`, 3) stopped before any merge request
was sent. Earlier pre-send stops are retried automatically, with a growing wait
(see the [merge controller](merge-controller.md#stopping-before-the-send)). After
the last one the publication is never attempted again, and the stop log line
ends in `attempts=exhausted`. The pull request stays open and the issue needs
re-delivery, so every increase needs an operator. The counter is reported by
the run that stopped the last attempt, so it counts at most once per
publication and can miss one: a last attempt that expires while queued (for
example while another replica holds the claim), or whose stop is classified
later by expiry, is not counted. The complete list is the publications with
three `not-sent` merge requests in the journal. Alert on increases:

```promql
increase(ai_sdlc_merge_attempts_exhausted_total[1h]) > 0
```

### Merge waits

The release manager keeps, for each published pull request it observes, the
latest [gate wait](merge-controller.md#waiting-for-the-gate). After every merge
poll, `ai_sdlc_merge_waiting{reason}` counts the pull requests whose latest
wait is still current, holds each reason
(`native-protection-insufficient`, `checks-not-passed`,
`review-changes-requested`, `review-threads-unresolved` and
`native-merge-not-ready`; 0 when none does).
`ai_sdlc_merge_unresolved_review_threads` sums their known unresolved review
thread counts. A pull request with more than 100 threads counts under
`review-threads-unresolved` but adds no thread count.

A wait is current for 30 minutes, or for three estimated selection cycles
(tracked pull requests times the time between polls) when that is longer,
capped at a day, so a waiting pull request still counts between its turns
however long the backlog. A pull request's wait ends when the gate next
observes it ready, closed or merged; `ai_sdlc_merge_parked{reason}` then
counts it while it is parked (`closed`, `merged-outside` or `refusal-denied`). A poll that handles a queued request, a reconciliation or a stop, or
observes another pull request, changes nothing, so the gauges do not drop
while a pull request still waits. Unknown reasons are dropped, not recorded.
When the merge loop cannot run because its credential or runtime is
unavailable, the series are removed. ai-sdlc cannot resolve review threads, so
a pull request held by them needs a person:

```promql
min_over_time(ai_sdlc_merge_waiting{reason="review-threads-unresolved"}[30m]) >= 1
```

### Quarantine

`ai_sdlc_quarantined{journal}` is `1` while an uncertain effect of a failed
request quarantines the journal, and `0` when none does. `journal` is
`publication` (sampled every publication poll, 5 s) or `merge` (every merge poll,
60 s, only when merge is enabled). A journal that cannot be read, or whose loop
cannot run because the credential or the merge runtime is unavailable, is removed
from the output rather than left at its last value. A merge quarantine does not make
the release manager unready, so this gauge, not the readiness probe, is the
signal:

```promql
max_over_time(ai_sdlc_quarantined{journal="merge"}[15m]) == 1
```

### Intake holds

`ai_sdlc_intake_held{reason="repository-busy"}` is the number of eligible
issues the intake holds after its latest complete scan, because another
issue's lane of the same repository is not terminal
([one lane per repository](repository-lanes.md)). `reason` is
`repository-busy` for these holds (`repository-not-ready` is described below). It is set after each complete scan, so an incomplete scan
keeps the previous value. A hold is expected while the earlier lane runs.
The lane check's limits are idle bounds, not a total hold time: each one
restarts while the lane works (a claimed generation holds until its command
expires plus five minutes; a delivery run's limit counts from its last
update, which its renewals move). A hold that lasts much longer than a
delivery deserves a look: it can be a quarantine that waits for
reconciliation or a person, a pull request awaiting its merge (up to 4 hours
of silence), or simply active work. The alert alone does not prove a
quarantine:

```promql
min_over_time(ai_sdlc_intake_held{reason="repository-busy"}[2h]) >= 1
```

`ai_sdlc_intake_lane_check_unavailable_total` counts eligible revisions the
intake recorded without the lane check because it could not run (no lane
grants before role provisioning ran again, or the query failed). The check
fails open, so one lane per repository is not enforced for those revisions;
the intake also logs a warning. Any increase needs attention:

```promql
increase(ai_sdlc_intake_lane_check_unavailable_total[1h]) > 0
```

`ai_sdlc_intake_held{reason="repository-not-ready"}` counts the issues held
because the repository is not ready at its base revision, or while its
readiness is being checked ([repository readiness](repository-readiness.md)).
A hold that lasts is expected while the base branch is red; it ends by
itself once a fix moves the base revision or an operator re-checks.

`ai_sdlc_intake_readiness_fail_open_total{warning}` counts eligible
revisions recorded without a ready repository because the readiness
machinery could not decide: `readiness-error` (every attempt ended in an
infrastructure error), `readiness-unclaimed` (no worker claimed the request
within 10 minutes), `readiness-overdue` (unfinished one hold bound after
the request, or the issue held as checking for longer than one hold bound
across base revisions; the bound follows the manifest's plan, see
[repository readiness](repository-readiness.md#the-gate)) or `gate-unavailable` (schema or grants older than migration
0078). The intake logs a warning per issue. Any increase needs attention:

```promql
increase(ai_sdlc_intake_readiness_fail_open_total[1h]) > 0
```

`ai_sdlc_intake_readiness_inherited_total` counts eligible revisions
recorded on an earlier base revision's recent ready result while their own
base revision was checked for the first time. It measures how often
inheritance spares a delivery the wait for a whole attempt, and how many
issues could have started on a base revision before its own result.

`ai_sdlc_intake_hold_release_failures_total` counts complete scans that
could not release the holds they no longer renewed (for example the intake
lost its update grant on `intake_lane_holds`). `ai_sdlc_intake_held` keeps
its previous value after such a scan, because the real count is unknown; the
next complete scan retries the release.

### Intake authorization

With the dependency disposition gate on, the intake reads the authorization
of every eligible issue whose body reports a dependency finding: the
authorizing label event and one GraphQL read of the body's author, last
editor and last edit time
([vulnerability intake](../architecture/vulnerability-intake.md#authorization)).
A rate limit stops the scan and backs it off, as for any GitHub read. Any
other failure skips that one issue: nothing is recorded for it, and its hold
and its open dependency disposition stay as they were, while the rest of the
scan and its end-of-scan releases go on without it.

`ai_sdlc_intake_authorization_unavailable_total{reason}` counts the skipped
issues per scan. `reason` is `label-event` (the authorizing label event
could not be read, or was another event), `authorship` (the GraphQL read
failed, was incomplete or named another issue), `body-mismatch` (the GraphQL
body differs from the REST body, byte for byte) or `updated-mismatch` (the
GraphQL read saw another version of the issue). Each skip also logs one
warning line with the issue number and the reason. An occasional skip
clears at the next scan; a steady rate does not:

```promql
sum(increase(ai_sdlc_intake_authorization_unavailable_total[1h])) > 10
```

This rate rule is the backup of the gauge below, which is kept in memory
and starts again from 0 when the intake restarts.

`ai_sdlc_intake_authorization_unavailable_issues` counts the issues whose
authorization was unavailable in at least 5 scans in a row. The intake logs
the issue and the reason once, when the issue reaches 5. The chart ships no
alert rule; the recommended one is:

```promql
min_over_time(ai_sdlc_intake_authorization_unavailable_issues[30m]) > 0
```

While it fires, the issue keeps whatever it held when its reads began to
fail. That includes a terminal `dependency-not-affected` hold: an issue held
at alert time may carry a `not_affected` verdict that a revoked
authorization or an unauthorized edit since would have released, because the
intake cannot read the facts that would release it. An open disposition is
released (`disposition-expired`) by the first scan that reads the issue past
its expiry. To act:

1. Fix the cause named in the log line: GitHub's GraphQL API or the
   intake's credential (`authorship`, `label-event`), or an issue whose REST
   and GraphQL answers disagree (`body-mismatch`, `updated-mismatch`, usually
   an edit in flight that the next scan reads consistently).
   Once the reads succeed, the next scan decides the issue on its current
   facts: a refused authorization releases the hold.
2. Re-apply the trigger label (remove it and add it again) when the issue
   should be decided again as a new request: it gets a new label event and
   a new content revision. This does not help while the reads still fail.
3. Or turn the gate off for the installation, which serves one repository
   (`AI_SDLC_INTAKE_DEPENDENCY_DISPOSITIONS` not `true`): the intake then
   reads no authorization, every issue goes through without a disposition,
   and terminal rows stay as history.

### Receiver rejections

`ai_sdlc_receiver_rejections_total{component,operation,reason}` counts each
signed delivery the receiving component refused, and the component logs one
`delivery rejected` line with the same fields. `operation` is a name from the
authority operation catalog, or `other` for any other path; request, envelope
and error text are never recorded. `reason` is one of:

- `operation-not-enabled`: the runtime boundary refused a catalog operation
  the component's installed capability flags do not enable. The boundary
  admits exactly `POST /internal/<operation>` for the operations the relay
  delivers, so under a consistent installation this means the relay and the
  receiver run with different flags.
- `runtime-in-maintenance`: the boundary refused any other path or method.
- `unknown-operation`, `policy-unavailable`, `identity-unavailable`,
  `invalid-envelope`, `authority-denied`, `event-conflict`,
  `delivery-unavailable`: the signed inbox's own error codes.

The relay records the receiver's code in the outbox row's `last_error` as
`receiver_rejected:<code>` when the answer carries one of these codes, and as
`receiver_rejected` otherwise.

```promql
increase(ai_sdlc_receiver_rejections_total[15m]) > 0
```

## Cardinality

Every label value is bounded twice:

1. **Allowlists.** `component`, `loop`, `role`, `effect`, `outcome`, `journal`,
   `reason`, `operation`, `state` and the queue `stage` accept only fixed values. The stop `stage` accepts only the output
   of the diagnostic functions above, each of which returns a fixed constant
   or `unknown`.
2. **Registry.** Any value outside its allowlist, or outside
   `^[a-z0-9][a-z0-9._-]{0,79}$`, is recorded as `other`. Each metric also
   holds at most 256 label sets and folds any further set into the all-`other`
   one.

Expected series per component:

| Metric | Upper bound | Typical |
|---|---|---|
| `ai_sdlc_queue_depth` | 3 | 1 to 3 |
| `ai_sdlc_stops_total` | 256 | Fewer than 20: one per stop class actually seen |
| `ai_sdlc_model_calls_total` | 27 | Fewer than 8 |
| `ai_sdlc_model_call_duration_seconds` | 27 label sets × 16 lines | Fewer than 8 label sets |
| `ai_sdlc_deliveries_total` | 5 | 4 to 5 |
| `ai_sdlc_publication_reconciliations_total` | 20 | Fewer than 4 |
| `ai_sdlc_merge_reconciliations_total` | 6 | Fewer than 3 |
| `ai_sdlc_merge_waiting` | 5 | 5 (release manager only) |
| `ai_sdlc_merge_unresolved_review_threads` | 1 | 1 (release manager only) |
| `ai_sdlc_merge_parked` | 3 | 3 (release manager only) |
| `ai_sdlc_merge_stranded_total` | 6 | 0; 1 after an upgrade that changed images (`review-configuration`) while pull requests waited (release manager only) |
| `ai_sdlc_already_satisfied_reviews_total` | 3 | Fewer than 3 (verifier only) |
| `ai_sdlc_verification_stop_detail_dropped_total` | 2 | 0: a verifier still on pre-0079 grants is a provisioning bug, not steady state (verifier only) |
| `ai_sdlc_review_findings_dropped_total` | 1 | 0: a verifier still on pre-0086 grants is a provisioning bug, not steady state (verifier only) |
| `ai_sdlc_quarantined` | 2 | 2 (release manager only) |
| `ai_sdlc_intake_held` | 2 | 2 (intake only) |
| `ai_sdlc_intake_readiness_fail_open_total` | 4 | 4 (intake only) |
| `ai_sdlc_intake_readiness_inherited_total` | 1 | 1 (intake only) |
| `ai_sdlc_intake_lane_check_unavailable_total` | 1 | 1 (intake only) |
| `ai_sdlc_intake_hold_release_failures_total` | 1 | 1 (intake only) |
| `ai_sdlc_intake_authorization_unavailable_total` | 4 | 0 under a healthy installation (intake only) |
| `ai_sdlc_intake_authorization_unavailable_issues` | 1 | 1 (intake only) |
| `ai_sdlc_receiver_rejections_total` | 256 | 0 under a healthy installation |
| `ai_sdlc_ci_failure_repair_steps_total` | 6 | 1 (`disabled`) unless the feature is enabled (release manager only) |
| `ai_sdlc_candidate_format_total` | 105 | Fewer than 4, and none without a formatter (worker only) |

Counters reset when a process starts: use `rate()` and `increase()`. A
labelled series appears only at its first increment, with no earlier zero
sample, so `increase()` does not count that first event: a single stop after
a restart shows only as a new series with value 1. To catch it, also alert on
series that were absent a window ago, for example
`ai_sdlc_stops_total unless ai_sdlc_stops_total offset 10m`.

## Enabling scraping

Metrics stay off by default. With the default values nothing renders, and
installations recorded before this setting render byte-identically. The
installer does not set these values yet; add them to the chart values of the
installation.

```yaml
metrics:
  enabled: true
  port: 9090                 # must differ from every component port
  scrapeFrom:                # required: the peers allowed to scrape
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: monitoring}
  podMonitor: {enabled: false, interval: 30s}
```

Enabling metrics adds `AI_SDLC_METRICS_ADDRESS` and a `metrics` container port
to each runtime Deployment, so those pods restart once. It also adds the
`<release>-metrics` NetworkPolicy. It requires `networkPolicy.enabled`
(the chart refuses metrics without it), so every pod it selects is already
isolated for ingress, and it adds the metrics port and nothing else. The chart refuses an empty `scrapeFrom`, because a NetworkPolicy rule
with no peers admits every source. It also refuses a `port` that collides with
a component or sidecar port. It cannot judge a peer's breadth: an entry such as
`{namespaceSelector: {}}` admits every pod in every namespace, so name the
monitoring namespace and pods explicitly.

### kind

A plain Prometheus in a `monitoring` namespace can discover the pods by their
labels and the `metrics` port name:

```yaml
scrape_configs:
  - job_name: ai-sdlc
    kubernetes_sd_configs:
      - role: pod
        namespaces: {names: [ai-sdlc-runtime]}
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_name]
        regex: ai-sdlc-k8s-runtime
        action: keep
      - source_labels: [__meta_kubernetes_pod_container_port_name]
        regex: metrics
        action: keep
```

`ai-sdlc-k8s-runtime` is the pod label `app.kubernetes.io/name` (the chart
name, unless `nameOverride` is set). If
the Prometheus Operator is installed, set `metrics.podMonitor.enabled: true`
instead. To check by hand without enabling anything, use the kubeconfig the
local installer wrote (it does not change the default context; see
[installation](../installation.md)):

```bash
kubectl --kubeconfig ~/.local/state/ai-sdlc/<cluster>/kubeconfig \
  -n ai-sdlc-runtime port-forward deploy/ai-sdlc-worker 8083
curl -s localhost:8083/metrics
```

### OpenShift

Enable [monitoring for user-defined projects][uwm] (`enableUserWorkload: true`
in the `cluster-monitoring-config` ConfigMap). Then install with:

```yaml
metrics:
  enabled: true
  scrapeFrom:
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: openshift-user-workload-monitoring}
  podMonitor: {enabled: true}
```

User workload monitoring scrapes the PodMonitor from the
`openshift-user-workload-monitoring` namespace, which is the peer the
NetworkPolicy admits. The metrics then appear under **Observe → Metrics** for
the runtime namespace.

[uwm]: https://docs.openshift.com/container-platform/latest/observability/monitoring/enabling-monitoring-for-user-defined-projects.html

## Not covered yet

- Lease expiries, gate denials and budget consumption (audit gap 3.2).
- Traces with correlation IDs, alert rules and dashboards (R4).
- No end-to-end scrape has been recorded on a live cluster yet; the chart
  output and the endpoints are covered by tests only.
