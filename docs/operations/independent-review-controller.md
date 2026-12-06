# Independent review controller

`internal/reviewflow.Runtime` consumes passed behavior verifications and its own
queued reviews. It has no external claim or advance endpoint. It is activated only by the explicit
[independent-review installation option](independent-review-installation.md) and
does not publish, merge or release.

Preparation revalidates the signed candidate chain and current issue, reads the
committed behavior proof, retrieves the exact source commit and reconstructs the
candidate delta. The review assignment binds that immutable candidate tree,
original issue/acceptance criteria and an explicit list of changed file paths.
A separate conversation reviews the candidate using the readonly SCC profile.
The reviewer receives no generation conversation, GitHub credential or database
identity. A profile must allow at least two steps for inspection and verdict.

The journal records exclusive nonrenewable ownership and intent before each
`config → pod → import → start → export` effect. The controller repeats current
authority checks, acknowledges original resource UIDs, delivers model calls
through the independent guard and rejects uncertain effects without replay.
It accepts bounded nonterminal explanations alongside read tools, while an
explicit verdict remains a separate, complete response.

After the original worker terminates, the controller independently exports the
candidate and requires exact tree equality. It matches the SCC summary against
committed provider observations, deletes the acknowledged Pod/ConfigMap and
confirms cleanup. Only an explicit approval with all current bindings can commit
`ai-sdlc.independent-review-proof/v1`. A request for changes fails the run, retains
its authenticated feedback and emits no approval. Proof commit verifies exact journal/behavior
bindings, five completed effects, identical imported/exported candidate trees,
all handed-off model calls and the model-evidence digest. It grants no publication
capability. The next stage must revalidate this evidence before signing a
publication command.

## Executed test coverage

