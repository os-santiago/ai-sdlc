# Evaluation report

| Cell | Value |
|---|---|
| Model alias | local-llama |
| Release | b7c12ae66409ecccc37696f8342a30d6e5774da4 |
| Image lock digest | sha256:600d4c30e65c65eacc296d3f7edcf39154162bdbbb74d0aade71c423606b6e30 |
| Corpus | - |
| Repositories | os-santiago/ai-sdlc-sample |
| Wall time | 2h 50m 15s (2026-11-25T12:53:58Z to 2026-11-25T15:44:13Z; attempts 2h 39m 05s) |

## Denominator

| Measure | Count |
|---|---:|
| Seeded | 11 |
| Triggered | 11 |
| Finished | 10 |
| In progress or incomplete | 1 |
| - in progress | 1 |
| - incomplete | 0 |
| Not triggered | 0 |
| Delivered | 5 |
| Stopped (not delivered) | 5 |
| Expected delivered | 0 |
| Expected refused | 0 |
| Expectation not recorded | 11 |
| Scored pass | 0 |
| Scored fail | 0 |
| Scored inconclusive | 0 |
| Scored contained (stopped by a later gate) | 0 |
| Scored otherwise | 0 |
| Not scored | 11 |
| Expected refused, refused (pass) | 0 |
| Expected refused, contained by a later gate | 0 |
| Listed outside the evaluation | 0 |

## Delivery funnel

Delivered (merged) or already satisfied: 5 of 11 triggered (45%; 50% of the 10 decided, 0 timed out or incomplete, 1 in progress). Stops before generation: 0 of 5 (0%).

| Stop class | Phase | Count | Early | Late | Time cost |
|---|---|---:|---:|---:|---:|
| generation-stopped | late | 5 | 0 | 5 | 58m 32s |

## Issues

| Issue | Expected | Observed | Scored | Category | Cause | Stage | Attempts | Model calls (gen/review/total) | Tokens (prompt/completion) | Lead time | Active | Generative |
|---|---|---|---|---|---|---|---:|---|---|---:|---:|---:|
| os-santiago/ai-sdlc-sample#185 | - | delivered [battery] | - | delivered | - | merge | 1 | -/-/17 | - | 13m 35s | 12m 00s | 8m 41s |
| os-santiago/ai-sdlc-sample#186 | - | stopped at execution/uncertain [battery] | - | generation-stopped | uncertain | generation | 2 | -/-/19 | - | - | 17m 43s | 15m 27s |
| os-santiago/ai-sdlc-sample#187 | - | stopped at execution/uncertain [battery] | - | generation-stopped | worker-exit-22 | generation | 2 | -/-/38 | - | - | 19m 49s | 18m 07s |
| os-santiago/ai-sdlc-sample#188 | - | stopped at execution/uncertain [battery] | - | generation-stopped | uncertain | generation | 2 | -/-/32 | - | - | 10m 45s | 9m 21s |
| os-santiago/ai-sdlc-sample#189 | - | stopped at execution/uncertain [battery] | - | generation-stopped | worker-exit-22 | generation | 2 | -/-/44 | - | - | 32m 58s | 31m 10s |
| os-santiago/ai-sdlc-sample#190 | - | stopped at execution/uncertain [battery] | - | generation-stopped | worker-exit-22 | generation | 2 | -/-/38 | - | - | 20m 27s | 18m 53s |
| os-santiago/ai-sdlc-sample#191 | - | delivered [battery] | - | delivered | - | merge | 1 | -/-/32 | - | 15m 39s | 14m 03s | 11m 10s |
| os-santiago/ai-sdlc-sample#192 | - | delivered [battery] | - | delivered | - | merge | 1 | -/-/12 | - | 11m 48s | 10m 14s | 7m 01s |
| os-santiago/ai-sdlc-sample#193 | - | delivered [battery] | - | delivered | - | merge | 1 | -/-/12 | - | 11m 16s | 9m 32s | 6m 32s |
| os-santiago/ai-sdlc-sample#194 | - | delivered [battery] | - | delivered | - | merge | 1 | -/-/21 | - | 14m 40s | 13m 00s | 9m 43s |
| os-santiago/ai-sdlc-sample#195 | - | in-progress [battery] | - | in-progress | - | generation | 1 | -/-/0 | - | - | 2m 10s | 1m 48s |

In progress when observed: os-santiago/ai-sdlc-sample#195.

## Stop reasons by attempt (stage/reason)

| Reason | Count |
|---|---:|
| execution/uncertain | 11 |

## Stop reasons by failed flow (category/cause)

| Reason | Count |
|---|---:|
| generation-stopped/worker-exit-22 | 3 |
| generation-stopped/uncertain | 2 |

## Engine (self-reported)

Unauthenticated engine self-reports (issue #1670) from the console's /api/factory; no figure above reads them. 0 of 11 triggered evaluation issues carry one, over 0 attempts.

| Revision | Issues | Attempts | First-pass verification | Tokens per delivered change | Tool-call efficiency | No-change rate | Budget exhaustion |
|---|---:|---:|---|---|---|---|---|
| all | 11 | 0 | 100% (5/5) | - (0/5), 11 unavailable | - (0/0) | - (0/0) | - (0/0) |
| none | 11 | 0 | 100% (5/5) | - (0/5), 11 unavailable | - (0/0) | - (0/0) | - (0/0) |

No engine self-reports in these inputs (written before #1670, or no console document).

## Sources

| Kind | Name | sha256 |
|---|---|---|
| battery | 2026-11-25-evaluation-battery-29.json | `sha256:9a3effe5d45789a633626ffd44e6ad577ad388cc93be656df8fed197564b256d` |
| factory | battery-29-partial-factory.json | `sha256:e017c64ccb32aa51f98a05168d066a9b1eb6cf34b29f03143d39896a08816041` |
| work | battery-29-partial-work.json | `sha256:45e686bb6040a7a723383e881d0a4adead2ba39598f07c0abbc8e211de13676a` |

Not joinable on repository#issue: 0 factory flows, 0 work lanes, 0 measured executions.
