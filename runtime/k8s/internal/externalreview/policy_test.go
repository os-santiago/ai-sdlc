package externalreview

import (
	"strings"
	"testing"
)

// The default is conservative and the policy document is strict and bounded.
func TestPolicyDefaultsAndBounds(t *testing.T) {
	d := Default()
	if !d.Valid() || d.Enabled || d.ResolveNotApplicable || d.MaxRounds != 1 || d.MaxThreads != 5 || len(d.Actors) != 0 {
		t.Fatal("default", d)
	}
	if ShouldResolve(d, false) || !ShouldResolve(d, true) {
		t.Fatal("default resolves a not-applicable thread")
	}
	ok := `{"version":"ai-sdlc.external-review/v1","enabled":true,"actors":["coderabbitai"],"maxThreads":5,"maxRounds":1,"deadlineSeconds":2700,"resolveNotApplicable":false}`
	if c, e := ParseConfig([]byte(ok)); e != nil || !c.Enabled {
		t.Fatal("valid policy refused", e)
	}
	for _, bad := range []string{
		strings.Replace(ok, `"maxRounds":1`, `"maxRounds":4`, 1),
		strings.Replace(ok, `"maxThreads":5`, `"maxThreads":11`, 1),
		strings.Replace(ok, `"maxThreads":5`, `"maxThreads":0`, 1),
		strings.Replace(ok, `"deadlineSeconds":2700`, `"deadlineSeconds":60`, 1),
		strings.Replace(ok, `["coderabbitai"]`, `[]`, 1),
		strings.Replace(ok, `["coderabbitai"]`, `["bad login!"]`, 1),
		strings.Replace(ok, `["coderabbitai"]`, `["a","a"]`, 1),
		strings.Replace(ok, `}`, `,"maxFiles":9}`, 1),
		strings.Replace(ok, `v1`, `v2`, 1),
		`{}`,
		strings.Repeat(" ", 5000),
	} {
		if _, e := ParseConfig([]byte(bad)); e != ErrConfig {
			t.Errorf("policy accepted: %s", bad)
		}
	}
}

// Replies are fixed templates; nothing else reaches the forge.
func TestRepliesAreFixedTemplates(t *testing.T) {
	r, ok := AddressedReply(strings.Repeat("d", 40))
	if !ok || !ValidReply(r) {
		t.Fatal("addressed reply", r)
	}
	if _, ok := AddressedReply("main"); ok {
		t.Fatal("non-commit accepted")
	}
	for _, code := range Codes {
		r, ok := NotApplicableReply(code)
		if !ok || !ValidReply(r) || len(r) > 200 {
			t.Errorf("code %s: %q", code, r)
		}
	}
	if _, ok := NotApplicableReply("because the reviewer said so"); ok {
		t.Fatal("free reason accepted")
	}
	for _, bad := range []string{"", "ai-sdlc: not applied automatically: anything goes.", "LGTM", "ai-sdlc: addressed in " + strings.Repeat("d", 40) + " after fresh verification and independent review. @someone"} {
		if ValidReply(bad) {
			t.Errorf("reply accepted: %q", bad)
		}
	}
}
