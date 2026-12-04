package verificationflow

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// scopeFixture installs a manifest whose publication allows only Java
// sources and tests within 64 bytes, and returns a loader of the policy that
// binds it with a command that policy authorized.
func scopeFixture(t *testing.T) (PolicyLoader, verification.Command) {
	t.Helper()
	m := project.Manifest{Version: project.ManifestVersion, Repository: "example/heroes", BaseBranch: "main",
		Publication:  project.Publication{Allow: []string{"src/main/java/**", "src/test/java/**"}, MaxChangedFiles: 4, MaxChangedBytes: 64, MaxFileBytes: 48},
		Verification: &project.Verification{Command: []string{"mvn", "test"}, Result: project.Result{ExitCode: true, JUnitPath: "target/surefire-reports"}, Repeat: 1}}
	project.SetInstalled(&m)
	t.Cleanup(func() { project.SetInstalled(nil) })
	material, err := authority.Bootstrap("example/heroes", "ai-sdlc-test")
	if err != nil {
		t.Fatal(err)
	}
	p := material.Policy
	p.ProjectSHA256 = m.Digest()
	load := func() (authority.Policy, intake.Config, string, error) { return p, intake.Config{}, "", nil }
	return load, verification.Command{Repository: m.Repository, AuthorityRevision: p.Revision()}
}

func scopeCandidate(t *testing.T, changes map[string]string) candidate.Delta {
	t.Helper()
	source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{
		{Path: "src/main/java/Hero.java", Mode: 0644, Data: []byte("class Hero {}\n")},
		{Path: "src/main/resources/openapi/openapi.yml", Mode: 0644, Data: []byte("openapi: 3.0.0\n")}}}
	result := source
	result.Files = append([]workspacebundle.File(nil), source.Files...)
	for i, f := range result.Files {
		if data, ok := changes[f.Path]; ok {
			result.Files[i].Data = []byte(data)
			delete(changes, f.Path)
		}
	}
	for path, data := range changes {
		result.Files = append(result.Files, workspacebundle.File{Path: path, Mode: 0644, Data: []byte(data)})
	}
	d, err := candidate.Build(source, result)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Issue #982: verification refuses a candidate publication would refuse, by
// publication's own rules over the authorizing policy's manifest, with the
// reason class and the empty summary only (a repair gets fixed feedback).
func TestPublicationScopeRefusesBeforeAnyRun(t *testing.T) {
	load, c := scopeFixture(t)
	for name, tc := range map[string]struct {
		changes map[string]string
		want    string
	}{
		"inside":       {map[string]string{"src/main/java/Hero.java": "class Hero { int x; }\n", "src/test/java/HeroTest.java": "class HeroTest {}\n"}, ""},
		"out of scope": {map[string]string{"src/main/java/Hero.java": "class Hero { int x; }\n", "src/main/resources/openapi/openapi.yml": "openapi: 3.1.0\n"}, project.OutOfPublicationScope},
		"too large":    {map[string]string{"src/main/java/Hero.java": "class Hero { int x; }\n", "src/test/java/HeroTest.java": "class HeroTest { void aLongTestName() {} }\n"}, project.DeltaTooLarge},
	} {
		refused, err := publicationScope(load, c, scopeCandidate(t, tc.changes))
		if err != nil {
			t.Fatal(name, err)
		}
		if tc.want == "" {
			if refused != nil {
				t.Fatal(name, "refused", refused.Reason)
			}
			continue
		}
		if refused == nil || refused.Reason != tc.want || refused.Failure == nil || !failuresummary.IsEmpty(*refused.Failure) || refused.CandidateResultSHA256 != NoRunResultSHA256 {
			t.Fatalf("%s: %+v", name, refused)
		}
		if strings.Contains(refused.Error(), "openapi") || strings.Contains(strings.Join(OperatorDiagnostics(*refused), " "), "openapi") {
			t.Fatal("a path reached a log surface", name)
		}
		if stopDecision("comparison-failed", *refused) != tc.want {
			t.Fatal("decision not recorded", name)
		}
		// The refusal is a failure record only with verification repair.
		if _, ok := failureToRecord(true, false, "comparison-failed", *refused, "verification-"+strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)); ok {
			t.Fatal("recorded without verification repair", name)
		}
		raw, ok := failureToRecord(true, true, "comparison-failed", *refused, "verification-"+strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64))
		if !ok {
			t.Fatal("not recorded with verification repair", name)
		}
		if got, err := ParseFailureRecord(raw, "verification-"+strings.Repeat("a", 64), strings.Repeat("b", 64)); err != nil || got.Reason != tc.want || !failuresummary.IsEmpty(got.Summary) {
			t.Fatal("record", name, err)
		}
	}
	// A command another policy revision authorized stops the run; a
	// repository with no bound manifest is left to publication.
	stale := c
	stale.AuthorityRevision = strings.Repeat("0", 64)
	if _, err := publicationScope(load, stale, scopeCandidate(t, map[string]string{"src/main/java/Hero.java": "x\n"})); !errors.As(err, new(ControllerError)) {
		t.Fatal("stale authority", err)
	}
	other := c
	other.Repository = "example/other"
	if refused, err := publicationScope(load, other, scopeCandidate(t, map[string]string{"README.md": "x\n"})); refused != nil || err != nil {
		t.Fatal("unbound repository", refused, err)
	}
}

// The scope check runs after the candidate baseline and before the first pod
// or ConfigMap is created, and its refusal is returned only under current
// authority (the fence), like the baseline's.
func TestPublicationScopeRunsBeforeAnyPod(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "controller.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var run *ast.FuncDecl
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "runWithMailbox" {
			run = fn
		}
	}
	if run == nil {
		t.Fatal("runWithMailbox not found")
	}
	order := map[string]token.Pos{}
	ast.Inspect(run.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := call.Fun.(*ast.Ident); ok {
			if _, seen := order[id.Name]; !seen {
				order[id.Name] = call.Pos()
			}
		}
		return true
	})
	baseline, scope, create := order["candidateBaseline"], order["publicationScope"], order["create"]
	if baseline == 0 || scope == 0 || create == 0 || !(baseline < scope && scope < create) {
		t.Fatal("publication scope is not checked between the baseline and the first create", baseline, scope, create)
	}
}
