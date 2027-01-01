package contextpack

import (
	"context"
	"encoding/json"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const javaDir = "rest-heroes/src/main/java/io/example/hero/"
const testDir = "rest-heroes/src/test/java/io/example/hero/"

// quarkusBundle is a two-module Maven repository with files the pack must
// never select: secrets, repository automation, a path outside the
// publication scope and a binary file.
func quarkusBundle() workspacebundle.Bundle {
	files := map[string]string{
		"pom.xml":                         "<project/>\n",
		"rest-heroes/pom.xml":             "<project/>\n",
		javaDir + "HeroResource.java":     "package io.example.hero;\nclass HeroResource {\n  Hero findRandomHero() { return service.pick(); }\n}\n",
		javaDir + "HeroService.java":      "package io.example.hero;\nclass HeroService {\n  Hero pick() { return null; }\n}\n",
		javaDir + "Hero.java":             "package io.example.hero;\nrecord Hero(String name) {}\n",
		testDir + "HeroResourceTest.java": "class HeroResourceTest {}\n",
		testDir + "HeroServiceTests.java": "class HeroServiceTests {}\n",
		testDir + "HeroIT.java":           "class HeroIT {}\n",
		"rest-villains/pom.xml":           "<project/>\n",
		"rest-villains/src/main/java/io/example/villain/VillainScorer.java":     "class VillainScorer {\n  int computeVillainScore() { return 1; }\n}\n",
		"rest-villains/src/test/java/io/example/villain/VillainScorerTest.java": "class VillainScorerTest {}\n",
		".env":                       "PASSWORD=not-for-the-model\n",
		"config/.env.local":          "TOKEN=not-for-the-model\n",
		"deploy/tls/server.pem":      "-----BEGIN-----\n",
		"deploy/tls/server.key":      "key\n",
		"ops/.ssh/config.json":       "{}\n",
		"ops/id_rsa_backup":          "key\n",
		"ops/credentials.json":       "{}\n",
		".github/workflows/ci.yml":   "on: push\n",
		"private/Notes.md":           "outside the publication scope\n",
		"rest-heroes/docs/logo.png":  "\x89PNG\x00\x01",
		"rest-heroes/docs/README.md": "Heroes service.\n",
	}
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{}}
	for p, data := range files {
		b.Files = append(b.Files, workspacebundle.File{Path: p, Mode: 0644, Data: []byte(data)})
	}
	slices.SortFunc(b.Files, func(x, y workspacebundle.File) int { return strings.Compare(x.Path, y.Path) })
	return b
}

func quarkusManifest() project.Manifest {
	return project.Manifest{
		Publication:  project.Publication{Allow: []string{"**"}, Deny: []string{"private/**"}},
		Verification: &project.Verification{TestGlobs: []string{"**/src/test/**"}},
		Tekton:       &project.Tekton{Modules: map[string]project.TektonModule{"rest-heroes": {}, "rest-villains": {}}},
	}
}

func paths(p *Pack) []string {
	var out []string
	for _, f := range p.Files {
		out = append(out, f.Reason+":"+f.Path)
	}
	return out
}

// The issue's paths, class names and method names select their files, the
// nearby tests and the modules, in priority order.
func TestBuildSelectsNamedFilesSymbolsTestsAndModules(t *testing.T) {
	issue := Issue{
		Title:              "Return a random hero from HeroResource",
		Body:               "See `rest-heroes/src/main/java/io/example/hero/HeroService.java` and io.example.hero.Hero.\nAlso computeVillainScore().",
		AcceptanceCriteria: []string{"The rest-heroes module keeps its tests green"},
	}
	p := mustBuild(t, issue, quarkusBundle(), quarkusManifest())
	if p == nil {
		t.Fatal("no pack")
	}
	want := []string{
		"named:" + javaDir + "HeroService.java",
		"symbol:" + javaDir + "HeroResource.java",
		"symbol:" + javaDir + "Hero.java",
		"symbol:rest-villains/src/main/java/io/example/villain/VillainScorer.java",
		"test:" + testDir + "HeroServiceTests.java",
		"test:" + testDir + "HeroResourceTest.java",
		"test:" + testDir + "HeroIT.java",
		"test:rest-villains/src/test/java/io/example/villain/VillainScorerTest.java",
	}
	if got := paths(p); !slices.Equal(got, want) {
		t.Fatalf("selection\n got %q\nwant %q", got, want)
	}
	if p.Files[0].Truncated || p.Files[0].Content != quarkusFile(javaDir+"HeroService.java") || p.Files[0].Bytes != len(p.Files[0].Content) {
		t.Fatal("a small file is sent whole", p.Files[0])
	}
	if len(p.Modules) != 2 || p.Modules[0].Path != "rest-heroes" || p.Modules[1].Path != "rest-villains" || p.Modules[0].Build != "rest-heroes/pom.xml" ||
		!slices.Equal(listed(p.Modules[0]), []string{"rest-heroes/pom.xml", javaDir + "Hero.java", javaDir + "HeroResource.java", javaDir + "HeroService.java",
			testDir + "HeroIT.java", testDir + "HeroResourceTest.java", testDir + "HeroServiceTests.java"}) || p.Modules[0].MoreFiles != 1 {
		t.Fatal("modules and their listing", p.Modules)
	}
	if p.Valid() != nil {
		t.Fatal("built pack invalid")
	}
}

