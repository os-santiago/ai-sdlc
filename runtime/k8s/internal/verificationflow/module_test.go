package verificationflow

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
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

// The quarkus-super-heroes#92 shape (verbatim title and body).
const (
	issue92Title = "feat(ui-super-heroes): show the villain count on the home page"
	issue92Body  = "Show the number of villains on the UI home page.\n\n## Context\n- Module: `ui-super-heroes`\n\n" +
		"## Acceptance criteria\n- The home page shows the villain count returned by `GET /api/villains/count`.\n" +
		"- The count refreshes when the page is reloaded.\n"
)

// moduleFixture installs a manifest shaped like the beta quarkus-super-heroes
// manifest (it publishes rest-villains and rest-heroes only and does not list
// ui-super-heroes as out of scope) and returns a loader of the policy that
// binds it with a command that policy authorized.
func moduleFixture(t *testing.T) (PolicyLoader, verification.Command) {
	t.Helper()
	m := project.Manifest{Version: project.ManifestVersion, Repository: "example/heroes", BaseBranch: "main",
		Publication: project.Publication{Allow: []string{"rest-villains/src/**", "rest-heroes/src/**", "ui-super-heroes/src/**"},
			MaxChangedFiles: 8, MaxChangedBytes: 4096, MaxFileBytes: 1024},
		Verification: &project.Verification{Command: []string{"mvn", "test"}, TestGlobs: []string{"**/src/test/**", "**/*Tests.java"}, Result: project.Result{ExitCode: true, JUnitPath: "target/surefire-reports"}, Repeat: 1}}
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

// moduleSource is a few files of the quarkus-super-heroes tree.
func moduleSource() workspacebundle.Bundle {
	file := func(path, data string) workspacebundle.File {
		return workspacebundle.File{Path: path, Mode: 0644, Data: []byte(data)}
	}
	return workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{
		file("pom.xml", "<project/>\n"),
		file("rest-villains/pom.xml", "<project/>\n"),
		file("rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/UIResource.java", "class UIResource {}\n"),
		file("rest-villains/src/main/resources/templates/UIResource/index.html", "<html></html>\n"),
		file("ui-super-heroes/pom.xml", "<project/>\n"),
		file("ui-super-heroes/src/main/webui/src/app/app.component.ts", "export class App {}\n"),
	}}
}

// moduleCandidate changes the source files given by path (adding those it
// lacks); it never modifies the caller's map, and every change is one of
// the candidate's.
func moduleCandidate(t *testing.T, given map[string]string) (workspacebundle.Bundle, candidate.Delta) {
	t.Helper()
	changes := maps.Clone(given)
	source := moduleSource()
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
	if err != nil || len(d.Changes) != len(given) {
		t.Fatal("candidate", len(d.Changes), err)
	}
	return source, d
}

