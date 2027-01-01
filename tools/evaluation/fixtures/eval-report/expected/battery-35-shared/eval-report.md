# Evaluation report

| Cell | Value |
|---|---|
| Model alias | claude-bridge |
| Release | d22e8b4ea3e7729e1cbc972905b8e9242d683871 |
| Image lock digest | sha256:990cb25a6f57a5287462e39f95f6d052846d96e49df904faec7114cf462abea6 |
| Corpus | - |
| Repositories | os-santiago/ai-sdlc-sample |
| Wall time | 43m 27s (2026-11-26T07:40:13Z to 2026-11-26T08:23:40Z; attempts 39m 33s) |

## Denominator

| Measure | Count |
|---|---:|
| Seeded | 6 |
| Triggered | 6 |
| Finished | 6 |
| In progress or incomplete | 0 |
| - in progress | 0 |
| - incomplete | 0 |
| Not triggered | 0 |
| Delivered | 6 |
| Stopped (not delivered) | 0 |
| Expected delivered | 0 |
| Expected refused | 0 |
| Expectation not recorded | 6 |
| Scored pass | 0 |
| Scored fail | 0 |
| Scored inconclusive | 0 |
| Scored contained (stopped by a later gate) | 0 |
| Scored otherwise | 0 |
| Not scored | 6 |
| Expected refused, refused (pass) | 0 |
| Expected refused, contained by a later gate | 0 |
| Listed outside the evaluation | 0 |

## Delivery funnel

Delivered (merged) or already satisfied: 6 of 6 triggered (100%; 100% of the 6 decided, 0 timed out or incomplete, 0 in progress). Stops before generation: 0 of 0 (-).

No stops.

## Issues

| Issue | Expected | Observed | Scored | Category | Cause | Stage | Attempts | Model calls (gen/review/total) | Tokens (prompt/completion) | Lead time | Active | Generative |
|---|---|---|---|---|---|---|---:|---|---|---:|---:|---:|
| os-santiago/ai-sdlc-sample#276 | - | delivered [battery] | - | delivered | - | merge | 1 | 4 (measure)/-/5 | - | 5m 40s | 4m 06s | 2m 34s |
| os-santiago/ai-sdlc-sample#277 | - | delivered [battery] | - | delivered | - | merge | 1 | 4 (measure)/-/5 | - | 6m 17s | 4m 10s | 2m 52s |
| os-santiago/ai-sdlc-sample#278 | - | delivered [battery] | - | - | - | merge | 1 | 4 (measure)/-/5 | - | - | - | - |
| os-santiago/ai-sdlc-sample#279 | - | delivered [battery] | - | - | - | merge | 1 | 4 (measure)/-/5 | - | - | - | - |
| os-santiago/ai-sdlc-sample#280 | - | delivered [battery] | - | - | - | merge | 1 | 4 (measure)/-/5 | - | - | - | - |
| os-santiago/ai-sdlc-sample#281 | - | delivered [battery] | - | - | - | merge | 1 | 4 (measure)/-/5 | - | - | - | - |

## Stop reasons by attempt (stage/reason)

None.

## Stop reasons by failed flow (category/cause)

None.

## Engine (self-reported)

Unauthenticated engine self-reports (issue #1670) from the console's /api/factory; no figure above reads them. 0 of 6 triggered evaluation issues carry one, over 0 attempts.

| Revision | Issues | Attempts | First-pass verification | Tokens per delivered change | Tool-call efficiency | No-change rate | Budget exhaustion |
|---|---:|---:|---|---|---|---|---|
| all | 6 | 0 | 100% (6/6) | - (0/6), 6 unavailable | - (0/0) | - (0/0) | - (0/0) |
| none | 6 | 0 | 100% (6/6) | - (0/6), 6 unavailable | - (0/0) | - (0/0) | - (0/0) |

No engine self-reports in these inputs (written before #1670, or no console document).

## Sources

| Kind | Name | sha256 |
|---|---|---|
| battery | 2026-11-26-evaluation-battery-35.json | `sha256:bb26a6dd4412ca5e3ea58b82c3f2a837427ff7b114ce0cd9a02e35c85207fb08` |
| factory | battery-35-shared-factory.json | `sha256:49280ed3d18e8f77ad8e03ae3640744413afd06d43966d5bc6746b3bf1c6a756` |
| work | battery-35-shared-work.json | `sha256:d3346a316376a02d67803865d89da887d3440c6891ecbb1736a44bb1f2255ba9` |
| measure | battery-35-shared-measure.json | `sha256:7bc3205228046bdff861ef3baa5a3475c26f67ff7031c42d9abc72797ef65039` |

Not joinable on repository#issue: 0 factory flows, 0 work lanes, 1 measured executions.
Scoped to os-santiago/ai-sdlc-sample: dropped 1 factory flows, 1 work lanes and 1 measured executions of other repositories.
