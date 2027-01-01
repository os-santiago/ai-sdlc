package cifailure

import (
	"strings"
	"testing"
)

// The default is off and the policy document is strict and bounded.
func TestPolicyDefaultsAndBounds(t *testing.T) {
	d := Default()
	if !d.Valid() || d.Enabled || d.DeadlineSeconds != 45*60 {
		t.Fatal("default", d)
	}
	ok := `{"version":"ai-sdlc.ci-failure-repair/v1","enabled":true,"deadlineSeconds":2700}`
	if c, e := ParseConfig([]byte(ok)); e != nil || !c.Enabled || c.DeadlineSeconds != 2700 {
		t.Fatal("valid policy refused", c, e)
	}
	for _, bad := range []string{
		strings.Replace(ok, `2700`, `60`, 1),
		strings.Replace(ok, `2700`, `7201`, 1),
		strings.Replace(ok, `v1`, `v2`, 1),
		strings.Replace(ok, `}`, `,"maxRounds":2}`, 1),
		`{"version":"ai-sdlc.ci-failure-repair/v1","enabled":true}`,
		`{}`,
		``,
		strings.Repeat(" ", 2000),
	} {
		if _, e := ParseConfig([]byte(bad)); e != ErrConfig {
			t.Errorf("policy accepted: %q", bad)
		}
	}
}
