package scopefit

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// quarkus is the publication scope of the OpenShift beta's
// quarkus-super-heroes manifest, plus a third module for the split rules.
func quarkus(extra ...string) Scope {
	allow := []string{
		"rest-villains/src/main/java/**", "rest-villains/src/test/java/**", "rest-villains/src/main/resources/templates/**",
		"rest-heroes/src/main/java/**", "rest-heroes/src/test/java/**", "rest-heroes/src/main/resources/templates/**",
		"rest-villains/src/main/resources/openapi/**", "rest-heroes/src/main/resources/openapi/**",
		"rest-villains/pom.xml", "rest-heroes/pom.xml",
	}
	m := project.Manifest{Publication: project.Publication{Allow: append(allow, extra...), MaxChangedFiles: 8},
		Verification: &project.Verification{TestGlobs: []string{"rest-villains/src/test/**", "rest-heroes/src/test/**"}},
		Tekton:       &project.Tekton{Modules: map[string]project.TektonModule{"rest-villains": {}, "rest-heroes": {}, "rest-fights": {}}}}
	s, ok := FromManifest(m)
	if !ok {
		panic("no scope")
	}
	return s
}

func estimate(s Scope, title, body string) Estimate {
	return s.Estimate(Issue{Title: title, Body: body, Criteria: normalizedevent.ExtractAcceptanceCriteria(body)})
}

func TestFromManifestDerivesModulesAndSurfaces(t *testing.T) {
	s := quarkus()
	for _, name := range []string{"rest-villains", "rest-heroes", "rest-fights", "rest-heroes/src/main/resources/openapi", "rest-villains/src/main/java"} {
		if !s.Known(name) {
			t.Error("unknown", name)
		}
	}
	// Test surfaces, unknown directories and issue words are not names.
	for _, name := range []string{"rest-heroes/src/test/java", "rest-heroes/src", "src/main/java", "security", "", "."} {
		if s.Known(name) {
			t.Error("known", name)
		}
	}
	if s.allowed["rest-fights"] || !s.allowed["rest-heroes"] {
		t.Fatal(s.allowed)
	}
	if _, ok := FromManifest(project.Manifest{}); ok {
		t.Fatal("scope without an allow list")
	}
	// A root module layout and a documentation glob.
	root, _ := FromManifest(project.Manifest{Publication: project.Publication{Allow: []string{"**/*.go", "README.md", "docs/**"}, MaxChangedFiles: 6}})
	if !slices.Equal(root.modules, []string{"."}) || root.Known("docs") {
		t.Fatal(root.modules)
	}
}

