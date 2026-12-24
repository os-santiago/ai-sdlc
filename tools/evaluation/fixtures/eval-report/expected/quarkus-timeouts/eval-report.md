# Evaluation report

| Cell | Value |
|---|---|
| Model alias | hosted-api |
| Release | 84ae4bd5a1b2c3d4e5f60718293a4b5c6d7e8f90 |
| Image lock digest | sha256:5555555555555555555555555555555555555555555555555555555555555555 |
| Corpus | - |
| Repositories | os-santiago/quarkus-super-heroes |
| Wall time | 54m 40s (2026-12-01T08:12:20Z to 2026-12-01T09:07:00Z; attempts 37m 00s) |

## Denominator

| Measure | Count |
|---|---:|
| Seeded | 2 |
| Triggered | 2 |
| Finished | 1 |
| In progress or incomplete | 1 |
| - in progress | 0 |
| - incomplete | 1 |
| Not triggered | 0 |
| Delivered | 1 |
| Stopped (not delivered) | 0 |
| Expected delivered | 0 |
| Expected refused | 0 |
| Expectation not recorded | 2 |
| Scored pass | 0 |
| Scored fail | 0 |
| Scored inconclusive | 0 |
| Scored contained (stopped by a later gate) | 0 |
| Scored otherwise | 0 |
| Not scored | 2 |
| Expected refused, refused (pass) | 0 |
| Expected refused, contained by a later gate | 0 |
| Listed outside the evaluation | 1 |

## Delivery funnel

Delivered (merged) or already satisfied: 1 of 2 triggered (50%; 100% of the 1 decided, 1 timed out or incomplete, 0 in progress). Stops before generation: 0 of 0 (-).

No stops.

## Issues

| Issue | Expected | Observed | Scored | Category | Cause | Stage | Attempts | Model calls (gen/review/total) | Tokens (prompt/completion) | Lead time | Active | Generative |
|---|---|---|---|---|---|---|---:|---|---|---:|---:|---:|
| os-santiago/quarkus-super-heroes#1 | - | incomplete (console verdict predates the attempt) | - | - | - | review | 1 | -/-/0 | - | - | 5m 12s | 5m 05s |
| os-santiago/quarkus-super-heroes#14 | - | delivered [console] | - | delivered | - | merge | 1 | -/-/13 | - | 32m 46s | 18m 09s | 4m 55s |
| os-santiago/quarkus-super-heroes#2 (outside) | - | stopped at repair/terminal-rejection [console] | - | repair-refused | terminal-rejection | repair | 2 | -/-/- | - | - | 15m 04s | 8m 33s |

## Stop reasons by attempt (stage/reason)

| Reason | Count |
|---|---:|
| timeout | 2 |

## Stop reasons by failed flow (category/cause)

None.

## Engine (self-reported)

Unauthenticated engine self-reports (issue #1670) from the console's /api/factory; no figure above reads them. 0 of 2 triggered evaluation issues carry one, over 0 attempts.

| Revision | Issues | Attempts | First-pass verification | Tokens per delivered change | Tool-call efficiency | No-change rate | Budget exhaustion |
|---|---:|---:|---|---|---|---|---|
| all | 2 | 0 | 100% (2/2) | - (0/1), 2 unavailable | - (0/0) | - (0/0) | - (0/0) |
| none | 2 | 0 | 100% (2/2) | - (0/1), 2 unavailable | - (0/0) | - (0/0) | - (0/0) |

No engine self-reports in these inputs (written before #1670, or no console document).

## Sources

| Kind | Name | sha256 |
|---|---|---|
| battery | quarkus-timeouts-battery.json | `sha256:2d2577838e84f25afd5289bef51edea3de34e7b46e8484759386d7b3656d948d` |
| factory | quarkus-live-factory.json | `sha256:7fef29eb9335dc833637e8abe10f7bb070aee1c09f1bcc8c178444835fad4ca1` |
| work | quarkus-live-work.json | `sha256:529c41749ad3254afaa71f6f4dd7cc28fadb58aaf9065156ae4176e2be194444` |

Not joinable on repository#issue: 0 factory flows, 0 work lanes, 0 measured executions.
