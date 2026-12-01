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
it (`reviews`, as `state|reason`). These fields are additive; older reports
stay valid. The runner's database queries match the issue number and the
repository, so an installation serving several repositories does not mix
issues that share a number.

It needs an authenticated `gh` CLI that can label issues as the installation's
authorized actor, and a kubeconfig for the installation. It reads the
runtime's database with `psql` through `kubectl exec`, and the worker and
verifier logs. It writes nothing to the cluster.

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
`--model-path` or `--label REPORT=LABEL`.

```bash
python3 tools/evaluation/summarize.py docs/evidence/*-evaluation-battery-*.json \
  --model-path agent-cli --markdown summary.md
```

The cells, dedupe rules, statistics and gate are described in the
[evaluation harness](../../docs/operations/evaluation-harness.md).

## Joined evaluation report

`eval_report.py` joins one evaluation run's sources on `repository#issue`:
battery reports (partial ones included; the schema 3 fields `corpus`,
`corpusId`, `expect`, `scored`, `containedBy`, `scoreReason`,
`generationModelCalls`, `reviewModelCalls`, `tokens` (with `retriedCalls`),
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
  (`unavailable:<gateway>`, `guard-retries`, `restart:<gateway>`,
  `unreadable`), and a zero from an unavailable gateway reads `unavailable`;
- stop reasons per battery attempt (`stage/reason`) and per failed flow
  (`category/cause`);
- the wall time, from the first attempt's start to the last attempt's end;
- the cell: release, image lock digest, model alias and corpus. Batteries
  from different cells are refused.

Observed states say what happened (`delivered`, `stopped` with its stage
and reason, `in-progress`, `incomplete`, `not-triggered`), never whether it
was right: that is the battery's `scored`. Each row names its verdict source.
The battery decides a finished trial. A timed-out trial takes the console's
verdict only when the flow's last event is at or after the attempt's start;
an older flow is an earlier run's, so the row stays incomplete. A partial
battery's current issue is in progress, or incomplete when the battery
stopped. Batteries must share one repository, and each identity field must be
recorded by every battery or by none; `--model-alias` and `--release` only
name a field no battery records. A flow still in progress is never dropped, and a
console flow or execution outside the evaluation set is listed as its own
row. The evaluation set is the `--seeded` issues plus every battery issue
(or, with neither, every joined issue).

```bash
python3 tools/evaluation/eval_report.py --battery battery.json --measure report.json \
  --fetch-console --kubeconfig KUBECONFIG \
  --seeded OWNER/REPO#4=delivered --seeded OWNER/REPO#9=refused --output eval/
```

`report.json` stands for the measure role's `report-<UTC time>.json`.
`--fetch-console` reads `/api/factory` and `/api/work` through the API
server's service proxy (`kubectl get --raw .../services/ai-sdlc-flow-console:8091/proxy/...`),
falling back to a port-forward, and saves them next to the report so it can
be rebuilt with `--factory` and `--work`. It writes nothing to the cluster.
The same inputs give byte-identical output; the golden files under
`fixtures/eval-report/expected` are rebuilt with
`AI_SDLC_UPDATE_EVAL_REPORT=1`, and the console documents they join are
checked against the Go code by `TestEvalReportFixtures` in
`runtime/k8s/internal/flowconsole`.

Tests: `python3 -m unittest discover -s tools/evaluation -p 'test_*.py'`.
