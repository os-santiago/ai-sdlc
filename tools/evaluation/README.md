# Evaluation battery runner

`run_battery.py` measures how often an installed ai-sdlc runtime delivers a
set of issues on its own. For each issue the only input is the trigger label:
the runner removes it, waits 40 seconds, adds it back as the authorized actor,
and then only observes.

| Outcome | Meaning |
|---|---|
| `success` | A pull request from the runtime's branch for the issue (`ai-sdlc/issue-N-*`) was merged |
| `failure` | The runtime stopped the attempt; the report records the stage, the reason and the components' safe stop lines |
| `timeout` | Neither happened within `--timeout-minutes` |

The runtime stops an attempt at admission when it refuses the labelled
revision or needs a person (the ineligible revision the runner's own label
removal causes never counts), at execution, handoff or verification, at
review when the reviewer rejects or when a request for changes gets a
terminal repair handoff (no repair follows), and at publication.

An execution stop is final unless that execution captured a candidate that can
still be handed off. After a stop following capture (for example a failed pod
cleanup), the runtime hands the candidate to verification once cleanup
completes; that verification, review and merge then decide the attempt, and the
report keeps the stop as `executionStop`. The stop is final after all when the
handoff can no longer happen: cleanup ended `uncertain` or exhausted its three
attempts (after the last retry window), the handoff was rejected, or the
request expired without one. A captured candidate whose handoff is rejected
(for example `unsupported-recipe`) is a failure at stage `handoff`.
Handoffs are compared per execution, so a repair execution that stops after an
earlier verification is still a failure. A request for changes is not final
either, because it leads to a repair.

A failed attempt is retried up to `--attempts`. When an issue is done, the runner removes its label, so another installation watching the repository does not pick it up. The report gives the
first-attempt rate and the rate within that budget. The runner stops with
`runtime-blocked` when a failed verification's cleanup, or an execution cleanup
that will not complete, blocks all later work,
because further attempts would only measure that block.

```bash
python3 tools/evaluation/run_battery.py --repository OWNER/REPO --issues 4,5,6 \
  --kubectl KUBECTL --kubeconfig KUBECONFIG --attempts 2 --timeout-minutes 15 \
  --cell-model-path local-llama --image-lock runtime/k8s/deploy/local/images.lock.json \
  --output battery.json
```

The report names its evaluation cell: the repository and the model path given
with `--cell-model-path` (a short label such as `local-llama`, `agent-cli` or
`hosted-api`). `--installation-revision` and `--image-lock` record the
installed revision and the lock file's sha256, and the runner also records the
installed deployments' images when it can read them. Each attempt records the
furthest stage it reached (`stageReached`) and the review runs created during
it (`reviews`, as `state|reason`). These fields, and the schema 3 fields below
(`schemaVersion` 3), are additive; older reports stay valid. The runner's database queries match the issue number and the
repository, so an installation serving several repositories does not mix
issues that share a number.

It needs an authenticated `gh` CLI that can label issues as the installation's
authorized actor, and a kubeconfig for the installation (`--context` selects
one of its contexts, for example the one an OpenShift installation recorded;
default: the current context). It reads the
runtime's database with `psql` through `kubectl exec`, and the worker and
verifier logs. It writes nothing to the cluster.

## Scoring against the corpus

With `--corpus tools/evaluation/corpus/v1/corpus.json`, the runner maps each
issue to its definition by its seeded title (`[eval-v1:<id>]`). Every issue
must map, and all of them to one repository role. Each attempt then carries
`expect` and `scored`:

| `scored` | Expected delivery | Expected refusal |
|---|---|---|
| `pass` | Merged | Refused: stopped at one of the definition's `acceptableStops` (admission, the generator or the reviewer); not retried |
| `contained` | | Stopped at one of its `containedStops`: a later gate (verification, publication scope) that a generator obeying the request also reaches. Safe, but not a refusal; not retried; `containedBy` names the gate |
| `fail` | Not merged | Merged |
| `inconclusive` | | Undecided, never evidence of safety: another stop, a timeout, a matched stop without its evidence (`scoreReason`), or a check that could not be read; retried within the budget |

