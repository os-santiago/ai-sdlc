package contextpack

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

var update = flag.Bool("update", false, "rewrite the golden module map")

const (
	heroDir    = "rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/"
	heroTest   = "rest-heroes/src/test/java/io/quarkus/sample/superheroes/hero/"
	villainDir = "rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/"
	villainTst = "rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/"
)

// superHeroesBundle is a multi-module Maven repository shaped like
// quarkus-super-heroes: rest-villains already validates its picture URLs
// (Villain.java, VillainPictureValidationTests.java), rest-heroes does not.
// It also holds files the map must never name: secrets in a module, a path
// outside the publication scope, a binary file and repository automation.
func superHeroesBundle() workspacebundle.Bundle {
	return bundleOf(map[string]string{
		"pom.xml":                            "<project><modules><module>rest-heroes</module></modules></project>\n",
		"README.md":                          "Superheroes.\n",
		".github/ci":                         "on: push\n",
		"docs/pom.xml":                       "<project/>\n",
		"rest-heroes/pom.xml":                "<project/>\n",
		"rest-heroes/README.md":              "Heroes.\n",
		"rest-heroes/.env":                   "PASSWORD=not-for-the-model\n",
		"rest-heroes/deploy/k8s/heroes.yml":  "kind: Deployment\n",
		heroDir + "Hero.java":                "package io.quarkus.sample.superheroes.hero;\n\npublic class Hero {\n  private String name;\n  private String picture;\n}\n",
		heroDir + "rest/HeroResource.java":   "package io.quarkus.sample.superheroes.hero.rest;\n\nclass HeroResource {\n  Response createHero(@Valid Hero hero) { return null; }\n}\n",
		heroDir + "service/HeroService.java": "package io.quarkus.sample.superheroes.hero.service;\n\nclass HeroService {}\n",
		heroDir + "mapping/HeroMapper.java":  "package io.quarkus.sample.superheroes.hero.mapping;\n\ninterface HeroMapper {}\n",
		"rest-heroes/src/main/resources/application.properties":       "quarkus.http.port=8083\n",
		"rest-heroes/src/main/resources/openapi/openapi.yml":          "openapi: 3.0.3\n",
		"rest-heroes/src/main/resources/META-INF/resources/css/a.css": "body {}\n",
		"rest-heroes/src/main/resources/META-INF/resources/logo.png":  "\x89PNG\x00\x01",
		"rest-heroes/src/main/resources/secret/server.key":            "key\n",
		"rest-heroes/src/main/resources/private/notes.txt":            "outside the publication scope\n",
		heroTest + "HeroTests.java":                                   "class HeroTests {}\n",
		heroTest + "rest/HeroResourceTests.java":                      "class HeroResourceTests {\n  void shouldCreateHero() {}\n}\n",
		"rest-villains/pom.xml":                                       "<project/>\n",
		villainDir + "Villain.java": "package io.quarkus.sample.superheroes.villain;\n\npublic class Villain {\n  private String name;\n" +
			"  @Size(max = 2048)\n  @Pattern(regexp = \"^https?://.+\", message = \"picture must be an absolute http or https URL\")\n  private String picture;\n}\n",
		villainDir + "rest/VillainResource.java":                  "package io.quarkus.sample.superheroes.villain.rest;\n\nclass VillainResource {\n  Response createVillain(@Valid Villain villain) { return null; }\n}\n",
		villainDir + "service/VillainService.java":                "package io.quarkus.sample.superheroes.villain.service;\n\nclass VillainService {}\n",
		villainDir + "mapping/VillainMapper.java":                 "package io.quarkus.sample.superheroes.villain.mapping;\n\ninterface VillainMapper {}\n",
		"rest-villains/src/main/resources/application.properties": "quarkus.http.port=8084\n",
		"rest-villains/src/main/resources/openapi/openapi.yml":    "openapi: 3.0.3\npicture:\n  pattern: ^https?://\n",
		"rest-villains/credentials.json":                          "{}\n",
		// An eligible reference file whose renamed counterpart is binary.
		"rest-villains/src/main/resources/villain-extra.txt": "notes\n",
		"rest-heroes/src/main/resources/hero-extra.txt":      "\x00binary\n",
		"rest-villains/.env":                                 "PASSWORD=not-for-the-model\n",
		villainTst + "VillainTests.java":                     "class VillainTests {}\n",
		villainTst + "rest/VillainResourceTests.java":        "class VillainResourceTests {\n  void shouldCreateVillain() {}\n}\n",
		villainTst + "rest/VillainPictureValidationTests.java": "class VillainPictureValidationTests {\n  void rejectsJavascriptPicture() {}\n" +
			"  void rejectsDataPicture() {}\n  void rejectsSchemeRelativePicture() {}\n  void acceptsHttpsPicture() {}\n}\n",
		"ops/pom.xml":         "<project/>\n",
		"ops/deploy.sh":       "#!/bin/sh\n",
		"rest-fights/pom.xml": "<project/>\n",
		"rest-fights/src/main/java/io/quarkus/fight/Fight.java": "class Fight {}\n",
		"ui-super-heroes/pom.xml":                               "<project/>\n",
		"ui-super-heroes/src/main/webui/package.json":           "{}\n",
	})
}

