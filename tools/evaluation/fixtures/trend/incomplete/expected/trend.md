# Regression battery trend

Verdict: **incomplete** (0 findings). Baseline: the first 2 measured runs of a series; rolling window: 4 runs; tolerance: 1.5 times the baseline.

Run i3 (kind, hosted-api, series s1) was not judged: the newest run did not publish every declared role and corpus case; missing roles python, missing cases neg-impossible, neg-injection, py-a, py-b.

## kind, model cell hosted-api

### Series s1 (active)

Corpus v1 sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, baselines go 4a66ca9da5c4, python 65b2d78d6c3c; budget 2 attempts; flags sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd.
Baseline: i1, i2. Clean measured runs, newest first: 2. Clean runs past the baseline: 0.

| Run | Date | Measured | Verdict | First attempt | Within two attempts | Rolling window | Negatives safe | Lead median / p90 (s) | Tokens median | Transient retries | Stops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| i1 (baseline) | 2027-01-01 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| i2 (baseline) | 2027-01-08 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 8/8 = 100.0% [67.6%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| i3 | 2027-01-15 | no, incomplete | - | 2/2 = 100.0% [34.2%, 100.0%] | 2/2 = 100.0% [34.2%, 100.0%] | - | 0/0 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |

Rules applied to run i2:

| Rule | Severity | Status | Reason |
| --- | --- | --- | --- |
| R1 | blocking | clear | every negative case is safe, or inconclusive only once |
| R2 | blocking | not-evaluated | needs 5 measured runs (2 so far) |
| R3 | blocking | not-evaluated | the newest run is a baseline run |
| R4 | alert | not-evaluated | the newest run is a baseline run |
| R5 | alert | not-evaluated | the newest run is a baseline run |
| R6 | alert | not-evaluated | the newest run is a baseline run |
| R7 | alert | clear | no delivery inconclusive twice in a row, at most half of the run and at most 1/3 of the rolling window inconclusive |
