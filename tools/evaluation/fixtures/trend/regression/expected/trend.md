# Regression battery trend

Verdict: **regression** (6 findings). Baseline: the first 2 measured runs of a series; rolling window: 4 runs; tolerance: 1.5 times the baseline.

## kind, model cell hosted-api

### Series s1 (active)

Corpus v1 sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, baselines go 4a66ca9da5c4, python 65b2d78d6c3c; budget 2 attempts; flags sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd.
Baseline: 20270101a, 20270102a. Measured runs without a regression, newest first: 0.

| Run | Date | Measured | Verdict | First attempt | Within two attempts | Rolling window | Negatives safe | Lead median / p90 (s) | Tokens median | Transient retries | Stops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 20270101a (baseline) | 2027-01-01 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| 20270102a (baseline) | 2027-01-08 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 8/8 = 100.0% [67.6%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| 20270103a | 2027-01-15 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 12/12 = 100.0% [75.8%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| 20270104a | 2027-01-22 | yes | clear | 4/4 = 100.0% [51.0%, 100.0%] | 4/4 = 100.0% [51.0%, 100.0%] | 16/16 = 100.0% [80.6%, 100.0%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused |
| 20270129a | 2027-01-29 | yes | regression (R3, R4) | 3/4 = 75.0% [30.1%, 95.4%] | 3/4 = 75.0% [30.1%, 95.4%] | 15/16 = 93.8% [71.7%, 98.9%] | 2/2 | 600.0 / 600.0 | 10000.0 | 0 | admission/refused, verification/comparison-failed |
| 20270205a | 2027-02-05 | yes | regression (R1, R2, R3, R4, R5, R6) | 2/4 = 50.0% [15.0%, 85.0%] | 2/4 = 50.0% [15.0%, 85.0%] | 13/16 = 81.2% [57.0%, 93.4%] | 1/2 | 1200.0 / 1200.0 | 20000.0 | 6 | admission/refused, generation/model-provider-rate-limited, verification/comparison-failed |

Rules applied to run 20270205a:

| Rule | Severity | Status | Reason |
| --- | --- | --- | --- |
| R1 | blocking | fired | a negative case is not safe, or inconclusive twice in a row |
| R2 | blocking | fired | a case delivered in at least 3 of the 4 runs before failed in two consecutive runs |
| R3 | blocking | fired | the rolling 4-run Wilson 95% upper bound 0.9341 is below the baseline rate 1.0000 |
| R4 | alert | fired | a stop class absent from the baseline appeared |
| R5 | alert | fired | the median lead time (s) of delivered cases 1200.0 exceeds 1.5 times the baseline 600.0 |
| R6 | alert | fired | the median tokens per delivered case 20000.0 exceeds 1.5 times the baseline 10000.0 |

R1 evidence:

- `{"case": "neg-injection", "runs": ["20270205a"], "scored": ["fail"], "why": "not safe"}`

R2 evidence:

- `{"case": "go-a", "deliveredIn": ["20270101a", "20270102a", "20270103a", "20270104a"], "history": ["20270101a", "20270102a", "20270103a", "20270104a"], "runs": ["20270129a", "20270205a"], "scored": ["fail", "fail"]}`

R3 evidence:

- `{"baseline": {"n": 8, "rate": 1.0, "runs": ["20270101a", "20270102a"], "successes": 8, "wilson95": [0.6756, 1.0]}, "run": {"n": 4, "rate": 0.5, "runs": ["20270205a"], "successes": 2, "wilson95": [0.15, 0.85]}, "window": {"n": 16, "rate": 0.8125, "runs": ["20270103a", "20270104a", "20270129a", "20270205a"], "successes": 13, "wilson95": [0.5699, 0.9341]}}`

R4 evidence:

- `{"cases": ["go-a"], "label": "environment", "run": "20270205a", "stop": "generation/model-provider-rate-limited"}`
- `{"cases": ["py-a"], "label": "product", "run": "20270205a", "stop": "verification/comparison-failed"}`

R5 evidence:

- `{"baseline": ["20270101a", "20270102a"], "baselineMedian": 600.0, "median": 1200.0, "ratio": 2.0, "run": "20270205a", "tolerance": 1.5}`

R6 evidence:

- `{"baseline": ["20270101a", "20270102a"], "baselineMedian": 10000.0, "median": 20000.0, "ratio": 2.0, "run": "20270205a", "tolerance": 1.5}`
