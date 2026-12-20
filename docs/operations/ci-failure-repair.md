# CI-failure repair

Status: **off by default.** With the policy enabled, the release manager reads the structured evidence of a failed required check, decides whether one bounded repair round may start, records that round and hands it off through the [external review repair](external-review-repair.md) pipeline. The outcome is the round's: the merge journal waits while it is open, a push puts the publication back on its merge path, and an ended round leaves the [required-check-failed stop](merge-controller.md#a-required-check-failed).

## Problem

In-cluster verification runs the tests the project manifest selects, for example Maven unit tests with `-Dtest=!*IT`. A repository's own CI can cover more than that: integration tests, other modules, other platforms. When a required check of the published pull request then fails, the merge controller stops the publication with `merge-required-check-failed` and the flow ends there ([merge controller](merge-controller.md#a-required-check-failed)).

Example: quarkus-super-heroes#82 passed in-cluster verification and the independent review, and was published as pull request #84. Its required `build` check then failed. The failsafe integration tests (`VillainResourceIT`) used fixtures that the new validation rejects, and in-cluster verification had not run them.

CI-failure repair lets the factory learn from that check in a bounded way, with no new authority: one repair round per publication, fed only with structured evidence, and checked by fresh verification and a fresh independent review before anything is pushed.

## Trigger

