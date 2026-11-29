# External review repair

Status: **off by default.** The building blocks, the journal, the planning step and the journal sweep are in place. Deriving, verifying and pushing a repaired candidate is the next stage. This page describes the design and what runs today.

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
| Only reviewed actors | `Config.Actors`. A thread is ai-sdlc's only while every comment in it is by a listed actor or is one of ai-sdlc's own replies. Comments by the publication credential's login are never trusted by login alone. On a thread, they count as ai-sdlc's only up to the number of replies the journal recorded as `sent` on it, which is zero before ai-sdlc answers. Any further comment by that login is a person's. In gh-cli mode the publication login is the installing maintainer's own account, so that maintainer's "still wrong, don't merge" counts as a human reply. The reader collects the comment count and the author of the first 20 comments. A thread anyone else opened or joined is classified `author-not-allowed` first, whatever else holds for it, for example a reviewer's thread where a maintainer replied "still wrong, don't merge". So is a thread with more than 20 comments, or with a comment from an account the forge no longer names. Such a thread never reaches the generator, and ai-sdlc never replies to it or resolves it. It is not ai-sdlc's to answer, so it keeps holding the merge gate until a person resolves it. The rule is applied again from a fresh read on every step, so a person who joins after ai-sdlc's reply also prevents the resolution |
| Files are limited by code, not by the prompt | `CheckDelta` refuses a repaired delta that changes a path `publication.allow` does not admit (deny rules and `.github/**` win), or that changes the test harness or the dependency set. `Triage` also skips threads on such paths. The harness is the manifest's `verification.harnessGlobs` plus its dependency files; a manifest without a verification block (such as the built-in reference repositories) uses the default harness below |
| Budget | `Authorize`: at most `maxRounds` rounds per publication (default 1, at most 3). An open or failed round ends the budget. Each round has a deadline (`deadlineSeconds`, default 45 minutes, at most 2 hours) |
| Thread bound | `maxThreads` per round (default 5, at most 10). Threads beyond it are classified `over-thread-limit` and get no reply, so a later round can still address them. A pull request with more than 100 threads is not read. A first comment over 64 KiB is not held: the thread is `unreadable`, and the rest of the read goes on. Comment bodies are read in batches of at most 10 per response (2 MiB each, split in halves when larger) |
| Lineage | All rounds share one publication, candidate and base. Round 1's parent is the published head, and each later round's parent is the previous round's pushed commit. The same feedback is never retried, and the delta stays cumulative against the original base |
| Generator context | The executor `Assignment.ExternalReview` binds its items through `Lineage.FeedbackSHA256`. It cannot be combined with a review repair, and it is admitted only before the round's deadline |
| Push | `Writer.FastForward` moves only the pull request branch, only forward, and only if the branch still points at the expected parent. It uses GraphQL `updateRefs` with `beforeOid` and `force: false`, so the server checks both in the same write. It re-reads the branch before and after. A branch that moved, even back to an ancestor in the window between read and write, writes nothing |
| Replies | `AddressedReply` and `NotApplicableReply` are fixed templates, and `ValidReply` refuses anything else. No review text, path or model output is ever posted |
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

Turning `resolveNotApplicable` on later resolves the `outdated` threads already answered. A resolution whose intent failed to record is retried by the next step. One whose forge outcome is unknown is `uncertain` and never retried.

## What runs today: planning

Planning runs only when the policy is enabled. After a merge poll that finds a published pull request waiting on `review-threads-unresolved`, the release manager does the following:

1. Reads the pull request's unresolved threads (`mergegate.Client.UnresolvedThreads`).
2. Triages them (`externalreview.Triage`).
3. Answers each not-applicable thread once with its fixed template reply. The reply is journaled in `external_review_replies` before the forge call and finished as `sent`, or as `uncertain` when the outcome is unknown. A thread with any row is never answered again. The thread is resolved only when `resolveNotApplicable` allows it, also journaled first.
4. Checks the round the remaining items would start against the budget and lineage of the recorded rounds (`externalreview.Authorize`).

Planning records no round, so it never spends a publication's budget; rounds are recorded by the stage that runs them. At most `maxThreads` threads get a forge write per step. Immediately before every forge write, the write fence re-checks:
- the policy: still enabled, with the same actors, thread bound and `resolveNotApplicable`;
- the publication: still published for the same candidate, with no merge attempt queued, claimed, merged, or failed other than provably not sent;
- the pull request: still open, not a draft, at the expected head, base and branch.

Any change refuses the write. When the policy is disabled, the step reads nothing beyond the merge gate and writes nothing to the forge.

The release manager logs one bounded line per step, for example:

```text
external review: plan-ready pull_request=11 items=1 not_applicable=0 replied=0 uncertain=0
```

The possible states are `disabled`, `no-threads`, `plan-ready`, `budget-exhausted`, `lineage-refused` and `not-applicable-only`. A failed step logs `external review stopped safely`, and it is counted in `ai_sdlc_stops_total{loop="external-review"}`.

## Journal and upgrades

Migration 0043 adds two tables:
- `external_review_rounds`: one planned round per publication at a time, chained round numbers, sanitized items and a deadline. A planned round past its deadline expires and still counts against the budget.
- `external_review_replies`.

Both tables are owned by the release manager under row-level security and granted with the merge capability. A configuration upgrade from a source without 0043 is admitted (`store.ExternalReviewMigrations`). On a source with 0043, a planned round, or a reply or resolution still at `intent`, is in-flight work that the upgrade fence refuses.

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

## Next stage

The following land in a separate change, because they change the signed execution and publication command contracts:
1. Recording a planned round, and deriving it into a generation from the published tree with `Assignment.ExternalReview`. The delta stays cumulative against the original base, and `CheckDelta` is applied to the delta from the published head.
2. Verification and a fresh independent review of the repaired candidate.
3. A publication journal effect that creates the commit with the published head as its only parent, then calls `FastForward`.
4. The merge gate accepting the recorded chain as the expected head.
5. Addressed replies and resolutions.
