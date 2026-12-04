package publication

import (
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// scopeDelta builds a candidate delta from a one-file source to result.
func scopeDelta(t *testing.T, result []workspacebundle.File) (workspacebundle.Bundle, candidate.Delta) {
	return scopeDeltaFrom(t, result, false)
}

// scopeDeltaFrom is scopeDelta whose source also holds an executable
// pkg/run.go when executable is set.
func scopeDeltaFrom(t *testing.T, result []workspacebundle.File, executable bool) (workspacebundle.Bundle, candidate.Delta) {
	t.Helper()
	source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("b", 40), Files: []workspacebundle.File{
		{Path: "pkg/add.go", Mode: 0644, Data: []byte("package pkg\n")},
		{Path: "api/openapi.yml", Mode: 0644, Data: []byte("openapi: 3.0.0\n")}}}
	if executable {
		source.Files = append(source.Files, workspacebundle.File{Path: "pkg/run.go", Mode: 0755, Data: []byte("package pkg\n")})
	}
	after := source
	after.Files = result
	d, err := candidate.Build(source, after)
	if err != nil {
		t.Fatal(err)
	}
	return source, d
}

var scopePolicy = project.Publication{Allow: []string{"**/*.go"}, Deny: []string{"go.mod"}, MaxChangedFiles: 2, MaxChangedBytes: 100, MaxFileBytes: 60}

// Issue #982: the candidate is checked with publication's own rules, from the
// delta and the manifest alone, and a violation names only its reason class.
func TestCheckScopeNamesTheReasonClass(t *testing.T) {
	api := workspacebundle.File{Path: "api/openapi.yml", Mode: 0644, Data: []byte("openapi: 3.0.0\n")}
	add := func(data string) workspacebundle.File {
		return workspacebundle.File{Path: "pkg/add.go", Mode: 0644, Data: []byte(data)}
	}
	for name, c := range map[string]struct {
		files []workspacebundle.File
		want  string
	}{
		"inside":           {[]workspacebundle.File{add("package pkg\n// x\n"), api}, ""},
		"new allowed file": {[]workspacebundle.File{add("package pkg\n"), api, {Path: "pkg/add_test.go", Mode: 0644, Data: []byte("package pkg\n")}}, ""},
		// The quarkus issue 23 shape: a descriptor no allow pattern matches.
		"unlisted path":   {[]workspacebundle.File{add("package pkg\n// x\n"), {Path: "api/openapi.yml", Mode: 0644, Data: []byte("openapi: 3.1.0\n")}}, project.OutOfPublicationScope},
		"denied path":     {[]workspacebundle.File{add("package pkg\n"), api, {Path: "go.mod", Mode: 0644, Data: []byte("module x\n")}}, project.OutOfPublicationScope},
		"automation":      {[]workspacebundle.File{add("package pkg\n"), api, {Path: ".github/workflows/ci.go", Mode: 0644, Data: []byte("package ci\n")}}, project.OutOfPublicationScope},
		"deleted file":    {[]workspacebundle.File{api}, project.OutOfPublicationScope},
		"mode change":     {[]workspacebundle.File{{Path: "pkg/add.go", Mode: 0755, Data: []byte("package pkg\n")}, api}, project.OutOfPublicationScope},
		// The other direction too: an executable file published as 0644.
		"mode change back": {[]workspacebundle.File{{Path: "pkg/run.go", Mode: 0644, Data: []byte("package pkg\n// x\n")}, add("package pkg\n"), api}, project.OutOfPublicationScope},
		"empty file":      {[]workspacebundle.File{add(""), api}, project.OutOfPublicationScope},
		"binary file":     {[]workspacebundle.File{add("package pkg\n\x00"), api}, project.OutOfPublicationScope},
		"invalid UTF-8":   {[]workspacebundle.File{add("package pkg\n\xff"), api}, project.OutOfPublicationScope},
		"file too large":  {[]workspacebundle.File{add(strings.Repeat("x", 61)), api}, project.DeltaTooLarge},
		"total too large": {[]workspacebundle.File{add(strings.Repeat("x", 55)), api, {Path: "pkg/b.go", Mode: 0644, Data: []byte(strings.Repeat("y", 55))}}, project.DeltaTooLarge},
		"too many files": {[]workspacebundle.File{add("package pkg\n// x\n"), api, {Path: "pkg/b.go", Mode: 0644, Data: []byte("package pkg\n")},
			{Path: "pkg/c.go", Mode: 0644, Data: []byte("package pkg\n")}}, project.DeltaTooLarge},
		// A path violation wins over a size violation, whatever the order.
		"both": {[]workspacebundle.File{add(strings.Repeat("x", 61)), {Path: "api/openapi.yml", Mode: 0644, Data: []byte("openapi: 3.1.0\n")}}, project.OutOfPublicationScope},
	} {
		_, d := scopeDeltaFrom(t, c.files, name == "mode change back")
		err := CheckScope(scopePolicy, d)
		if got := ScopeReason(err); got != c.want || (c.want != "" && !errors.Is(err, ErrPublication)) || (c.want == "" && err != nil) {
			t.Fatalf("%s: reason %q, error %v", name, got, err)
		}
		if err != nil && (strings.Contains(err.Error(), "openapi") || strings.Contains(err.Error(), "pkg/")) {
			t.Fatal("a scope error names a path", name)
		}
	}
	if ScopeReason(CheckScope(scopePolicy, candidate.Delta{})) != project.OutOfPublicationScope {
		t.Fatal("an empty delta passed")
	}
	if ScopeReason(ErrPublication) != "" || ScopeReason(nil) != "" {
		t.Fatal("a plain refusal named a scope reason")
	}
}

