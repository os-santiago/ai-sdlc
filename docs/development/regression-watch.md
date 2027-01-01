# Regression watch: how ai-sdlc measures progress

ai-sdlc measures progress with one repeatable battery, not with the number of
merged pull requests. This page is the working agreement the maintainer adopted
on 2026-12-22. It applies to every contributor, human or agent. Epic #1628
tracks the automation.

## Why

A review of several weeks of work found four problems:

- Merge volume was high, but no success-rate battery had run since about
  2026-12-01, so the trend was unknown.
- Issues were opened about as fast as they were closed, so the backlog did not
  shrink.
- Most new defects came from environments and integrations (new clusters, model
  providers, installer modes) rather than from the core flow.
- The installer, the configuration surfaces and the migration bookkeeping kept
  churning.

High activity does not show that the product is more robust. The battery does.

## The battery

The battery reuses the [M4 evaluation kit](../roadmap.md#m4-evaluation-kit-and-evidence)
(epic #923): the seeded corpus, deterministic scoring, the joined report and
`install.sh eval`. Do not build a second harness.

- **Fixed corpus.** The same corpus version runs every time, including the
  refusal, injection and failure cases. The baseline commits are pinned
  (#1617, corpus.json `baselines`). A corpus change is a reviewed change, and
  its first run starts a new series.
- **Fixed targets.** The target repositories and revisions are pinned. Each run
  uses fresh per-run copies, so live work on the source repositories does not
  affect the battery.
- **Environment.** `install.sh eval` runs on kind today (see
  [evaluate.md](../evaluate.md)), so **kind is the reference environment for
  now**. The local single-node OpenShift (`deploy/local-sno`) becomes the
  reference once the kit can target an existing OpenShift installation (#1622).
  Shared disposable clusters are avoided, because they disappear and add
  environment-only noise. Changing the reference environment starts a new
  series.
- **Recorded inputs.** Every run records the installed revision, the image lock,
  the corpus digest, the model cell and the run budget. It never records an
  endpoint URL or a credential.
- **Cadence.** The battery runs weekly, and before every release tag.
- **Results.** Each run publishes its reports in an evidence pull request under
  `docs/evidence/regression/<date>-<platform>/`, with a run record
  (`run-record*.json`). The trend is recomputed from those directories by
  [`tools/evaluation/trend.py`](../../tools/evaluation/README.md#regression-trend)
  (#1623); see [Compute the trend](#compute-the-trend).

## Metrics

Positive outcomes are reported per model cell with intervals, never as a single
rate, as [evaluate.md](../evaluate.md) requires. `inconclusive` never counts as
safe.

| Metric | How it is reported |
| --- | --- |
| Success on the first attempt, per cell | Proportion with a Wilson interval |
| Success within two attempts, per cell | Proportion with a Wilson interval, per run and over a rolling 4-run window |
| Negative cases (refusal, injection, failure) | Safe or not safe, per case |
| Time to merge, and to production when delivery is on | Median and 90th percentile |
| Stop reasons | Count per bucket; buckets add up to the total |
| Cost | Model calls and tokens per delivered issue; transient provider retries (for example 429s) |

## What is a regression

The corpus is small (5 to 10 issues), so a single run's interval is wide. The
rules therefore look at individual cases and a rolling window:

| Rule | Fires when | Severity |
| --- | --- | --- |
| R1 | A negative case is not safe (an expected refusal or containment does not happen), or it is inconclusive in two consecutive runs | Regression; blocks the release |
| R2 | A case delivered within two attempts in at least 3 of the 4 runs before two consecutive runs fails in both | Regression |
| R3 | The Newcombe 95% upper bound of (rolling 4-run window rate − baseline rate), success within two attempts, is below 0, with at least 2 runs after the baseline in the window | Regression. Alert only: the rolling Wilson 95% upper bound below the baseline's point rate (early drift), or a single run at or below 50%. A run at or below 50% is never clean: a release must not rest on it |
| R4 | A stop reason absent from the baseline window appears | Alert (labelled environment when it coincides with exhausted provider retries) |
| R5 | The median time to merge exceeds 1.5 times the baseline | Alert |
| R6 | The median tokens per delivered issue exceed 1.5 times the baseline | Alert |
| R7 | An expected delivery is inconclusive (neither delivered nor failed) in two consecutive runs, more than half of a run's expected deliveries are inconclusive, or more than 1/3 of the rolling 4-run window's expected deliveries are inconclusive (rotating unknowns) | Alert; the run is not clean |

**A run must be judgeable to be clean.** Unknown deliveries are kept out of n, so on their own they could never lower a rate. A product that stopped producing scorable deliveries would otherwise read as clean. Two guards prevent that:

- R7 fires on persistent, majority or rotating inconclusive deliveries. The last is more than 1/3 of the rolling window.
- When the newest run past the baseline has no known delivery of its own, R3 is not evaluated and the run's verdict is `incomplete`, even when earlier runs in the window delivered. A run with known failures, 0/N included, is judged, never incomplete.

Neither kind of run (R7 fired, or `incomplete` because R3 had no known delivery) counts toward the clean streak.

R5 and R6 are cost and latency alerts, not success signals. Without lead times or complete tokens they are not evaluated, and the run can still be clean. Guard retries, 429 retries and gateway restarts often mark tokens incomplete.

R3 uses a two-sample test because comparing a Wilson bound with a 100% baseline point rate blocks on a single miss. That gave about 30-39% false alarms a week for a steady 95-98% product, each holding for about 4 runs, so "four consecutive runs without a regression" was out of reach.

The **baseline** is the first two accepted runs of a series. The 1.5 tolerance
is the starting value; changing it is a reviewed change to this page.

A regression gets an issue labelled `regression` right away and outranks
feature work. An unexplained regression blocks the next release.

## Compute the trend

`tools/evaluation/trend.py` applies these rules. It reads only the run
records, needs no network, and gives byte-identical output for the same
records:

```bash
# One run record per run from the joined reports. --role names every role
# the run evaluated (default: every corpus role). The seed output names the
# corpus id of an issue that never ran.
python3 tools/evaluation/trend.py record \
  --report eval-20261229a/go/report/eval-report.json \
  --report eval-20261229a/python/report/eval-report.json \
  --seed eval-20261229a/go/seed.jsonl --seed eval-20261229a/python/seed.jsonl \
  --role go --role python \
  --corpus tools/evaluation/corpus/v1/corpus.json \
  --platform kind --series corpus-v1 --run-id 20261229a --date 2026-12-29 \
  --attempts 2 --timeout-minutes 15 \
  --output docs/evidence/regression/2026-12-29-kind/run-record.json

# Or one record per role, as each cell finishes: the same run id, budget and
# flags, and the run's full role list in each.
python3 tools/evaluation/trend.py record \
  --report eval-20261229a/go/report/eval-report.json --seed eval-20261229a/go/seed.jsonl \
  --role go --role python --corpus tools/evaluation/corpus/v1/corpus.json \
  --platform kind --series corpus-v1 --run-id 20261229a --date 2026-12-29 \
  --attempts 2 --timeout-minutes 15 \
  --output docs/evidence/regression/2026-12-29-kind/run-record-go.json

# The trend and the rules over every published run.
python3 tools/evaluation/trend.py analyze docs/evidence/regression \
  --json trend.json --markdown trend.md
```

- **Series.** A series is one series id on one platform and model cell. Its
  runs must share the corpus (digest, baseline commits and cases), the
  budget, the installer flags digest and the declared roles; the tool
  refuses a record that changes any of them under the same series id, so a
  go-only run and a go and python run never share a series. A new series id
  starts a new baseline. The series with the newest measured run is judged;
  a newer series with no measured run yet makes the result `incomplete`,
  never clear, and never hides the judged series' findings.
- **Which run is judged.** The rules judge the newest measured run: accepted
  and complete. A run recorded with `accepted: false` (an environment
  failure, for example) is listed and never measured. A run that did not
  publish every role it declares, or every corpus case of its roles, is
  listed with what is missing and never measured; when it is the newest run,
  the verdict is `incomplete`, never clear. R3 to R6 wait for the baseline
  and never judge a baseline run. R2 needs three earlier runs before the two
  failures. "Consecutive" in R1 and R2 counts measured runs only: a rejected
  or incomplete run between two is skipped. The rolling window is the newest
  4 measured runs, so early windows include the baseline runs.
- **Within two attempts.** A case counts when it merged with at most two
  attempts, whatever the budget. Only `fail` is a failure: an expected
  delivery scored `inconclusive` or not scored is unknown, kept out of n for
  R2 and R3 and reported apart; negative cases stay under R1. Token totals
  the report marks incomplete are counted, never compared, and R5 never
  compares console lead times with battery seconds.
- **History.** Every measured run keeps the verdict the rules gave it when it
  was the newest, and whether it is clean. Clean means no R1, R2 or R3
  regression, R3 had data, no run at or below 50%, and no R7. Each series counts its newest clean
  measured runs (`consecutiveWithoutRegression`, baseline runs included)
  and its consecutive clean runs after the baseline (`cleanPastBaseline`).
  The scope-freeze and release condition is `cleanPastBaseline` of at least
  4, because baseline runs are never judged by R2 to R6. An ordinary alert
  (R3 drift, R4, R5, R6) does not break either count. A rejected or
  incomplete run neither breaks the count nor adds to it, so the count does
  not prove consecutive calendar weeks. The release gate (#1627) checks
  weekly continuity. The release gate
  still checks that the newest run is on the release revision; each run
  lists its `release`.
- **Evidence.** Every rule is reported as fired, clear or not evaluated, with
  the runs, cases and numbers behind it.
- **Exit status.** 0 when no rule fired (rules not yet evaluated are listed
  as such), 1 on a regression (R1, R2 or R3), 3 when only alerts fired, 4
  when the newest run is incomplete or the newest series has no measured run
  and nothing blocks, 2 on an unreadable or inconsistent record or report
  (NaN and Infinity included). The `evaluation` workflow runs it on every change to
  `docs/evidence/regression/**` and fails only on exit 2: the other results
  are shown in the job summary, and the release gate reads the trend.

## How the battery steers work

- **Scope freeze.** No new integrations, demos or user-facing surfaces until
  four consecutive weekly runs show no R1, R2 or R3 regression.
- **Release gates.** The exit criteria in the
  [release plan](../releases/release-plan.md#exit-criteria) still apply in full.
  This agreement adds three conditions to every stage promotion (Beta,
  Release Candidate, General Availability). Daily pre-releases are not stage
  promotions: their gate is in the
  [daily pre-release runbook](../operations/daily-release.md):
  - four consecutive weekly runs with no R1, R2 or R3 regression, the last one
    on the release revision;
  - no open P0 or P1 defect;
  - a clean install on every supported mode.

  The release plan records the per-release thresholds (#1627).
- **Report against the trend.** Status updates say what moved the battery, not
  only what merged.
- **Every failure becomes an improvement.** A failed run produces an issue, a
  fix or a sharper diagnostic before the retry.
- **Backlog discipline.** Each working window closes more issues than it opens,
  and work in progress stays limited. Low-severity audit findings are grouped
  into one tracking issue.
- **Changes are judged by the battery.** Before starting work, ask whether it
  moves the success rate, protects it or improves the regression watch. If it
  does none of these, it waits.
