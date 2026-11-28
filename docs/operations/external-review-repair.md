# External review repair

Status: **off by default.** The building blocks, the journal and the planning step are in place. Deriving, verifying and pushing a repaired candidate is the next stage. This page describes the design and what runs today.

## Problem

The merge ruleset that the installer creates requires every review thread to be resolved. A third-party reviewer such as CodeRabbit, a bot or a person can open a thread on a pull request that ai-sdlc published. That thread holds the pull request in `merge-waiting-for-review-threads` (see the [merge controller](merge-controller.md#waiting-for-the-gate)) until someone resolves it.

External review repair turns such threads into one bounded repair round. Before anything is published, the repaired candidate is verified and independently reviewed again. It is then pushed to the same pull request branch, and each thread gets a fixed reply and, where policy allows, is resolved.

## Why not the existing review repair

The existing [review repair](review-repair.md) needs inputs a third-party thread does not have:
- a verifier-written `review_feedback` row with reason `request-changes`;
- reviewer prose bound to the provider response, ending in `VERDICT: request_changes`;
- an unexpired attempt-1 parent, with one repair per work item.

It also refuses any work item that has already published (`NOT EXISTS publication_handoffs`), and a repaired child always gets a new branch and pull request. External review repair is therefore a sibling derivation with the same guarantees: a budget, a lineage, a cumulative delta, and fresh verification and independent review before publication.

## Guarantees

| Guarantee | How it is enforced (`internal/externalreview`) |
|---|---|
| Reviewer text is untrusted | `Sanitize` checks size, encoding and charset. `Fence` emits the text only as JSON inside a fixed `<untrusted-external-review>` fence (see the table below) |
| Only reviewed actors | `Config.Actors`. A thread by anyone else is answered with `author-not-allowed` and never reaches the generator |
| Files are limited by code, not by the prompt | `CheckDelta` refuses a repaired delta that changes a path `publication.allow` does not admit (deny rules and `.github/**` win), or that changes the test harness or the dependency set. `Triage` also skips threads on such paths |
| Budget | `Authorize`: at most `maxRounds` rounds per publication (default 1, at most 3). An open or failed round ends the budget. Each round has a deadline (`deadlineSeconds`, default 45 minutes, at most 2 hours) |
| Thread bound | `maxThreads` per round (default 5, at most 10). Threads beyond it are answered `over-thread-limit`. A pull request with more than 100 threads is not read |
| Lineage | All rounds share one publication, candidate and base. Round 1's parent is the published head, and each later round's parent is the previous round's pushed commit. The same feedback is never retried, and the delta stays cumulative against the original base |
| Generator context | The executor `Assignment.ExternalReview` binds its items through `Lineage.FeedbackSHA256`. It cannot be combined with a review repair, and it is admitted only before the round's deadline |
| Push | `Writer.FastForward` moves only the pull request branch, only forward, and only if the branch still points at the expected parent. It uses GraphQL `updateRefs` with `beforeOid` and `force: false`, so the server checks both in the same write. It re-reads the branch before and after. A branch that moved, even back to an ancestor in the window between read and write, writes nothing |
| Replies | `AddressedReply` and `NotApplicableReply` are fixed templates, and `ValidReply` refuses anything else. No review text, path or model output is ever posted |
| Resolution | An addressed thread is resolved. A not-applicable thread is resolved only when `resolveNotApplicable` is true; the default is false, so a person resolves it |
| Identity | The publication credential. The installer verifies `pull_requests: write` only when the feature is enabled (see below) |

The untrusted-text rules are:

| Rule | Bound |
|---|---|
| Raw comment size | At most 64 KiB, and valid UTF-8 |
| Removed content | HTML comments, `<details>` blocks including nested ones (machine prompts, committable suggestions), and HTML tags |
| Charset | Only printable characters and newlines remain. Control, format (bidirectional overrides, zero-width), private-use and unassigned code points are dropped |
| Size after filtering | At most 4 KiB per comment and 16 KiB per round |

## Policy

The installation policy document (`ai-sdlc.external-review/v1`, parsed by `ParseConfig`):

```json
{"version":"ai-sdlc.external-review/v1","enabled":true,"actors":["coderabbitai"],"maxThreads":5,"maxRounds":1,"deadlineSeconds":2700,"resolveNotApplicable":false}
```

The installer renders this document into the merge ConfigMap as `external-review.json` (chart value `merge.externalReviewJSON`). The release manager reads it at `/etc/ai-sdlc/merge/external-review.json`. When the file is absent (the default), the feature is off. An invalid file stops the step rather than enabling it.

## Installer

`--external-review-repair` (configuration key `externalReviewRepair`) requires publication, merge and independent review. When it is set, importing or revalidating the publication credential also verifies that the credential can write pull request comments and resolve threads. This applies to the normal, prepared and `credentials` paths; `credentials` only revalidates an existing publication credential. Verification requires all of the following:
- GitHub reports OAuth scopes (`X-OAuth-Scopes`) that include `repo`, or `public_repo` for a public repository;
- the account has write access to the repository;
- the repository is not archived.

A credential that reports no scopes, such as a fine-grained token, cannot be verified and is refused. When the flag is not set, nothing about the credential checks changes.

| Option | Configuration key | Effect |
|---|---|---|
| `--external-review-repair` | `externalReviewRepair` | Enables the feature. Requires publication, merge, independent review and at least one actor |
| `--external-review-actor LOGIN` (repeatable, 1 to 8) | `externalReviewActors` | Reviewer logins whose threads may be addressed |
| `--external-review-resolve-not-applicable` | `externalReviewResolveNotApplicable` | Also resolve threads answered as not applicable. Off by default |

## Planning and derivation

Planning runs only when the policy is enabled. After a merge poll that finds a published pull request waiting on `review-threads-unresolved`, the release manager does the following:

1. Reads the pull request's unresolved threads (`mergegate.Client.UnresolvedThreads`).
2. Triages them (`externalreview.Triage`).
3. Answers each not-applicable thread once with its fixed template reply. The reply is journaled in `external_review_replies` before the forge call and finished as `sent`, or as `uncertain` when the outcome is unknown. A thread with any row is never answered again. The thread is resolved only when `resolveNotApplicable` allows it, also journaled first.
4. Checks the round the remaining items would start against the budget and lineage of the recorded rounds (`externalreview.Authorize`). Round 1's parent is the published head; after a pushed round, the parent is that round's result, and a pull request whose head is not that chain head is refused (`lineage-refused`).
5. Records a round that passes (`plan-ready`) in `external_review_rounds`, which spends it from the budget, and hands it to the orchestrator: the signed `repair-external-review` command (`externalreview.Command`) is appended to the outbox in the transaction that sets the round's `handoff_id`. A round is handed off at most once. A round recorded just before a failed hand-off is handed off on the next step with its recorded lineage. While a round is open, the step reports `repair-in-progress`.

Only a round that passes the budget and lineage is recorded; every other outcome records nothing. Recording and hand-off need the installation to enable the signed operation (`AI_SDLC_EXTERNAL_REVIEW`, rendered only with an enabled policy); without it the step stops at `plan-ready`.

The orchestrator derives a handed-off round in its signed inbox transaction (`externalreviewflow.DeriveEffect`):
- it re-reads the round (planned, before its deadline, with the command's `handoff_id`), checks that the command's reference binds the round's lineage, and that the journaled items are the ones the lineage binds;
- it reads the start candidate (round 1: the published candidate; later rounds: the previous pushed round's own child) and verifies its signed generation as it was issued, under the current policy, with the current generation profile and model configuration;
- it takes the work item's ledger locks, checks the issue snapshot, and inserts one `external_repair_executions` row (the unique round refuses a second child) and a new `external_repair_model_budgets` allowance;
- it appends the child `execute-work` command: the start candidate's command with the next attempt, the round reference (`externalReview`), and an expiry no later than the round's deadline;
- after every wait, it rechecks the reservation, the round, the issue, its inputs and the clock.

The child's allowance is the reviewed per-attempt model limits: a new, bounded allowance per round, never a transfer or refund of the original budget's capacity. The operator's `maxRounds` bounds how many exist.

Every forge write re-reads the policy first, and a disabled policy refuses the write. When the policy is disabled, the step reads nothing beyond the merge gate and writes nothing.

The release manager logs one bounded line per step, for example:

```text
external review: derived pull_request=11 items=1 not_applicable=0 replied=0 uncertain=0
```

The possible states are `disabled`, `no-threads`, `plan-ready`, `derived`, `repair-in-progress`, `budget-exhausted`, `lineage-refused` and `not-applicable-only`. A failed step logs `external review stopped safely`, and it is counted in `ai_sdlc_stops_total{loop="external-review"}`.

## Journal and upgrades

Migration 0043 adds two tables:
- `external_review_rounds`: one planned round per publication at a time, chained round numbers, sanitized items and a deadline. A planned round past its deadline expires and still counts against the budget.
- `external_review_replies`.

Both tables are owned by the release manager under row-level security and granted with the merge capability. A configuration upgrade from a source without 0043 is admitted (`store.ExternalReviewMigrations`). On a source with 0043, a planned round, or a reply or resolution still at `intent`, is in-flight work that the upgrade fence refuses.

## Next stage

The following land in a separate change, because they change the signed execution and publication command contracts:
1. Recording a planned round, and deriving it into a generation from the published tree with `Assignment.ExternalReview`. The delta stays cumulative against the original base, and `CheckDelta` is applied to the delta from the published head.
2. Verification and a fresh independent review of the repaired candidate.
3. A publication journal effect that creates the commit with the published head as its only parent, then calls `FastForward`.
4. The merge gate accepting the recorded chain as the expected head.
5. Addressed replies and resolutions.