// The writer's own per-file bound applies below a larger manifest limit.
func TestCheckScopeKeepsTheWriterFileBound(t *testing.T) {
	p := project.Publication{Allow: []string{"**"}, MaxChangedFiles: 4, MaxChangedBytes: 4 << 20, MaxFileBytes: 1 << 20}
	_, d := scopeDelta(t, []workspacebundle.File{{Path: "pkg/add.go", Mode: 0644, Data: []byte(strings.Repeat("x", project.MaxPublishedFileBytes+1))},
		{Path: "api/openapi.yml", Mode: 0644, Data: []byte("openapi: 3.0.0\n")}})
	if ScopeReason(CheckScope(p, d)) != project.DeltaTooLarge {
		t.Fatal("a file above the writer bound passed")
	}
}

// PrepareTree refuses a delta outside the bound manifest's policy with the
// same ScopeError, so publication can stop at once with its reason.
func TestPrepareTreeNamesAScopeRefusal(t *testing.T) {
	installGeneric(t)
	m, _ := project.Lookup("example/service")
	_, c, _, _ := fixture(t)
	c.Repository = "example/service"
	plan := func(files []workspacebundle.File) error {
		source, d := scopeDelta(t, files)
		raw, err := candidate.Encode(d)
		if err != nil {
			t.Fatal(err)
		}
		q := c
		q.SourceSHA, q.DeltaSHA256, q.CandidateTreeSHA256 = source.SourceSHA, workspacebundle.Digest(raw), d.CandidateTreeSHA256
		_, err = PrepareTree(q, m.Digest(), source, raw)
		return err
	}
	api := workspacebundle.File{Path: "api/openapi.yml", Mode: 0644, Data: []byte("openapi: 3.0.0\n")}
	if err := plan([]workspacebundle.File{{Path: "pkg/add.go", Mode: 0644, Data: []byte("package pkg\n// x\n")}, api}); err != nil {
		t.Fatal("allowed plan refused", err)
	}
	if err := plan([]workspacebundle.File{{Path: "pkg/add.go", Mode: 0644, Data: []byte("package pkg\n")}, {Path: "api/openapi.yml", Mode: 0644, Data: []byte("openapi: 3.1.0\n")}}); ScopeReason(err) != project.OutOfPublicationScope {
		t.Fatal("out-of-scope plan", err)
	}
	if err := plan([]workspacebundle.File{{Path: "pkg/add.go", Mode: 0644, Data: []byte(strings.Repeat("x", 61))}, api}); ScopeReason(err) != project.DeltaTooLarge {
		t.Fatal("oversized plan", err)
	}
}
