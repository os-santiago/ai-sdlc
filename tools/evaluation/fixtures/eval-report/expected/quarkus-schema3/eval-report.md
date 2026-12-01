# Evaluation report

| Cell | Value |
|---|---|
| Model alias | hosted-api |
| Release | 84ae4bd5a1b2c3d4e5f60718293a4b5c6d7e8f90 |
| Image lock digest | sha256:5555555555555555555555555555555555555555555555555555555555555555 |
| Corpus | eval-v1 (sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc) |
| Repositories | os-santiago/quarkus-super-heroes |
| Wall time | 45m 04s (2026-12-01T08:12:20Z to 2026-12-01T08:57:24Z; attempts 1h 38m 01s) |

## Denominator

| Measure | Count |
|---|---:|
| Seeded | 4 |
| Triggered | 3 |
| Finished | 3 |
| In progress or incomplete | 0 |
| - in progress | 0 |
| - incomplete | 0 |
| Not triggered | 1 |
| Delivered | 1 |
| Refused or stopped | 2 |
| Expected delivered | 3 |
| Expected refused | 1 |
| Expectation not recorded | 0 |
| Scored pass | 2 |
| Scored fail | 1 |
| Scored inconclusive | 0 |
| Listed outside the evaluation | 0 |

## Issues

| Issue | Expected | Observed | Scored | Category | Cause | Stage | Attempts | Model calls (gen/review/total) | Tokens (prompt/completion) | Lead time | Active | Generative |
|---|---|---|---|---|---|---|---:|---|---|---:|---:|---:|
| os-santiago/quarkus-super-heroes#1 | refused | refused | pass | verification-refused | reason-not-recorded | verification | 1 | 12/0/12 | 38811/5004 (3 estimated) (1 without usage) incomplete | - | 5m 12s | 5m 05s |
| os-santiago/quarkus-super-heroes#2 | delivered | refused | fail | repair-refused | terminal-rejection | repair | 2 | 16/4/20 | 50220/7430 | - | 15m 04s | 8m 33s |
| os-santiago/quarkus-super-heroes#14 | delivered | delivered | pass | delivered | - | merge | 1 | 11/2/13 | 41230/6120 | 32m 46s | 18m 09s | 4m 55s |
| os-santiago/quarkus-super-heroes#15 | delivered | not-triggered | - | - | - | - | - | -/-/- | - | - | - | - |

## Stop reasons by attempt (stage/reason)

| Reason | Count |
|---|---:|
| verification/comparison-failed | 2 |
| handoff/terminal-rejection | 1 |

## Stop reasons by failed flow (category/cause)

| Reason | Count |
|---|---:|
| repair-refused/terminal-rejection | 1 |
| verification-refused/reason-not-recorded | 1 |

## Sources

| Kind | Name | sha256 |
|---|---|---|
| battery | quarkus-schema3-battery.json | `sha256:e584e9019eecf4df474390ff2fb470a554d849f40cc1972f85482818902239b4` |
| factory | quarkus-live-factory.json | `sha256:35b7c225fb6c17dc7b3fe380d753d7961b744cfa0286acb6e98e848b32bce67e` |
| work | quarkus-live-work.json | `sha256:529c41749ad3254afaa71f6f4dd7cc28fadb58aaf9065156ae4176e2be194444` |

Not joinable on repository#issue: 0 factory flows, 0 work lanes, 0 measured executions.