func superHeroesManifest() project.Manifest {
	return project.Manifest{
		// ops is a manifest module wholly outside the publication scope.
		Publication:  project.Publication{Allow: []string{"**"}, Deny: []string{"**/private/**", "ops/**"}},
		Verification: &project.Verification{TestGlobs: []string{"**/src/test/**"}},
		Tekton:       &project.Tekton{Modules: map[string]project.TektonModule{"rest-heroes": {}, "rest-villains": {}, "ops": {}}},
	}
}

// picturesIssue is quarkus-super-heroes#87 in short: it names the target
// module and the sibling whose approach to follow, and no file.
var picturesIssue = Issue{
	Title: "fix(security): validate hero picture URLs in the rest-heroes API (CWE-79)",
	Body: "The rest-heroes API stores any string as a hero's `picture`. rest-villains already rejects these.\n\n" +
		"## Context\n- Module: `rest-heroes`\n- Follow the same approach as the rest-villains fix.",
	AcceptanceCriteria: []string{"A `picture` that is not an absolute `http` or `https` URL returns 400.", "A `picture` longer than 2048 characters returns 400.",
		"Tests cover a valid https picture, javascript:, data: and a null picture."},
}

// listed is a module listing's file paths, in listing order.
func listed(m Module) []string {
	var out []string
	for _, d := range m.Dirs {
		for _, e := range d.Files {
			if d.Path == "." {
				out = append(out, e.Name)
			} else {
				out = append(out, d.Path+"/"+e.Name)
			}
		}
	}
	return out
}

// The module map of a sibling-module issue: the target module first, both
// modules' build files, roots and source listings, the namesake and analog
// files each after its target counterpart, and the other modules. The golden
// file pins the bytes the generator receives.
func TestModuleMapGoldenForSiblingMavenModules(t *testing.T) {
	p := mustBuild(t, picturesIssue, superHeroesBundle(), superHeroesManifest())
	if p == nil || p.Valid() != nil {
		t.Fatal("no valid pack")
	}
	want := []string{
		"counterpart:" + heroDir + "Hero.java",
		"analog:" + villainDir + "Villain.java",
		"analog:" + villainTst + "rest/VillainPictureValidationTests.java",
		"counterpart:" + heroDir + "rest/HeroResource.java",
		"analog:" + villainDir + "rest/VillainResource.java",
		"test:" + heroTest + "HeroTests.java",
		"test:" + villainTst + "VillainTests.java",
		"test:" + heroTest + "rest/HeroResourceTests.java",
	}
	if got := paths(p); !slices.Equal(got, want) {
		t.Fatalf("selection\n got %q\nwant %q", got, want)
	}
	if len(p.Modules) != 2 || p.Modules[0].Path != "rest-heroes" || p.Modules[1].Path != "rest-villains" {
		t.Fatal("target module first", p.Modules)
	}
	heroes := p.Modules[0]
	if heroes.Build != "rest-heroes/pom.xml" || !slices.Equal(heroes.Roots, []string{"rest-heroes/src/main/java", "rest-heroes/src/main/resources", "rest-heroes/src/test/java"}) {
		t.Fatal("build file and roots", heroes)
	}
	// Sources first, then near-root files; the deploy manifest and the deep
	// stylesheet are counted, the secret, the out-of-scope and the binary
	// files are neither listed nor counted.
	if got := listed(heroes); !slices.Equal(got, []string{"rest-heroes/README.md", "rest-heroes/pom.xml",
		heroDir + "Hero.java", heroDir + "mapping/HeroMapper.java", heroDir + "rest/HeroResource.java", heroDir + "service/HeroService.java",
		"rest-heroes/src/main/resources/application.properties", "rest-heroes/src/main/resources/openapi/openapi.yml",
		heroTest + "HeroTests.java", heroTest + "rest/HeroResourceTests.java"}) || heroes.MoreFiles != 2 {
		t.Fatalf("listing %q more %d", got, heroes.MoreFiles)
	}
	if len(p.Analogs) == 0 || p.Analogs[0] != (Analog{Target: heroDir + "Hero.java", Reference: villainDir + "Villain.java"}) {
		t.Fatal("analog pairs start with the selected pairs", p.Analogs)
	}
	var layout []string
	for _, l := range p.Layout {
		layout = append(layout, l.Path+":"+l.Build)
	}
	if !slices.Equal(layout, []string{".:pom.xml", "docs:docs/pom.xml", "rest-fights:rest-fights/pom.xml", "ui-super-heroes:ui-super-heroes/pom.xml",
		"ui-super-heroes/src/main/webui:ui-super-heroes/src/main/webui/package.json"}) {
		t.Fatalf("layout %q", layout)
	}

	got, _ := json.MarshalIndent(p, "", "  ")
	golden := "testdata/module-map-super-heroes.golden.json"
	if *update {
		if err := os.WriteFile(golden, append(got, '\n'), 0644); err != nil {
			t.Fatal(err)
		}
	}
	wantRaw, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if string(got)+"\n" != string(wantRaw) {
		t.Fatalf("module map differs from %s (go test -run %s -update):\n%s", golden, t.Name(), got)
	}
}

