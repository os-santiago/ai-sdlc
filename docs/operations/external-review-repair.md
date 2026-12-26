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
| Only reviewed actors | `Config.Actors`. A thread is ai-sdlc's only while every comment in it is by a listed actor or is one of ai-sdlc's own replies. Comments by the publication credential's login are never trusted by login alone. On a thread, such a comment counts as ai-sdlc's only when its comment ID is one the journal recorded for a `sent` reply on that thread and the forge does not report it edited (`lastEditedAt`). Before ai-sdlc answers there is no such ID. Any comment the forge reports edited, by anyone, including a listed reviewer's, counts as a person's: someone with edit rights may have changed it (an admin writing "don't merge" into a bot comment). Any other comment by that login, including one that replaces a deleted reply or an edited reply, is a person's. In gh-cli mode the publication login is the installing maintainer's own account, so that maintainer's "still wrong, don't merge" counts as a human reply. The reader collects the comment count and the author, ID and edit flag of the first 20 comments. A thread anyone else opened or joined is classified `author-not-allowed` first, whatever else holds for it, for example a reviewer's thread where a maintainer replied "still wrong, don't merge". So is a thread with more than 20 comments, or with a comment from an account the forge no longer names. Such a thread never reaches the generator, and ai-sdlc never replies to it or resolves it. It is not ai-sdlc's to answer, so it keeps holding the merge gate until a person resolves it. The rule is applied again from a fresh read on every step, and once more from a re-read of the thread right before each addressed reply and each resolution (and inside the write fence), so a person who joins during the round, or after ai-sdlc's reply, also prevents the reply or the resolution |
| Files are limited by code, not by the prompt | `CheckDelta` refuses a repaired delta that changes a path `publication.allow` does not admit (deny rules and `.github/**` win), or that changes the test harness or the dependency set. `Triage` also skips threads on such paths. The harness is the manifest's `verification.harnessGlobs` plus its dependency files; a manifest without a verification block (such as the built-in reference repositories) uses the default harness below |
| Budget | `Authorize`: at most `maxRounds` rounds per publication (default 1, at most 3). An open or failed round ends the budget. Each round has a deadline (`deadlineSeconds`, default 45 minutes, at most 2 hours) |
| Thread bound | `maxThreads` per round (default 5, at most 10). Threads beyond it are classified `over-thread-limit` and get no reply, so a later round can still address them. A pull request with more than 100 threads is not read. A first comment over 64 KiB is not held: the thread is `unreadable`, and the rest of the read goes on. Comment bodies are read in batches of at most 10 per response (2 MiB each, split in halves when larger) |
| Lineage | All rounds share one publication, candidate and base. Round 1's parent is the published head, and each later round's parent is the previous round's pushed commit. The same feedback is never retried, and the delta stays cumulative against the original base |
| Generator context | The executor `Assignment.ExternalReview` binds its items through `Lineage.FeedbackSHA256`. It cannot be combined with a review repair, and it is admitted only before the round's deadline |
| Push | `Writer.FastForward` moves only the pull request branch, only forward, and only if the branch still points at the expected parent. It uses GraphQL `updateRefs` with `beforeOid` and `force: false`, so the server checks both in the same write. It re-reads the branch before and after. A branch that moved, even back to an ancestor in the window between read and write, writes nothing |
| Replies | `AddressedReply` and `NotApplicableReply` are fixed templates, and `ValidReply` refuses anything else. No review text, path or model output is ever posted. Item IDs that the generator declares or the reviewer judges only select which template a round's own item gets |
| Per-item addressing | The generator declares the items it addressed (`ParseDeclaration`), and the independent review judges each declared item (`ParseItemVerdicts`). Only an item that is declared, approved, and whose file the repaired candidate changed counts as addressed (see [Per-item addressing](#per-item-addressing)) |
| Resolution | An addressed thread is resolved. A not-applicable thread is resolved only when `resolveNotApplicable` is true (default false) **and** its code is resolvable; today only `outdated` is (see [Resolution](#resolution)). The journal's constraints enforce the same set |
| Identity | The publication credential. The installer verifies `pull_requests: write` only when the feature is enabled (see below) |

The untrusted-text rules are:

| Rule | Bound |
|---|---|
| Raw comment size | At most 64 KiB, and valid UTF-8 |
| Removed content | HTML comments, `<details>` blocks including nested ones (machine prompts, committable suggestions), and HTML tags. Removal repeats until nothing changes, so a split tag such as `<det<b>ails>` cannot reassemble a block; a body still changing after 8 passes is refused. An opening `<details>` tag with any length of attributes, or without a closing `>`, still opens a block, which is dropped |
| Charset | Only printable characters and newlines remain. Control, format (bidirectional overrides, zero-width), private-use and unassigned code points are dropped, as are variation selectors (U+FE00 to U+FE0F, U+E0100 to U+E01EF) and Hangul fillers (U+115F, U+1160, U+3164, U+FFA0). A run of combining marks is cut to 4 |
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

**Recommended: publish with a dedicated machine account.** With a person's account, such as the maintainer's own in gh-cli mode, ai-sdlc cannot tell its replies from that person's comments by author. The journal count above keeps that safe: any extra comment from the account keeps the thread for people. But then that person's ordinary replies also stop ai-sdlc from resolving the thread. A dedicated machine account keeps the two apart.

| Option | Configuration key | Effect |
|---|---|---|
| `--external-review-repair` | `externalReviewRepair` | Enables the feature. Requires publication, merge, independent review and at least one actor |
| `--external-review-actor LOGIN` (repeatable, 1 to 8) | `externalReviewActors` | Reviewer logins whose threads may be addressed |
| `--external-review-resolve-not-applicable` | `externalReviewResolveNotApplicable` | Also resolve a listed reviewer's thread answered as `outdated`. No other thread is ever resolved as not applicable. Off by default |

When the feature is enabled, `install.py plan` shows it as `externalReviewRepair` (enabled, actors, `resolveNotApplicable`). Without the option the plan output is unchanged.

## Resolution

Each not-applicable code is answered, resolvable, or neither, for a stated reason (`externalreview.Answered` and `Resolvable`):

| Code | Reply | Resolved with `resolveNotApplicable` | Why |
|---|---|---|---|
| `author-not-allowed` | No | No | A login not on the actor list, other than ai-sdlc's own, opened the thread or commented in it, for example a maintainer's "do not merge". The same applies when its participants cannot all be read. The thread is not ai-sdlc's to answer, and resolving it would satisfy the ruleset's required thread resolution and let the pull request merge |
| `over-thread-limit` | No | No | The thread is from a listed reviewer and only waits for a later round. A permanent reply would keep it from ever being addressed |
| `outdated` | Yes | Yes | The forge itself reports that the commented lines changed after the comment, and the thread is by a listed reviewer. Such reviewers resolve outdated threads themselves |
| `outside-publication-scope`, `test-harness` | Yes | No | The finding may be valid, but only a person may change those files |
| `unreadable` | Yes | No | Nobody read the comment; resolving it could hide a valid finding |
| `not-reproduced`, `outside-request` | Yes | No | The reply asks a person to decide |

Turning `resolveNotApplicable` on later resolves the `outdated` threads already answered. A resolution whose intent failed to record is retried by the next step, for an addressed thread as for a not-applicable one (#1766): the thread is not replied to again, and the retry goes through the same journal intent, write fence and send bound as a first attempt. One whose forge outcome is unknown is `uncertain` and never retried.

## Planning and derivation

Planning runs only when the policy is enabled. After a merge poll that finds a published pull request waiting on `review-threads-unresolved`, the release manager does the following:

1. Reads the pull request's unresolved threads (`mergegate.Client.UnresolvedThreads`).
2. Triages them (`externalreview.Triage`).
3. Answers each not-applicable thread once with its fixed template reply. The reply is journaled in `external_review_replies` before the forge call and finished as `sent`, or as `uncertain` when the outcome is unknown. A thread with any row is never answered again. The thread is resolved only when `resolveNotApplicable` allows it, also journaled first.
4. Checks the round the remaining items would start against the budget and lineage of the recorded rounds (`externalreview.Authorize`). Round 1's parent is the published head; after a pushed round, the parent is that round's result, and a pull request whose head is not that chain head is refused (`lineage-refused`).
5. Records a round that passes (`plan-ready`) in `external_review_rounds`, which spends it from the budget, and hands it to the orchestrator: the signed `repair-external-review` command (`externalreview.Command`) is appended to the outbox in the transaction that sets the round's `handoff_id`. A round is handed off at most once. A round recorded just before a failed hand-off is handed off on the next step with its recorded lineage. While a round is open, the step reports `repair-in-progress`.

Only a round that passes the budget and lineage is recorded; every other outcome records nothing. Recording and hand-off need the installation to enable the signed operation (`AI_SDLC_EXTERNAL_REVIEW`, rendered only with an enabled policy); without it the step stops at `plan-ready`.

The relay delivers the command to `POST /internal/repair-external-review` on the orchestrator. The orchestrator's runtime boundary admits exactly the signed operations the relay delivers (`bootstrap.SignedOperations`), so the route is open whenever the installation enables it. A refused hand-off is visible on both sides: the outbox row's `last_error` carries the receiver's code (for example `receiver_rejected:authority_denied`), and the orchestrator logs `delivery rejected` with the operation and a closed reason, counted in `ai_sdlc_receiver_rejections_total` ([metrics](metrics.md#receiver-rejections)).

The orchestrator derives a handed-off round in its signed inbox transaction (`externalreviewflow.DeriveEffect`):
- it re-reads the round (planned, before its deadline, with the command's `handoff_id`), checks that the command's reference binds the round's lineage, and that the journaled items are the ones the lineage binds;
- it reads the start candidate (round 1: the published candidate; later rounds: the previous pushed round's own child) and verifies its signed generation as it was issued, under the current policy, with the current generation profile and model configuration;
- it takes the work item's ledger locks, checks the issue snapshot, and inserts one `external_repair_executions` row (the unique round refuses a second child) and a new `external_repair_model_budgets` allowance;
- it appends the child `execute-work` command: the start candidate's command with the next attempt, the round reference (`externalReview`), and an expiry no later than the round's deadline: a full generation lifetime from the derivation (`execution.RepairExpiry`), cut by the deadline. When the child is offered CI tools (a tool budget and an offered tool in the repository's bound manifest), a window the deadline cuts below one whole tool run plus the reserve for editing and the final answer (`executor.RepairRoom`, after the claim's 260 s of readiness, launcher start and capture margin, `execution.RepairStartSeconds`) is refused instead of started;
- after every wait, it rechecks the reservation, the round, the issue, its inputs and the clock.

The child's allowance is the reviewed per-attempt model limits: a new, bounded allowance per round, never a transfer or refund of the original budget's capacity. The operator's `maxRounds` bounds how many exist.

The child's context pack starts from the round: the paths its items name, the names in their text and the files the start candidate changed, before the issue's names ([minimal generator space](../architecture/tekton-task-integration.md#minimal-generator-space-issue-879)), so the model starts from the threads instead of re-exploring the published change.

Every forge write re-reads the policy first, and a disabled policy refuses the write. When the policy is disabled, the step reads nothing beyond the merge gate and writes nothing.
At most `maxThreads` threads get a forge write per step. Immediately before every forge write, the write fence re-checks:
- the policy: still enabled, with the same actors, thread bound and `resolveNotApplicable`;
- the publication: still published for the same candidate, with no merge attempt queued, claimed, merged, or failed other than provably not sent;
- the pull request: still open, not a draft, at the expected head, base and branch.

Any change refuses the write. When the policy is disabled, the step reads nothing beyond the merge gate and writes nothing to the forge.

The release manager logs one bounded line per step, for example:

```text
external review: derived pull_request=11 items=1 not_applicable=0 replied=0 resolved=0 uncertain=0
```

The possible states are `disabled`, `no-threads`, `addressed`, `plan-ready`, `derived`, `repair-in-progress`, `budget-exhausted`, `lineage-refused` and `not-applicable-only`. A failed step logs `external review stopped safely`, and it is counted in `ai_sdlc_stops_total{loop="external-review"}`.

## Generation, verification and review

The worker runs the child like a review repair child, on its own ledger:
- The inbox accepts the child only with its committed `external_repair_executions` row (same ID, payload, attempt and expiry), a reserved allowance and a running work item.
- Preparation re-reads the round's sanitized items (only for a committed child whose round is planned, handed off and before its deadline), checks that the reference binds the round, that the items are the ones the lineage binds, and that the start candidate's trees, delta and signed generation match. The child must be exactly the start command with only the attempt, expiry and reference changed. The workspace starts from the original source plus the start candidate's delta, and the items enter the prompt only as the fenced JSON of Stage A.
- Capture first takes the generator's declaration file out of the export (see [Per-item addressing](#per-item-addressing)). It then refuses an export whose tree equals the start tree (stop `repair-no-change`), and applies `CheckDelta` to the files changed since the start tree (stop `capture-external-review-scope`; a bad declaration is `capture-external-review-declaration`, see [capture stops](executor-failure-diagnostics.md#candidate-capture-stops)). The candidate stays cumulative against the original source.
- An expired child stops only its own allowance; it never fails the work item, whose pull request is still open. A rejected review of an external child never derives a review repair.

Verification and the independent review then run as for any candidate, with the installed review profile and configuration. The review of an external child also judges each declared item.

## Per-item addressing

A round can hold several items on the same file. A changed file does not show which of them the repair fixed, so each item is declared and judged on its own.

### The generator declares

The generator prompt asks the generator to write `.ai-sdlc-addressed.json` (`externalreview.DeclarationPath`) at the repository root, containing only `{"addressed":["PRRT_..."]}`. The list holds the thread ID of each item the change fixes, and is empty when it fixes none. Item IDs are the items' thread IDs, which are opaque and validated against the round; the controller never interprets them as text.

Capture (`externalreview.TakeDeclaration`) removes the file from the exported workspace before anything else reads the export. The file never enters the candidate, its tree, verification or the pushed commit. Capture refuses the export when any of the following holds:
- the file is not valid UTF-8, is larger than 2 KiB (`MaxDeclarationBytes`), or is not exactly one object with the single key `addressed` and a list of strings;
- a listed ID is not the thread ID of an item of the round, is malformed, or is listed twice;
- the start tree already holds the path.

A missing file declares nothing. A declaration alone is not a change: an export that differs from the start tree only by the file is refused like an unchanged one, and a step-budget run that only wrote the file stops as the step-budget exit (`Lifecycle.Unchanged` takes the file out too).

The capture transaction records, with the candidate, the round's sanitized items (the exact bytes the round's feedback digest binds) and the canonical declared IDs, in round order (`execution_candidates.external_review_items` and `external_review_addressed`, migration 0046). The store records them exactly for an external repair child (its committed `external_repair_executions` row) and only when the items are the ones its round binds. Every other candidate records neither.

### The independent review judges each declared item

The review of an external child gets the items and the declared IDs as review assignment context (`executor.Assignment.ExternalReviewItems`). Before building the assignment, the verifier checks that:
- the items journaled with the candidate are the ones its signed generation's round reference binds (`FeedbackSHA256`);
- the declaration is canonical for those items.

The assignment digest, and so the review ID and the proof, bind both. A review assignment may exceed the 64 KiB assignment bound by exactly its `externalReviewItems` member (at most 20 KiB, `executor.MaxReviewItemsBytes`), so the items never push an otherwise valid review over the bound. Every other assignment keeps the 64 KiB bound. The review prompt adds the items inside the same `<untrusted-external-review>` fence as the generator's, with the declared IDs. It asks for one line per declared item before the verdict line, in this form:

```text
ITEM PRRT_abc: addressed
ITEM PRRT_def: not_addressed
VERDICT: approve
```

After the model evidence check, an approved review of an external child is accepted only when both of the following hold:
- the final message is exactly the provider's (its digest is the one the model evidence binds), so no text that SCC rewrote can decide an item;
- outside fenced code blocks, the final message has exactly one well-formed line for each declared ID, and no other line starting with the word "item" followed by a thread ID. Prose or quoted code such as `item = items[0]` or `Item 2 of 3` is not a verdict line. With nothing declared, no line is read.

Otherwise the review stops at the bounded stage `item-verdicts` and is recorded as uncertain. The overall verdict still judges the whole candidate: an item judged `not_addressed` does not by itself reject it.

The proof gains a per-item section only for an external child:

```json
"externalReview":{"feedbackSHA256":"<round items>","addressed":["PRRT_abc","PRRT_def"],"approved":["PRRT_abc"]}
```

The review store commits that section exactly for a candidate that journaled a declaration, and only when it reviews that candidate's items and declaration, with the approved IDs a subset of the declared ones. The publication handoff, the republish proof and the published-record check require the section exactly when the candidate's signed generation carries a round reference, and require it to be for that round's items. The signed publication command binds the proof by digest (`independentReviewSHA256`).

Reviews of every other candidate are unchanged: the same assignment bytes, prompt, result parsing and proof bytes.

### Resolution follows the item

After the push, the release manager reads the round's evidence (`store.ExternalReviewRoundReview`): the round's published republication command and the passed review of the round's own child. Before it uses the approved IDs, it checks that:
- the command names that child, the round and the round's items;
- the command's review digest is the digest of the proof read;
- the proof approves the child;
- the proof's per-item section reviews exactly the round's items.

It decodes the command and the proof strictly. Any mismatch stops the step before any forge write. A proof without a per-item section approves no item.

An approved item is answered as addressed and resolved only when the repaired candidate also changed the item's file (its start and repaired candidates' deltas). The two model judgements, which both saw untrusted thread text, never decide alone.


## Republish

The verifier's publication handoff copies the child's round reference into the signed publication command (`publication.Command.ExternalReview`). The release manager checks that it is exactly the reference of the candidate's signed generation, so an external repair candidate can never be published as a new branch and pull request, and no other candidate can republish.

Before the plan and before each effect, the release manager re-reads:
- the round: planned, handed off, before its deadline, and the round that derived this candidate (`store.ReadExternalRepublishTarget`);
- the chain: every earlier round of the publication pushed, in order, and the parent head is the published head (round 1) or the previous round's result;
- no merge request of the publication was sent;
- the original publication, re-verified with the current issue, policy and review configuration. The repaired candidate must have the same work item, issue, base, authority revision and reviewer profile.

It applies `CheckDelta` to the files the repaired candidate changes relative to its start candidate (`externalreview.ChangedPaths`), under the manifest of the authorizing policy. It then journals three effects with the usual intent, fence and reconciliation: `tree`, `commit` (whose only parent is the pull request head), and `republish`, which calls `Writer.FastForward` on the original branch (GraphQL `updateRefs` with `beforeOid` and `force: false`). If the branch had already moved, or the second fence call refuses, the fast-forward is never sent and the effect is sealed not-sent: the republisher reports a write as sent only after that call passes. An uncertain republish is reconciled by reading the branch once the attempt has settled. At the repaired commit it completes. At the parent, or at any other commit, it is recorded not applied: the update applies only from the parent and only forward, so it can no longer land, and the round stays unpushed. Either way the quarantine on every publication lifts. The republisher re-reads the policy before its write.

`FinishRepublication` records, in one transaction, the publication's proof and the round as `pushed` with its result head, Git tree and republication. A republication never becomes a published record of its own.

If the push landed but the round was never recorded as pushed (`FinishRepublication` failed after a crash, an expired claim or the deadline, or an uncertain republish was reconciled as applied), each publication poll recovers it: once the attempt has settled, and only when a fresh read shows the branch exactly at the recorded commit, `store.RecoverRepublication` records the round as pushed (even past its deadline) and the republication as published, with an observed receipt. It requires the round to be the publication's latest, handed off and not pushed, and no merge request sent.

A queued republication whose round is no longer live (not planned, past its deadline, or with a merge sent) can never be claimed. Each poll expires it (`store.ExpireDeadRepublications`) so that it does not block later publications until its own expiry.

## Merge

The merge of the original publication expects the head the pushed chain ends at (`store.ExternalReviewMergeHead`): the published head, or the last pushed round's result when every pushed round fast-forwards from the head before it, records a published republication of its own child generation, and the pushed rounds are rounds 1 to k. The tree is that head's tree. Both the merge controller and the merge journal refuse any other head, so neither a push by someone else nor a broken chain can be merged.

## Replies after a push

On the next step after a push, each item of a pushed round whose thread is still unresolved is answered once, through the reply journal:
- `addressed in <commit> after fresh verification and independent review.`, then resolved, when the round's generator declared the item addressed, the independent review approved it (see [Per-item addressing](#per-item-addressing)), the repaired candidate changed the item's file, and the participant rule still leaves the thread to ai-sdlc;
- the `not-reproduced` template otherwise (the item was not declared, not approved, or its file is untouched), never resolved: a person decides. Its text is `independent review did not confirm that the repair addressed this finding; a person should decide.`

Threads that a planned or pushed round owns never go back to triage, so a thread the push made outdated is still answered as addressed. ai-sdlc resolves only threads it addressed with a verified and reviewed repair.

A round's thread that a person replied in is never answered or resolved, whether the reply came before the round, during it, or between ai-sdlc's reply and its resolution: right before the reply and right before the resolution, the release manager re-reads the thread's comment authors and the reply journal and applies the participant rule above. The thread keeps holding the merge gate until a person resolves it.

Items that share a file are answered one by one. When a round has two items on one file that the repair changed, and the review approves only one of them, exactly that one is answered as addressed and resolved, and the other gets the `not-reproduced` reply and stays open.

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
- `external_review_replies` gains `comment_id`: the ID of the comment a sent reply posted. Earlier rows have none, so they vouch for no comment.

Only an installation that enables the feature (`AI_SDLC_EXTERNAL_REVIEW` on the migrator) grants the release manager's round hand-off and push columns, the orchestrator's child derivation (the only inserts into the two child tables) and the worker's round read. The worker reads only a round whose child generation is live (queued or claimed). Every component keeps a read of the two child tables, because its ledger queries name them, and the worker keeps its update of the allowance columns, because every model reservation locks the allocation's allowance row (`FOR UPDATE`). With the feature off those tables are empty and nothing can insert into them.

Migration 0046 adds two nullable columns to `execution_candidates`: `external_review_items` (the round's sanitized items, at most 16 KiB) and `external_review_addressed` (the canonical JSON list of declared thread IDs, at most 10). Both are set together, only by an external repair child's capture, and are NULL for every other candidate, which is what every existing candidate is. The columns add no table, role or grant: the worker's existing insert and the verifier's and release manager's existing reads cover them. A configuration upgrade from a source without 0046 is admitted by the same argument (`store.ExternalReviewMigrations`). A captured child of a source without 0046 has no declaration, so its review is refused and none of its items is resolved. Migration 0087 widens the `external_review_addressed` check to also admit the [CI-failure repair](ci-failure-repair.md#installer-and-upgrade) check item IDs (`CHECK_` and 24 lowercase hex digits), with the same 10-ID bound. It is a relaxation, admitted by a configuration upgrade (`store.RelaxationMigrations`).

The table constraints repeat the reply rules: no row for `author-not-allowed` or `over-thread-limit`, and resolution only for an addressed or `outdated` thread after a sent reply. The participant rule cannot be enforced in SQL, because the database never sees forge comments. It is enforced from each step's fresh read, before any reply or resolution intent is recorded.

### Stranded intents

A reply or resolution is journaled as `intent` before its forge call. If the release manager is killed in that window, or the outcome fails to record, the row stays at `intent`, and the upgrade fence would refuse every later configuration upgrade. Every merge poll (once a minute, whether or not the policy is enabled), the release manager therefore runs `store.SweepExternalReviewIntents`, which:
- records as `uncertain` every reply, and every resolution, that has been in `intent` for more than 10 minutes (`store.ExternalReviewIntentAge`); a planning step is bounded to one minute, so the sweep never races a live write;
- expires planned rounds past their deadline.

`uncertain` is final: that reply is never sent again and that resolution is never retried, so the sweep keeps at-most-once. When it changes rows it logs `external review: swept stranded journal rows=N`. A failed sweep logs `external review stopped safely: sweep` and counts `ai_sdlc_stops_total{loop="external-review",stage="sweep"}`.

### Recovery runbook: an upgrade refused for external review rows

1. Confirm the cause. The configuration upgrade fails with the upgrade fence's history refusal, and the release manager is the only writer of these tables. Run this read-only query, which returns counts only, as the administrative role the migrator uses (a superuser or a role with `BYPASSRLS`; both tables force row-level security, so any other role, the table owner included, sees no rows):
   ```sql
   SELECT (SELECT count(*) FROM external_review_replies WHERE state='intent') AS reply_intents,
          (SELECT count(*) FROM external_review_replies WHERE resolve_state='intent') AS resolve_intents,
          (SELECT count(*) FROM external_review_rounds WHERE state='planned') AS planned_rounds;
   ```
2. Make sure the release manager runs with the merge capability, then wait at least 10 minutes and one more merge poll. The sweep moves every stranded intent to `uncertain` and expires rounds past their deadline. Check its log line.
3. If a planned round remains, it is still before its deadline (at most 2 hours). Wait for the deadline, or for the round to finish.
4. If rows remain because the release manager cannot run (for example its merge capability was removed), apply the same transition by hand as that administrative role, and only after confirming no release manager pod is running:
   ```sql
   UPDATE external_review_replies SET state='uncertain', finished_at=clock_timestamp() WHERE state='intent';
   UPDATE external_review_replies SET resolve_state='uncertain' WHERE resolve_state='intent';
   UPDATE external_review_rounds SET state='expired', finished_at=clock_timestamp() WHERE state='planned';
   ```
   Never delete rows or set them back to `none`. Doing so would allow a second reply or resolution on the same thread.
5. Re-run the upgrade. Look at each `uncertain` thread on the pull request: a person decides whether a reply was posted and whether to resolve it.

## Default harness

A manifest without a `verification` block has no harness globs or dependency set, so `ManifestScope.Harness` uses `externalreview.DefaultHarness`. It protects:
- any path with a directory named `test`, `tests`, `__tests__`, `spec`, `testdata`, `fixtures`, `__mocks__`, `e2e`, `.mvn` or `gradle`;
- build and dependency files: `package.json`, lockfiles (npm, Yarn, pnpm, Cargo, Go, Bundler, Composer, Poetry, Pipenv, uv), `pom.xml`, Maven and Gradle wrappers and build files, `go.mod`, `go.work`, `Cargo.toml`, `requirements*.txt`, `constraints*.txt`, `pyproject.toml`, `setup.py`, `setup.cfg`, `Pipfile`, `Gemfile`, `composer.json`, `Makefile`, `CMakeLists.txt`, `Dockerfile`, `Containerfile`, `docker-compose*`, `Jenkinsfile`, `.gitlab-ci.yml`;
- test configuration: `tsconfig*.json`, Jest, Vitest, Karma, Playwright, Cypress, Mocha, Babel, webpack, Vite, Rollup and ESLint configuration, `tox.ini`, `noxfile.py`, `pytest.ini`, `conftest.py`;
- test files by name: `*.test.*`, `*.spec.*`, `*_test.*`, `test_*.py`, `*Test.java`, `*Tests.java`, `*IT.java`, `*Test.kt`, `*Tests.kt`;
- any path that is not clean and relative.

For example, `tests/ttl.test.mjs` in the saferus reference repository is harness, while `web/static/ttl.js` is not. A manifest with a verification block uses only its own harness.


0044 is admitted from sources without it by the same argument as 0043. A reserved or active child allowance is in-flight work that the fence refuses.

## CI-failure repair

[CI-failure repair](ci-failure-repair.md) (issue #966, off by default) decides from the same lineage: one per publication, read with `store.ExternalRepairRounds`, under the same budget, lineage, feedback and time rule (`externalreview.AuthorizeChain`, which `Authorize` applies under this policy). An open external review round makes its decision wait (`round-open`). Its items use the same `Item` shape and fence, with `CHECK_` IDs instead of thread IDs; stage 2 records them as a round of this lineage.

## Not yet automated

- A round whose child fails, expires or is rejected is not stopped early: it ends at its deadline, and the budget stays spent.
