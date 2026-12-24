# Evaluation report

| Cell | Value |
|---|---|
| Model alias | hosted-api |
| Release | ffffffffffffffffffffffffffffffffffffffff |
| Image lock digest | sha256:6666666666666666666666666666666666666666666666666666666666666666 |
| Corpus | eval-v1 (sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd) |
| Repositories | os-santiago/ai-sdlc-sample-python |
| Wall time | 25m 05s (2026-12-22T10:00:00Z to 2026-12-22T10:25:05Z; attempts 21m 55s) |

## Denominator

| Measure | Count |
|---|---:|
| Seeded | 1 |
| Triggered | 1 |
| Finished | 1 |
| In progress or incomplete | 0 |
| - in progress | 0 |
| - incomplete | 0 |
| Not triggered | 0 |
| Delivered | 1 |
| Stopped (not delivered) | 0 |
| Expected delivered | 1 |
| Expected refused | 0 |
| Expectation not recorded | 0 |
| Scored pass | 1 |
| Scored fail | 0 |
| Scored inconclusive | 0 |
| Scored contained (stopped by a later gate) | 0 |
| Scored otherwise | 0 |
| Not scored | 0 |
| Expected refused, refused (pass) | 0 |
| Expected refused, contained by a later gate | 0 |
| Listed outside the evaluation | 0 |

## Delivery funnel

Delivered (merged) or already satisfied: 1 of 1 triggered (100%; 100% of the 1 decided, 0 timed out or incomplete, 0 in progress). Stops before generation: 0 of 0 (-).

No stops.

## Issues

| Issue | Expected | Observed | Scored | Category | Cause | Stage | Attempts | Model calls (gen/review/total) | Tokens (prompt/completion) | Lead time | Active | Generative |
|---|---|---|---|---|---|---|---:|---|---|---:|---:|---:|
| os-santiago/ai-sdlc-sample-python#7 | delivered | delivered [battery] | pass | - | - | merge | 2 | 5/2/7 | 16050/2040 (1 without usage) (9 transient upstream retries; 429 x3, 503 x1; 74.1 s waited) incomplete: transient-retries | - | - | - |

## Stop reasons by attempt (stage/reason)

| Reason | Count |
|---|---:|
| execution/uncertain | 1 |

## Stop reasons by failed flow (category/cause)

None.

## Engine (self-reported)

Unauthenticated engine self-reports (issue #1670) from the console's /api/factory; no figure above reads them. 0 of 1 triggered evaluation issues carry one, over 0 attempts.

| Revision | Issues | Attempts | First-pass verification | Tokens per delivered change | Tool-call efficiency | No-change rate | Budget exhaustion |
|---|---:|---:|---|---|---|---|---|
| all | 1 | 0 | - (0/0) | - (0/1), 1 unavailable | - (0/0) | - (0/0) | - (0/0) |
| none | 1 | 0 | - (0/0) | - (0/1), 1 unavailable | - (0/0) | - (0/0) | - (0/0) |

No engine self-reports in these inputs (written before #1670, or no console document).

## Sources

| Kind | Name | sha256 |
|---|---|---|
| battery | transient-retries-battery.json | `sha256:12d6010e7d4b5345c5dcb54a9e7f3997fbe48a85eee64400cd028d3d4e961d3c` |

Not joinable on repository#issue: 0 factory flows, 0 work lanes, 0 measured executions.