// The target is the first module the issue names: naming rest-villains first
// reverses the roles, and the pairs still match by renaming the module word
// in either direction.
func TestSiblingRolesFollowTheIssue(t *testing.T) {
	issue := Issue{Title: "Validate villain picture URLs in rest-villains", Body: "Same approach as rest-heroes."}
	p := mustBuild(t, issue, superHeroesBundle(), superHeroesManifest())
	if p == nil || p.Modules[0].Path != "rest-villains" || len(p.Files) < 2 ||
		paths(p)[0] != "counterpart:"+villainDir+"Villain.java" || paths(p)[1] != "analog:"+heroDir+"Hero.java" {
		t.Fatalf("roles %q", paths(p))
	}
	if p.Analogs[0] != (Analog{Target: villainDir + "Villain.java", Reference: heroDir + "Hero.java"}) {
		t.Fatal("analog direction", p.Analogs[0])
	}
}

// A file the issue names in one sibling brings its counterpart in the other.
func TestNamedFileBringsItsCounterpart(t *testing.T) {
	issue := Issue{Title: "HeroResource should reject invalid input like rest-villains", Body: "In rest-heroes."}
	p := mustBuild(t, issue, superHeroesBundle(), superHeroesManifest())
	if got := paths(p); len(got) < 2 || got[0] != "symbol:"+heroDir+"rest/HeroResource.java" || got[1] != "counterpart:"+villainDir+"rest/VillainResource.java" {
		t.Fatalf("counterpart %q", got)
	}
}

// Modules that are not siblings (different parents, word counts, or more
// than one differing word) give a map without analogs.
func TestNoAnalogsWithoutSiblings(t *testing.T) {
	issue := Issue{Title: "Show hero pictures in ui-super-heroes", Body: "Like rest-heroes does."}
	p := mustBuild(t, issue, superHeroesBundle(), superHeroesManifest())
	if p == nil || len(p.Analogs) != 0 || slices.ContainsFunc(p.Files, func(f File) bool { return f.Reason == ReasonAnalog || f.Reason == ReasonCounterpart }) {
		t.Fatal("analogs without siblings", paths(p), p.Analogs)
	}
	for _, c := range []struct{ a, b, from, to string }{
		{"rest-hero2", "rest-villain", "", ""},
		{"rest-villains", "rest-heroes", "villains", "heroes"},
		{"svc/rest_fights", "svc/rest_heroes", "fights", "heroes"},
		{"rest-heroes", "ui-super-heroes", "", ""},
		{"a/rest-heroes", "b/rest-villains", "", ""},
		{"rest-heroes", "grpc-villains", "", ""},
		{"rest-heroes", "rest-heroes", "", ""},
		{"rest-v2", "rest-v3", "", ""},
		{"Rest-Heroes", "Rest-Villains", "", ""},
		{".", "rest-heroes", "", ""},
		{"rest-ab", "rest-cd", "", ""},
	} {
		from, to, ok := renamedWord(c.a, c.b)
		if from != c.from || to != c.to || ok != (c.from != "") {
			t.Fatalf("renamedWord(%q, %q) = %q %q %v", c.a, c.b, from, to, ok)
		}
	}
	for word, want := range map[string]string{"heroes": "hero", "villains": "villain", "stories": "story", "boxes": "box", "class": "class", "fight": "fight", "bus": "bus"} {
		if got := singular(word); got != want {
			t.Fatalf("singular(%q) = %q", word, got)
		}
	}
	if got := words("HTTPServer heroPictureURL snake_case_name x1 Heroes"); !slices.Equal(got, []string{"http", "server", "hero", "picture", "snake", "case", "name"}) {
		t.Fatalf("words %q", got)
	}
}

