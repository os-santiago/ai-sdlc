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
	"config/application.properties", "src/main/java/App.java",
}

func TestDeclaredModuleReadsOneExplicitDeclaration(t *testing.T) {
	for name, tc := range map[string]struct {
		title, body string
		want        string
		titleScope  []string
	}{
		"#92 title and module line": {issue92Title, issue92Body, "ui-super-heroes", nil},
		"multi-segment module line": {"Add a field", "Module: rest-villains/src/main/resources\n", "rest-villains/src/main/resources", nil},
		"category title scope":      {"fix(security): validate picture URLs", "## Context\n- Module: `rest-villains`\n", "rest-villains", []string{"security"}},
		"title scope only":          {"feat(rest-heroes): add a field", "Body.\n", "rest-heroes", nil},
		"form field":                {"Add a field", "### Module\n\nrest-heroes\n\n### Acceptance criteria\n\n- x\n", "rest-heroes", nil},
		"bold module line":          {"Add a field", "**Module:** `rest-heroes`.\n", "rest-heroes", nil},
		"aside after the name":      {"Add a field", "- Module: `ui-super-heroes` (the Angular UI)\n", "ui-super-heroes", nil},
		"nested module path":        {"Add a field", "Module: services/rest-narration\n", "services/rest-narration", nil},
		"same name twice":           {"Add a field", "Module: rest-heroes\n\n### Module\n\nrest-heroes\n", "rest-heroes", nil},
	} {
		got, ok := DeclaredModule(tc.title, tc.body)
		if !ok || got.Module != tc.want || !slices.Equal(got.TitleScope, tc.titleScope) || got.FromTitle != (name == "title scope only") {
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

func TestModuleDirectoriesNeedsAModuleRoot(t *testing.T) {
	for module, want := range map[string][]string{
		"ui-super-heroes":         {"ui-super-heroes"},
		"rest-narration":          {"services/rest-narration"},
		"services/rest-narration": {"services/rest-narration"},
		// A body declaration below a module root is anchored at it.
		"rest-villains/src/main/resources": {"rest-villains"},
		"config":                           nil,
		"src":                              nil,
		"ui":                               nil,
		"security":                         nil,
		"../x":                             nil,
	} {
		if got := ModuleDirectories(Declaration{Module: module}, quarkusTree); !slices.Equal(got, want) {
			t.Errorf("%s: %v", module, got)
		}
	}
	// A title scope alone names a module only as a module root itself.
	if got := ModuleDirectories(Declaration{Module: "ui-super-heroes", FromTitle: true}, quarkusTree); !slices.Equal(got, []string{"ui-super-heroes"}) {
		t.Errorf("title module root: %v", got)
	}
	if got := ModuleDirectories(Declaration{Module: "rest-villains/src/main/resources", FromTitle: true}, quarkusTree); got != nil {
		t.Errorf("title below a module root: %v", got)
	}
}

// Issue #1353 audit (M1): a title scope that names a plain directory, not
// a module root, never refuses a correct candidate elsewhere.
func TestModuleMismatchIgnoresTitleScopesOfPlainDirectories(t *testing.T) {
	for name, tc := range map[string]struct {
		title   string
		files   []string
		changed []string
	}{
		"root config directory": {"fix(config): read the timeout", []string{"pom.xml", "config/application.yaml", "src/main/java/App.java"},
			[]string{"src/main/java/App.java"}},
		"go api package": {"fix(api): reject empty names", []string{"go.mod", "api/types.go", "internal/server/h.go"},
			[]string{"internal/server/h.go"}},
		"cli directory": {"fix(cli): print the version", []string{"go.mod", "cli/main.go", "cmd/tool/main.go", "internal/version/v.go"},
			[]string{"internal/version/v.go"}},
		"ui assets": {"feat(ui): show the count", []string{"package.json", "ui/logo.svg", "web/package.json", "web/src/App.tsx"},
			[]string{"web/src/App.tsx"}},
	} {
		d, ok := DeclaredModule(tc.title, "Body.\n")
		if !ok || !d.FromTitle {
			t.Fatalf("%s: %#v", name, d)
		}
		if ModuleMismatch(d, tc.files, tc.changed, nil) {
			t.Errorf("%s refused", name)
		}
	}
}

// Issue #1353 audit (L1, L2): a multi-segment declaration is judged by its
// module root, and tests the manifest's globs match count as tests
// wherever they live.
func TestModuleMismatchAnchorsDeclarationsAndKnowsTestGlobs(t *testing.T) {
	d, ok := DeclaredModule("Add a field", "Module: rest-villains/src/main/resources\n")
	if !ok {
		t.Fatal("declaration")
	}
	if ModuleMismatch(d, quarkusTree, []string{"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/Villain.java"}, nil) {
		t.Fatal("change in the declared module root refused")
	}
	if !ModuleMismatch(d, quarkusTree, []string{"rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/Hero.java"}, nil) {
		t.Fatal("change in another module accepted")
	}
	files := []string{"go.mod", "api/go.mod", "api/count.go", "server/go.mod", "server/count.go"}
	d = Declaration{Module: "server"}
	// A test only the manifest's globs know (no conventional test name).
	colocated := []string{"api/count_check.go"}
	if !ModuleMismatch(d, files, colocated, nil) {
		t.Fatal("without the test globs an unconventional colocated test is code")
	}
	isTest := (&project.Verification{TestGlobs: []string{"**/*_check.go"}}).MatchesTest
	if ModuleMismatch(d, files, colocated, isTest) {
		t.Fatal("colocated test refused")
	}
	if !ModuleMismatch(d, files, append(colocated, "api/count.go"), isTest) {
		t.Fatal("code beside the test accepted")
	}
}

// Issue #1353: the #92 shape (declared ui-super-heroes, a candidate that
// changes only rest-villains) misses its module; a candidate that changes
// the declared module, also beside other modules, does not, and nothing
// refuses without a declaration that names a module of the tree.
func TestModuleMismatchRefusesOnlyChangesOutsideTheDeclaredModule(t *testing.T) {
	d, ok := DeclaredModule(issue92Title, issue92Body)
	if !ok || !ModuleMismatch(d, quarkusTree, pr97, nil) {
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
		if ModuleMismatch(d, quarkusTree, changed, nil) {
			t.Errorf("%s refused", name)
		}
	}
	for name, decl := range map[string]Declaration{
		"unknown module":         {Module: "security"},
		"plain directory":        {Module: "ui"},
		"directory, no module":   {Module: "config"},
		"title directory":        {Module: "src", FromTitle: true},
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
		if ModuleMismatch(decl, quarkusTree, changed, nil) {
			t.Errorf("%s refused", name)
		}
	}
	// A nested module is matched by its directory, not its name alone.
	if !ModuleMismatch(Declaration{Module: "rest-narration"}, quarkusTree, pr97, nil) {
		t.Fatal("nested module")
	}
	// A category title scope that is no module leaves the declaration whole.
	if !ModuleMismatch(Declaration{Module: "ui-super-heroes", TitleScope: []string{"security"}}, quarkusTree, pr97, nil) {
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
		// Quotes and trailing punctuation are stripped as plainList does.
		"quoted, punctuated": "**Module:** `ui-super-heroes`.\n\n## Acceptance criteria\n- It shows.\n",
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
		// An in-scope module named in a declaration context (the rest of the
		// declaration line, a Services line) is in scope (audit L4).
		"in-scope module after an aside": {"Show the villain count", "Module: ui-super-heroes (frontend) and rest-villains\n\n## Acceptance criteria\n- It shows.\n"},
		"in-scope module in the reason":  {"Show the villain count", "Module: ui-super-heroes, needs rest-villains endpoint\n\n## Acceptance criteria\n- It shows.\n"},
		"in-scope service line":          {issue92Title, "Services: rest-villains\n\n## Acceptance criteria\n- It shows.\n"},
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

// Tests beside the code ("api/count_test.go") accompany a change like tests
// in a test directory: a candidate that changes only them never misses the
// declared module, while code beside them still does.
func TestModuleMismatchIgnoresTestsBesideTheCode(t *testing.T) {
	tree := []string{"go.mod", "ui/package.json", "ui/src/app.ts", "api/go.mod", "api/count.go"}
	ui := Declaration{Module: "ui"}
	for _, changed := range [][]string{
		{"api/count_test.go"},
		{"api/src/test/CountTest.java"},
		{"api/tests/CountIT.java"},
		{"api/tests/test_utils.py"},
		{"api/spec/FooSpec.scala"},
		{"api/tests/FooTest.php"},
		{"api/CountTests.java"},
		{"api/conftest.py"},
		{"api/tests.py"},
		{"api/foo_tests.py"},
		{"api/foo.cy.ts"},
		{"api/test_count.py"},
		{"api/count_test.py"},
		{"api/count.spec.ts"},
		{"api/count.test.tsx"},
		{"api/count_spec.rb"},
	} {
		if ModuleMismatch(ui, tree, changed, nil) {
			t.Errorf("%v refused", changed)
		}
	}
	if !ModuleMismatch(ui, tree, []string{"api/count.go", "api/count_test.go"}, nil) {
		t.Fatal("code beside its test")
	}
	// Ambiguous names outside test directories are code.
	for _, p := range []string{
		"api/OrderSpec.scala", "api/LoadTest.php", "api/CountTest.java", "api/CountIT.java",
		"api/LoadTest.java", "api/ABTest.java", "api/AUDIT.java", "api/LIMIT.java", "api/test_utils.py", "api/mytest_count.py",
	} {
		if !ModuleMismatch(ui, tree, []string{p}, nil) {
			t.Errorf("production path %s ignored", p)
		}
	}
	for _, p := range []string{"api/Latest.java", "api/contest.py", "api/testing.go", "api/attest.ts", "api/count_test.go.orig"} {
		if testPath(p) {
			t.Errorf("%s is a test", p)
		}
	}
}

func TestSlashUIKeepsPossibleModule(t *testing.T) {
	for _, tc := range []struct {
		allow, path string
		npm         []string
	}{
		{"packages/**", "packages/UI/src/app.ts", nil},
		{"packages/*/src/**", "packages/UI/src/app.ts", nil},
		{"packages/U?/src/**", "packages/UI/src/app.ts", nil},
		{"src/packages/**", "src/packages/UI/src/app.ts", nil},
		{"src/packages/**", "src/packages/UI/src/app.ts", []string{"src/packages/UI", "src/packages/other/UI"}},
	} {
		pub := project.Publication{Allow: []string{tc.allow}, MaxChangedFiles: 4, OutOfScopeModules: []string{"frontend"}}
		m := project.Manifest{Publication: pub}
		if tc.npm != nil {
			m.Tekton = &project.Tekton{NpmDirectories: tc.npm}
		}
		s, ok := FromManifest(m)
		if !ok || !pub.Allows(tc.path) || !slices.Contains(s.outside, "frontend") {
			t.Fatalf("expected an allowed UI module and excluded frontend for %+v", tc)
		}
		for _, body := range []string{"Modules: frontend / UI", "Modules: frontend / `UI`"} {
			if estimate(s, "Do it", body+"\n\n## Acceptance criteria\n- It works.\n").OutOfBounds {
				t.Errorf("%q refused despite possible UI module for %+v", body, tc)
			}
		}
	}
}

// Issue #1353 review: a quoted, punctuated declaration names its module;
// an incomplete list (an unknown plain name continues it) never refuses on
// its out-of-scope member; names up to the manifest's 256-byte bound are
// recognized.
func TestScopeFitOutOfScopeDeclarationEdges(t *testing.T) {
	scope := func(outside ...string) Scope {
		s, ok := FromManifest(project.Manifest{Publication: project.Publication{Allow: []string{"backend/src/**"},
			MaxChangedFiles: 4, OutOfScopeModules: outside}})
		if !ok {
			t.Fatal("no scope")
		}
		return s
	}
	s := scope("frontend")
	for body, want := range map[string]bool{
		"Module: `frontend`.":                                            true,
		"Module: \"frontend\";":                                          true,
		"Module: frontend (the UI)":                                      true,
		"Modules: frontend, unknown-module":                              false,
		"Modules: frontend and unknown-module":                           false,
		"Modules: frontend unknown-module, backend":                      false,
		"Modules: frontend, unknown-module, backend":                     false,
		"Modules: frontend, backend":                                     false,
		"Modules: frontend, and more":                                    true,
		"Modules: frontend and others":                                   true,
		"Modules: frontend, etc.":                                        true,
		"Modules: frontend / `UI`":                                       false,
		"Modules: frontend / UI":                                         false,
		"Modules: frontend / UI / unknown":                               false,
		"Modules: frontend, UI":                                          false,
		"Modules: frontend y otros":                                      true,
		"Modules: frontend only, nothing else":                           true,
		"Modules: frontend, unknown-module, etc.":                        false,
		"Modules: frontend & co":                                         true,
		"Modules: frontend and other":                                    true,
		"Modules: frontend y otras":                                      true,
		"Modules: frontend and others: packages/web/src/features/search": false,
		"Modules: frontend, other packages-web":                          false,
		"Modules: frontend, and more tests":                              false,
		"Modules: frontend and others, etc.":                             true,
		// Mutation pins (#1399): a stopped unknown token before a separator,
		// the separator reset after a known name, and a non-path token.
		"Modules: frontend notes., and more":            true,
		"Modules: frontend and frontend changes":        true,
		"Modules: frontend, (see below)":                true,
		"Modules: frontend unknown-module, unknown-two": false,
		"Modules: frontend/":                            true,
		"Module: `frontend.` unknown-module, x":         true,
		"Modules: frontend and others, `etc.`":          true,
		"Modules: frontend and others, `etc`.":          true,
		"Modules: frontend, and More":                   true,
		"Modules: frontend. backend":                    false,
		"Modules: frontend + unknown-module":            false,
		"Modules: frontend, see below":                  false,
	} {
		if e := estimate(s, "Do it", body+"\n\n## Acceptance criteria\n- It works.\n"); e.OutOfBounds != want {
			t.Errorf("%q: OutOfBounds = %v", body, e.OutOfBounds)
		}
	}
	// A module that happens to be named like a filler word is still a module.
	if e := estimate(scope("frontend", "other"), "Do it", "Module: other\n\n## Acceptance criteria\n- It works.\n"); !e.OutOfBounds {
		t.Errorf("an out-of-scope module named like a filler word was ignored: %#v", e)
	}
	for _, n := range []int{201, project.MaxOutOfScopeModuleBytes} {
		long := strings.Repeat("f", n)
		if e := estimate(scope(long), "Do it", "Module: "+long+"\n"); !e.OutOfBounds {
			t.Errorf("%d bytes: %#v", n, e)
		}
		known, _ := FromManifest(project.Manifest{Publication: project.Publication{Allow: []string{long + "/src/**"}, MaxChangedFiles: 4}})
		if known.moduleNamed(long, false) != long {
			t.Errorf("%d-byte known module", n)
		}
	}
}

// Issue #1396 (re-audit of #1391): a plain directory named exactly is
// judged beside the nested module root of the same last segment, never
// replaced by it. For a body declaration a change inside the exact
// directory counts as inside; a title scope naming the plain directory
// names no module at all.
func TestModuleDirectoriesPlainDirectoryBesideNestedRoot(t *testing.T) {
	tree := []string{
		"pom.xml", "config/app.yaml",
		"services/config/pom.xml", "services/config/src/main/java/C.java",
		"rest-heroes/pom.xml", "rest-heroes/src/main/java/H.java",
	}
	body := Declaration{Module: "config"}
	if got := ModuleDirectories(body, tree); !slices.Equal(got, []string{"config", "services/config"}) {
		t.Fatalf("body: %v", got)
	}
	for _, changed := range [][]string{
		{"config/app.yaml"},
		{"services/config/src/main/java/C.java"},
		{"config/app.yaml", "services/config/src/main/java/C.java"},
	} {
		if ModuleMismatch(body, tree, changed, nil) {
			t.Errorf("%v refused", changed)
		}
	}
	if !ModuleMismatch(body, tree, []string{"rest-heroes/src/main/java/H.java"}, nil) {
		t.Fatal("code in another module accepted")
	}
	title := Declaration{Module: "config", FromTitle: true}
	if got := ModuleDirectories(title, tree); got != nil {
		t.Fatalf("title: %v", got)
	}
	if ModuleMismatch(title, tree, []string{"rest-heroes/src/main/java/H.java"}, nil) {
		t.Fatal("title scope refused")
	}
	// The Go shape: a plain api/ package beside web/api/package.json.
	goTree := []string{"go.mod", "api/types.go", "web/api/package.json", "web/api/src/a.ts", "internal/server/h.go"}
	if got := ModuleDirectories(Declaration{Module: "api", FromTitle: true}, goTree); got != nil {
		t.Fatalf("go title: %v", got)
	}
	if ModuleMismatch(Declaration{Module: "api", FromTitle: true}, goTree, []string{"internal/server/h.go"}, nil) {
		t.Fatal("go title scope refused")
	}
	goBody := Declaration{Module: "api"}
	if got := ModuleDirectories(goBody, goTree); !slices.Equal(got, []string{"api", "web/api"}) {
		t.Fatalf("go body: %v", got)
	}
	if ModuleMismatch(goBody, goTree, []string{"api/types.go"}, nil) ||
		ModuleMismatch(goBody, goTree, []string{"web/api/src/a.ts"}, nil) {
		t.Fatal("change inside a named directory refused")
	}
	if !ModuleMismatch(goBody, goTree, []string{"internal/server/h.go"}, nil) {
		t.Fatal("go code elsewhere accepted")
	}
	single := []string{"pom.xml", "src/App.java", "config/app.yaml"}
	if ModuleMismatch(Declaration{Module: "src"}, single, []string{"config/app.yaml"}, nil) {
		t.Fatal("plain src directory triggered a single-module refusal")
	}
}

// Issue #1396: an ancestor build file of the declared module (a nested
// module's parent or aggregator POM) accompanies the change and is never
// "code elsewhere", like a root build file.
func TestModuleMismatchExemptsAncestorBuildFiles(t *testing.T) {
	d := Declaration{Module: "rest-narration"}
	if got := ModuleDirectories(d, quarkusTree); !slices.Equal(got, []string{"services/rest-narration"}) {
		t.Fatalf("%v", got)
	}
	for name, changed := range map[string][]string{
		"aggregator pom only":   {"services/pom.xml"},
		"aggregator and module": {"services/pom.xml", "services/rest-narration/src/main/java/N.java"},
		"module build file":     {"services/rest-narration/pom.xml"},
		"root and aggregator":   {"pom.xml", "services/pom.xml"},
		"aggregator and test":   {"services/pom.xml", "rest-heroes/src/test/java/HTest.java"},
	} {
		if ModuleMismatch(d, quarkusTree, changed, nil) {
			t.Errorf("%s refused", name)
		}
	}
	for name, changed := range map[string][]string{
		"aggregator plus other code": {"services/pom.xml", "rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/Hero.java"},
		"sibling build file":         {"other/pom.xml"},
		"partial parent name":        {"service/pom.xml"},
		"other ancestor level":       {"deep/services/pom.xml"},
		"non-build ancestor file":    {"services/util.java"},
	} {
		if !ModuleMismatch(d, quarkusTree, changed, nil) {
			t.Errorf("%s accepted", name)
		}
	}
	// The exemption is for build files of the declared module's ancestors:
	// a deeper ancestor and a direct parent of a two-level module.
	deep := []string{"pom.xml", "a/b/mod/pom.xml", "a/b/mod/src/M.java", "x/pom.xml", "x/src/X.java"}
	deepDecl := Declaration{Module: "a/b/mod"}
	for _, changed := range [][]string{{"a/b/pom.xml"}, {"a/pom.xml"}} {
		if ModuleMismatch(deepDecl, deep, changed, nil) {
			t.Errorf("%v refused", changed)
		}
	}
	if !ModuleMismatch(deepDecl, deep, []string{"x/pom.xml"}, nil) {
		t.Fatal("build file of an unrelated directory accepted")
	}
}

// Issue #1396: a build file under src/main/webui (Quinoa) or
// src/main/resources is a single module's asset tooling, not a module root
// a title-only declaration names. A body declaration still names it.
func TestModuleDirectoriesTitleIgnoresAssetBuildFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		module  string
		files   []string
		code    string
		bodyDir string
	}{
		"quinoa webui": {"webui", []string{"pom.xml", "src/main/java/App.java", "src/main/webui/package.json",
			"src/main/webui/src/app.ts"}, "src/main/java/App.java", "src/main/webui"},
		"nested webui": {"webui", []string{"pom.xml", "mod/pom.xml", "mod/src/main/java/A.java",
			"mod/src/main/webui/package.json"}, "mod/src/main/java/A.java", "mod/src/main/webui"},
		"under resources": {"tool", []string{"pom.xml", "src/main/java/App.java",
			"src/main/resources/tool/package.json"}, "src/main/java/App.java", "src/main/resources/tool"},
		"resources root": {"resources", []string{"pom.xml", "src/main/java/App.java",
			"src/main/resources/package.json"}, "src/main/java/App.java", "src/main/resources"},
	} {
		title := Declaration{Module: tc.module, FromTitle: true}
		if got := ModuleDirectories(title, tc.files); got != nil {
			t.Errorf("%s title: %v", name, got)
		}
		if ModuleMismatch(title, tc.files, []string{tc.code}, nil) {
			t.Errorf("%s title scope refused", name)
		}
		body := Declaration{Module: tc.module}
		if got := ModuleDirectories(body, tc.files); !slices.Equal(got, []string{tc.bodyDir}) {
			t.Errorf("%s body: %v", name, got)
		}
		if !ModuleMismatch(body, tc.files, []string{tc.code}, nil) {
			t.Errorf("%s body declaration not judged", name)
		}
	}
	// Other asset shapes stay module roots for a title scope.
	if got := ModuleDirectories(Declaration{Module: "static", FromTitle: true},
		[]string{"pom.xml", "static/package.json", "static/app.js", "src/main/java/App.java"}); !slices.Equal(got, []string{"static"}) {
		t.Fatalf("static: %v", got)
	}
}

// Issue #1396: setup.cfg stays a Python build file that marks a module
// root here (one entry wider than init-manifest's MODULE_BUILD_FILES), and
// a declaration name is case-sensitive: a differently-cased name matches
// no directory, so nothing is judged — a missed catch, never a refusal.
func TestModuleDirectoriesConsistencyEdges(t *testing.T) {
	python := []string{"pyproject.toml", "pkg/setup.cfg", "pkg/mod.py", "other/setup.py", "other/mod.py"}
	if got := ModuleDirectories(Declaration{Module: "pkg"}, python); !slices.Equal(got, []string{"pkg"}) {
		t.Fatalf("setup.cfg root: %v", got)
	}
	if !ModuleMismatch(Declaration{Module: "pkg"}, python, []string{"other/mod.py"}, nil) {
		t.Fatal("code in another module accepted")
	}
	if got := ModuleDirectories(Declaration{Module: "UI-Super-Heroes"}, quarkusTree); got != nil {
		t.Fatalf("case: %v", got)
	}
	if ModuleMismatch(Declaration{Module: "UI-Super-Heroes"}, quarkusTree, pr97, nil) {
		t.Fatal("differently-cased name refused")
	}
}

// Second review round of #1391.
func TestDeclarationReviewRoundTwo(t *testing.T) {
	// An unreadable body declaration is no declaration: the title scope
	// never stands in for it.
	if d, ok := DeclaredModule("fix(ui): show it", "Modules: (ui, api)\n"); ok {
		t.Fatalf("unreadable body declaration fell back to the title: %#v", d)
	}
	if d, ok := DeclaredModule("fix(ui): show it", "Show it.\n"); !ok || d.Module != "ui" || !d.FromTitle {
		t.Fatalf("title fallback without a body declaration: %#v %v", d, ok)
	}
	tree := []string{"ui/pom.xml", "ui/src/App.java", "api/pom.xml", "api/src/App.java"}
	if d, ok := DeclaredModule("fix(ui): show it", "Modules: (ui, api)\n"); ok && ModuleMismatch(d, tree, []string{"api/src/App.java"}, nil) {
		t.Fatal("unreadable declaration refused")
	}

	// An unknown path of any depth continues a list.
	s, _ := FromManifest(project.Manifest{Publication: project.Publication{Allow: []string{"api/src/**"}, MaxChangedFiles: 4,
		OutOfScopeModules: []string{"frontend"}}})
	for body, want := range map[string]bool{
		"Modules: frontend, packages/web/src/features/search": false,
		"Modules: frontend, packages/web/search":              false,
		"Module: frontend (the UI)":                           true,
	} {
		if e := estimate(s, "Do it", body+"\n"); e.OutOfBounds != want {
			t.Errorf("%q: OutOfBounds = %v", body, e.OutOfBounds)
		}
	}
	if unknownPath(strings.Repeat("a", project.MaxOutOfScopeModuleBytes+1)) || unknownPath("a/../b") || unknownPath("(ui") || !unknownPath("a/b/c/d/e/f") {
		t.Fatal("unknownPath")
	}

	// An out-of-scope entry the verification test globs match is a test.
	e2e, _ := FromManifest(project.Manifest{Publication: project.Publication{Allow: []string{"api/src/**"}, MaxChangedFiles: 4,
		OutOfScopeModules: []string{"e2e-suite", "frontend"}}, Verification: &project.Verification{TestGlobs: []string{"e2e-suite/**"}}})
	if !slices.Equal(e2e.outside, []string{"frontend"}) {
		t.Fatal(e2e.outside)
	}
	if e := estimate(e2e, "Do it", "Module: e2e-suite\n"); e.OutOfBounds {
		t.Fatalf("test-glob entry refused: %#v", e)
	}

	// Java IT needs a test root. ITCase and non-Java IT require a
	// lowercase letter or digit before the suffix.
	for p, want := range map[string]bool{
		"api/Count2IT.kt":                      true,
		"api/LIMIT.kt":                         false,
		"api/CountITCase.java":                 true,
		"api/CountIT.java":                     false,
		"api/src/test/Count2IT.java":           true,
		"api/AUDIT.java":                       false,
		"api/AUDITCase.java":                   false,
		"api/TestDataLoader.java":              false,
		"api/TestUtils.java":                   false,
		"api/ITService.java":                   false,
		"api/src/test/TestCount.java":          true,
		"api/src/main/TestCount.java":          false,
		"api/conftest.py":                      true,
		"api/tests.py":                         true,
		"api/count_tests.py":                   true,
		"api/src/test/scala/CountSpec.scala":   true,
		"api/src/test/scala/CountTest.scala":   true,
		"api/src/main/scala/LoadTest.scala":    false,
		"api/src/main/scala/ABTest.scala":      false,
		"api/ABTest.scala":                     false,
		"api/CountTest.scala":                  true,
		"api/Count2Test.scala":                 true,
		"api/src/main/scala/ProductSpec.scala": false,
		"api/tests/CountTest.php":              true,
		"api/src/ABTest.php":                   false,
		"web/count.cy.mjs":                     true,
		"web/count.cy.ts":                      true,
		"api/Spec.scala":                       false,
		"api/contests.py":                      false,
		"api/count.cy.go":                      false,
	} {
		if testPath(p) != want {
			t.Errorf("testPath(%s) = %v", p, !want)
		}
	}
}

func TestTitleScopeAmbiguousWithAssetTooling(t *testing.T) {
	for _, name := range []string{"webui", "resources"} {
		t.Run(name, func(t *testing.T) {
			asset := "src/main/" + name
			app := asset + "/src/app.ts"
			service := "services/" + name
			files := []string{"pom.xml", asset + "/package.json", app, service + "/pom.xml"}
			d, ok := DeclaredModule("fix("+name+"): update app", "")
			if !ok || !d.FromTitle {
				t.Fatalf("expected title declaration, got %+v", d)
			}
			if ModuleMismatch(d, files, []string{app}, nil) {
				t.Error("ambiguous title refused an asset change")
			}
			if got := ModuleDirectories(d, files); got != nil {
				t.Errorf("ambiguous title resolved to %v", got)
			}
			if !ModuleMismatch(Declaration{Module: service, FromTitle: true}, files, []string{app}, nil) {
				t.Error("qualified service title accepted an asset change")
			}
		})
	}
}
