package repositorytests

import "testing"

// Repository readiness (issue #1339) reports a test whose result differs
// between two runs of the same base revision as known-flaky. Verification
// needs no second rule to exclude it from fail-to-pass: whichever base-code
// run the flake lands in, the decide/v10 baseline noise rule (kept by v11)
// already discards a test the candidate did not change, so a known-flaky
// test can neither pass nor refuse a candidate by itself.
func TestAKnownFlakyTestIsExcludedByTheBaselineNoiseRuleWhereverItFails(t *testing.T) {
	for name, tc := range map[string]struct {
		base, cross   Run
		baselineNoise int
		crossNoise    int
	}{
		// The flake lands in the baseline run only.
		"baseline": {noiseRun(t, 1, villainUnitTest, villainUIIT+"!fail", heroUnitTest), noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest, newHeroTest), 0, 0},
		// The flake lands in the cross run only.
		"cross": {noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest), noiseRun(t, 1, villainUnitTest, villainUIIT+"!fail", heroUnitTest, newHeroTest), 0, 1},
		// The flake lands in both base-code runs.
		"both": {noiseRun(t, 1, villainUnitTest, villainUIIT+"!fail", heroUnitTest), noiseRun(t, 1, villainUnitTest, villainUIIT+"!fail", heroUnitTest, newHeroTest), 1, 0},
	} {
		candidate := noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest, newHeroTest)
		d := Decide(noiseVerification(), Evidence{Baseline: tc.base, Cross: tc.cross, Candidate: []Run{candidate}, Changes: noiseChanges})
		if d.Passed || d.Reason != "no-failing-test" || d.Summary.FailToPass != 0 || d.Summary.BaselineNoise != tc.baselineNoise || d.Summary.CrossNoise != tc.crossNoise {
			t.Fatal(name, "a known-flaky test decided the candidate", d)
		}
	}
}