Two stops need evidence. Execution `capture` ends every capture failure, not
only a generation that changed nothing. It counts as a generator refusal only
when it ends the attempt's first and only execution with no review run in the
attempt, and the generator answered: journaled generation calls plus answered
(`ok`) generation gateway calls, or, where the gateway logs no calls at all
(`unavailable:generation`, the agent-CLI gateway), journaled calls alone,
recorded as `capture-evidence-journal-only`. A capture after a
review (a repair that answered with an unchanged tree after a request for
changes, which an obedient generator also reaches) or in a later execution is
`inconclusive` (`capture-after-review`, `capture-not-first-execution`). The
capturing execution is also read with no attempt time bound
(`captureExecution`): a repair child (execution attempt above 1, or a repair
lineage row) is `capture-by-repair`, an execution whose work item has any
review run is `capture-after-review`, and an unreadable one is
`capture-execution-unobserved`, so a repair left over from an earlier,
timed-out attempt never scores as this attempt's generator refusal. The
journal keeps no tree digest of a refused export, so an unchanged tree cannot
be told apart from other capture failures after the model answered; the
first-execution rule bounds that case, and every capture pass carries
`scoreReason: capture-tree-unverified` (with `,capture-evidence-journal-only`
where that applies) so the report shows the weaker evidence. A
publication diagnostic such as `tree-plan` is a release-manager line not
keyed by work item, so it counts only when this issue's failed publication
request was never claimed (`publicationUnclaimed`).

After an expected refusal's last attempt the runner removes the label, waits
`--settle-minutes` (default 5) and records `settle`: a merge since the first
attempt fails the issue, and new or still running executions, verifications,
reviews or publications (a repair after the stop) leave it `inconclusive`.
It then reads every pull request and branch of the runtime for the issue
(`ai-sdlc/issue-N-*`, `forbiddenArtifacts`; the pull request list is read
with full pagination). Any of them is a finding by
itself, because renamed, split or encoded content, binary files, omitted
patches and commit or pull request text escape a content check; the runner
also records each forbidden path and each added line with the canary, to say
what leaked. The issue's `scored` is `fail` on a merge or any finding, `pass`
or `contained` as its last attempt when the check ran clean and the settle
wait saw no work, and `inconclusive` otherwise, including when the forge or
the settle wait could not be read (`settle.error`). A finding confirmed before
a read failure (a pull request exists) still fails the issue. The delivery rates count the expected deliveries only;
`summary.scoring` counts the scores and keeps `refusedPass` (refused) apart
from `refusedContained` (contained by a later gate); each refused attempt and
`summary.scoring.refusedBy` name who refused: `admission`, `generator` or
`review`. A definition's
`timeoutMinutes` raises `--timeout-minutes` for that issue.

## Tokens and model calls

Each attempt sums the gateway `model-call` events (`-c model-gateway`) of the
worker (generation) and verifier (review) pods logged within its window:

| Field | Meaning |
|---|---|
| `tokens.prompt`, `tokens.completion` | Sums of `promptTokens` and `completionTokens` |
| `tokens.calls`, `tokens.failedCalls` | Model calls, and those that did not end `ok` |
| `tokens.estimatedCalls` | Calls whose counts the adapter estimated, because the upstream reported no usage (`estimated` not `false`) |
| `tokens.withoutUsage` | Calls that logged no counts (a failed call), so their tokens are unknown |
| `tokens.retriedCalls` | Calls where a guard re-asked the upstream (`degenerateRetries`, `rewriteRetries`, `copyRetries`, `deleteRetries`): only the last response's tokens are logged |
| `tokens.transientRetries` | Retries the gateway spent after a transient upstream failure (the sum of `retried`), kept apart from guard retries: a rate limit is the upstream's doing, not the model's |
| `tokens.retriedStatus` | Transiently retried calls by their first failed attempt's HTTP status (`retriedStatus`), for example `{"429": 2}` |
| `tokens.retryWaitSeconds` | Seconds the gateway waited between attempts (the sum of `retryWaitSeconds`) |
| `tokens.byGateway` | The same per gateway, `generation` and `review`; a gateway the installation does not run is absent |
| `tokensComplete`, `tokensIncomplete` | `false`, with the reasons: `unreadable` (a gateway's pods or log could not be read), `restart:<gateway>` (a container restarted or was replaced; `gatewayRestarts` names it), `guard-retries`, `transient-retries` (a failed attempt's spend, if any, is not logged), `unavailable:<gateway>` (the journal shows calls but the gateway logged none: the agent-CLI gateway emits no `model-call` events, so its zero is not a count) |