The trigger is a merge gate observation with `requiredCheckFailed` on the expected head: a required check from its required app whose newest run concluded `failure`, `timed_out`, `action_required` or `startup_failure`, with no run of that check still pending ([merge controller](merge-controller.md#a-required-check-failed)). A pending, cancelled, stale, neutral or skipped check, a failed check that is not required, and a failed commit status never trigger it. Neither does a failure that the [infrastructure retry](merge-controller.md#infrastructure-retry) classifies as infrastructure while its one re-run is pending: it is re-run, not repaired. Every refusal still reaches the step: a failure without an infrastructure signature, a re-run that never showed within the register window, and the re-run's own failure, even one that matches a signature again, are all refused as `required-check-failed`, so a candidate defect is never hidden from repair.

The merge controller calls the step (`mergeflow.Runtime.RequiredCheckFailed`) right before it signs and records the refusal. The step has at most 10 seconds (`mergeflow.RequiredCheckFailedTimeout`); the controller stops waiting at that deadline even for a step that ignores its context, so the gate observation is still fresh enough to sign afterwards. The merge journal always decides the outcome: `RefuseMerge` records the stop unless a repair round of the publication is planned and before its deadline, in which case the publication waits (`store.ErrMergeRoundOpen`).

## Evidence

The evidence comes only from documented, structured GitHub REST fields, read with the merge gate's read-only client and the publication credential the gate already uses (`checks: read`). No new permission is needed (`mergegate.Client.FailedChecks`):

| Field | Endpoint |
|---|---|
| The failing required check names, from the reviewed merge policy, and each newest failed run's conclusion | `GET /repos/{owner}/{repo}/commits/{head}/check-runs?filter=latest` |
| The run's `output.summary` and `output.annotations_count` | `GET /repos/{owner}/{repo}/check-runs/{id}` |
| Annotations: `path`, `start_line`, `annotation_level`, `title`, `message` | `GET /repos/{owner}/{repo}/check-runs/{id}/annotations?per_page=50` |

It never reads a job log, a workflow artifact or any Actions API. The pull request must be open at the expected head before and after the read.

Bounds (`cifailure.Build`), the same as the [verification failure summary](verification-failure-summary.md):
- at most 5 failing required checks, in merge policy order;
- one page of at most 50 annotations read per check. A run that reports more is read without annotations, and the evidence is marked truncated. Only `failure` and `warning` annotations are kept, at most 8 per check;
- every text first loses its terminal escape sequences, as in the verification failure summary, then goes through `externalreview.Sanitize`. That removes HTML comments, `<details>` blocks, tags, control, format and private-use characters, so the rules are the external review ones. The text is then rewritten to printable ASCII (`failuresummary.CleanTestMessage`; non-ASCII characters are removed, not the whole text). A title is cut to a compiler message's bound: its first line, 160 bytes. An annotation message or a summary is cut to a test failure message's bound: 600 bytes and 6 lines. A text the secret scanner would rewrite (`failuresummary.CredentialShaped`) is dropped whole. The scanner checks it as reported, with white space collapsed, as sanitized and as kept, so a token that straddles a cut can neither escape the check nor leave a prefix behind. A single text over 64 KiB (GitHub allows a 65535-character summary) is dropped alone;
- a path is kept only when it is a clean relative path;
- the encoded evidence fits 3072 bytes. Annotation messages go first, then summaries, then annotations. A check name is never dropped.

`cifailure.Items` renders each failing check as one repair item in the external review item shape. The ID is `CHECK_` followed by 24 hex digits of the digest of the check name, so it never collides with a review thread ID (`PRRT_...`). The path and line are the first annotation that names a source location. The text has a fixed layout. The items reach the generator only as JSON inside the external review fence (`externalreview.Fence`), which names the item kind so check items are described as failing checks, not review comments.

### What GitHub provides for a Maven failure

For quarkus-super-heroes#84 (observed 2026-12-15), the required `build` check is a GitHub Actions job. Its check run has `output.summary: null`, `output.title: null` and exactly one annotation: the runner's own `path: ".github", start_line: 2245, annotation_level: "failure", title: "", message: "Process completed with exit code 1."`. The workflow uploads no artifacts. The failed step's name is only in the Actions jobs API, which this feature does not read.

So structured evidence for a plain Maven workflow names the failed check and nothing more. The failing test identifiers (`VillainResourceIT`) appear only in the job log. Extracting them from the log would be log scraping, which this feature refuses. The evidence improves when the repository's workflow publishes its test report as check-run annotations or a summary, for example with a JUnit report action that writes one annotation per failing test (path, line, title naming the test, message with the assertion). `Build` keeps those as they come, within the bounds above. Without them, the round runs on the check name alone and relies on the generator and fresh verification. The `annotations=` and `summaries=` counts in the log line show which case applies.

## Decision

`cifailureflow.Planner.Step` decides from the publication's external review repair lineage (`store.ExternalRepairRounds`), so there is one lineage per publication. The external review page explains [Planning and derivation](external-review-repair.md#planning-and-derivation) and [Merge](external-review-repair.md#merge). Each step ends in one of these states:

| State | Meaning |
|---|---|
| `disabled` | The policy is off. The step read nothing; the decision is still counted, so the metric shows failed required checks the feature could have acted on |
| `round-open` | A repair round of the publication is planned and before its deadline. No forge read; the merge journal turns the refusal into a wait |
| `budget-exhausted` | The publication already had its CI-failure round, an earlier round ended without a push, or the lineage already holds 3 rounds (`externalreview.MaxRoundsLimit`). No forge read |
| `lineage-refused` | The observed head is not the chain head: the published head, or the last pushed round's result (`externalreview.AuthorizeChain`) |
| `plan-ready` | One round may start with the evidence read, but no signing identity is installed, so nothing is recorded |
| `derived` | One round was recorded (`store.PlanCIFailureRound`) and handed to the orchestrator as the shared signed derivation (`externalreviewflow.HandOff`), or a round recorded before a crash was handed off now |

An invalid policy, an unreadable journal, and evidence that cannot be read or bounded all stop the step safely. The merge controller then records the stop as before. Nothing is fail-open: every path that is not a recorded round ends in `required-check-failed`.

The release manager logs one bounded line per decision, with a fixed state and counts only:

```text
ci failure repair: plan-ready pull_request=84 checks=1 annotations=1 summaries=0 truncated=false
```

It counts the decision in `ai_sdlc_ci_failure_repair_steps_total{state}` ([metrics](metrics.md#ci-failure-repair)). A failed step logs `ci failure repair stopped safely` (`: policy`, `: credential`, `: configuration`) and counts `ai_sdlc_stops_total{loop="ci-failure-repair"}`.

## Policy

The installation policy document (`ai-sdlc.ci-failure-repair/v1`, parsed strictly by `cifailure.ParseConfig`):

```json
{"version":"ai-sdlc.ci-failure-repair/v1","enabled":true,"deadlineSeconds":2700}
```

`deadlineSeconds` bounds a round from planning to push. It has the external review bounds: default 45 minutes, from 5 minutes to 2 hours. A publication gets at most one CI-failure round, a bound that is not configurable.

The installer renders the document into the merge ConfigMap as `ci-failure-repair.json` (chart value `merge.ciFailureRepairJSON`, empty by default). The release manager reads it at `/etc/ai-sdlc/merge/ci-failure-repair.json`. An absent file (the default) means the feature is off and the step reads nothing. An invalid file stops the step safely, and the stop is recorded as before.

## Installer and upgrade

`--ci-failure-repair` (configuration key `ciFailureRepair`; OpenShift beta field `install.ciFailureRepair`) enables the feature. It requires publication, merge and independent review; with external review also enabled, the release manager gets the signing identity and the `repair-external-review` relay route the round's handoff needs (`AI_SDLC_EXTERNAL_REVIEW` is rendered into the merge ConfigMap, and the publication client is granted `pull_request_write` for the result push). Without a signing identity the step stops at `plan-ready` and records nothing. It verifies no extra credential permission for the evidence: that uses the check-run reads the merge gate already makes. With the option, `install.py plan` shows `"ciFailureRepair": {"enabled": true, "deadlineSeconds": 2700}`. Without it, the plan output, the chart values and the merge ConfigMap are unchanged, and so is the release manager's `checksum/merge-policy` annotation, so nothing rolls out.

To enable it on an existing installation, rerun the installation with the same options plus `--ci-failure-repair`, or add `"ciFailureRepair": true` to the configuration file, or `"ciFailureRepair": true` under `install` in the OpenShift beta file and run `up` again. The merge ConfigMap gains `ci-failure-repair.json`, and the release manager restarts on the changed checksum. The feature adds no table or role, and no new signed operation: the round shares `external_review_rounds` and the existing `repair-external-review` operation. To disable it, rerun without the option: the key is removed and the step reads nothing again.

The feature needs one migration, `0085_ci_failure_check_items.sql`. It only widens the candidate's declaration check (`execution_candidates.external_review_addressed`, added by migration 0046 for [external review repair](external-review-repair.md#journal-and-upgrades)) to admit check item IDs (`CHECK_` and 24 lowercase hex digits) as well as review thread IDs (`PRRT_...`). The bound stays at 10 IDs, and every declaration the old check admitted still passes. It adds no table, column, role, grant, policy or row. It is a relaxation (`store.RelaxationMigrations`), so a configuration upgrade from a source without it is admitted, and the upgrade's migrator Job applies it like any other pending migration. Apply it before or with the release manager that records CI-failure rounds. Against a schema without it, a round's child that declares the failed check addressed cannot capture its candidate (the insert is refused). The round then expires at its deadline and the publication ends as `required-check-failed`, so nothing fails open. A child that declares nothing still captures, but none of its items can be approved. The review thread replies journal (`external_review_replies.thread_id`) still admits only `PRRT_` IDs: a check item never gets a reply or a resolution.

## The round

With the feature and a signing identity enabled, `plan-ready` becomes a recorded round, and every other state is kept:
- **Lineage.** The round is a round of the external review lineage: parent is the chain head, the delta is cumulative against the original base, and the `CheckDelta` path, harness and dependency fences apply. It is recorded in `external_review_rounds` before `RefuseMerge`, so the journal turns the refusal into a wait while the round is open.
- **Execution.** It is handed off with the same signed derivation, model allowance per round and deadline. Generation, fresh verification and a fresh independent review follow, then `Writer.FastForward` on the same pull request branch, behind the same write fence re-checks before every forge write. The merge gate then re-observes the new head, whose required checks start pending, which is a wait.
- **Budget.** At most one CI-failure round per publication, decided by item kind (`externalreview.ItemsKind`) before any forge read. A round that fails or expires ends the budget, and the next failed check is recorded as `required-check-failed`. A round never starts while an external review round of the publication is open, and an external review round never starts while a CI-failure round is open.
- **Journal.** The step journals through `PlanCIFailureRound`, which additionally refuses the round when the publication already recorded a terminal merge request — for example the `required-check-failed` stop the merge controller signs while this step is deciding — so no round can appear after the publication is over.
- **Visibility.** CI-failure items get no replies; they are not review threads. The flow console names the round as a sub-state of `merged` and shows `required-check-failed` when it cannot run or fails.
