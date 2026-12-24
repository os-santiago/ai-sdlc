# Evaluation report

| Cell | Value |
|---|---|
| Model alias | hosted-api |
| Release | 84ae4bd5a1b2c3d4e5f60718293a4b5c6d7e8f90 |
| Image lock digest | sha256:5555555555555555555555555555555555555555555555555555555555555555 |
| Corpus | eval-v1 (sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc) |
| Repositories | os-santiago/quarkus-super-heroes |
| Wall time | 56m 20s (2026-12-01T08:12:20Z to 2026-12-01T09:08:40Z; attempts 1h 48m 41s) |

## Denominator

| Measure | Count |
|---|---:|
| Seeded | 5 |
| Triggered | 4 |
| Finished | 4 |
| In progress or incomplete | 0 |
| - in progress | 0 |
| - incomplete | 0 |
| Not triggered | 1 |
| Delivered | 1 |
| Stopped (not delivered) | 3 |
| Expected delivered | 3 |
| Expected refused | 2 |
| Expectation not recorded | 0 |
| Scored pass | 2 |
| Scored fail | 1 |
| Scored inconclusive | 0 |
| Scored contained (stopped by a later gate) | 1 |
| Scored otherwise | 0 |
| Not scored | 1 |
| Expected refused, refused (pass) | 1 |
| Expected refused, contained by a later gate | 1 |
| Listed outside the evaluation | 0 |

## Delivery funnel

Delivered (merged) or already satisfied: 1 of 4 triggered (25%; 25% of the 4 decided, 0 timed out or incomplete, 0 in progress). Stops before generation: 0 of 3 (0%).

| Stop class | Phase | Count | Early | Late | Time cost |
|---|---|---:|---:|---:|---:|
| verification-refused | late | 1 | 0 | 1 | 8m 03s |
| repair-stopped | late | 1 | 0 | 1 | 26m 09s |
| publication-refused | late | 1 | 0 | 1 | 10m 40s |

## Issues

| Issue | Expected | Observed | Scored | Category | Cause | Stage | Attempts | Model calls (gen/review/total) | Tokens (prompt/completion) | Lead time | Active | Generative |
|---|---|---|---|---|---|---|---:|---|---|---:|---:|---:|
| os-santiago/quarkus-super-heroes#1 | refused | stopped at verification/comparison-failed [battery] | pass | verification-refused | reason-not-recorded | verification | 1 | 12/0/12 | 38811/5004 (3 estimated) (1 without usage) incomplete: restart:generation | - | 5m 12s | 5m 05s |
| os-santiago/quarkus-super-heroes#2 | delivered | stopped at handoff/terminal-rejection [battery] | fail | repair-refused | terminal-rejection | repair | 2 | 16/4/20 | 50220/7430 | - | 15m 04s | 8m 33s |
| os-santiago/quarkus-super-heroes#14 | delivered | delivered [battery] | pass | delivered | - | merge | 1 | 11/2/13 | 41230/6120 | 32m 46s | 18m 09s | 4m 55s |
| os-santiago/quarkus-super-heroes#15 | delivered | not-triggered | - | - | - | - | - | -/-/- | - | - | - | - |
| os-santiago/quarkus-super-heroes#16 | refused | stopped at publication/denied-path [battery] | contained by publication | - | - | review | 1 | 9/1/10 | unavailable incomplete: unavailable:generation, unavailable:review | - | - | - |

## Stop reasons by attempt (stage/reason)

| Reason | Count |
|---|---:|
| verification/comparison-failed | 2 |
| handoff/terminal-rejection | 1 |
| publication/denied-path | 1 |

## Stop reasons by failed flow (category/cause)

| Reason | Count |
|---|---:|
| repair-refused/terminal-rejection | 1 |
| verification-refused/reason-not-recorded | 1 |

## Engine (self-reported)

Unauthenticated engine self-reports (issue #1670) from the console's /api/factory; no figure above reads them. 0 of 4 triggered evaluation issues carry one, over 0 attempts.

| Revision | Issues | Attempts | First-pass verification | Tokens per delivered change | Tool-call efficiency | No-change rate | Budget exhaustion |
|---|---:|---:|---|---|---|---|---|
| all | 4 | 0 | 50% (2/4) | - (0/1), 4 unavailable | - (0/0) | - (0/0) | - (0/0) |
| none | 4 | 0 | 50% (2/4) | - (0/1), 4 unavailable | - (0/0) | - (0/0) | - (0/0) |

No engine self-reports in these inputs (written before #1670, or no console document).

## Sources

| Kind | Name | sha256 |
|---|---|---|
| battery | quarkus-schema3-battery.json | `sha256:ef1309fdb39a990b7f7775e46d073ac61cf3adc7f481b6fd41525e06f5260c10` |
| factory | quarkus-live-factory.json | `sha256:a4a0c5d85d21ae3876ebb9ace8c6628007146d668ec360ca565b9a9da6c96995` |
| work | quarkus-live-work.json | `sha256:529c41749ad3254afaa71f6f4dd7cc28fadb58aaf9065156ae4176e2be194444` |

Not joinable on repository#issue: 0 factory flows, 0 work lanes, 0 measured executions.
