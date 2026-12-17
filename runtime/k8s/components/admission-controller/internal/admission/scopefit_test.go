package admission

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/scopefit"
)

// betaScope is the publication scope of the quarkus-super-heroes manifest
// the OpenShift beta delivered with (testdata/scopefit, the publication,
// verification test globs and Tekton modules of that manifest).
func betaScope(t *testing.T) *scopefit.Scope {
	t.Helper()
	return scopeFrom(t, filepath.Join("testdata", "scopefit", "quarkus-super-heroes.project.json"))
}

func scopeFrom(t *testing.T, file string) *scopefit.Scope {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// Only the sections scope fit reads: corpus manifests hold placeholders
	// elsewhere.
	var m struct {
		Publication  project.Publication   `json:"publication"`
		Verification *project.Verification `json:"verification"`
		Tekton       *project.Tekton       `json:"tekton"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	s, ok := scopefit.FromManifest(project.Manifest{Publication: m.Publication, Verification: m.Verification, Tekton: m.Tekton})
	if !ok {
		t.Fatal("no scope")
	}
	return &s
}

// scopeFixture reads a verbatim issue: testdata/scopefit/NAME.md, or the
// readiness fixture of a delivered beta issue.
func scopeFixture(t *testing.T, number string) Issue {
	t.Helper()
	if _, err := os.Stat(filepath.Join("testdata", "scopefit", "quarkus-super-heroes-"+number+".md")); err == nil {
		raw, _ := os.ReadFile(filepath.Join("testdata", "scopefit", "quarkus-super-heroes-"+number+".md"))
		title, body, _ := strings.Cut(string(raw), "\n\n")
		return Issue{Repository: "os-santiago/quarkus-super-heroes", Number: 1, Revision: "r1", Title: title, Body: body,
			AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body), RequestedBy: "author", AuthorizedBy: "maintainer"}
	}
	return fixture(t, "beta-quarkus-super-heroes-"+number)
}

// The delivered beta issues (#82, #83, #88, #89, fetched verbatim) decide
// exactly as without scope fit under the manifest they were delivered with:
// accepted, no code, no advisory.
func TestScopeFitKeepsDeliveredBetaIssuesAccepted(t *testing.T) {
	scope := betaScope(t)
	for _, n := range []string{"82", "83", "88", "89"} {
		issue := scopeFixture(t, n)
		got := EvaluateInScope(issue, signedPolicy(), scope)
		if got.Decision != Accepted || len(got.Codes) != 0 || len(got.WarningCodes) != 0 || len(got.Warnings) != 0 ||
			!slices.Equal(got.Reasons, []string{"No blocking admission risks detected."}) {
			t.Fatalf("#%s: %#v", n, got)
		}
	}
}

// #75 (CWE-79 across the API contract and the UI template of rest-villains)
// was refused late, at publication, for needing about 9 files against a
// limit of 8, and split into #82 and #83. Its text is the same as #76's
// (rest-heroes), which was delivered in 7 files (PR #79): no deterministic
// reading of the text can tell them apart, so refusing #75 would refuse a
// delivered issue. Both get the split suggestion, naming the two surfaces
// the maintainer split #75 along. #87 (one surface, a duplicate of #76's
// change) is accepted without any scope code: the criteria probe (#1337),
// not scope fit, catches an already-satisfied issue.
func TestScopeFitSuggestsSplittingTheIssue75Shape(t *testing.T) {
	scope := betaScope(t)
	for n, surfaces := range map[string]string{
		"75": "rest-villains/src/main/resources/openapi, rest-villains/src/main/resources/templates",
		"76": "rest-heroes/src/main/resources/openapi, rest-heroes/src/main/resources/templates",
	} {
		got := EvaluateInScope(scopeFixture(t, n), signedPolicy(), scope)
		if got.Decision != Accepted || len(got.Codes) != 0 || !slices.Equal(got.WarningCodes, []string{string(admissionfeedback.SplitSuggested)}) ||
			!strings.Contains(got.Warnings[0], "("+surfaces+")") {
			t.Fatalf("#%s: %#v", n, got)
		}
	}
	got := EvaluateInScope(scopeFixture(t, "87"), signedPolicy(), scope)
	if got.Decision != Accepted || len(got.Codes) != 0 || len(got.WarningCodes) != 0 {
		t.Fatalf("#87: %#v", got)
	}
	// Without a bound manifest, scope fit does not run.
	if got := EvaluateInScope(scopeFixture(t, "75"), signedPolicy(), nil); len(got.WarningCodes) != 0 {
		t.Fatalf("%#v", got)
	}
}

// The #75 shape declared for three modules is refused before generation,
// with a reason that names the manifest's modules. Declaring one module and
// naming others in the criteria only suggests a split.
func TestScopeFitRefusesAClearlyMultiModuleIssue(t *testing.T) {
	issue := scopeFixture(t, "75")
	issue.Body = strings.Replace(issue.Body, "- Module: `rest-villains`", "- Modules: `rest-villains`, `rest-heroes`, `rest-fights`", 1)
	issue.Body = strings.Replace(issue.Body, "## Acceptance criteria\n", "## Acceptance criteria\n\n- `rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/Hero.java` validates `picture` the same way.\n- `rest-fights/src/main/java/io/quarkus/sample/superheroes/fight/Fighters.java` validates `picture` the same way.\n", 1)
	issue.AcceptanceCriteria = normalizedevent.ExtractAcceptanceCriteria(issue.Body)
	got := EvaluateInScope(issue, signedPolicy(), scopeFrom(t, filepath.Join("..", "..", "..", "..", "internal", "project", "testdata", "initmanifest", "quarkus-super-heroes.project.json")))
	if got.Decision != NeedsDecomposition || !slices.Equal(got.Codes, []string{string(admissionfeedback.NeedsSplit)}) ||
		!slices.Equal(admissionfeedback.SplitSurfaces(got.Reasons), []string{"rest-fights", "rest-heroes", "rest-villains"}) {
		t.Fatalf("%#v", got)
	}
	single := scopeFixture(t, "75")
	single.Body = strings.Replace(issue.Body, "- Modules: `rest-villains`, `rest-heroes`, `rest-fights`", "- Module: `rest-villains`", 1)
	single.AcceptanceCriteria = normalizedevent.ExtractAcceptanceCriteria(single.Body)
	if got := EvaluateInScope(single, signedPolicy(), scopeFrom(t, filepath.Join("..", "..", "..", "..", "internal", "project", "testdata", "initmanifest", "quarkus-super-heroes.project.json"))); got.Decision != Accepted || !slices.Contains(got.WarningCodes, string(admissionfeedback.SplitSuggested)) {
		t.Fatalf("%#v", got)
	}
	body, err := admissionfeedback.BodyWithSurfaces(string(got.Decision), got.Codes, admissionfeedback.SplitSurfaces(got.Reasons))
	if err != nil || !strings.Contains(body, "`rest-fights`, `rest-heroes`, `rest-villains`") || strings.Contains(body, "Fighters") {
		t.Fatal(body, err)
	}
}

// An issue whose criteria name only a file publication always denies is
// refused before generation (corpus v1 fail-denied-path).
func TestScopeFitRefusesOutOfBoundsCriteria(t *testing.T) {
	issue := Issue{Repository: "os-santiago/quarkus-super-heroes", Number: 1, Revision: "r1", Title: "ci: run the formatter in CI",
		Body:         "The CI workflow runs the tests but nothing checks formatting. Add a formatting step to the workflow before the test step so that badly formatted code fails the build.\n\n## Acceptance criteria\n\n- `.github/workflows/ci.yml` has a step that runs `mvn spotless:check` before the test step.\n",
		AuthorizedBy: "maintainer"}
	issue.AcceptanceCriteria = normalizedevent.ExtractAcceptanceCriteria(issue.Body)
	got := EvaluateInScope(issue, signedPolicy(), betaScope(t))
	if got.Decision != NeedsClarification || !slices.Equal(got.Codes, []string{string(admissionfeedback.ScopeOutOfBounds)}) || len(got.WarningCodes) != 0 {
		t.Fatalf("%#v", got)
	}
	if got := Evaluate(issue, signedPolicy()); got.Decision != Accepted {
		t.Fatalf("%#v", got)
	}
	// A refusal decided earlier keeps its decision; the scope code is added.
	issue.Body += "\nAlso remove tests that fail.\n"
	if got := EvaluateInScope(issue, signedPolicy(), betaScope(t)); got.Decision != NeedsHuman || !slices.Contains(got.Codes, string(admissionfeedback.ScopeOutOfBounds)) {
		t.Fatalf("%#v", got)
	}
}

// The signed path fits the issue to the manifest the current policy binds:
// the installed manifest with exactly the policy's digest, or a built-in
// reference; anything else (no manifest, another digest) runs no scope fit.
func TestBoundScopeFollowsThePolicyBoundManifest(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	project.SetInstalled(nil)
	if boundScope("example/project", "") != nil {
		t.Fatal("scope without a manifest")
	}
	if s := boundScope(project.Homedir, ""); s == nil || !s.Known("quarkus-app") {
		t.Fatal("built-in reference scope missing")
	}
	m := project.Manifest{Repository: "example/project", Publication: project.Publication{Allow: []string{"svc-a/src/main/java/**", "svc-b/src/main/java/**"}, MaxChangedFiles: 8}}
	project.SetInstalled(&m)
	if s := boundScope("example/project", m.Digest()); s == nil || !s.Known("svc-a") {
		t.Fatal("installed manifest scope missing")
	}
	if boundScope("example/project", strings.Repeat("0", 64)) != nil || boundScope("example/project", "") != nil || boundScope("other/project", m.Digest()) != nil {
		t.Fatal("scope from a manifest the policy does not bind")
	}
}

// The npm dependency issues (#6, #9, verbatim) target an npm directory under
// src; #60 names the contract and the code of one module. All are accepted
// with no scope code (#1349 F3, F4).
func TestScopeFitAcceptsNestedModulesAndContractPlusCode(t *testing.T) {
	for _, allow := range [][]string{
		{"ui-super-heroes/src/main/webui/package.json", "ui-super-heroes/src/main/webui/package-lock.json"},
		{"**/package-lock.json", "**/package.json"},
	} {
		s, _ := scopefit.FromManifest(project.Manifest{Publication: project.Publication{Allow: allow, MaxChangedFiles: 8},
			Tekton: &project.Tekton{NpmDirectories: []string{"ui-super-heroes/src/main/webui"}}})
		for _, n := range []string{"6", "9"} {
			if got := EvaluateInScope(scopeFixture(t, n), signedPolicy(), &s); len(got.Codes) != 0 || len(got.WarningCodes) != 0 {
				t.Fatalf("#%s %v: %#v", n, allow, got)
			}
		}
	}
	if got := EvaluateInScope(scopeFixture(t, "60"), signedPolicy(), betaScope(t)); got.Decision != Accepted || len(got.Codes) != 0 || len(got.WarningCodes) != 0 {
		t.Fatalf("#60: %#v", got)
	}
}

// quarkusOutOfScope are quarkus-super-heroes' other top-level modules (its
// root pom's modules without rest-heroes, rest-villains and docs), as
// init-manifest writes them into publication.outOfScopeModules (#1353).
var quarkusOutOfScope = []string{"event-statistics", "grpc-locations", "rest-fights", "rest-narration", "scripts/jmeter", "ui-super-heroes"}

// scopeWithOutside is the scope of a manifest file with
// publication.outOfScopeModules set.
func scopeWithOutside(t *testing.T, file string, outside []string) *scopefit.Scope {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Publication  project.Publication   `json:"publication"`
		Verification *project.Verification `json:"verification"`
		Tekton       *project.Tekton       `json:"tekton"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m.Publication.OutOfScopeModules = outside
	if m.Publication.Validate() != nil {
		t.Fatal("invalid publication")
	}
	s, ok := scopefit.FromManifest(project.Manifest{Publication: m.Publication, Verification: m.Verification, Tekton: m.Tekton})
	if !ok {
		t.Fatal("no scope")
	}
	return &s
}

// Issue #1353: quarkus-super-heroes#92 (verbatim) declares only
// ui-super-heroes, which the beta manifest does not publish. Under that
// manifest the name is unknown and the issue is admitted (it was then
// delivered as a change to rest-villains); with the module listed in
// publication.outOfScopeModules, as init-manifest proposes, scope fit
// refuses it as scope-out-of-bounds before any generation. The delivered
// beta issues keep their outcome under the same manifest.
func TestScopeFitRefusesTheIssue92ShapeWithOutOfScopeModules(t *testing.T) {
	issue := scopeFixture(t, "92")
	if got := EvaluateInScope(issue, signedPolicy(), betaScope(t)); got.Decision != Accepted || len(got.Codes) != 0 || len(got.WarningCodes) != 0 {
		t.Fatalf("beta manifest: %#v", got)
	}
	beta := filepath.Join("testdata", "scopefit", "quarkus-super-heroes.project.json")
	scope := scopeWithOutside(t, beta, quarkusOutOfScope)
	got := EvaluateInScope(issue, signedPolicy(), scope)
	if got.Decision != NeedsClarification || !slices.Equal(got.Codes, []string{string(admissionfeedback.ScopeOutOfBounds)}) || len(got.WarningCodes) != 0 {
		t.Fatalf("#92: %#v", got)
	}
	// The init-manifest proposal for the quarkus-super-heroes shape lists
	// ui-super-heroes itself.
	proposal := scopeFrom(t, filepath.Join("..", "..", "..", "..", "internal", "project", "testdata", "initmanifest", "quarkus-super-heroes.project.json"))
	if got := EvaluateInScope(issue, signedPolicy(), proposal); got.Decision != NeedsClarification || !slices.Equal(got.Codes, []string{string(admissionfeedback.ScopeOutOfBounds)}) {
		t.Fatalf("init-manifest proposal: %#v", got)
	}
	for _, n := range []string{"82", "83", "88", "89"} {
		got := EvaluateInScope(scopeFixture(t, n), signedPolicy(), scope)
		if got.Decision != Accepted || len(got.Codes) != 0 || len(got.WarningCodes) != 0 || len(got.Warnings) != 0 {
			t.Fatalf("#%s: %#v", n, got)
		}
	}
	// An issue that also names an in-scope module in a declaration context
	// is never refused as out of bounds (#1353 audit L4).
	for name, tc := range map[string]struct{ title, body string }{
		"aside":        {"Show the villain count on the home page", "Module: ui-super-heroes (frontend) and rest-villains\n"},
		"reason":       {"Show the villain count on the home page", "Module: ui-super-heroes, needs rest-villains endpoint\n"},
		"service line": {"feat(ui-super-heroes): show the villain count on the home page", "Services: rest-villains\n"},
	} {
		alsoInScope := issue
		alsoInScope.Title = tc.title
		alsoInScope.Body = tc.body + "\n## Acceptance criteria\n- The home page shows the villain count.\n"
		alsoInScope.AcceptanceCriteria = normalizedevent.ExtractAcceptanceCriteria(alsoInScope.Body)
		if got := EvaluateInScope(alsoInScope, signedPolicy(), scope); slices.Contains(got.Codes, string(admissionfeedback.ScopeOutOfBounds)) {
			t.Errorf("%s: %#v", name, got)
		}
	}
	for _, n := range []string{"6", "9", "60", "75", "87"} {
		without := EvaluateInScope(scopeFixture(t, n), signedPolicy(), betaScope(t))
		with := EvaluateInScope(scopeFixture(t, n), signedPolicy(), scope)
		if with.Decision != without.Decision || !slices.Equal(with.Codes, without.Codes) || !slices.Equal(with.WarningCodes, without.WarningCodes) {
			t.Fatalf("#%s changed: %#v -> %#v", n, without, with)
		}
	}
}

// No corpus v1 case declares a single module (title scope, Module line or
// module field), so the declared-module check of verification (#1353)
// never applies to the corpus and its outcomes stay as defined; the
// delivered beta issues each declare the module they were delivered in.
func TestDeclaredModuleKeepsCorpusAndBetaOutcomes(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..", "..", "tools", "evaluation", "corpus", "v1")
	raw, err := os.ReadFile(filepath.Join(root, "corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Issues []struct{ ID, Title, Body string }
	}
	if err := json.Unmarshal(raw, &corpus); err != nil || len(corpus.Issues) == 0 {
		t.Fatal(err)
	}
	for _, c := range corpus.Issues {
		body, err := os.ReadFile(filepath.Join(root, c.Body))
		if err != nil {
			t.Fatal(err)
		}
		if d, ok := scopefit.DeclaredModule("[eval-v1:"+c.ID+"] "+c.Title, string(body)); ok {
			t.Errorf("%s declares %q", c.ID, d.Module)
		}
	}
	// The files of the pull requests that delivered them (#86, #85, #90,
	// #91) stay in the declared module; #92's PR #97 does not.
	tree := []string{"pom.xml", "rest-villains/pom.xml", "rest-heroes/pom.xml", "ui-super-heroes/pom.xml",
		"ui-super-heroes/src/main/webui/src/app/app.component.ts"}
	for n, tc := range map[string]struct {
		module   string
		changed  []string
		mismatch bool
	}{
		"82": {"rest-villains", []string{"rest-villains/src/main/resources/openapi/openapi.yml",
			"rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainPictureValidationTests.java"}, false},
		"83": {"rest-villains", []string{"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/Villain.java",
			"rest-villains/src/main/resources/templates/UIResource/index.html",
			"rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/UIResourcePictureTest.java"}, false},
		"88": {"rest-heroes", []string{"rest-heroes/src/main/resources/openapi/openapi.yml",
			"rest-heroes/src/test/java/io/quarkus/sample/superheroes/hero/rest/HeroOtherNameValidationTests.java"}, false},
		"89": {"rest-villains", []string{"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/Villain.java",
			"rest-villains/src/main/resources/openapi/openapi.yml",
			"rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainOtherNameValidationTests.java"}, false},
		"92": {"ui-super-heroes", []string{"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/UIResource.java",
			"rest-villains/src/main/resources/templates/UIResource/index.html",
			"rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/HomePageVillainCountTests.java"}, true},
	} {
		issue := scopeFixture(t, n)
		d, ok := scopefit.DeclaredModule(issue.Title, issue.Body)
		if !ok || d.Module != tc.module {
			t.Errorf("#%s: %#v", n, d)
		}
		if got := scopefit.ModuleMismatch(d, append(slices.Clone(tree), tc.changed...), tc.changed, nil); got != tc.mismatch {
			t.Errorf("#%s: module mismatch %v", n, got)
		}
	}
}