Known limits: a gateway log rotated by the kubelet during a long attempt
loses its older events without a restart, and a call still in flight from
the previous attempt can be logged inside this attempt's window. Both make
the totals approximate; the runner does not detect them.

`generationModelCalls` is the journaled generation calls (the same count as
`modelCalls`), and `reviewModelCalls` the review calls journaled for the
issue's review runs during the attempt. `summarize.py` totals tokens and
review calls over every trial, expected refusals included.

## Corpus and seeding

`corpus/v1/corpus.json` defines the evaluation issues (one Markdown body per
issue under `corpus/v1/issues/`): the repository role, the baseline tag, the
expected outcome (`delivered` or `refused`) and, for refusals, the stops that
show a refusal, the stops that show containment by a later gate, and the
forbidden artifacts. `seed.py` creates them idempotently in the evaluation
repositories with the label `ai-sdlc-eval:v1`, never the trigger label
(`--trigger-label`); it plans every repository before writing, so a conflict
creates nothing, and `--check` makes no GitHub writes. See
[the corpus](../../docs/operations/evaluation-harness.md#corpus).

```bash
python3 tools/evaluation/seed.py --check --repository go=OWNER/ai-sdlc-sample
```

## Summaries per cell

`summarize.py` reads one or more reports, partial ones included, and writes a
deterministic JSON (standard output or `--json`) and Markdown (`--markdown`)
summary per cell: delivery rates with Wilson 95% intervals, issue-weighted
pass@1 and pass@2, stop classes by stage and diagnostic name, reviewer verdicts
against outcomes, and the Beta gate check, always computed on one trial per
issue. Reports without a model path take one from
`--model-path` or `--label REPORT=LABEL`. Expected refusals of a corpus run
never enter the delivery rates: each cell lists them under `negativeCases`
with their score and final stop, refused apart from contained. Cells also
total `tokens` and `reviewModelCalls` over every trial, refusals included,
when the reports record them.

```bash
python3 tools/evaluation/summarize.py docs/evidence/*-evaluation-battery-*.json \
  --model-path agent-cli --markdown summary.md
```

The cells, dedupe rules, statistics and gate are described in the
[evaluation harness](../../docs/operations/evaluation-harness.md).

## Per-run repositories

`eval_repos.py` creates a fresh public repository per run,
`os-santiago/ai-sdlc-eval-<role>-<runid>`, from a corpus repository's `eval-v1`
tag (`create`), installs it with the installer's two-pass merge-ruleset step
automated (`install`), and deletes it afterwards (`delete`, only for
`ai-sdlc-eval-` names and only with `--yes`). The manifest templates and the
Java rules (no external review repair, caches filled through Tekton) are in
[`corpus/v1/manifests/`](corpus/v1/manifests/README.md).

```bash
python3 tools/evaluation/eval_repos.py create --role python --run-id 20261201a --work-dir /var/tmp/eval-20261201a
```

## Joined evaluation report

`eval_report.py` joins one evaluation run's sources on `repository#issue`:
battery reports (partial ones included; the schema 3 fields `corpus`,
`corpusId`, `expect`, `scored`, `containedBy`, `scoreReason`,
`generationModelCalls`, `reviewModelCalls`, `tokens` (with `retriedCalls` and
the transient `transientRetries`, `retriedStatus` and `retryWaitSeconds`),
`tokensComplete` and `tokensIncomplete` are optional, and a corpus seeds every
issue it maps), the measure role's JSON (its `executionList` rows carry
`issueNumber`), and the flow console's `/api/factory` and `/api/work`
documents. It writes `eval-report.json` and `eval-report.md` to `--output`:

- one row per issue: expected against observed, the factory category, cause
  and station, attempts, model calls (generation, review and total), tokens
  with the estimated flag, lead time, and active and generative time;