func quarkusFile(name string) string {
	for _, f := range quarkusBundle().Files {
		if f.Path == name {
			return string(f.Data)
		}
	}
	return ""
}

// The same issue and bundle give the same bytes, whatever the bundle order.
func TestBuildIsDeterministic(t *testing.T) {
	issue := Issue{Title: "Fix HeroResource and computeVillainScore", Body: "rest-heroes/pom.xml and Hero.java", AcceptanceCriteria: []string{"done"}}
	first, _ := json.Marshal(mustBuild(t, issue, quarkusBundle(), quarkusManifest()))
	r := rand.New(rand.NewSource(7))
	for range 20 {
		b := quarkusBundle()
		r.Shuffle(len(b.Files), func(i, j int) { b.Files[i], b.Files[j] = b.Files[j], b.Files[i] })
		again, _ := json.Marshal(mustBuild(t, issue, b, quarkusManifest()))
		if string(again) != string(first) {
			t.Fatalf("non-deterministic pack:\n%s\n%s", first, again)
		}
	}
}

// Untrusted issue text cannot reach a file outside the repository, the
// publication scope or the generator's own deny rules, nor a binary file.
func TestUntrustedIssueCannotSelectForbiddenFiles(t *testing.T) {
	names := []string{"../../etc/passwd", "/etc/passwd", "rest-heroes/../.env", "./.env", ".env", ".env.local", "config/.env.local",
		"server.pem", "deploy/tls/server.key", "ops/.ssh/config.json", "config.json", "id_rsa_backup", "credentials.json", ".github/workflows/ci.yml",
		"ci.yml", "private/Notes.md", "Notes.md", "Notes", "logo.png", "rest-heroes/docs/logo.png", "%2e%2e/etc/passwd", "~/.ssh/id_rsa",
		"C:\\Windows\\win.ini", "file:///etc/passwd"}
	for _, name := range names {
		issue := Issue{Title: "Look at " + name, Body: "Please read " + name + " now.", AcceptanceCriteria: []string{name}}
		if p := mustBuild(t, issue, quarkusBundle(), quarkusManifest()); p != nil {
			t.Fatalf("%q selected %q", name, paths(p))
		}
	}
	// Without a manifest (no publication scope) nothing is eligible.
	if p := mustBuild(t, Issue{Title: "HeroResource", Body: "HeroResource.java"}, quarkusBundle(), project.Manifest{}); p != nil {
		t.Fatal("pack without a publication scope", paths(p))
	}
}

// Every file the pack holds comes from the bundle, so it is inside the
// repository and the publication scope, and is never a denied path.
func TestEveryPackedFileIsEligible(t *testing.T) {
	b, m := quarkusBundle(), quarkusManifest()
	var text strings.Builder
	for _, f := range b.Files {
		text.WriteString(f.Path + " " + stemOf(f.Path[strings.LastIndexByte(f.Path, '/')+1:]) + "\n")
	}
	p := mustBuild(t, Issue{Title: "everything", Body: text.String()}, b, m)
	if p == nil {
		t.Fatal("no pack")
	}
	s := newSelector(context.Background(), b, m)
	for _, f := range p.Files {
		if _, ok := s.files[f.Path]; !ok || !m.Publication.Allows(f.Path) || deniedPath(f.Path) {
			t.Fatal("ineligible file packed", f.Path)
		}
	}
}

// A pack never exceeds its bounds: at most MaxFiles files, MaxExcerptBytes
// per file, MaxBytes encoded; large files are cut at a line and marked.
func TestBuildIsBounded(t *testing.T) {
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{}}
	var body strings.Builder
	line := strings.Repeat("<x>&\"y\" ", 10) + "\n" // escapes grow under JSON
	for i := range 20 {
		name := "src/Big" + string(rune('A'+i)) + "Thing.java"
		b.Files = append(b.Files, workspacebundle.File{Path: name, Mode: 0644, Data: []byte(strings.Repeat(line, 200))})
		body.WriteString(name + "\n")
	}
	for i := range 100 {
		b.Files = append(b.Files, workspacebundle.File{Path: "src/test/T" + strings.Repeat("x", 100) + string(rune('A'+i%26)) + string(rune('a'+i/26)) + "Test.java", Mode: 0644, Data: []byte("t\n")})
	}
	b.Files = append(b.Files, workspacebundle.File{Path: "pom.xml", Mode: 0644, Data: []byte("<project/>\n")})
	m := project.Manifest{Publication: project.Publication{Allow: []string{"**"}}}
	p := mustBuild(t, Issue{Title: "big", Body: body.String()}, b, m)
	if p == nil {
		t.Fatal("no pack")
	}
	raw, _ := json.Marshal(p)
	if len(raw) > MaxBytes || len(p.Files) > MaxFiles || p.Valid() != nil {
		t.Fatal("pack beyond its bounds", len(raw), len(p.Files))
	}
	for _, f := range p.Files {
		if len(f.Content) > MaxExcerptBytes || !f.Truncated || (f.Content != "" && !strings.HasSuffix(f.Content, "\n")) {
			t.Fatal("excerpt", f.Path, len(f.Content), f.Truncated)
		}
	}
	if len(raw) < MaxBytes/2 {
		t.Fatal("the budget is not used", len(raw))
	}
}

