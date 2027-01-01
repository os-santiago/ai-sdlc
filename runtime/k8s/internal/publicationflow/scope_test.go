package publicationflow

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// scopeCommand installs a manifest whose publication allows only Java
// sources and tests (the quarkus issue 23 shape) and returns the loader of
// the policy that binds it with a command that policy authorized for delta.
func scopeCommand(t *testing.T, changes map[string]string) (func() (authority.Policy, intake.Config, string, error), publication.Command, []byte) {
	t.Helper()
	m := project.Manifest{Version: project.ManifestVersion, Repository: "example/heroes", BaseBranch: "main",
		Publication:  project.Publication{Allow: []string{"src/main/java/**", "src/test/java/**"}, MaxChangedFiles: 4, MaxChangedBytes: 64, MaxFileBytes: 48},
		Verification: &project.Verification{Command: []string{"mvn", "test"}, Result: project.Result{ExitCode: true}, Repeat: 1}}
	project.SetInstalled(&m)
	t.Cleanup(func() { project.SetInstalled(nil) })
	material, err := authority.Bootstrap(m.Repository, "ai-sdlc-test")
	if err != nil {
		t.Fatal(err)
	}
	p := material.Policy
	p.ProjectSHA256 = m.Digest()
	source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{
		{Path: "src/main/java/Hero.java", Mode: 0644, Data: []byte("class Hero {}\n")},
		{Path: "src/main/resources/openapi/openapi.yml", Mode: 0644, Data: []byte("openapi: 3.0.0\n")}}}
	result := source
	result.Files = append([]workspacebundle.File(nil), source.Files...)
	for i := range result.Files {
		if data, ok := changes[result.Files[i].Path]; ok {
			result.Files[i].Data = []byte(data)
		}
	}
	d, err := candidate.Build(source, result)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := candidate.Encode(d)
	if err != nil {
		t.Fatal(err)
	}
	c := publication.Command{Repository: m.Repository, AuthorityRevision: p.Revision(), DeltaSHA256: workspacebundle.Digest(raw)}
	return func() (authority.Policy, intake.Config, string, error) { return p, intake.Config{}, "", nil }, c, raw
}

// Issue #982: publication refuses a delta outside the authorizing manifest's
// publication policy before it fetches the source, with the reason class.
func TestScopeBeforeSourceNamesTheReason(t *testing.T) {
	for name, tc := range map[string]struct {
		changes map[string]string
		want    string
	}{
		"inside":       {map[string]string{"src/main/java/Hero.java": "class Hero { int x; }\n"}, ""},
		"out of scope": {map[string]string{"src/main/java/Hero.java": "class Hero { int x; }\n", "src/main/resources/openapi/openapi.yml": "openapi: 3.1.0\n"}, project.OutOfPublicationScope},
		"too large":    {map[string]string{"src/main/java/Hero.java": "class Hero { int aVeryLongFieldNameThatGrowsTheFile; }\n"}, project.DeltaTooLarge},
	} {
		load, c, delta := scopeCommand(t, tc.changes)
		if got := scopeBeforeSource(load, c, delta); got != tc.want {
			t.Fatalf("%s: %q", name, got)
		}
		// What the check cannot bind is left to the checks after the fetch.
		other := c
		other.AuthorityRevision = strings.Repeat("0", 64)
		substituted := c
		substituted.DeltaSHA256 = strings.Repeat("f", 64)
		unbound := c
		unbound.Repository = "example/other"
		for label, cmd := range map[string]publication.Command{"other revision": other, "substituted delta": substituted, "unbound repository": unbound} {
			if got := scopeBeforeSource(load, cmd, delta); got != "" {
				t.Fatal(name, label, got)
			}
		}
	}
}

// run checks the scope before it fetches the source, and refuses a tree plan
// (PrepareTree) terminally rather than leaving the request queued.
func TestRunChecksScopeBeforeTheFetch(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "controller.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var run *ast.FuncDecl
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "run" {
			run = fn
		}
	}
	if run == nil {
		t.Fatal("run not found")
	}
	first := map[string]token.Pos{}
	refusals := 0
	ast.Inspect(run.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name := ""
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			name = fun.Name
		case *ast.SelectorExpr:
			name = fun.Sel.Name
		}
		if _, seen := first[name]; name != "" && !seen {
			first[name] = call.Pos()
		}
		if name == "refuse" {
			refusals++
		}
		return true
	})
	if first["scopeBeforeSource"] == 0 || first["fetch"] == 0 || first["scopeBeforeSource"] > first["fetch"] || first["ClaimPublication"] < first["refuse"] {
		t.Fatal("scope is not checked before the fetch and the claim", first)
	}
	// The scope refusal, the source bound, both tree plan refusals and the
	// moved base (issue #1265), which is checked before the claim.
	if refusals != 5 {
		t.Fatal("refusal sites", refusals)
	}
	if first["baseMoved"] == 0 || first["baseMoved"] > first["ClaimPublication"] {
		t.Fatal("the base is not checked before the claim", first)
	}
}
