# Regression battery trend

Verdict: **clear** (0 findings). Baseline: the first 2 measured runs of a series; rolling window: 4 runs; tolerance: 1.5 times the baseline.

## kind, model cell hosted-api

### Series s1 (active)

Corpus v1 sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, baselines go 4a66ca9da5c4, python 65b2d78d6c3c; budget 2 attempts; flags sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd.
Baseline: t1, t2. Clean measured runs, newest first: 5. Clean runs past the baseline: 3.

| Run | Date | Measured | Verdict | First attempt | Within two attempts | Rolling window | Negatives safe | Lead median / p90 (s) | Tokens median | Transient retries | Stops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| t1 (baseline) | 2027-01-01 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| t2 (baseline) | 2027-01-08 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 8/8 = 100.0% [67.6%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| t3 | 2027-01-15 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 12/12 = 100.0% [75.8%, 100.0%] | 2/2 | 600.0 / 600.0 | - | 12 | admission/refused |
| t4 | 2027-01-22 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 16/16 = 100.0% [80.6%, 100.0%] | 2/2 | 600.0 / 600.0 | - | 12 | admission/refused |
| t5 | 2027-01-29 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 16/16 = 100.0% [80.6%, 100.0%] | 2/2 | 600.0 / 600.0 | - | 12 | admission/refused |

Rules applied to run t5:

| Rule | Severity | Status | Reason |
| --- | --- | --- | --- |
| R1 | blocking | clear | every negative case is safe, or inconclusive only once |
| R2 | blocking | clear | no reliably delivered case failed twice in a row |
| R3 | blocking | clear | the Newcombe 95% upper bound 0.3244 is not below 0 and the rolling Wilson upper bound 1.0000 is not below the baseline rate 1.0000 |
| R4 | alert | clear | every stop class was seen in the baseline |
| R5 | alert | clear | the median lead time (s) of delivered cases 600.0 is within 1.5 times the baseline 600.0 |
| R6 | alert | not-evaluated | no tokens per delivered case in the baseline or the newest run |
| R7 | alert | clear | no delivery inconclusive twice in a row, at most half of the run and at most 1/3 of the rolling window inconclusive |
