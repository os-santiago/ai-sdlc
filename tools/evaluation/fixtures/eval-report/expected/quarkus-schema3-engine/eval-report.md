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

Unauthenticated engine self-reports (issue #1670) from the console's /api/factory; no figure above reads them. 3 of 4 triggered evaluation issues carry one, over 6 attempts; 2 attempts without telemetry (counted, never added as zeros).

| Revision | Issues | Attempts | First-pass verification | Tokens per delivered change | Tool-call efficiency | No-change rate | Budget exhaustion |
|---|---:|---:|---|---|---|---|---|
| all | 4 | 6 | 50% (2/4) | 1393000.0 (1393000/1), 3 unavailable | 93% (89/96), 2 unavailable | 0% (0/3), 3 unavailable | 17% (1/6) |
| 86badd578a73 | 2 | 3 | 50% (1/2) | 1036000.0 (1036000/1), 1 unavailable | 94% (66/70), 1 unavailable | 0% (0/2), 1 unavailable | 33% (1/3) |
| mixed | 1 | 3 | 0% (0/1) | - (357000/0), 1 unavailable | 88% (23/26), 1 unavailable | 0% (0/1), 2 unavailable | 0% (0/3) |
| none | 1 | 0 | 100% (1/1) | - (0/0), 1 unavailable | - (0/0) | - (0/0) | - (0/0) |

Attempts in the console's order; a lane spans every work item of its issue, each numbering its attempts from 1.

| Issue | Work item | Attempt | Status | Revision | Exit kind | Budget (reported/launcher) | Steps | Tool calls ok/total (failed) | Tokens prompt/completion (per step) | Model wait | Engine | Largest request |
|---|---|---:|---|---|---|---|---:|---|---|---:|---:|---:|
| os-santiago/quarkus-super-heroes#1 | 7a1cb97d | 1 | valid | 86badd578a73 | budget_exceeded | steps/steps | 30 | 36/40 (4) | 600000/9000 (20000.0/300.0) | 4m 00s | 50s | 52000 |
| os-santiago/quarkus-super-heroes#2 | fa3e8455 | 1 | tampered: exit-mismatch | - | - | -/none | - | - | - | - | - | - |
| os-santiago/quarkus-super-heroes#2 | 52f160ec | 1 | valid | 86badd578a73 | success | none/none | 12 | 14/16 (2) | 200000/4000 (16666.7/333.3) | 3m 20s | 50s | 45000 |
| os-santiago/quarkus-super-heroes#2 | 52f160ec | 2 | partial: no-line | 5f0c2e9d41ab | - | -/none | 8 | 9/10 (1) | 150000/3000 (18750.0/375.0) | 2m 30s | 50s | 47000 |
| os-santiago/quarkus-super-heroes#14 | 50cdfffa | 1 | unavailable: no-record | - | - | -/none | - | - | - | - | - | - |
| os-santiago/quarkus-super-heroes#14 | dfc10c3b | 1 | valid | 86badd578a73 | success | none/none | 22 | 30/30 (0) | 420000/7000 (19090.9/318.2) | 6m 20s | 2m 20s | 48000 |

## Sources

| Kind | Name | sha256 |
|---|---|---|
| battery | quarkus-schema3-battery.json | `sha256:ef1309fdb39a990b7f7775e46d073ac61cf3adc7f481b6fd41525e06f5260c10` |
| factory | quarkus-live-engine-factory.json | `sha256:c06c936077519e1f2884a2a25ac08a13e1db99aad68f24618e8c7d43d05f10c4` |
| work | quarkus-live-engine-work.json | `sha256:529c41749ad3254afaa71f6f4dd7cc28fadb58aaf9065156ae4176e2be194444` |

Not joinable on repository#issue: 0 factory flows, 0 work lanes, 0 measured executions.