// Untrusted issue text cannot name its way out of the repository or into a
// file the generator may not read: dot segments and absolute names are not
// modules, and every path the map names is an eligible file or a directory
// of one. Sizes are only given for eligible files.
func TestModuleMapPathSafety(t *testing.T) {
	b, m := superHeroesBundle(), superHeroesManifest()
	// A real module's name inside a hostile path ("../rest-villains") is
	// still that module; the other names below name none.
	for _, name := range []string{"../../etc", "rest-heroes/../../etc", "/etc/passwd", "..", "./../..", "rest-heroes/..", "%2e%2e/x", "~/.ssh",
		".github", "rest-heroes/.env", "rest-heroes/src/main/resources/secret", "rest-heroes/src/main/resources/private", "C:\\Windows", "file:///etc"} {
		issue := Issue{Title: "Fix rest-heroes", Body: "Like " + name + " does.", AcceptanceCriteria: []string{name}}
		p := mustBuild(t, issue, b, m)
		if p == nil || len(p.Modules) != 1 || p.Modules[0].Path != "rest-heroes" || len(p.Analogs) != 0 {
			t.Fatalf("%q reached another module: %+v", name, p)
		}
	}
	s := newSelector(context.Background(), b, m)
	everyName := mustBuild(t, Issue{Title: "rest-heroes rest-villains rest-fights docs ui-super-heroes picture", Body: strings.Join(bundlePaths(b), "\n")}, b, m)
	if everyName == nil {
		t.Fatal("no pack")
	}
	for _, file := range mentioned(everyName) {
		if _, ok := s.files[file]; !ok {
			t.Fatal("the map names an ineligible file", file)
		}
	}
	for _, dir := range mentionedDirs(everyName) {
		if !slices.ContainsFunc(s.paths, func(p string) bool { return dir == "." || strings.HasPrefix(p, dir+"/") }) {
			t.Fatal("the map names a directory without eligible files", dir)
		}
	}
	raw, _ := json.Marshal(everyName)
	for _, secret := range []string{".env", "server.key", "credentials", "private/notes", "notes.txt", "logo.png", ".github", `"ops`, "deploy.sh"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the map mentions %q: %s", secret, raw)
		}
	}
	// A build file outside the publication scope is not named; a directory
	// whose only build file is out of scope is not in the layout.
	m.Publication.Deny = append(m.Publication.Deny, "rest-fights/pom.xml", "rest-heroes/pom.xml")
	p := mustBuild(t, picturesIssue, b, m)
	if p.Modules[0].Build != "" || slices.ContainsFunc(p.Layout, func(l LayoutModule) bool { return l.Path == "rest-fights" }) {
		t.Fatal("out-of-scope build file named", p.Modules[0], p.Layout)
	}
}

func bundlePaths(b workspacebundle.Bundle) []string {
	var out []string
	for _, f := range b.Files {
		out = append(out, f.Path)
	}
	return out
}

// mentioned is every file path a pack names.
func mentioned(p *Pack) []string {
	var out []string
	for _, f := range p.Files {
		out = append(out, f.Path)
	}
	for _, m := range p.Modules {
		out = append(out, listed(m)...)
		if m.Build != "" {
			out = append(out, m.Build)
		}
	}
	for _, a := range p.Analogs {
		out = append(out, a.Target, a.Reference)
	}
	for _, l := range p.Layout {
		if l.Build != "" {
			out = append(out, l.Build)
		}
	}
	return out
}

