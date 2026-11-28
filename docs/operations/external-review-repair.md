# External review repair

Status: **off by default. The building blocks are in place, but the runtime loop is not wired yet.** This page describes the design and what exists today.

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
{"version":"ai-sdlc.external-review/v1","enabled":false,"actors":[],"maxThreads":5,"maxRounds":1,"deadlineSeconds":2700,"resolveNotApplicable":false}
```

Enabling it requires at least one actor, for example `coderabbitai`.

## Installer

`--external-review-repair` (configuration key `externalReviewRepair`) requires publication, merge and independent review. When it is set, importing or revalidating the publication credential also verifies that the credential can write pull request comments and resolve threads. This applies to the normal, prepared and `credentials` paths; `credentials` only revalidates an existing publication credential. Verification requires all of the following:
- GitHub reports OAuth scopes (`X-OAuth-Scopes`) that include `repo`, or `public_repo` for a public repository;
- the account has write access to the repository;
- the repository is not archived.

A credential that reports no scopes, such as a fine-grained token, cannot be verified and is refused. When the flag is not set, nothing about the credential checks changes.

## Not wired yet

The following land in a follow-up:
- the release manager loop that reads threads (`mergegate.Client.UnresolvedThreads`) for a publication waiting on review threads;
- the store tables for rounds (a migration, which needs its own upgrade bridge);
- the derivation that queues the round as a generation, then runs verification and independent review of the repaired candidate;
- the publication journal effect that creates the fast-forward commit and pushes it;
- the replies and resolutions.

Until then, enabling the flag only verifies the credential, and the runtime never writes to a review thread.
