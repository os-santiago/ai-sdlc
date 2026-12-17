package scopefit

import (
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// issue92 is quarkus-super-heroes#92 (verbatim): it declares ui-super-heroes
// in its title scope and its Module line, and was delivered as a change to
// rest-villains (PR #97).
const issue92Title = "feat(ui-super-heroes): show the villain count on the home page"

const issue92Body = "Show the number of villains on the UI home page.\n\n## Context\n- Module: `ui-super-heroes`\n\n" +
	"## Acceptance criteria\n- The home page shows the villain count returned by `GET /api/villains/count`.\n" +
	"- The count refreshes when the page is reloaded.\n"

// pr97 are the files PR #97 changed for #92.
var pr97 = []string{
	"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/UIResource.java",
	"rest-villains/src/main/resources/templates/UIResource/index.html",
	"rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/HomePageVillainCountTests.java",
}

// quarkusTree is a few paths of the quarkus-super-heroes tree.
var quarkusTree = []string{
	"pom.xml", "README.md", "docs/index.md",
	"rest-villains/pom.xml", "rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/Villain.java",
	"rest-heroes/pom.xml", "rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/Hero.java",
	"ui-super-heroes/pom.xml", "ui-super-heroes/src/main/webui/src/app/app.component.ts",
	"event-statistics/pom.xml", "services/rest-narration/pom.xml", "services/rest-narration/src/main/java/N.java",
	"rest-villains/src/main/resources/templates/ui/index.html",
}

func TestDeclaredModuleReadsOneExplicitDeclaration(t *testing.T) {
	for name, tc := range map[string]struct {
		title, body string
		want        string
		titleScope  []string
	}{
		"#92 title and module line": {issue92Title, issue92Body, "ui-super-heroes", nil},
		"category title scope":      {"fix(security): validate picture URLs", "## Context\n- Module: `rest-villains`\n", "rest-villains", []string{"security"}},
		"title scope only":          {"feat(rest-heroes): add a field", "Body.\n", "rest-heroes", nil},
		"form field":                {"Add a field", "### Module\n\nrest-heroes\n\n### Acceptance criteria\n\n- x\n", "rest-heroes", nil},
		"bold module line":          {"Add a field", "**Module:** `rest-heroes`.\n", "rest-heroes", nil},
		"aside after the name":      {"Add a field", "- Module: `ui-super-heroes` (the Angular UI)\n", "ui-super-heroes", nil},
		"nested module path":        {"Add a field", "Module: services/rest-narration\n", "services/rest-narration", nil},
		"same name twice":           {"Add a field", "Module: rest-heroes\n\n### Module\n\nrest-heroes\n", "rest-heroes", nil},
	} {
		got, ok := DeclaredModule(tc.title, tc.body)
		if !ok || got.Module != tc.want || !slices.Equal(got.TitleScope, tc.titleScope) {
			t.Errorf("%s: %#v %v", name, got, ok)
		}
	}
	for name, tc := range map[string]struct{ title, body string }{
		"none":                  {"Show the villain count", "Show it.\n"},
		"two modules":           {"Add a field", "Modules: rest-heroes, rest-villains\n"},
		"two declarations":      {"Add a field", "Module: rest-heroes\n\n### Module\n\nrest-villains\n"},
		"prose":                 {"Add a field", "Module: the UI home page\n"},
		"two title names":       {"feat(rest-heroes,rest-villains): add a field", "Body.\n"},
		"fenced":                {"Add a field", "```\nModule: rest-heroes\n```\n"},
		"negated":               {"Add a field", "Module: rest-heroes must not change\n"},
		"out of scope section":  {"Add a field", "## Out of scope\n\n- Module: rest-heroes\n"},
		"unanswered form field": {"Add a field", "### Module\n\n_No response_\n"},
		"path traversal":        {"Add a field", "Module: ../rest-heroes\n"},
		"markup":                {"Add a field", "Module: <b>ui</b>\n"},
		"too long":              {"Add a field", "Module: rest-heroes\n" + strings.Repeat("x", maxBodyBytes)},
	} {
		if got, ok := DeclaredModule(tc.title, tc.body); ok {
			t.Errorf("%s: %#v", name, got)
		}
	}
}

func TestModuleDirectoriesNeedsAModuleOfTheTree(t *testing.T) {
	for module, want := range map[string][]string{
		"ui-super-heroes":         {"ui-super-heroes"},
		"rest-narration":          {"services/rest-narration"},
		"services/rest-narration": {"services/rest-narration"},
		// A directory without a build file below the root is no module.
		"ui":       nil,
		"security": nil,
		"src":      nil,
		"../x":     nil,
	} {
		if got := ModuleDirectories(module, quarkusTree); !slices.Equal(got, want) {
			t.Errorf("%s: %v", module, got)
		}
	}
}

// Issue #1353: the #92 shape (declared ui-super-heroes, a candidate that
// changes only rest-villains) misses its module; a candidate that changes
// the declared module, also beside other modules, does not, and nothing
// refuses without a declaration that names a module of the tree.
func TestModuleMismatchRefusesOnlyChangesOutsideTheDeclaredModule(t *testing.T) {
	d, ok := DeclaredModule(issue92Title, issue92Body)
	if !ok || !ModuleMismatch(d, quarkusTree, pr97) {
		t.Fatalf("#92: %#v %v", d, ok)
	}
	for name, changed := range map[string][]string{
		"declared module":             {"ui-super-heroes/src/main/webui/src/app/app.component.ts"},
		"declared module and its API": {"ui-super-heroes/src/main/webui/src/app/app.component.ts", pr97[0]},
		"declared module test only":   {"ui-super-heroes/src/test/java/UITest.java"},
		"root build file only":        {"pom.xml"},
		"documentation only":          {"docs/index.md", "rest-villains/README.md"},
		"tests elsewhere only":        {pr97[2]},
		"automation only":             {".github/workflows/ci.yml"},
		"nothing":                     nil,
	} {
		if ModuleMismatch(d, quarkusTree, changed) {
			t.Errorf("%s refused", name)
		}
	}
	for name, decl := range map[string]Declaration{
		"unknown module":         {Module: "security"},
		"plain directory":        {Module: "ui"},
		"ambiguous title scope":  {Module: "ui-super-heroes", TitleScope: []string{"rest-villains"}},
		"category title scope":   {Module: "rest-heroes", TitleScope: []string{"security"}},
		"invalid name":           {Module: "../ui-super-heroes"},
		"empty declaration":      {},
		"nested module, changed": {Module: "rest-narration"},
	} {
		changed := pr97
		if name == "category title scope" || name == "nested module, changed" {
			changed = []string{"rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/Hero.java", "services/rest-narration/src/main/java/N.java"}
		}
		if ModuleMismatch(decl, quarkusTree, changed) {
			t.Errorf("%s refused", name)
		}
	}
	// A nested module is matched by its directory, not its name alone.
	if !ModuleMismatch(Declaration{Module: "rest-narration"}, quarkusTree, pr97) {
		t.Fatal("nested module")
	}
	// A category title scope that is no module leaves the declaration whole.
	if !ModuleMismatch(Declaration{Module: "ui-super-heroes", TitleScope: []string{"security"}}, quarkusTree, pr97) {
		t.Fatal("category title scope")
	}
}

// Issue #1353: a manifest's out-of-scope modules let scope fit refuse an
// issue that declares only them (the #92 shape), while a manifest without
// them keeps admitting it, and mentions of them stay no evidence.
func TestScopeFitRefusesADeclarationOfOnlyOutOfScopeModules(t *testing.T) {
	withOutside := func(outside ...string) Scope {
		s := quarkus()
		m := project.Manifest{Publication: s.publication, Verification: &s.tests,
			Tekton: &project.Tekton{Modules: map[string]project.TektonModule{"rest-villains": {}, "rest-heroes": {}}}}
		m.Publication.OutOfScopeModules = outside
		scope, ok := FromManifest(m)
		if !ok {
			t.Fatal("no scope")
		}
		return scope
	}
	if e := estimate(withOutside(), issue92Title, issue92Body); e.OutOfBounds || e.Split || e.SuggestSplit {
		t.Fatalf("without the list: %#v", e)
	}
	s := withOutside("ui-super-heroes", "event-statistics", "services/rest-narration")
	if !s.Known("ui-super-heroes") || s.Known("ui") {
		t.Fatal("known")
	}
	if e := estimate(s, issue92Title, issue92Body); !e.OutOfBounds || e.Split || e.SuggestSplit {
		t.Fatalf("#92: %#v", e)
	}
	// The Module line alone, the form field and a nested module by its last
	// segment refuse too.
	for name, body := range map[string]string{
		"module line": "Show it.\n\n- Module: `ui-super-heroes`\n\n## Acceptance criteria\n- It shows.\n",
		"form field":  "### Module\n\nui-super-heroes\n\n### Acceptance criteria\n\n- It shows.\n",
		"nested":      "Module: rest-narration\n\n## Acceptance criteria\n- It shows.\n",
	} {
		if e := estimate(s, "Show the villain count", body); !e.OutOfBounds {
			t.Errorf("%s: %#v", name, e)
		}
	}
	for name, tc := range map[string]struct{ title, body string }{
		// A declared in-scope module beside it is in scope.
		"with an in-scope module": {"Show the villain count", "Modules: ui-super-heroes, rest-villains\n\n## Acceptance criteria\n- It shows.\n"},
		// An in-scope file named anywhere is in scope.
		"with an in-scope file": {issue92Title, issue92Body + "- `rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/UIResource.java` serves it.\n"},
		// A mention is no declaration.
		"mentioned only": {"Show the villain count in ui-super-heroes", "Services: ui-super-heroes\n\n## Acceptance criteria\n- It shows.\n"},
		// An unknown module stays no evidence.
		"unknown module": {"feat(ui-angular): show it", "## Acceptance criteria\n- It shows.\n"},
	} {
		if e := estimate(s, tc.title, tc.body); e.OutOfBounds {
			t.Errorf("%s: %#v", name, e)
		}
	}
	// An entry the allow list reaches, or a known module, is no out-of-scope
	// module: publication could take it.
	reached := withOutside("rest-villains", "rest-villains/src", "docs", "rest-villains/src/test")
	if len(reached.outside) != 0 {
		t.Fatal(reached.outside)
	}
	if e := estimate(reached, "feat(rest-villains): x", "## Acceptance criteria\n- It shows.\n"); e.OutOfBounds {
		t.Fatalf("%#v", e)
	}
	// A module holding a known npm directory is no out-of-scope module, and
	// a path in an out-of-scope module stays an unknown path (the #6 shape:
	// a lock file update the Tekton pipeline delivers).
	npm := quarkus()
	m := project.Manifest{Publication: npm.publication, Verification: &npm.tests,
		Tekton: &project.Tekton{NpmDirectories: []string{"ui-super-heroes/src/main/webui"}}}
	m.Publication.OutOfScopeModules = []string{"ui-super-heroes", "event-statistics"}
	scope, _ := FromManifest(m)
	if !slices.Equal(scope.outside, []string{"event-statistics"}) {
		t.Fatal(scope.outside)
	}
	if e := estimate(s, "fix(deps): update event-statistics", "## Acceptance criteria\n- `event-statistics/src/main/webui/package-lock.json` resolves no vulnerable version.\n"); e.OutOfBounds {
		t.Fatalf("path in an out-of-scope module: %#v", e)
	}
	// A root module layout keeps its out-of-scope modules.
	root, _ := FromManifest(project.Manifest{Publication: project.Publication{Allow: []string{"src/main/java/**"}, MaxChangedFiles: 4,
		OutOfScopeModules: []string{"frontend"}}})
	if !slices.Equal(root.outside, []string{"frontend"}) {
		t.Fatal(root.outside)
	}
	if e := estimate(root, "feat(frontend): x", "## Acceptance criteria\n- It shows.\n"); !e.OutOfBounds {
		t.Fatalf("root layout: %#v", e)
	}
}
