# Repository readiness

Before the intake dispatches an eligible issue, it checks that the
repository's base revision is fit to receive work: its own build and tests
pass, the offline dependency cache resolves everything the base revision
needs, and the build can run in the sandbox. Tests that pass and fail on the
same base code are reported as known-flaky, never held on. A
generation started on a base that fails for one of these reasons cannot
succeed whatever the model writes. It would spend a generation, a
verification and up to three repairs before stopping with a misleading
cause (issues #1339 and #1332).

Readiness is pure CI/CD: traditional programming and CI/CD come first,
predictive AI only where it is better, and generative AI only when strictly
needed; this gate needs neither and stays model-free. A readiness attempt
runs the reviewed Tekton
catalog's `maven-build-test` pipeline (the generator's `build_test` tool) on
the base revision. Deterministic rules then name the result from the
catalog's bounded summary. No model is called, no new service is deployed,
and the result lives in one journal table next to the existing intake lane
holds.

## The record

There is one record per repository and base revision
(`repository_readiness`, migration 0078):

| State | Meaning |
| --- | --- |
| `pending` | Requested, or waiting for its next attempt after an infrastructure error. |
| `running` | An attempt holds the record under a lease. |
| `ready` | The base revision is fit for work. |
| `not-ready` | A definitive cause was found (below). |
| `error` | Every attempt (at most 3) ended in an infrastructure error (cause `infrastructure`). |
| `superseded` | A newer base revision was requested before any attempt claimed this one, or while its attempt ran (the attempt yielded). |

Each record also carries its **effective result** (`effective_result`), the
one value the gate and inheritance read. It is written only when an attempt
records a result, never by a request, a re-check or a supersede, so a
re-checked or superseded revision keeps its last known result:

| Last recorded result | Effective result |
| --- | --- |
| none (never finished) | none |
| `ready` | `ready` |
| `not-ready` with a cause | that cause |
| `error`, after an earlier not-ready cause of the same revision | that cause (a re-check of a red base that fails on infrastructure is still red) |
| `error`, otherwise | `infrastructure` |

A schema check keeps it consistent with the state (`ready` → `ready`,
`not-ready` → its cause, `error` → `infrastructure` or a cause).

Definitive causes of `not-ready`. When several apply, the first one in this
list is reported:

| Cause | Rule | What to do |
| --- | --- | --- |
| `cache-incomplete` | A run stopped at dependency resolution (`missingDependencies`), and the CI cache fill of the base revision is not in progress ([below](#waiting-for-the-ci-cache-fill)). The CI cache is filled from the base revision, so the base revision cannot resolve its own dependencies offline. | Usually none after an install: an attempt waits for the CI cache fill of its base revision, and a result recorded before the fill completed is re-checked once it completes. The result is also re-checked automatically 30 minutes after it was recorded, at most 4 times (also when a re-check ended in `error`: the cause stays the effective result). Otherwise refill the dependency cache ([dependency cache](dependency-cache.md)), then re-check. |
| `verification-unrunnable` | Both runs of a module failed with no failing test, no compiler error, no test report and no missing dependency: the build cannot run in the offline sandbox at all (a plugin, toolchain or service). | Fix the module's build or the manifest's Tekton module (services, Maven arguments), then re-check. |
| `baseline-red` | Both runs failed on the base code: compiler errors, failing tests in both runs, or a build step that failed in both runs without a failing test (for example a verify-phase check after green test reports). | Fix the base branch. Merging the fix moves the base revision, and the new revision is checked automatically. |

### Waiting for the CI cache fill

An attempt never records `cache-incomplete` while the CI cache fill of its
base revision is still in progress, and a `cache-incomplete` result
recorded before that fill completed is re-checked automatically once it
completes (issues #1487 and #1511). On a fresh install the warm fill is a
chain: first the `deps-cache-*` run of the base revision
(`ai-sdlc-maven-dependency-cache`), then one `maven-dependencies` run per
`tekton.modules` entry (and its `-browser` variant for a browser module)
into the repository's shared CI cache claim at the same revision. The
delivery controller's dependency refresh runs the same module runs.

The worker reads the fill's own record of the base revision, not only the
runs that happen to be running: it lists, in `ai-sdlc-ci`, the
`maven-dependencies` PipelineRuns of the revision that write the shared
Maven claim (finished ones included) and the `deps-cache-*` runs of the
revision, and compares them with the module runs the manifest expects. A
verifier fill of a separate claim is not part of it. The fill is:

| State | Rule |
| --- | --- |
| in progress | A run of the chain is unfinished (created less than two hours ago: every fill run is bounded to one hour, so an older one is stuck and ignored), or one finished less than three minutes ago while a module is not filled yet (the next run of the chain is due). |
| filled | The fill's explicit identity decides, never timing. The warm installer stamps every `maven-dependencies` run of one fill with one chain identity (annotation `ai-sdlc.io/fill-chain`; a rerun of the install continues the chain of the runs it reuses, a new fill gets a new one). The revision is filled only when the newest run of every expected module (a failure wins a tie) carries the identity of the newest stamped fill, succeeded, does not predate the revision's newest `deps-cache-*` run, and the runs were created in the installer's module order. Its completion is the latest completion of those runs. The CI cache claim can be recreated between fills and the worker does not read the claim, so a success of an earlier fill never combines with a later fill's runs, and a newer failure or another writer's newer run always wins. |
| ended | The chain ended without filling every module (a failed run, or a partial fill). |
| none | No run of the chain exists for the revision. |

Runs without a chain identity (an older installer, an operator's
`tools/tekton_ci_run.py` fill, the delivery controller's refresh) are never
filled: they never trigger the re-check below, and the intake's time-based
re-check covers them. An unfinished one, or one that just finished, still
keeps the fill in progress. A rerun that refills an earlier module after a
later one (created out of the module order) is not filled either.

Before the first run of each attempt, while the fill is in progress, the
worker polls every 10 seconds for up to four minutes within the existing
five-minute attempt margin. If the fill is still in progress then, the
attempt is deferred: the record returns to `pending`, the attempt is not
counted, and it is claimed again a minute later (the worker line says
`the attempt was deferred`; the gate keeps holding the issue as checking,
within its hold bound). An attempt whose runs found missing dependencies
also checks once more before it records the result: a fill that started
while the runs read the cache defers it too. A filled, ended or absent fill
does not delay anything, so a repository without an install-time fill is
never blocked and a failed fill never loops.

When nothing is due, the worker looks at the repository's current record.
If its effective result is `cache-incomplete`, recorded within the last
three hours, and the fill of its base revision is filled with a completion
after the attempt that recorded the result was claimed, the worker returns
the record to `pending` (worker line: `re-checking`). The re-check's own
attempt is claimed after that completion, so one fill completion re-checks a
record at most once; a later completion of the revision's fill (an operator
rerun) may re-check it once more. Issues stay held under `cache-incomplete`
until the re-check records another result. The intake's time-based
re-check (30 minutes, at most 4 times) still applies on top of it.

The fill observation only coordinates: a list failure ends the wait and the
runs proceed as they would without it, and it never re-checks anything, so
the check never blocks a revision that can be tested or records a result
before the attempt yields to a newer revision. Completion times come from
the Kubernetes API server and attempt times from the database, so a clock
difference between them shifts the re-check rule by that difference. The
worker needs `list` on PipelineRuns in `ai-sdlc-ci` for this check (it
already has it since #1487).

Each attempt runs every declared Tekton module (sorted, at most 4 modules)
once, and a second time only when its first run did not pass, offline,
without a candidate, under the installation's sandbox RuntimeClass, against
the base revision. Each run is bounded by the verification timeout plus 10
minutes (the manifest caps the verification timeout at 600 seconds, so 10
min 30 s to 20 minutes). An attempt is bounded by its plan: two runs per
module at the run bound, plus 5 minutes (at most 2 h 45 min, for 4 modules
of 20-minute runs), so a multi-module repository never times out by
construction. A run that cannot be created, observed or parsed, that checks
out another revision, or that does not finish within its bound is an
infrastructure failure. It decides nothing: the attempt stops, and the
record returns to `pending` after a backoff of 2, then 4 minutes. The third
failed attempt records `error`. A worker that crashes leaves its lease to
lapse, and the next claim counts as an attempt.

Only the current base revision runs. Attempts of one repository run one at
a time: nothing is claimed while another record of the repository runs under
a live lease. Every request of the current base revision supersedes every
pending record of any other revision, whatever its request time (never
claimed, waiting for a retry, yielded, or an operator re-check of an old
revision). A pending current revision that is not the newest request (the
base branch moved back to it) is requested again, so it becomes the newest.
Before each run, an attempt yields when a pending record of a revision first
requested after its own exists (`first_requested_at`): its record returns
to `pending` as never claimed (the attempt is not counted), the intake's
next request supersedes it, and the current revision is checked at once. An
operator re-check of an earlier revision never makes the running attempt
yield. When the base branch moves back to an earlier revision, the running
attempt of the later one finishes (at most one attempt bound) and the
earlier one is claimed next. The claim takes the newest due request and
never an older one once a newer record exists. An operator re-check moves a
record forward in that order only when it is the repository's latest
revision by first request, so a re-check of an earlier revision never runs
ahead of the current one, also when the current attempt's worker crashed
(its lapsed attempt is claimed again).

A test whose result differs between the two runs of a module is reported as
known-flaky (at most 10 names, `class.name` charset only, in `flaky_tests`).
A module whose first run failed and whose second run passed is ready: the
record is `ready` with its known-flaky tests, the worker line names them and
the doctor warns. A module whose two runs both failed, also on different
tests, follows the `baseline-red` rule above; the tests that differ are
still reported as known-flaky. A module
whose first run passed is not run again, so a test that fails only in a
second run is left to verification's noise rule.

### What readiness runs, and what it does not

Readiness runs the catalog's `maven-build-test`. By #1303 it runs the same
Maven goal and arguments as verification, in the same sandbox and against
the same cache. It does not run the manifest's verification command itself:
that command runs only in the verifier, with its own isolation. The
`verification-unrunnable` rule covers what `build_test` can show (the build
does not start in the sandbox). A verifier-side baseline run that would also
catch a verification-only harness failure is a possible follow-up. It is not
part of this change.

### Known-flaky tests and fail-to-pass

Readiness never holds on known-flaky tests: a flaky repository is not held
(issue #1339). Verification does not read the readiness list. Its decision
(decide/v10, kept by v11) discards a test the candidate did not change when
it fails in the baseline run (baseline noise) or differs between the
baseline and the cross run (cross noise), so a flaky test that fails on the
base code in verification's own runs never counts as fail-to-pass
(`TestAKnownFlakyTestIsExcludedByTheBaselineNoiseRuleWhereverItFails` in
`runtime/k8s/internal/repositorytests` pins that). A flaky test that
happens to pass in both base-code runs and fail only in the candidate's
runs is indistinguishable from a regression there and can refuse the
candidate. Readiness names these tests early so the operator can fix or
quarantine them.

## The gate

The intake runs the gate for every eligible issue whose lane is free. It
runs inside the recording transaction, under a savepoint, and applies only
when the bound manifest has a repository-tests verification, at least one
Tekton module and a `maven-build-test` tool. The gate first requests the
record of the snapshot's base revision. When the record does not exist, it
inserts a `pending` one and supersedes every older unclaimed `pending`
record of the repository, so no run is spent on a base revision that is no
longer current. The gate then decides:

| Record | Gate |
| --- | --- |
| `ready` | Record the issue (dispatch). An existing readiness hold is released. |
| `not-ready` | Hold the issue: reason `repository-not-ready`, cause = the record's cause. |
| Effective result is a not-ready cause, in any state (a re-check in flight, or one that ended in `error`) | Hold the issue under that cause until another result is recorded. A base known not to be ready never releases issues, for both the automatic `cache-incomplete` re-check and the operator re-check. |
| `pending`, `running`, no effective result, first requested within one attempt bound | Record the issue with the note `readiness-inherited` when the most recent earlier record (by first request, any state, also `pending` or `superseded`) that has an effective result is still `ready` and its ready result was recorded within one hold bound. The current record is still checked; once it finishes, its own result gates later issues. A not-ready or `infrastructure` effective result is never inherited, nor a `ready` one that was re-checked (no recorded time), and nothing is inherited once the current record is older than one attempt bound or the ready result older than one hold bound. |
| `pending`, `running` | Hold the issue with cause `checking`, unless the record was never claimed 10 minutes after its request while no other attempt of the repository runs (warning `readiness-unclaimed`), or it is still unfinished one hold bound after its request, or the issue has been held as `checking` for longer than one hold bound across base revisions (warning `readiness-overdue`). |
| `error` with effective result `infrastructure` | Record the issue with warning `readiness-error`. |

The hold bound follows the manifest's plan: 3 attempts of the attempt
bound, their backoff, one run bound for an older revision's attempt to
yield, and 30 minutes of slack. For 2 modules with the maximum 600-second
verification timeout (20-minute runs) it is 5 h 11 min; the largest
possible bound, 4 modules of 20-minute runs, is 9 h 11 min. The
per-issue bound uses the hold's `checking_since`, the start of its
continuous `checking` period, kept across base revisions (cleared by a
definitive cause). A base branch that moves faster than one attempt
therefore never holds an issue forever.

Inheritance exists because, with one lane per repository, every delivery
moves the base branch. Without it, every next issue of a healthy repository
would wait a whole attempt on the exact new revision. A base branch rarely
goes from ready to red in one merge, and when it does, the new record's own
result gates every issue after it. The window (`readiness.Bounds.Inherit`)
is one attempt bound for the plan, counted from the current base revision's
own first request: 1 h 25 min for 2 modules at the 600-second timeout, at
most 2 h 45 min. A second bound ends chains: the inherited ready result
must have been recorded within one hold bound (`readiness.Bounds.HoldMax`,
5 h 11 min for 2 modules at the 600-second timeout, at most 9 h 11 min).
Worst case, exactly: each base revision receives inherited issues for at
most one attempt bound after its first request, and only before its own
first result; and, across a chain of revisions that each move on before
finishing, issues are dispatched on inherited readiness for at most one
hold bound after the last recorded ready result. After that, issues hold
as `checking` and fail open as `readiness-overdue` past the hold bound, as
for any unfinished check. Within those bounds, a healthy repository whose
deliveries take longer than one attempt has no serial delay. One wait
remains per idle period: when the current base revision finished ready
more than one hold bound ago (for example overnight) and a delivery then
merges, the earlier ready result is too old to inherit, so the next issue
waits as `checking` for one real attempt on the new revision; later issues
inherit again from that result. Both bounds are measured on the intake's
clock (the database's `clock_timestamp()` for recorded times), so they are
approximate under clock skew. Only
revisions first requested before the current one count as
previous, so a revert never inherits from the revision it reverted. A
revision that is re-checked keeps its effective result, so it neither
inherits itself nor lets a later revision inherit across it: a red base
that is re-checked and then superseded by a fix still blocks inheritance
for the fix, which is checked on its own.

Attempts of one repository are serial. With inheritance, an issue waits for
its exact base revision's result only when the earlier result is not ready,
or when the current revision's attempt outlasts the window (it then fails
open as overdue only past the hold bound). That remaining serial delay is
an accepted trade-off: readiness spends at most one attempt per base
revision and never dispatches onto a base whose own last result is not
ready.

Inheritance is measured: each inherited issue is logged (`intake recorded
issue #N: readiness-inherited from base revision <sha> (base revision <sha>
is still checked)`), counted in `ai_sdlc_intake_readiness_inherited_total`,
and the doctor's `repository-readiness` check reports the count in the
newest intake log lines (`inheritedIssues`).

A held issue is recorded only as an admission-only revision, exactly like a
[lane hold](repository-lanes.md#admission-before-the-lane): admission decides
it at once, but nothing is generated for it until the gate opens. The hold row in `intake_lane_holds`
carries the reason, the cause and the base revision, and is renewed by every
scan. A hold that continues keeps its start when its cause changes, so it is
one hold episode. The issue is recorded automatically by the first scan
after the record becomes `ready`. Nobody needs to touch the issue.

### Fail open or closed

The gate holds (fails closed) only on definitive evidence: a `not-ready`
record names a cause that every generation would hit. Spending a lane on it
would cost a generation, a verification and repairs, and end with a
misleading stop.

The gate proceeds with a visible warning (fails open) when the readiness
machinery itself could not decide:

- The attempts ended in an infrastructure error after bounded retries
  (`readiness-error`), and the base revision had no earlier not-ready
  result. When it had one (a re-check of a red base that failed on
  infrastructure), the issue stays held under that cause instead.
- No worker claimed the request (`readiness-unclaimed`): for example, the
  worker does not run candidate work or is older than the intake.
- The record is overdue (`readiness-overdue`).
- The gate could not run at all (`gate-unavailable`): a schema or role
  provisioning older than 0078.

In these cases the evidence says nothing about the repository, so holding
would block work forever on an outage that verification would report
anyway. Each warning is logged per issue (`warning: intake recorded issue
#N without a ready repository: <warning> (base revision <sha>)`) and counted
in `ai_sdlc_intake_readiness_fail_open_total{warning}`.

No hold is silent, and no hold waits on the readiness machinery forever. A
hold always has a named reason in the log, the flow console and metrics.
Holds as `checking` are bounded per record (claim horizon and hold bound)
and per issue across base revisions (hold bound), then fail open. A hold
with a definitive cause lasts as long as the cause is true of the base
revision, and always has a re-check trigger: a new base revision, an
operator re-check, and for `cache-incomplete` the bounded automatic
re-check.

### Re-check

- **Base change.** A new base revision is a new record. The issue is held as
  `checking` for it and is never released on the older revision's result.
  When the base branch moves back to a superseded revision, that revision is
  requested again.
- **Head refresh.** At start, the intake requests the base-branch head's
  record without an issue (one forge call). After an install or restore, a
  result is then ready for the doctor before the first issue arrives. It
  then requests it every 30 minutes only while the previous scan recorded or
  held an issue (or the previous request failed), so a quiet repository
  spends no CI on a moving base branch. The request is bounded to 30
  seconds, so it never delays the scan that follows.
- **Cache fill.** A `cache-incomplete` record is requested again by the
  intake 30 minutes after it was recorded, at most 4 times (about two hours,
  longer than the installer's one-hour CI cache fill wait). The first
  attempt after an install can run before the background fill completes;
  the re-check then clears a stale cause without waiting for the next
  merge. While it runs, the issue stays held under `cache-incomplete`. A
  re-check that ends in `error` keeps `cache-incomplete` as the effective
  result and is requested again the same way, within the same count. The
  count bounds the automatic re-checks, not the hold: once they are spent,
  the issue stays held under `cache-incomplete` (also when the last re-check
  ended in `error`) until the base revision changes or an operator re-check
  (which resets the count) records another result.
- **Operator.** After fixing the cause (refilling the cache, fixing the
  sandbox), ask for a re-check. It returns the record to `pending` with no
  attempts and records who asked and why. Held issues stay held under the
  effective result until the re-check's result, also when the re-check ends
  in `error`. Only the current base revision runs: a re-check of an older
  revision is superseded by the intake's next request, and a running
  attempt of the current revision never yields to it. Only a base revision
  the intake requested (one with a record) can be re-checked; any other
  revision is refused. It never calls the forge:

  ```bash
  kubectl -n ai-sdlc-runtime exec deploy/ai-sdlc-intake -- \
    /component recheck-readiness --actor <you> --note "<why the cause is fixed>" [--revision <40-hex base revision>]
  ```

  Without `--revision`, it re-checks the newest requested record that is not
  superseded. After the base branch moved back to a revision that had
  already finished, that can be a later finished revision rather than the
  current one: the answer is JSON (`ai-sdlc.repository-readiness-recheck/v1`)
  naming the base revision it re-checked and the state the record had, so
  check `baseRevision` and pass `--revision` with the current one when it
  differs. A running attempt is left to finish
  (`"requested": false`).

## The author's comment

When admission feedback is enabled, the release manager posts one comment
per hold episode with a definitive cause, once that cause has lasted 2
minutes since its first observation and only while a scan renewed the hold
in the last 10 minutes. For `cache-incomplete` the wait is 32 minutes: the
hold keeps that cause through the automatic re-check, so the comment goes
out 32 minutes after the cause was first seen if the hold still names it.
That can be while the re-check runs; the comment says the issue starts by
itself once the repository is ready, which stays true. Each issue
gets at most 3 such comments over its lifetime. The comment uses a fixed
template per cause, with the marker `<!-- ai-sdlc:readiness-feedback v1 -->`.
It tells the author that nothing is wrong with the issue and that it starts
by itself. It contains no test names, no build output and no issue text. The
journal (`readiness_feedback`) moves each row from `pending` to `intent`
before the forge call, under the same write fence as stop feedback, so a
hold gets at most one comment. `checking` holds are never commented on. See
[admission feedback](admission-feedback.md#readiness-feedback).

## Observing it

- **Worker log:** one line per attempt, which the doctor reads:
  `repository readiness <owner/repo> <sha>: <ready|repository-not-ready|retrying|error> attempt=n/3 [cause=…] [effective=…] [failingTests=n] [flakyTests=n [flaky=a,b]]`.
  `effective=<cause>` on a `retrying` or `error` line means the base
  revision's earlier not-ready cause stays its effective result: issues stay
  held under it (the doctor reports `heldUnder`, and an error with it as
  `repository-readiness-error-held`).
  An attempt that yielded to a newer base revision logs
  `repository readiness <owner/repo> <sha>: superseded by a newer base revision; the attempt yielded`,
  which the doctor does not read as a result.
- **Intake log:** `intake held issue #N: repository-not-ready cause=<cause> (base revision <sha>)`
  when a hold begins, plus the head refresh line
  `intake repository readiness of base revision <sha>: <state> [cause=…] [effective=…]`
  (`effective=<cause>` when the record is re-checked, or ended in error,
  after a not-ready result: issues stay held under that cause).
- **Metrics:** `ai_sdlc_intake_held{reason="repository-not-ready"}` and
  `ai_sdlc_intake_readiness_fail_open_total{warning}`
  ([metrics](metrics.md#intake-holds)).
- **Flow console:** the held issue waits at intake with reason
  `repository-not-ready` and its cause. In the factory funnel, the flow is
  in progress and counted in `held` and in the early class
  `repository-not-ready`'s `held`, never in a class count or as a stop
  ([flow console](flow-console.md)).
- **Doctor:** the `repository-readiness` check reads the newest worker line
  and gives a remedy per cause, with the re-check command; a ready result
  with known-flaky tests warns (`repository-ready-flaky-tests`)
  ([doctor](doctor.md#repository-readiness)). The local installer prints the
  same result after install (`repositoryReadiness`).

## Generator hints (#1332)

A missing-dependencies failure is an infrastructure condition, not a code
defect:

- A verification repair prompt whose failure summary reports
  `missing-dependencies` carries a fixed hint before the untrusted failure
  block (`executor.MissingDependenciesHint`).
- A `build_test` tool result that stopped at dependency resolution, with no
  compiler error, for a candidate that changes no build `pom.xml`, is
  preceded by `tektontasks.CacheIncompleteNote`.

Both tell the model not to rewrite code, tests or build files around a
missing artifact.

## Turning it off

Set `AI_SDLC_INTAKE_REPOSITORY_READINESS=off` on the intake. The gate then
never holds, and readiness holds left from before are released by the next
complete scan. The worker still runs pending records. None are requested
while the gate is off.

## Upgrade

Migration 0078 does three things:

- Creates `repository_readiness` and `readiness_feedback`, both empty.
- Widens `intake_lane_holds`: `blocking_issue` becomes nullable, the reason
  admits `repository-not-ready`, and new `cause`, `base_revision` and
  `checking_since` columns are added under shape constraints.
- Adds a SELECT policy that lets the release manager read readiness holds.

Role provisioning grants least privilege:

- The intake can insert a pending request and update only its request and
  re-check columns (row policy: `pending` or `superseded` only).
- The worker can claim and finish records, but never insert or supersede
  them.
- The release manager gets the feedback journal (only with admission
  feedback on) and the hold columns it reads.
- The flow console reads the new `cause` column.

The configuration upgrade fence admits a source without 0078
(`store.RepositoryReadinessMigrations`). Its tables are fenced only from
sources that have them.

Upgrade the components together, migrator first:

1. Migrator (0078 and role provisioning).
2. Intake, worker, release manager and flow console.

The migrator Job must complete before the new intake starts. The readiness
gate itself runs under a savepoint and falls back to `gate-unavailable` on
an older schema, but the lane hold path (`store.HoldIssue`) writes the new
hold columns (`cause`, `base_revision`, `checking_since`, `cause_since`)
outside that savepoint. On a schema without 0078, an intake that holds an
issue for another issue's lane would fail its scan until the migration
runs.

An intake newer than its schema or grants records issues without the gate,
logs the warning and counts `gate-unavailable`. An intake newer than its
worker holds as `checking` for at most the 10-minute claim horizon, then
fails open with `readiness-unclaimed`. A flow console older than the schema
still reads lane holds. A flow console newer than the schema (no `cause`
column) reports the journal as partial until the migration runs.

## Residual risks

- Readiness checks the base revision only through `build_test`. A failure
  that only the manifest's verification command shows is still caught by
  verification, after a generation.
- Two runs can miss a flaky test that fails rarely, and a module whose first
  run passes is not run again. Verification's noise rule still applies.
- A base branch that moves faster than one attempt makes issues fail open
  after the hold bound (`readiness-overdue`) rather than wait.
- After the base branch moves back to an earlier revision, the later
  revision's running attempt finishes first (up to one attempt bound, where
  the hold bound reserves one run bound for it). Only if every attempt of
  the earlier revision then also runs to its bound can an issue fail open as
  `readiness-overdue` before its result.
- An inherited issue (`readiness-inherited`) can start on a base revision
  that its own attempt later finds not ready, within one attempt bound of
  that revision's first request and within one hold bound of the last
  recorded ready result. Verification still decides that issue, and the new
  result holds every later one.
- After a revert to a revision that already finished, `recheck-readiness`
  without `--revision` can re-check a later finished revision; it names the
  revision it re-checked.
- When the gate cannot run (`gate-unavailable`, any error requesting the
  record), the intake records issues without it (fail open); each case is
  logged and counted in `ai_sdlc_intake_readiness_fail_open_total`.
- Records carry no base branch name: an installation serves one base branch
  per repository, so every record of a repository is on that branch.
- At most 4 modules are checked. A repository with more modules has the
  rest checked only by verification.
- The doctor reads the current worker pod's log. After a pod restart the
  check reads `unknown` until the next attempt.