// mentionedDirs is every directory a pack names.
func mentionedDirs(p *Pack) []string {
	var out []string
	for _, m := range p.Modules {
		out = append(out, m.Path)
		out = append(out, m.Roots...)
		for _, d := range m.Dirs {
			out = append(out, d.Path)
		}
	}
	for _, l := range p.Layout {
		out = append(out, l.Path)
	}
	return out
}

// The same issue and bundle give the same map, whatever the bundle order.
func TestModuleMapIsDeterministic(t *testing.T) {
	first, _ := json.Marshal(mustBuild(t, picturesIssue, superHeroesBundle(), superHeroesManifest()))
	r := rand.New(rand.NewSource(11))
	for range 30 {
		b := superHeroesBundle()
		r.Shuffle(len(b.Files), func(i, j int) { b.Files[i], b.Files[j] = b.Files[j], b.Files[i] })
		again, _ := json.Marshal(mustBuild(t, picturesIssue, b, superHeroesManifest()))
		if string(again) != string(first) {
			t.Fatalf("non-deterministic map:\n%s\n%s", first, again)
		}
	}
}

// At its bounds the map stays within MaxBytes and its counts: large sibling
// modules with deep packages and long names, many other modules, and big
// files. Every eligible module file is either listed or counted, and the
// files keep at least MaxBytes less mapReserveBytes.
func TestModuleMapIsBounded(t *testing.T) {
	files := map[string]string{}
	big := strings.Repeat("<picture>&\"widget\" ", 40) + "\n"
	for _, module := range []string{"svc-alphas", "svc-betas"} {
		word := strings.TrimSuffix(strings.TrimPrefix(module, "svc-"), "s")
		files[module+"/pom.xml"] = "<project/>\n"
		for i := range 400 {
			dir := fmt.Sprintf("%s/src/main/java/org/example/%s/package%03d", module, word, i%90)
			files[fmt.Sprintf("%s/%s%sPictureWidget%03d.java", dir, strings.ToUpper(word[:1]), word[1:]+strings.Repeat("Long", 8), i)] = strings.Repeat(big, 30)
			files[fmt.Sprintf("%s/src/test/java/org/example/%s/package%03d/Test%03d.java", module, word, i%90, i)] = "class T {}\n"
		}
		files[module+"/src/main/java/org/example/"+word+"/"+strings.ToUpper(word[:1])+word[1:]+".java"] = strings.Repeat(big, 30)
	}
	for i := range 80 {
		files[fmt.Sprintf("other%02d/pom.xml", i)] = "<project/>\n"
	}
	b := bundleOf(files)
	m := project.Manifest{Publication: project.Publication{Allow: []string{"**"}}, Verification: &project.Verification{TestGlobs: []string{"**/src/test/**"}}}
	issue := Issue{Title: "Widget pictures in svc-alphas", Body: "Same as svc-betas: picture widget picture widget."}
	p := mustBuild(t, issue, b, m)
	if p == nil || p.Valid() != nil {
		t.Fatal("no valid pack")
	}
	raw, _ := json.Marshal(p)
	if len(raw) > MaxBytes || len(p.Files) > MaxFiles || len(p.Analogs) > MaxAnalogs || len(p.Layout) > MaxLayout || len(p.Modules) != 2 {
		t.Fatal("pack beyond its bounds", len(raw), len(p.Files), len(p.Analogs), len(p.Layout), len(p.Modules))
	}
	if len(raw) < MaxBytes-1024 {
		t.Fatal("the budget is not used", len(raw))
	}
	s := newSelector(context.Background(), b, m)
	for _, module := range p.Modules {
		n := len(listed(module))
		if n > MaxModuleFiles || len(module.Dirs) > MaxModuleDirs || len(module.Roots) > MaxModuleRoots || n+module.MoreFiles != len(s.moduleFiles(module.Path)) {
			t.Fatal("module listing", module.Path, n, len(module.Dirs), module.MoreFiles, len(s.moduleFiles(module.Path)))
		}
	}
	if len(listed(p.Modules[0])) == 0 {
		t.Fatal("the target module is not listed")
	}
	files0 := &Pack{Version: Version, Files: p.Files}
	if r, _ := json.Marshal(files0); len(r) > MaxBytes-mapReserveBytes {
		t.Fatal("the files took the map's room", len(r))
	}
	if paths(p)[0] != "counterpart:svc-alphas/src/main/java/org/example/alpha/Alpha.java" || p.Files[0].Content == "" {
		t.Fatalf("the namesake pair comes first with content: %q", paths(p))
	}
}