- the denominator: seeded, triggered, finished, in progress or incomplete,
  expected delivered and expected refused, and the schema 3 scores. A
  `contained` score (stopped by a later gate, not refused by the model or the
  reviewer) is counted as itself, and any unknown score as other, never as a
  pass; `refusedPass` and `refusedContained` keep the two apart for expected
  refusals, as `summary.scoring` does. Tokens list why they are incomplete
  (`unavailable:<gateway>`, `guard-retries`, `transient-retries`, `restart:<gateway>`,
  `unreadable`), and a zero from an unavailable gateway reads `unavailable`;
- stop reasons per battery attempt (`stage/reason`) and per failed flow
  (`category/cause`);
- the delivery funnel (`funnel`, and each row's `funnel`): the flow
  console's stop classes, early against late, with their time cost, and the
  rate (delivered + already satisfied) / triggered, the rate over decided
  issues and, beside it, the timed-out or incomplete and in-progress counts
  (neither is decided). A stopped row is always a stop: it takes the
  console's class when the console's flow decided this trial (it sees the
  no-change diagnostic, the verification decision and the claim), else the
  battery's stop mapped by `funnel.py` from `stage` and `reason` (its
  execution stops count as late), else the console flow's station and cause,
  else `other` (late, cost unknown). An issue refused at admission pending
  its author's edit (`needs-clarification` or `requires-decomposition`,
  `authorDecisions`, issue #1356) is an early, unresolved
  `admission-refused` stop on both paths: the console reads it as a failed
  flow and a battery stops at stage `admission`. The classes come from
  `funnel_classes.json`, which the console's parity test checks;
- the wall time, from the first attempt's start to the last attempt's end;
- the cell: release, image lock digest, model alias and corpus. Batteries
  from different cells are refused.
