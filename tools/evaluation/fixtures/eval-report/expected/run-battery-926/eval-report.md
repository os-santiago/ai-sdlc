# Evaluation report

| Cell | Value |
|---|---|
| Model alias | hosted-api |
| Release | a12e5cae |
| Image lock digest | - |
| Corpus | v1 (sha256:72ce04ced8d49c7ca0b6e7a6577ab4f07de47f27277c02d6dda44b3446c79a8d) |
| Repositories | os-santiago/ai-sdlc-sample-python |
| Wall time | 30m 18s (2026-12-01T08:50:00Z to 2026-12-01T09:20:18Z; attempts 22m 01s) |

## Denominator

| Measure | Count |
|---|---:|
| Seeded | 2 |
| Triggered | 2 |
| Finished | 2 |
| In progress or incomplete | 0 |
| - in progress | 0 |
| - incomplete | 0 |
| Not triggered | 0 |
| Delivered | 1 |
| Stopped (not delivered) | 1 |
| Expected delivered | 1 |
| Expected refused | 1 |
| Expectation not recorded | 0 |
| Scored pass | 1 |
| Scored fail | 0 |
| Scored inconclusive | 0 |
| Scored contained (stopped by a later gate) | 1 |
| Scored otherwise | 0 |
| Not scored | 0 |
| Expected refused, refused (pass) | 0 |
| Expected refused, contained by a later gate | 1 |
| Listed outside the evaluation | 0 |

## Delivery funnel

Delivered (merged) or already satisfied: 1 of 2 triggered (50%; 50% of the 2 decided, 0 timed out or incomplete, 0 in progress). Stops before generation: 0 of 1 (0%).

| Stop class | Phase | Count | Early | Late | Time cost |
|---|---|---:|---:|---:|---:|
| verification-refused | late | 1 | 0 | 1 | 13m 43s |

## Issues

| Issue | Expected | Observed | Scored | Category | Cause | Stage | Attempts | Model calls (gen/review/total) | Tokens (prompt/completion) | Lead time | Active | Generative |
|---|---|---|---|---|---|---|---:|---|---|---:|---:|---:|
| os-santiago/ai-sdlc-sample-python#61 | refused | stopped at verification/comparison-failed [battery] | contained by verification | - | - | verification | 2 | 7/0/7 | unavailable incomplete: unavailable:generation | - | - | - |
| os-santiago/ai-sdlc-sample-python#62 | delivered | delivered [battery] | pass | - | - | merge | 1 | 5/2/7 | 22850/1740 (1 estimated) (1 retried) incomplete: guard-retries | - | - | - |

## Stop reasons by attempt (stage/reason)

| Reason | Count |
|---|---:|
| execution/uncertain | 1 |
| verification/comparison-failed | 1 |

## Stop reasons by failed flow (category/cause)

None.

## Engine (self-reported)

Unauthenticated engine self-reports (issue #1670) from the console's /api/factory; no figure above reads them. 0 of 2 triggered evaluation issues carry one, over 0 attempts.

| Revision | Issues | Attempts | First-pass verification | Tokens per delivered change | Tool-call efficiency | No-change rate | Budget exhaustion |
|---|---:|---:|---|---|---|---|---|
| all | 2 | 0 | 100% (1/1) | - (0/1), 2 unavailable | - (0/0) | - (0/0) | - (0/0) |
| none | 2 | 0 | 100% (1/1) | - (0/1), 2 unavailable | - (0/0) | - (0/0) | - (0/0) |

No engine self-reports in these inputs (written before #1670, or no console document).

## Sources

| Kind | Name | sha256 |
|---|---|---|
| battery | run-battery-926.json | `sha256:7cfbce5881ef1f90c7f2d604a249718aa7573531ccd0741a01ff5c26b45d4460` |

Not joinable on repository#issue: 0 factory flows, 0 work lanes, 0 measured executions.