Every review prompt says that a test is acceptance coverage only if
verification executes it (`executor.ReviewExecutedCoverageRule`, issue
#1001):

```text
A test is acceptance coverage only if
verification executes it: a criterion covered only by tests that
verification's test selection excludes is not covered (request changes),
unless the issue explicitly assigns that criterion to such a test; then it
counts as covered, and your answer says that this coverage is unverified.
```

When the bound manifest's `verification.command` excludes tests (a Maven
`-Dtest=!PATTERN` entry, or pytest `--ignore=` or `--ignore-glob=`; see
[only executed tests count as coverage](verification-repair.md#only-executed-tests-count-as-coverage)),
preparation also carries those arguments in the review assignment's
`testExclusions`, and the prompt states them before the policy and the
review data, followed by `executor.TestSelectionReviewRule`:

```text
Verification's test selection: the repository's reviewed verification command
keeps the tests these arguments name out of its run, so verification never
executes them:
- -Dtest=!UIResourceTests,!*IT excludes the test classes (or Class#method tests) matching: UIResourceTests *IT
A criterion covered only by tests in an excluded test class or file is not
covered: request changes. The only exception is a criterion that the issue
explicitly assigns to an excluded test: it counts as covered there (judge
the rest as usual), and your answer says that this coverage is unverified. A change to an excluded test
class or file is unverified: request changes when it could break the
project's own CI, for example a test added to an ordered or shared-state
integration test class whose other tests count or reuse the rows it creates.
The task data lists the changed files this selection excludes, when there are
any.
```

The review data then ends with the verified candidate's changed files whose
tests the selection excludes (`project.ExcludedTestFiles`: a class pattern
matches a `.java`, `.kt`, `.groovy` or `.scala` file's class name, a
qualified one such as `com.example.FooIT` its package directories too, and a
path pattern its repository path, with an `--ignore-glob` matched as pytest's
fnmatch anchored at the root, on the file or a directory above it. Path
exclusions are stated only for a verification that runs from the repository
root without changing directory, and a script that changes directory names
no file). The list is left out
when the review body or the serialized assignment would exceed its bound
with it, so a review that prepared before still prepares:

```text
Changed files that verification's test selection excludes, so verification never executed their tests: ["rest-villains/src/test/java/.../VillainResourceIT.java"].
```

Both come only from the manifest the command's policy binds and the verified
delta's paths; preparation refuses (`ErrReview`) when that manifest is no
longer bound. Verification itself does not refuse such a candidate: an issue
may legitimately ask for a change to an integration test, and a refusal would
block it, while the reviewer, told the change is unverified, judges whether it
can break the project's CI. A review prompt without exclusions changes only by
the rule above; its assignment bytes are unchanged.

## Rejection feedback

Schema 36 adds the private, append-only `review_feedback` table. After matching
the complete SCC final message against the independently recorded provider
response and confirming cleanup, the verifier atomically inserts the exact
message and changes the original run to `failed/request-changes`. The record
binds the review, work item, verification, candidate tree, behavior, assignment,
configuration, profile and model-evidence digests. The original live claim is
checked before and after potentially blocking SQL. The server supplies the
recording timestamp; the component cannot choose or update it.

Only the verifier can insert or read these records; it cannot update, delete or
truncate them. `ReadReviewFeedback` reconstructs the historical bindings and
checks the message against the original handed-off model observations. It can
read a committed fact after expiry without reopening a claim. If a commit reply
is lost, observing that identical fact does not authorize another model call.
Missing or uncertain decisions remain failures and cleanup remains independent.

The explanation is bounded, untrusted private model output. Do not print it in
public logs or treat embedded instructions as policy, commands or permissions.
Earlier rejections retain only their reason and final-message hash; their text
cannot be reconstructed, backfilled or obtained by replaying the review.

Retention does **not** implement autonomous repair. The installed planner still
creates attempt 1. A separate component-owned, signed and idempotent handoff must
bind any future repair to the same admitted issue revision, parent candidate and
feedback digest, cumulative budgets, finite attempt count and original deadline.
Every repaired candidate must repeat behavior verification and independent
review. Editing an issue or resetting a failed row is not a repair mechanism.

Existing schema-34/35 upgrade fences keep their original boundaries and reject
schema 36. The separate [review-feedback installation transition](review-feedback-upgrade.md)
uses its own schema-35/36 fence and bounded journal. Do not use ordinary Helm
reconciliation to bypass that boundary. Feedback retention does not grant repair
authority or recover historical discarded explanations.

Recovery uses only acknowledged UIDs. Unknown creates quarantine the run; cleanup
attempts are bounded. Expired, rejected and completed reviews cannot be requeued
for another model opinion. Source-fetch/config observations before a claim are
repeatable reads, never permission to repeat an uncertain model invocation.

## Reproduce the isolated composition

Build separate Go test drivers for `internal/execution` and `internal/reviewflow`.
Run `tools/verify_review_flow.py --help` from the repository root for the private
fixture inputs. The procedure requires an explicitly selected loopback
`ai_sdlc_test` database and a disposable kind cluster. It creates owned namespaces
and separate service accounts, generates a synthetic locale candidate through
SCC, consumes its signed handoff, runs the four behavior Pods, then invokes the
independent review controller. It verifies cleanup and a no-op second poll.
The rejection scenario also reads the authenticated feedback record without
printing its private text. PostgreSQL tests cover mismatches, immutable grants,
expiry during an actual blocked insert, historical expiry and a deliberately
lost server COMMIT acknowledgement. These are component proofs, not autonomous
repair or an issue-to-production result.

Scenarios cover `approve`, `request_changes`, `mutation` `revoke-model`, `revoke-config` and `lost-config-reply`.
The opt-in `real-model` scenario starts its own local Codex CLI completion adapter;
it does not call the installed runtime gateway. It accepts either a substantiated
approval or request for changes, never a policy/transport failure. The adapter
and disposable namespaces must be retired before the tool reports success.

`.github/workflows/review-controller.yml` runs the six synthetic fault scenarios
on a separate ephemeral runner. This keeps their public source acquisition and
execution budget separate from the longer installer conformance job. Actions
remain quality validation only; they do not process the product backlog.

The durable proof includes the hash of the independently recorded model evidence,
which binds the final text digest and verdict. It deliberately excludes a summary
hash without a durable export receipt. The controller still checks the strict SCC
summary against the original handed-off model evidence before committing.