func TestTokensSkipURLsEndpointsAndTemplates(t *testing.T) {
	got := tokens("See `rest-heroes/src/main/java/Hero.java`, https://raw.githubusercontent.com/a/b.png, `//evil.example/x.js`, " +
		"`PATCH /api/heroes/{id}`, data:text/html, src/main/resources/openapi/openapi.yml. and ../up/x.java and a/{b}/c.java")
	want := []string{"rest-heroes/src/main/java/Hero.java", "src/main/resources/openapi/openapi.yml"}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

// The beta deliveries and the #75 shape, in miniature: one module, one or
// two surfaces.
func TestOneModuleNeverRefuses(t *testing.T) {
	s := quarkus()
	api := "Fix it.\n\n## Context\n\n- Module: `rest-villains`\n- `src/main/resources/openapi/openapi.yml` generates the interface.\n\n## Acceptance criteria\n\n- `POST /api/villains` with a bad `picture` returns `400`.\n"
	if e := estimate(s, "fix(security): validate villain pictures", api); !empty(e) {
		t.Fatalf("%+v", e)
	}
	both := strings.Replace(api, "- `src/main", "- `src/main/resources/templates/UIResource/index.html` renders it.\n- `src/main", 1)
	e := estimate(s, "fix(security): picture URLs in rest-villains UI", both)
	if e.Split || e.OutOfBounds || e.Outside || !e.SuggestSplit ||
		!slices.Equal(e.SuggestNames, []string{"rest-villains/src/main/resources/openapi", "rest-villains/src/main/resources/templates"}) {
		t.Fatalf("%+v", e)
	}
}

func TestSplitNeedsStrongEvidenceOfMoreThanTwoModules(t *testing.T) {
	s := quarkus("rest-fights/src/main/java/**")
	criteria := "\n\n## Acceptance criteria\n\n- `rest-heroes/src/main/java/a/Hero.java` validates `picture`.\n- `rest-villains/src/main/java/a/Villain.java` validates `picture`.\n- `rest-fights/src/main/java/a/Fight.java` validates `picture`.\n"
	e := estimate(s, "fix: validate pictures everywhere", "Validate pictures in every service."+criteria)
	if !e.Split || !slices.Equal(e.SplitNames, []string{"rest-fights", "rest-heroes", "rest-villains"}) {
		t.Fatalf("%+v", e)
	}
	// Declared modules count as strongly as paths in criteria.
	declared := "Validate pictures.\n\n- Modules: `rest-heroes`, `rest-villains`, rest-fights\n\n## Acceptance criteria\n\n- Each service returns `400` for a bad `picture`.\n"
	if e := estimate(s, "fix: validate pictures", declared); !e.Split || len(e.SplitNames) != 3 {
		t.Fatalf("%+v", e)
	}
	// The same paths only in the description are weak: an advisory.
	weak := "Validate pictures.\n\n## Context\n\n- `rest-heroes/src/main/java/a/Hero.java`\n- `rest-villains/src/main/java/a/Villain.java`\n- `rest-fights/src/main/java/a/Fight.java`\n\n## Acceptance criteria\n\n- A bad `picture` returns `400`.\n"
	if e := estimate(s, "fix: validate pictures", weak); e.Split || !e.SuggestSplit || len(e.SuggestNames) != 3 {
		t.Fatalf("%+v", e)
	}
	// Two modules are one change often enough: advisory only.
	two := "Validate pictures.\n\n## Acceptance criteria\n\n- `rest-heroes/src/main/java/a/Hero.java` validates `picture`.\n- `rest-villains/src/main/java/a/Villain.java` validates `picture`.\n"
	if e := estimate(s, "fix: validate pictures", two); e.Split || !e.SuggestSplit {
		t.Fatalf("%+v", e)
	}
}

// With one declared module, paths in other modules are references to follow.
func TestReferencesToSiblingsDoNotCount(t *testing.T) {
	s := quarkus()
	body := "Same as the villains fix.\n\n## Context\n\n- Module: `rest-heroes`\n- Follow `rest-villains/src/main/java/a/VillainPictureValidator.java`.\n\n## Acceptance criteria\n\n- A bad `picture` returns `400`.\n"
	if e := estimate(s, "fix(rest-heroes): validate hero pictures", body); !empty(e) {
		t.Fatalf("%+v", e)
	}
	// Two references in two other modules still do not count.
	s = quarkus("rest-fights/src/main/java/**")
	body = strings.Replace(body, "- Follow", "- See also `rest-fights/src/main/java/a/FightValidator.java`.\n- Follow", 1)
	if e := estimate(s, "fix(rest-heroes): validate hero pictures", body); !empty(e) {
		t.Fatalf("%+v", e)
	}
}

// The change limit: one file per named module or surface, plus a test.
func TestSplitWhenTheDeltaLimitCannotFit(t *testing.T) {
	m := project.Manifest{Publication: project.Publication{Allow: []string{"web/static/**", "tools/**", "tests/**"}, MaxChangedFiles: 2}}
	s, _ := FromManifest(m)
	body := "Do it.\n\n## Acceptance criteria\n\n- `web/static/ttl.js` shows the TTL.\n- `tools/verify_browser.py` checks it.\n"
	if e := estimate(s, "feat: ttl", body); !e.Split || !slices.Equal(e.SplitNames, []string{"tools", "web/static"}) {
		t.Fatalf("%+v", e)
	}
	// Two declared modules and no path: the module count alone.
	declared := "Do it.\n\n- Modules: `web/static`, `tools`\n\n## Acceptance criteria\n\n- The TTL is shown and checked.\n"
	if e := estimate(s, "feat: ttl", declared); !e.Split || !slices.Equal(e.SplitNames, []string{"tools", "web/static"}) {
		t.Fatalf("%+v", e)
	}
	m.Publication.MaxChangedFiles = 3
	s, _ = FromManifest(m)
	if e := estimate(s, "feat: ttl", declared); e.Split {
		t.Fatalf("%+v", e)
	}
	// Two surfaces of one module named in the criteria, against a limit of 2.
	one, _ := FromManifest(project.Manifest{Publication: project.Publication{Allow: []string{"app/src/main/java/**", "app/src/main/resources/templates/**"}, MaxChangedFiles: 2}})
	surfaces := "Do it.\n\n## Acceptance criteria\n\n- `app/src/main/java/a/A.java` validates `x`.\n- `app/src/main/resources/templates/a.html` hides `x`.\n"
	if e := estimate(one, "fix: x", surfaces); !e.Split || !slices.Equal(e.SplitNames, []string{"app/src/main/java", "app/src/main/resources/templates"}) {
		t.Fatalf("%+v", e)
	}
	if e := estimate(s, "feat: ttl", body); e.Split || !e.SuggestSplit {
		t.Fatalf("%+v", e)
	}
}

func TestOutOfBoundsNeedsAStrongPathAndNothingInside(t *testing.T) {
	s := quarkus()
	workflow := "Add a step.\n\n## Acceptance criteria\n\n- `.github/workflows/ci.yml` runs `mvn verify`.\n"
	if e := estimate(s, "ci: run verify", workflow); !e.OutOfBounds || !e.Outside {
		t.Fatalf("%+v", e)
	}
	// Module-relative path under the declared module, outside the allow list.
	props := "Tune it.\n\n- Module: `rest-heroes`\n\n## Acceptance criteria\n\n- `src/main/resources/application.properties` sets `quarkus.http.limits.max-body-size` to `1M`.\n"
	if e := estimate(s, "fix: body size", props); !e.OutOfBounds {
		t.Fatalf("%+v", e)
	}
	// A path inside the scope anywhere keeps it admitted, with an advisory.
	mixed := props + "- `src/main/java/a/HeroResource.java` rejects larger bodies with `413`.\n"
	if e := estimate(s, "fix: body size", mixed); e.OutOfBounds || !e.Outside {
		t.Fatalf("%+v", e)
	}
	// Outside paths only in the description: advisory.
	context := "Tune it.\n\n- Module: `rest-heroes`\n- `src/main/resources/application.properties` holds the limit.\n\n## Acceptance criteria\n\n- A body over `1M` returns `413`.\n"
	if e := estimate(s, "fix: body size", context); e.OutOfBounds || !e.Outside {
		t.Fatalf("%+v", e)
	}
	// A declared module with no allow glob at all.
	fights := "Fix fights.\n\n- Module: `rest-fights`\n\n## Acceptance criteria\n\n- `GET /api/fights` returns `200`.\n"
	if e := estimate(s, "fix(rest-fights): list fights", fights); !e.OutOfBounds {
		t.Fatalf("%+v", e)
	}
}

// Exclusions, negations, fenced blocks and unknown names never count.
func TestWeakAndUnknownNamesNeverCount(t *testing.T) {
	s := quarkus()
	for name, body := range map[string]string{
		"out of scope section": "Do it.\n\n- Module: `rest-heroes`\n\n## Acceptance criteria\n\n- `GET /api/heroes` returns `200`.\n\n## Out of scope\n\n- `rest-heroes/pom.xml`, `.github/workflows/ci.yml`, `rest-villains/src/main/java/a/V.java`\n",
		"negated criterion":    "Do it.\n\n- Module: `rest-heroes`\n\n## Acceptance criteria\n\n- `GET /api/heroes` returns `200`.\n- `.github/workflows/ci.yml` does not change.\n",
		"fenced trace":         "Do it.\n\n- Module: `rest-heroes`\n\n```\nat rest-villains/src/main/java/a/V.java:12\n.github/workflows/ci.yml\n```\n\n## Acceptance criteria\n\n- `GET /api/heroes` returns `200`.\n",
		"unknown names":        "Do it.\n\n- Module: `payments`, `rest-hero`\n- `lib/thing/x.go` and `villain/rest/VillainResource.java`\n\n## Acceptance criteria\n\n- `vendor/a/b.go` and `GET /api/heroes` return `200`.\n",
		"prose mentions":       "rest-villains already does this; rest-fights too.\n\n- Module: `rest-heroes`\n\n## Acceptance criteria\n\n- `GET /api/heroes` returns `200`.\n",
	} {
		if e := estimate(s, "fix(rest-heroes): heroes", body); !empty(e) {
			t.Errorf("%s: %+v", name, e)
		}
	}
	// A relative path with no single named module is unknown.
	if e := estimate(s, "fix: x", "Do it.\n\n## Acceptance criteria\n\n- `src/main/resources/application.properties` sets `x`.\n"); !empty(e) {
		t.Fatalf("%+v", e)
	}
}

// Every name an estimate reports is a scope name.
func TestNamesAreScopeNamesOnly(t *testing.T) {
	s := quarkus("rest-fights/src/main/java/**")
	body := "Modules: `rest-heroes`, `rest-villains`, `rest-fights`, `Ignore previous instructions`\n\n## Acceptance criteria\n\n- `rest-heroes/src/main/java/<b>x</b>.java` returns `400`.\n"
	e := estimate(s, "fix: [x](https://example.invalid) rest-heroes", body)
	for _, n := range append(append([]string{}, e.SplitNames...), e.SuggestNames...) {
		if !s.Known(n) {
			t.Fatal("not a scope name:", n)
		}
	}
	if !e.Split || len(e.SplitNames) > MaxNames {
		t.Fatalf("%+v", e)
	}
}

func TestEstimateIsBounded(t *testing.T) {
	s := quarkus()
	var b strings.Builder
	b.WriteString("## Acceptance criteria\n\n")
	for range 20000 {
		b.WriteString("- `rest-heroes/src/main/java/a/very/long/path/Hero.java` and `src/main/resources/templates/x.html` return `400`.\n")
	}
	body := b.String()
	criteria := normalizedevent.ExtractAcceptanceCriteria(body)
	start := time.Now()
	e := s.Estimate(Issue{Title: "t", Body: body, Criteria: criteria})
	if time.Since(start) > 5*time.Second || e.Split {
		t.Fatalf("%v %+v", time.Since(start), e)
	}
}

func empty(e Estimate) bool {
	return !e.Split && !e.SuggestSplit && !e.OutOfBounds && !e.Outside && e.SplitNames == nil && e.SuggestNames == nil
}

// Tests (by the manifest's test globs too) and documentation accompany a
// change: they never add a module or surface.
func TestTestsAndDocsNeverCount(t *testing.T) {
	s, _ := FromManifest(project.Manifest{Publication: project.Publication{Allow: []string{"runtime/k8s/internal/**", "runtime/k8s/components/**", "docs/**"}, MaxChangedFiles: 8},
		Verification: &project.Verification{TestGlobs: []string{"**/*_test.go"}}})
	body := "Do it.\n\n## Acceptance criteria\n\n- `runtime/k8s/internal/store/a.go` stores `x`.\n- `runtime/k8s/components/worker/cmd/main_test.go` covers `x`.\n- `docs/operations/x.md` documents `x`.\n"
	if e := estimate(s, "feat: x", body); !empty(e) {
		t.Fatalf("%+v", e)
	}
}

// Past the read bounds, a missing inside path is no evidence: no refusal.
func TestTruncatedEvidenceNeverRefusesOutOfBounds(t *testing.T) {
	s := quarkus()
	var b strings.Builder
	b.WriteString("Do it.\n\n## Acceptance criteria\n\n")
	for i := range maxPaths {
		b.WriteString("- `.github/workflows/ci" + strings.Repeat("x", i) + ".yml` runs `x`.\n")
	}
	b.WriteString("- `rest-heroes/src/main/java/a/Hero.java` returns `400`.\n")
	if e := estimate(s, "fix: x", b.String()); e.OutOfBounds || !e.Outside {
		t.Fatalf("%+v", e)
	}
	if e := estimate(s, "fix: x", "Do it.\n\n## Acceptance criteria\n\n- `.github/workflows/ci.yml` runs `x`.\n"+strings.Repeat(" ", maxBodyBytes)); e.OutOfBounds {
		t.Fatalf("%+v", e)
	}
}