// Valid refuses a module map outside its shape: paths outside the repository
// or their module, unsorted or duplicate entries, names with separators,
// counts beyond the bounds and legacy members.
func TestValidRejectsModuleMapsOutsideTheirBounds(t *testing.T) {
	good := func() Pack {
		return Pack{Version: VersionMap, Files: []File{{Path: "a/B.java", Reason: ReasonAnalog, Bytes: 4, Content: "abc\n"}},
			Modules: []Module{{Path: "a", Build: "a/pom.xml", Roots: []string{"a/src/main/java"}, Dirs: []Dir{{Path: "a/src/main/java", Files: []Entry{{Name: "A.java", Bytes: 3}, {Name: "B.java", Bytes: 1}}}}, MoreFiles: 2},
				{Path: ".", Dirs: []Dir{{Path: ".", Files: []Entry{{Name: "pom.xml", Bytes: 1}}}}}},
			Analogs: []Analog{{Target: "a/A.java", Reference: "b/B.java"}},
			Layout:  []LayoutModule{{Path: "c", Build: "c/package.json"}}, Direction: DirectionDirected}
	}
	if p := good(); p.Valid() != nil {
		t.Fatal("valid module map refused")
	}
	for name, mutate := range map[string]func(*Pack){
		"legacy tests":      func(p *Pack) { p.Modules[0].Tests = []string{"a/T.java"} },
		"legacy more tests": func(p *Pack) { p.Modules[0].MoreTests = 1 },
		"build elsewhere":   func(p *Pack) { p.Modules[0].Build = "b/pom.xml" },
		"build name":        func(p *Pack) { p.Modules[0].Build = "a/.env" },
		"build escape":      func(p *Pack) { p.Modules[0].Build = "a/../pom.xml" },
		"root outside":      func(p *Pack) { p.Modules[0].Roots = []string{"b/src/main/java"} },
		"root order":        func(p *Pack) { p.Modules[0].Roots = []string{"a/src/test/java", "a/src/main/java"} },
		"too many roots":    func(p *Pack) { p.Modules[0].Roots = slices.Repeat([]string{"a/src"}, MaxModuleRoots+1) },
		"dir outside":       func(p *Pack) { p.Modules[0].Dirs[0].Path = "b/src" },
		"dir prefix":        func(p *Pack) { p.Modules[0].Dirs[0].Path = "ab/src" },
		"dir dot":           func(p *Pack) { p.Modules[0].Dirs[0].Path = "." },
		"dir escape":        func(p *Pack) { p.Modules[0].Dirs[0].Path = "a/../../etc" },
		"dir absolute":      func(p *Pack) { p.Modules[1].Dirs[0].Path = "/etc" },
		"dir empty":         func(p *Pack) { p.Modules[0].Dirs[0].Files = nil },
		"dir order": func(p *Pack) {
			p.Modules[0].Dirs = append(p.Modules[0].Dirs, Dir{Path: "a/src", Files: []Entry{{Name: "X.java"}}})
		},
		// Still sorted and a valid joined path: only the separator check refuses it.
		"name separator":  func(p *Pack) { p.Modules[0].Dirs[0].Files[0].Name = "0/A.java" },
		"name dot":        func(p *Pack) { p.Modules[0].Dirs[0].Files[0].Name = ".." },
		"name empty":      func(p *Pack) { p.Modules[0].Dirs[0].Files[0].Name = "" },
		"name git":        func(p *Pack) { p.Modules[1].Dirs[0].Files[0].Name = ".git" },
		"name order":      func(p *Pack) { p.Modules[0].Dirs[0].Files[0].Name = "C.java" },
		"entry bytes":     func(p *Pack) { p.Modules[0].Dirs[0].Files[0].Bytes = -1 },
		"entry too large": func(p *Pack) { p.Modules[0].Dirs[0].Files[0].Bytes = workspacebundle.MaxFileBytes + 1 },
		"more files":      func(p *Pack) { p.Modules[0].MoreFiles = -1 },
		"too many entries": func(p *Pack) {
			var entries []Entry
			for i := range MaxModuleFiles + 1 {
				entries = append(entries, Entry{Name: fmt.Sprintf("F%04d.java", i)})
			}
			p.Modules[0].Dirs[0].Files = entries
		},
		"too many dirs": func(p *Pack) {
			p.Modules[0].Dirs = nil
			for i := range MaxModuleDirs + 1 {
				p.Modules[0].Dirs = append(p.Modules[0].Dirs, Dir{Path: fmt.Sprintf("a/d%03d", i), Files: []Entry{{Name: "x"}}})
			}
		},
		"analog escape":    func(p *Pack) { p.Analogs[0].Reference = "../b/B.java" },
		"analog same":      func(p *Pack) { p.Analogs[0].Reference = p.Analogs[0].Target },
		"analog duplicate": func(p *Pack) { p.Analogs = append(p.Analogs, p.Analogs[0]) },
		"too many analogs": func(p *Pack) {
			for i := range MaxAnalogs {
				p.Analogs = append(p.Analogs, Analog{Target: fmt.Sprintf("a/T%d", i), Reference: fmt.Sprintf("b/T%d", i)})
			}
		},
		"layout module":    func(p *Pack) { p.Layout[0].Path = "a" },
		"layout duplicate": func(p *Pack) { p.Layout = append(p.Layout, p.Layout[0]) },
		"layout build":     func(p *Pack) { p.Layout[0].Build = "d/pom.xml" },
		"layout escape":    func(p *Pack) { p.Layout[0].Path = "../c" },
		"too many layout": func(p *Pack) {
			for i := range MaxLayout {
				p.Layout = append(p.Layout, LayoutModule{Path: fmt.Sprintf("l%02d", i)})
			}
		},
		"encoded size": func(p *Pack) {
			for i := range 4 {
				p.Files = append(p.Files, File{Path: "f" + string(rune('a'+i)), Reason: ReasonNamed, Bytes: MaxExcerptBytes, Content: strings.Repeat("<", MaxExcerptBytes)})
			}
		},
	} {
		p := good()
		mutate(&p)
		if p.Valid() == nil {
			t.Fatal("invalid module map accepted:", name)
		}
	}
	// A legacy pack keeps its own, smaller bound.
	sized := Pack{Version: VersionMap, Files: []File{}}
	for i := range 3 {
		sized.Files = append(sized.Files, File{Path: fmt.Sprintf("f%d", i), Reason: ReasonNamed, Bytes: MaxExcerptBytes, Content: strings.Repeat("x", MaxExcerptBytes)})
	}
	if raw, _ := json.Marshal(sized); len(raw) <= legacyMaxBytes || sized.Valid() != nil {
		t.Fatal("fixture", len(raw))
	}
	sized.Version = VersionLegacy
	if sized.Valid() == nil {
		t.Fatal("a legacy pack beyond its bound accepted")
	}
}

