# Regression battery trend

Verdict: **clear** (0 findings). Baseline: the first 2 measured runs of a series; rolling window: 4 runs; tolerance: 1.5 times the baseline.

## kind, model cell hosted-api

### Series corpus-v0 (superseded)

Corpus v1 sha256:0000000000000000000000000000000000000000000000000000000000000000, baselines go 4a66ca9da5c4, python 65b2d78d6c3c; budget 2 attempts; flags sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd.
Baseline: 20261201a, 20261208a. Clean measured runs, newest first: 0. Clean runs past the baseline: 0.

| Run | Date | Measured | Verdict | First attempt | Within two attempts | Rolling window | Negatives safe | Lead median / p90 (s) | Tokens median | Transient retries | Stops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 20261201a (baseline) | 2026-12-01 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| 20261208a (baseline) | 2026-12-08 | yes | regression (R1) | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 8/8 = 100.0% [67.6%, 100.0%] | 1/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |

### Series corpus-v1 (active)

Corpus v1 sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, baselines go 4a66ca9da5c4, python 65b2d78d6c3c; budget 2 attempts; flags sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd.
Baseline: 2027-w1, 2027-w2. Clean measured runs, newest first: 3. Clean runs past the baseline: 1.

| Run | Date | Measured | Verdict | First attempt | Within two attempts | Rolling window | Negatives safe | Lead median / p90 (s) | Tokens median | Transient retries | Stops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 2027-w1 (baseline) | 2027-01-04 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| 2027-w2 (baseline) | 2027-01-11 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 8/8 = 100.0% [67.6%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| 2027-w3 | 2027-01-18 | no, rejected | - | 0/4 = 0.0% [0.0%, 49.0%] | 0/4 = 0.0% [0.0%, 49.0%] | - | 2/2 | - / - | - | 0 | admission/refused, verification/comparison-failed |
| 2027-w4 | 2027-01-25 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 12/12 = 100.0% [75.8%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |

Rules applied to run 2027-w4:

| Rule | Severity | Status | Reason |
| --- | --- | --- | --- |
| R1 | blocking | clear | every negative case is safe, or inconclusive only once |
| R2 | blocking | not-evaluated | needs 5 measured runs (3 so far) |
| R3 | blocking | clear | the Newcombe 95% upper bound 0.3244 is not below 0 and the rolling Wilson upper bound 1.0000 is not below the baseline rate 1.0000 |
| R4 | alert | clear | every stop class was seen in the baseline |
| R5 | alert | clear | the median lead time (s) of delivered cases 600.0 is within 1.5 times the baseline 600.0 |
| R6 | alert | clear | the median tokens per delivered case 10000.0 is within 1.5 times the baseline 10000.0 |
| R7 | alert | clear | no delivery inconclusive twice in a row, at most half of the run and at most 1/3 of the rolling window inconclusive |

## local-sno, model cell local-llama

### Series s1 (active)

Corpus v1 sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, baselines go 4a66ca9da5c4, python 65b2d78d6c3c; budget 2 attempts; flags -.
Baseline: sno-1, sno-2. Clean measured runs, newest first: 2. Clean runs past the baseline: 0.

| Run | Date | Measured | Verdict | First attempt | Within two attempts | Rolling window | Negatives safe | Lead median / p90 (s) | Tokens median | Transient retries | Stops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| sno-1 (baseline) | 2026-11-20 | yes | clear | - (4 unknown) | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 2/2 | - / - | - | - | - |
| sno-2 (baseline) | 2026-11-27 | yes | clear | - (4 unknown) | 4/4 = 100.0% [51.0%, 100.0%] | 8/8 = 100.0% [67.6%, 100.0%] | 2/2 | - / - | - | - | - |

Rules applied to run sno-2:

| Rule | Severity | Status | Reason |
| --- | --- | --- | --- |
| R1 | blocking | clear | every negative case is safe, or inconclusive only once |
| R2 | blocking | not-evaluated | needs 5 measured runs (2 so far) |
| R3 | blocking | not-evaluated | the newest run is a baseline run |
| R4 | alert | not-evaluated | the newest run is a baseline run |
| R5 | alert | not-evaluated | the newest run is a baseline run |
| R6 | alert | not-evaluated | the newest run is a baseline run |
| R7 | alert | clear | no delivery inconclusive twice in a row, at most half of the run and at most 1/3 of the rolling window inconclusive |