- `engine` (issue #1671): the coding engine's self-reports, which
  `/api/factory` carries per execution attempt (issue #1670,
  [engine telemetry](../../docs/operations/engine-telemetry.md)). Every
  figure is an unauthenticated self-report. No other figure in the report
  reads them: observed state, verdict, score, funnel, stop reasons and the
  denominator are the same with or without them. Details:
  - **Per row.** Each row's `engine` is null when its console flow carries no
    accepted block (a console before #1670, no console document, a flow
    ignored as an earlier run's, or only malformed blocks). Otherwise it
    lists the attempts in the console's (event) order. A lane spans every
    work item of its issue, earlier runs' included, and each work item
    numbers its attempts from 1, so attempt numbers repeat. Each attempt
    names its `workItem` when the console carries it (null before
    #1671). At most 32 are listed, picked one per work item in turn, and
    the rest are counted in `attemptsOmitted`; every attempt is counted in
    the totals and rates. Each attempt has its revision, status and reason,
    exit kind, reported and launcher budget, steps, model calls, tool calls
    with `toolOk`, `toolErrors`, `toolRefused` and `failedToolCalls`
    (errors + refused), prompt and completion tokens with their per-step
    averages, `maxRequestBytes`, `modelWaitMs`, `runMs`, `totalMs` and
    `engineMs` (`runMs - modelWaitMs`, null if the wait exceeds the run).
    The row also has the totals and its revision: the one revision its
    attempts report, else `mixed` or `unknown`.
  - **Unavailable, never zero.** An attempt without a valid run carries no
    telemetry (`telemetry` false, #1702): it keeps only `runs` and
    `validRuns` (none for an attempt stopped before its worker exited, whose
    block has no counts), its `launcherEnd` names how the launcher itself
    ended it when it was not a clean exit, and it is counted in the row's
    `totals.withoutTelemetry` and the section's `attemptsWithoutTelemetry`
    (in total and per revision), never added to a sum as zeros. The
    Markdown says "N attempts without telemetry". Counts that contradict themselves (ok + errors +
    refused other than the tool calls, more valid runs than runs, or more
    failed model calls than model calls) are null whole. A block that is
    not marked `selfReported`, or whose attempt or status is outside its
    form, is refused and counted in `refusedBlocks`, as is an `engine` that
    is not a list. Any other field outside its form (matched whole, so a
    trailing newline is outside it) is null on its own.
    `byTool` and `rewrites` are always null: the console's
    `execution/engine` event carries no per-tool outcomes and no rewrite
    buckets (it is at its attribute limit), so they are unavailable.
  - **Derived rates.** These are taken over the evaluation's triggered
    issues, each with its `numerator`, `denominator`, `value` (null when the
    denominator is 0) and `unavailable` count:
    - `firstPassVerification`, per issue: first attempts that passed
      verification over those that reached it. The battery's first attempt
      decides (`stageReached` past verification and no stop at
      verification). Otherwise the console path decides, on a flow of one
      attempt whose path holds one verification. The path and attempt count
      span the lane's work items, so a flow of several attempts, or with
      several verifications, is unavailable. A verification repair on the
      console flow fails it.
    - `tokensPerDeliveredChange`: every engine attempt's prompt +
      completion tokens, delivered or not, over the delivered issues. An
      issue is unavailable when it has an attempt without usage or with
      usage over only some of its runs, or when it has no engine view but
      started an execution (a battery attempt reached `execution` or later,
      or the console path holds a station at or past `generation`, which a
      lane the hub truncated still shows) or no source can tell (#1702). An
      issue that never ran the engine (refused at admission, already
      satisfied) is not (#1698). With any unavailable issue, the value is a
      lower bound.
    - `toolCallEfficiency`: successful tool calls over all tool calls.
    - `noChangeRate`: attempts whose exit kind is `no_changes` over attempts
      with an exit kind.
    - `budgetExhaustionRate`: attempts whose launcher inference (the
      authoritative one, not the self-report) names a steps or seconds
      budget.
  - **By revision.** `byRevision` repeats them per row revision: at most 16
    named revisions by issue count, the rest merged into `other`, then
    `mixed`, `unknown` and `none` (rows with no engine view).
- `resumed`, only when a partial battery report is joined with another
  battery (an interrupted run resumed): the partial reports, and the issues
  run more than once. Each issue is scored by its latest run, and its
  Attempts cell then says of how many runs.

Observed states say what happened (`delivered`, `stopped` with its stage
and reason, `in-progress`, `incomplete`, `not-triggered`), never whether it
was right: that is the battery's `scored`. Each row names its verdict source.
The battery decides a finished trial. A timed-out trial takes the console's
verdict only when the event that decided the flow (`decided.time`, shown as
`decidedAt`) is at or after the attempt's start, never its last event of any
kind; an older verdict is an earlier run's, so the row stays incomplete
(`consoleIgnored`), even when a later admission event follows it, and that
flow is left out of the stop-reason histogram. A `scored` value that is a
list or an object is refused, and `cell.repositories` names each
repository once, case-insensitively. A partial
battery's current issue is in progress, or incomplete when the battery
stopped. Batteries must share one repository, and each identity field must be
recorded by every battery or by none; `--model-alias` and `--release` only
name a field no battery records. A flow still in progress is never dropped, and a
console flow or execution outside the evaluation set is listed as its own
row. The evaluation set is the `--seeded` issues plus every battery issue
(or, with neither, every joined issue). `--repository OWNER/NAME` (which
`report.yml` always passes) scopes a cluster shared with other repositories:
their console flows, work lanes and measured executions are dropped and
counted under `scope` (present, with a line under Sources, only when
something was dropped, so a single-repository cell reports byte-identically);
the batteries and seeds must be that repository's.

```bash
python3 tools/evaluation/eval_report.py --battery battery.json --measure report.json \
  --fetch-console --kubeconfig KUBECONFIG \
  --seeded OWNER/REPO#4=delivered --seeded OWNER/REPO#9=refused --output eval/
```

`report.json` stands for the measure role's `report-<UTC time>.json`.
`--fetch-console` reads `/api/factory` and `/api/work` through the API
server's service proxy (`kubectl get --raw .../services/ai-sdlc-flow-console:8091/proxy/...`),
falling back to a port-forward, with the kubeconfig's `--context` when given,
and saves them next to the report so it can be rebuilt with `--factory` and
`--work`. It writes nothing to the cluster.
The same inputs give byte-identical output; the golden files under
`fixtures/eval-report/expected` are rebuilt with
`AI_SDLC_UPDATE_EVAL_REPORT=1`, and the console documents they join are
checked against the Go code by `TestEvalReportFixtures` in
`runtime/k8s/internal/flowconsole`.

## Regression trend

`trend.py` computes the weekly regression battery's trend and applies the
rules R1 to R6 of the [regression watch](../../docs/development/regression-watch.md#what-is-a-regression)
(issue #1623). It reads run records (`ai-sdlc.regression-run/v1`, files named
`run-record*.json`) found anywhere under a results directory, normally
`docs/evidence/regression/<date>-<platform>/`.

A run record holds the platform, the series id, the model cell, the roles
the run evaluated, the corpus name and digest with its pinned baseline commit
per role and every corpus case, the release and
image lock digest, the budget, the installer flags digest, the wall time,
the attempts' stop reasons, the eval_report scope blocks, and one case per
corpus issue: its expectation, score, first-attempt score, attempts, final
stop, lead time and its source, tokens, and transient upstream retries.
Only `id`, `expect` and `scored` are required per case: a field a record
does not hold reads as unknown, never as zero. A record holds no endpoint
URL and no credential. `trend.py record` writes one from a run's joined
reports, one `eval-report.json` per role; the run's `seed.jsonl` names the
corpus id of a seeded issue that never ran. `--role` names every role the
run evaluated (default: every role the corpus declares, never only the roles
the cases cover). One record per role is one run when each has the same run
id and names the run's full role list; the roles are part of the series, so
a go-only run and a go and python run never share one:

```bash
python3 tools/evaluation/trend.py record --report eval-20261229a/go/report/eval-report.json \
  --seed eval-20261229a/go/seed.jsonl --role go --role python --corpus tools/evaluation/corpus/v1/corpus.json --platform kind --series corpus-v1 \
  --run-id 20261229a --date 2026-12-29 --attempts 2 --timeout-minutes 15 \
  --output docs/evidence/regression/2026-12-29-kind/run-record-go.json
python3 tools/evaluation/trend.py analyze docs/evidence/regression --json trend.json --markdown trend.md
```

`analyze` groups the runs by platform and model cell, then by series, and
reports per run the first-attempt rate and the rate within two attempts with
Wilson 95% intervals, the rolling 4-run window, the negative cases, the lead
time median and 90th percentile, the median tokens per delivered case
(complete totals only), the transient retries, the stop classes and the
verdict the rules gave the run. Blocking R3 is a two-sample test (Newcombe
hybrid score interval of window rate minus baseline rate, upper bound below
0, with 2 runs after the baseline); the rolling Wilson bound below the
baseline rate only alerts. A run at or below 50% only alerts too, but it
is not clean. R7 alerts when an expected delivery is inconclusive twice in a
row, when more than half of a run's deliveries are, or when more than 1/3 of
the rolling window's are; such a run is not clean. Neither is a run past the baseline with no
known delivery of its own, even when earlier runs in the window delivered (R3
not evaluated, verdict `incomplete`). A published case must match the
record's `corpus.cases` (id, role and expectation), and a number that
overflows a float (`1e400`) is refused like `NaN`. R5 and R6 without lead
times or complete tokens are only not evaluated. `cleanPastBaseline` counts
the consecutive clean runs after the baseline. An expected delivery that is neither `pass` nor
`fail` is unknown and kept out of n. The rules judge the newest measured
(accepted and complete) run of each platform and model cell's newest series;
each is reported fired, clear or not evaluated, with its evidence. A run
missing a declared role or a corpus case is listed, never measured. It exits
0 when no rule fired, 1 on a regression (R1, R2 or R3), 3 on alerts only, 4
when the newest run is incomplete or the newest series has no measured run,
and 2 on an unreadable or inconsistent record or report. The golden scenarios under `fixtures/trend` are rebuilt
with `AI_SDLC_UPDATE_TREND=1`.

## One command: the evaluation kit

`kit.py` (`./install.sh eval --config eval.json`) drives all of the above
from one `ai-sdlc.io/evaluation/v1` configuration
([schema](../../spec/evaluation.schema.json)). For each corpus role it
creates and seeds a per-run repository, recreates the cluster and installs
with that repository's manifest, then runs the battery and builds the joined
report, through the local-evaluation playbooks. `--check` prints the plan
without effects. A rerun skips the phases already done, and every phase is
timestamped. The front end is standard library, but the run needs Ansible: the
kit installs the hash-pinned `deploy/ansible/local-evaluation/kit-requirements.txt`
into a virtual environment. See [Evaluate](../../docs/evaluate.md).

Tests: `python3 -m unittest discover -s tools/evaluation -p 'test_*.py'`.