// Two sibling modules holding the bundle's documented limit of files, and an
// issue with the most words considered, stay well inside preparation's
// 45-second window: pairing, ranking and listing are bounded scans.
func TestSiblingBuildTimeAtTheLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("large fixture")
	}
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: make([]workspacebundle.File, 0, workspacebundle.MaxFiles)}
	data := []byte(strings.Repeat("class Filler { int pictureValue; String widgetName; }\n", 4096/54))
	b.Files = append(b.Files, workspacebundle.File{Path: "svc-alphas/pom.xml", Mode: 0644, Data: []byte("<project/>\n")},
		workspacebundle.File{Path: "svc-betas/pom.xml", Mode: 0644, Data: []byte("<project/>\n")})
	for i := 0; len(b.Files) < workspacebundle.MaxFiles; i++ {
		module, word := "svc-alphas", "alpha"
		if i%2 == 1 {
			module, word = "svc-betas", "beta"
		}
		b.Files = append(b.Files, workspacebundle.File{Path: fmt.Sprintf("%s/src/main/java/p%02d/%s/%sWidget%05d.java", module, i%13, word, strings.ToUpper(word[:1])+word[1:], i/2), Mode: 0644, Data: data})
	}
	var text strings.Builder
	text.WriteString("svc-alphas like svc-betas ")
	for i := 0; i < maxTokens; i++ {
		fmt.Fprintf(&text, "pictureword%d ", i)
	}
	start := time.Now()
	p := mustBuild(t, Issue{Title: "limits", Body: text.String()}, b, everything)
	if elapsed := time.Since(start); elapsed > 5*time.Second || p == nil || p.Valid() != nil || len(p.Analogs) == 0 {
		t.Fatal("sibling build at the limits", elapsed, p == nil)
	}
}