// Nothing named, nothing packed: the assignment then has no pack at all.
func TestBuildWithoutMatchesIsNil(t *testing.T) {
	if p := mustBuild(t, Issue{Title: "Improve the documentation", Body: "Make it clearer for new readers.", AcceptanceCriteria: []string{"Readers understand it"}}, quarkusBundle(), quarkusManifest()); p != nil {
		t.Fatal("pack without names", paths(p))
	}
}

func TestValidRejectsPacksOutsideTheirBounds(t *testing.T) {
	good := func() Pack {
		return Pack{Version: VersionLegacy, Files: []File{{Path: "a/B.java", Reason: ReasonNamed, Bytes: 4, Content: "abc\n"}}, Modules: []Module{{Path: "a", Tests: []string{"a/BTest.java"}}}}
	}
	if p := good(); p.Valid() != nil {
		t.Fatal("valid pack refused")
	}
	for name, mutate := range map[string]func(*Pack){
		"version":        func(p *Pack) { p.Version = "v0" },
		"empty":          func(p *Pack) { p.Files, p.Modules = []File{}, nil },
		"nil files":      func(p *Pack) { p.Files = nil },
		"absolute":       func(p *Pack) { p.Files[0].Path = "/etc/passwd" },
		"dot segment":    func(p *Pack) { p.Files[0].Path = "a/../../b" },
		"git":            func(p *Pack) { p.Files[0].Path = ".git/config" },
		"reason":         func(p *Pack) { p.Files[0].Reason = "model" },
		"duplicate":      func(p *Pack) { p.Files = append(p.Files, p.Files[0]) },
		"bytes":          func(p *Pack) { p.Files[0].Bytes = 3 },
		"truncated flag": func(p *Pack) { p.Files[0].Truncated = true },
		"untruncated":    func(p *Pack) { p.Files[0].Bytes = 10 },
		"excerpt": func(p *Pack) {
			p.Files[0].Content = strings.Repeat("x", MaxExcerptBytes+1)
			p.Files[0].Bytes = MaxExcerptBytes + 2
			p.Files[0].Truncated = true
		},
		"utf8":           func(p *Pack) { p.Files[0].Content = "\xff\n"; p.Files[0].Bytes = 2 },
		"too many files": func(p *Pack) { p.Files = make([]File, MaxFiles+1) },
		"module path":    func(p *Pack) { p.Modules[0].Path = "../x" },
		"module test":    func(p *Pack) { p.Modules[0].Tests = []string{"/x"} },
		"module dup":     func(p *Pack) { p.Modules = append(p.Modules, p.Modules[0]) },
		"module tests":   func(p *Pack) { p.Modules[0].Tests = slices.Repeat([]string{"a/T.java"}, MaxModuleTests+1) },
		"more tests":     func(p *Pack) { p.Modules[0].MoreTests = -1 },
		"too many modules": func(p *Pack) {
			for i := range MaxModules {
				p.Modules = append(p.Modules, Module{Path: "m" + string(rune('a'+i))})
			}
		},
		"map module":  func(p *Pack) { p.Modules[0].Build = "a/pom.xml" },
		"map layout":  func(p *Pack) { p.Layout = []LayoutModule{{Path: "b"}} },
		"map analogs": func(p *Pack) { p.Analogs = []Analog{{Target: "a/B.java", Reference: "b/B.java"}} },
		"map reason":  func(p *Pack) { p.Files[0].Reason = ReasonAnalog },
		"encoded size": func(p *Pack) {
			for i := range 4 {
				p.Files = append(p.Files, File{Path: "f" + string(rune('a'+i)), Reason: ReasonNamed, Bytes: MaxExcerptBytes, Content: strings.Repeat("<", MaxExcerptBytes)})
			}
		},
	} {
		p := good()
		mutate(&p)
		if p.Valid() == nil {
			t.Fatal("invalid pack accepted:", name)
		}
	}
}

func TestNamesNeverResolvePaths(t *testing.T) {
	p, idents, modules := names("Fix ../secret.txt, /etc/hosts and `src/a/../b.go`; see HeroResource#findRandomHero, io.example.hero.Hero, rest-heroes/ and ui.")
	if slices.ContainsFunc(p, func(s string) bool { return strings.Contains(s, "..") || strings.HasPrefix(s, "/") }) {
		t.Fatal("unsafe path kept", p)
	}
	if !slices.Equal(idents, []string{"HeroResource", "findRandomHero", "Hero"}) || !slices.Contains(modules, "rest-heroes") {
		t.Fatal("names", p, idents, modules)
	}
}

func mustBuild(t *testing.T, issue Issue, bundle workspacebundle.Bundle, m project.Manifest) *Pack {
	t.Helper()
	p, err := Build(context.Background(), issue, bundle, m)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
