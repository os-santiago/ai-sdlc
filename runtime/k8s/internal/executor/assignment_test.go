package executor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func profileFixture() Profile {
	return Profile{Version: ProfileVersion, Model: "fixture-model", MaxSteps: 8, MaxSeconds: 60, MaxTokens: 2048, ADevSHA256: strings.Repeat("a", 64)}
}
func assignmentFixture(now time.Time) Assignment {
	return Assignment{Version: AssignmentVersion, WorkItemID: "11111111-1111-4111-8111-111111111111", Attempt: 1, Repository: "fixture/product", SourceSHA: strings.Repeat("b", 40), TreeSHA256: strings.Repeat("c", 64), ProfileSHA256: strings.Repeat("d", 64), AuthorityRevision: strings.Repeat("e", 64), IssueNumbers: []int{1}, Title: "Bounded fixture", Body: "Synthetic input, not execution authority.", AcceptanceCriteria: []string{"Preserve the source fixture"}, ExpiresAt: now.Add(time.Minute).UnixMilli()}
}
func TestBoundAssignmentAndProfile(t *testing.T) {
	now := time.Now()
	a := assignmentFixture(now)
	raw, _ := json.Marshal(a)
	got, e := ParseAssignment(raw, workspacebundle.Digest(raw), now)
	if e != nil || got.WorkItemID != a.WorkItemID {
		t.Fatal(e)
	}
	p := profileFixture()
	raw, _ = json.Marshal(p)
	if _, e = ParseProfile(raw, workspacebundle.Digest(raw)); e != nil {
		t.Fatal(e)
	}
	if _, e = ParseProfile(raw, strings.Repeat("f", 64)); e == nil {
		t.Fatal("profile digest mismatch accepted")
	}
}
func TestAssignmentRejectsAmbiguityAndExpiredState(t *testing.T) {
	now := time.Now()
	a := assignmentFixture(now)
	raw, _ := json.Marshal(a)
	variants := []string{strings.Replace(string(raw), `"version":`, `"Version":`, 1), strings.Replace(string(raw), `"attempt":1`, `"attempt":1,"attempt":2`, 1), strings.Replace(string(raw), `"issueNumbers":[1]`, `"issueNumbers":null`, 1), string(raw) + `{}`, strings.Replace(string(raw), `"attempt":1`, `"attempt":1,"command":"shell"`, 1)}
	for _, v := range variants {
		if _, e := ParseAssignment([]byte(v), workspacebundle.Digest([]byte(v)), now); e == nil {
			t.Fatal("ambiguous assignment accepted")
		}
	}
	mutations := []func(*Assignment){func(a *Assignment) { a.Attempt = 17 }, func(a *Assignment) { a.ExpiresAt = now.UnixMilli() }, func(a *Assignment) { a.ExpiresAt = now.Add(2 * time.Hour).UnixMilli() }, func(a *Assignment) { a.Repository = "../product" }, func(a *Assignment) { a.IssueNumbers = []int{1, 1} }, func(a *Assignment) { a.AcceptanceCriteria = []string{""} }, func(a *Assignment) { a.TreeSHA256 = "unbound" }, func(a *Assignment) { a.Body = strings.Repeat("x", 32*1024+1) }}
	for _, mutate := range mutations {
		a := assignmentFixture(now)
		mutate(&a)
		raw, _ := json.Marshal(a)
		if _, e := ParseAssignment(raw, workspacebundle.Digest(raw), now); e == nil {
			t.Fatal("invalid bound accepted")
		}
	}
	if _, e := ParseAssignment(raw, strings.Repeat("f", 64), now); e == nil {
		t.Fatal("assignment digest mismatch accepted")
	}
}
func TestProfileRejectsUnboundedOrExecutableConfiguration(t *testing.T) {
	mutations := []func(*Profile){func(p *Profile) { p.MaxSteps = 65 }, func(p *Profile) { p.MaxSeconds = 0 }, func(p *Profile) { p.MaxSeconds = 1801 }, func(p *Profile) { p.MaxTokens = 8193 }, func(p *Profile) { p.Model = "with whitespace" }, func(p *Profile) { p.ADevSHA256 = "unpinned" }}
	for _, mutate := range mutations {
		p := profileFixture()
		mutate(&p)
		raw, _ := json.Marshal(p)
		if _, e := ParseProfile(raw, workspacebundle.Digest(raw)); e == nil {
			t.Fatal("invalid profile accepted")
		}
	}
	// The step bound is the 64-call cap (#1003; 48 under #968): one model
	// call per step.
	top := profileFixture()
	top.MaxSteps = 64
	if raw, _ := json.Marshal(top); func() error { _, e := ParseProfile(raw, workspacebundle.Digest(raw)); return e }() != nil {
		t.Fatal("64 steps refused")
	}
	raw, _ := json.Marshal(profileFixture())
	raw = append(raw[:len(raw)-1], []byte(`,"providerURL":"http://attacker"}`)...)
	if _, e := ParseProfile(raw, workspacebundle.Digest(raw)); e == nil {
		t.Fatal("provider override accepted")
	}
}

// A repair child's generation ends CaptureSeconds before its command
// expires: its claim ends no later than that expiry (for example one an
// external review round's deadline cut), and export and capture follow the
// generation.
func TestRepairGenerationKeepsTheCaptureMargin(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	at := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	for _, c := range []struct {
		max     int
		expires int64
		want    int
		ok      bool
	}{
		{600, at(30 * time.Minute), 600, true},  // a full window keeps the profile budget
		{600, at(400 * time.Second), 340, true}, // a cut window keeps 60 s for capture
		{600, at(61 * time.Second), 1, true},    // the last whole second
		{600, at(60 * time.Second), 0, false},   // only the capture margin left
		{600, at(-time.Second), 0, false},       // expired
		{120, at(400*time.Second + 500*time.Millisecond), 120, true},
	} {
		got, ok := RepairGenerationSeconds(c.max, c.expires, now)
		if got != c.want || ok != c.ok {
			t.Fatal("repair generation", c, got, ok)
		}
		if ok && time.Duration(got+CaptureSeconds)*time.Second > time.UnixMilli(c.expires).Sub(now) {
			t.Fatal("generation leaves no capture margin", c, got)
		}
	}
}