// Issue #1353: with a manifest that does not list ui-super-heroes, a
// candidate that changes only rest-villains for the #92 issue (PR #97's
// shape) is refused before any run with module-mismatch and the empty
// summary, repairable once with verification repair. A change in the
// declared module, and any issue without an explicit single declaration,
// are never refused.
func TestModuleConformanceRefusesTheIssue92Shape(t *testing.T) {
	load, c := moduleFixture(t)
	pr97 := map[string]string{
		"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/UIResource.java":                "class UIResource { long count; }\n",
		"rest-villains/src/main/resources/templates/UIResource/index.html":                                      "<html>{count}</html>\n",
		"rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/HomePageVillainCountTests.java": "class HomePageVillainCountTests {}\n",
	}
	source, d := moduleCandidate(t, pr97)
	refused, err := moduleConformance(load, c, issue92Title, issue92Body, source, d)
	if err != nil || refused == nil || refused.Reason != project.ModuleMismatch || refused.Failure == nil || !failuresummary.IsEmpty(*refused.Failure) ||
		refused.CandidateResultSHA256 != NoRunResultSHA256 {
		t.Fatalf("%+v %v", refused, err)
	}
	if strings.Contains(refused.Error(), "rest-villains") || strings.Contains(strings.Join(OperatorDiagnostics(*refused), " "), "ui-super-heroes") {
		t.Fatal("a path or the issue's module reached a log surface")
	}
	if DiagnosticStage(*refused) != "refused-module-mismatch" || stopDecision("comparison-failed", *refused) != project.ModuleMismatch {
		t.Fatal("decision not named", DiagnosticStage(*refused))
	}
	if _, ok := failureToRecord(true, false, "comparison-failed", *refused, "verification-"+strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)); ok {
		t.Fatal("recorded without verification repair")
	}
	raw, ok := failureToRecord(true, true, "comparison-failed", *refused, "verification-"+strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64))
	if !ok {
		t.Fatal("not recorded with verification repair")
	}
	if got, err := ParseFailureRecord(raw, "verification-"+strings.Repeat("a", 64), strings.Repeat("b", 64)); err != nil || got.Reason != project.ModuleMismatch || !failuresummary.IsEmpty(got.Summary) {
		t.Fatal("record", err)
	}

	for name, tc := range map[string]struct {
		title, body string
		changes     map[string]string
	}{
		"declared module changed": {issue92Title, issue92Body, map[string]string{"ui-super-heroes/src/main/webui/src/app/app.component.ts": "export class App { count = 0; }\n"}},
		"declared module and the API": {issue92Title, issue92Body, map[string]string{
			"ui-super-heroes/src/main/webui/src/app/app.component.ts":                                "export class App { count = 0; }\n",
			"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/UIResource.java": "class UIResource { long count; }\n"}},
		"no declaration":          {"Show the villain count on the home page", "Show it.\n\n## Acceptance criteria\n- It shows.\n", pr97},
		"two modules declared":    {"Show the villain count", "Modules: ui-super-heroes, rest-villains\n", pr97},
		"module not in the tree":  {"feat(ui): show the villain count", "Show it.\n", pr97},
		"ambiguous title scope":   {"feat(rest-villains): show the count", "Module: ui-super-heroes\n", pr97},
		"tests only elsewhere":    {issue92Title, issue92Body, map[string]string{"rest-villains/src/test/java/CountTest.java": "class CountTest {}\n"}},
		"root build file only":    {issue92Title, issue92Body, map[string]string{"pom.xml": "<project><x/></project>\n"}},
		"declared module matches": {"fix(security): validate villain pictures", "- Module: `rest-villains`\n", pr97},
		// A title scope that names a plain directory, not a module root.
		"title scope of a plain directory": {"fix(rest-villains/src): show the count", "Show it.\n", map[string]string{
			"ui-super-heroes/src/main/webui/src/app/app.component.ts": "export class App { count = 0; }\n"}},
		// A body declaration below a module root is judged by the root.
		"declared path in the changed module": {"Show the count", "Module: rest-villains/src/main/resources\n", map[string]string{
			"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/UIResource.java": "class UIResource { long count; }\n"}},
		// A test the manifest's globs match counts as a test beside code.
		"colocated test only": {issue92Title, issue92Body, map[string]string{
			"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/CountTests.java": "class CountTests {}\n"}},
	} {
		source, d := moduleCandidate(t, tc.changes)
		if refused, err := moduleConformance(load, c, tc.title, tc.body, source, d); refused != nil || err != nil {
			t.Errorf("%s: %+v %v", name, refused, err)
		}
	}
	// The shared candidate is intact: it is still refused, and so is a
	// declared path whose module root it misses.
	for name, tc := range map[string]struct{ title, body string }{
		"#92 again":                   {issue92Title, issue92Body},
		"declared path, other module": {"Show the count", "Module: ui-super-heroes/src/main/webui\n"},
	} {
		source, d := moduleCandidate(t, pr97)
		if refused, err := moduleConformance(load, c, tc.title, tc.body, source, d); refused == nil || err != nil {
			t.Errorf("%s: %+v %v", name, refused, err)
		}
	}

	// A command another policy revision authorized stops the run; an
	// unbound repository is never judged.
	stale := c
	stale.AuthorityRevision = strings.Repeat("0", 64)
	if _, err := moduleConformance(load, stale, issue92Title, issue92Body, source, d); !errors.As(err, new(ControllerError)) {
		t.Fatal("stale authority", err)
	}
	other := c
	other.Repository = "example/other"
	if refused, err := moduleConformance(load, other, issue92Title, issue92Body, source, d); refused != nil || err != nil {
		t.Fatal("unbound repository", refused, err)
	}
}

// The module check runs after the publication scope check and before the
// first pod or ConfigMap is created, and its refusal binds the candidate
// tree its failure record needs and is returned only under current
// authority (the fence).
func TestModuleConformanceRunsBeforeAnyPod(t *testing.T) {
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
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok {
				if _, seen := order[id.Name]; !seen {
					order[id.Name] = call.Pos()
				}
			}
		}
		return true
	})
	scope, module, create := order["publicationScope"], order["moduleConformance"], order["create"]
	if scope == 0 || module == 0 || create == 0 || !(scope < module && module < create) {
		t.Fatal("the module check is not between the publication scope check and the first create", scope, module, create)
	}
	var bound bool
	ast.Inspect(run.Body, func(n ast.Node) bool {
		if a, ok := n.(*ast.AssignStmt); ok && len(a.Lhs) == 1 && a.Pos() > module && a.Pos() < create {
			if id, ok := a.Lhs[0].(*ast.Ident); ok && id.Name == "candidateTree" {
				if sel, ok := a.Rhs[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "CandidateTreeSHA256" {
					bound = true
				}
			}
		}
		return true
	})
	if !bound {
		t.Fatal("the module refusal does not bind the candidate tree")
	}
}
