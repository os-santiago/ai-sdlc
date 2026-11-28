# External review repair

Status: **off by default.** With the policy enabled, one bounded round runs end to end: planning, derivation, generation, verification, a fresh independent review, the push to the same pull request branch, and the replies. This page describes the design and what runs.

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
external review: derived pull_request=11 items=1 not_applicable=0 replied=0 resolved=0 uncertain=0
```

The possible states are `disabled`, `no-threads`, `addressed`, `plan-ready`, `derived`, `repair-in-progress`, `budget-exhausted`, `lineage-refused` and `not-applicable-only`. A failed step logs `external review stopped safely`, and it is counted in `ai_sdlc_stops_total{loop="external-review"}`.

## Generation, verification and review

The worker runs the child like a review repair child, on its own ledger:
- The inbox accepts the child only with its committed `external_repair_executions` row (same ID, payload, attempt and expiry), a reserved allowance and a running work item.
- Preparation re-reads the round's sanitized items (only for a committed child whose round is planned, handed off and before its deadline), checks that the reference binds the round, that the items are the ones the lineage binds, and that the start candidate's trees, delta and signed generation match. The child must be exactly the start command with only the attempt, expiry and reference changed. The workspace starts from the original source plus the start candidate's delta, and the items enter the prompt only as the fenced JSON of Stage A.
- Capture refuses an export whose tree equals the start tree, and applies `CheckDelta` to the files changed since the start tree. The candidate stays cumulative against the original source.
- An expired child stops only its own allowance; it never fails the work item, whose pull request is still open. A rejected review of an external child never derives a review repair.

Verification and the independent review then run as for any candidate, with the installed review profile and configuration.

## Republish

The verifier's publication handoff copies the child's round reference into the signed publication command (`publication.Command.ExternalReview`). The release manager checks that it is exactly the reference of the candidate's signed generation, so an external repair candidate can never be published as a new branch and pull request, and no other candidate can republish.

Before the plan and before each effect, the release manager re-reads:
- the round: planned, handed off, before its deadline, and the round that derived this candidate (`store.ReadExternalRepublishTarget`);
- the chain: every earlier round of the publication pushed, in order, and the parent head is the published head (round 1) or the previous round's result;
- no merge request of the publication was sent;
- the original publication, re-verified with the current issue, policy and review configuration. The repaired candidate must have the same work item, issue, base, authority revision and reviewer profile.

It applies `CheckDelta` to the files the repaired candidate changes relative to its start candidate (`externalreview.ChangedPaths`), under the manifest of the authorizing policy. It then journals three effects with the usual intent, fence and reconciliation: `tree`, `commit` (whose only parent is the pull request head), and `republish`, which calls `Writer.FastForward` on the original branch (GraphQL `updateRefs` with `beforeOid` and `force: false`). If the branch had already moved, the fast-forward is never sent and the effect is sealed not-sent. An uncertain republish is reconciled by reading the branch: at the repaired commit it completes; anywhere else, including back at the parent, it stays quarantined. The republisher re-reads the policy before its write.

`FinishRepublication` records, in one transaction, the publication's proof and the round as `pushed` with its result head, Git tree and republication. A republication never becomes a published record of its own.

## Merge

The merge of the original publication expects the head the pushed chain ends at (`store.ExternalReviewMergeHead`): the published head, or the last pushed round's result when every pushed round fast-forwards from the head before it and the pushed rounds are rounds 1 to k. The tree is that head's tree. Both the merge controller and the merge journal refuse any other head, so neither a push by someone else nor a broken chain can be merged.

## Replies after a push

On the next step after a push, each item of a pushed round whose thread is still unresolved is answered once, through the reply journal:
- `addressed in <commit> after fresh verification and independent review.`, then resolved, when the repaired candidate changed the item's file;
- the `not-reproduced` template otherwise, never resolved: a person decides.

Threads that a planned or pushed round owns never go back to triage, so a thread the push made outdated is still answered as addressed. ai-sdlc resolves only threads it addressed with a verified and reviewed repair.

## Journal and upgrades

Migration 0043 adds two tables:
- `external_review_rounds`: one planned round per publication at a time, chained round numbers, sanitized items and a deadline. A planned round past its deadline expires and still counts against the budget.
- `external_review_replies`.

Both tables are owned by the release manager under row-level security and granted with the merge capability. A configuration upgrade from a source without 0043 is admitted (`store.ExternalReviewMigrations`). On a source with 0043, a planned round, or a reply or resolution still at `intent`, is in-flight work that the upgrade fence refuses.

Migration 0044 extends the journal:
- `external_review_rounds` gains `handoff_id`, `republication_id` and `result_tree`. A pushed round must have all three.
- `external_repair_executions`: one child per round, written by the orchestrator.
- `external_repair_model_budgets`: the child's allowance. The orchestrator writes it, the worker consumes it, and at most one is live per work item.
- The publication effect kinds gain `republish`.

0044 is admitted from sources without it by the same argument as 0043. A reserved or active child allowance is in-flight work that the fence refuses.

## Not yet automated

- A round whose child fails, expires or is rejected is not stopped early: it ends at its deadline, and the budget stays spent.
