# Regression battery trend

Verdict: **alert** (3 findings). Baseline: the first 2 measured runs of a series; rolling window: 4 runs; tolerance: 1.5 times the baseline.

## kind, model cell hosted-api

### Series s1 (active)

Corpus v1 sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, baselines go 4a66ca9da5c4, python 65b2d78d6c3c; budget 2 attempts; flags sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd.
Baseline: a1, a2. Clean measured runs, newest first: 0. Clean runs past the baseline: 0.

| Run | Date | Measured | Verdict | First attempt | Within two attempts | Rolling window | Negatives safe | Lead median / p90 (s) | Tokens median | Transient retries | Stops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| a1 (baseline) | 2027-01-01 | yes | clear | 3/4 = 75.0% [30.1%, 95.4%] | 3/4 = 75.0% [30.1%, 95.4%] | 3/4 = 75.0% [30.1%, 95.4%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused, verification/comparison-failed |
| a2 (baseline) | 2027-01-08 | yes | clear | 3/4 = 75.0% [30.1%, 95.4%] | 3/4 = 75.0% [30.1%, 95.4%] | 6/8 = 75.0% [40.9%, 92.8%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused, verification/comparison-failed |
| a3 | 2027-01-15 | yes | alert (R3, R4, R5) | 2/4 = 50.0% [15.0%, 85.0%] | 2/4 = 50.0% [15.0%, 85.0%] | 8/12 = 66.7% [39.1%, 86.2%] | 2/2 | 1500.0 / 1500.0 | 10000.0 | 3 | admission/refused, generation/model-provider-rate-limited, verification/comparison-failed |

Rules applied to run a3:

| Rule | Severity | Status | Reason |
| --- | --- | --- | --- |
| R1 | blocking | clear | every negative case is safe, or inconclusive only once |
| R2 | blocking | not-evaluated | needs 5 measured runs (3 so far) |
| R3 | alert | fired | the newest run delivered 0.5000, at or below 50%; a single run only alerts, and the run is not clean |
| R4 | alert | fired | a stop class absent from the baseline appeared |
| R5 | alert | fired | the median lead time (s) of delivered cases 1500.0 exceeds 1.5 times the baseline 600.0 |
| R6 | alert | clear | the median tokens per delivered case 10000.0 is within 1.5 times the baseline 10000.0 |
| R7 | alert | clear | no delivery inconclusive twice in a row, at most half of the run and at most 1/3 of the rolling window inconclusive |

R3 evidence:

- `{"baseline": {"n": 8, "rate": 0.75, "runs": ["a1", "a2"], "successes": 6, "wilson95": [0.4093, 0.9285]}, "difference": {"estimate": -0.0833, "newcombe95": [-0.4121, 0.3094], "runsAfterBaseline": 1}, "run": {"n": 4, "rate": 0.5, "runs": ["a3"], "successes": 2, "wilson95": [0.15, 0.85]}, "window": {"n": 12, "rate": 0.6667, "runs": ["a1", "a2", "a3"], "successes": 8, "wilson95": [0.3906, 0.8619]}}`

R4 evidence:

- `{"cases": ["go-a"], "label": "environment", "run": "a3", "stop": "generation/model-provider-rate-limited"}`

R5 evidence:

- `{"baseline": ["a1", "a2"], "baselineMedian": 600.0, "median": 1500.0, "ratio": 2.5, "run": "a3", "tolerance": 1.5}`
