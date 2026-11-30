package contextpack

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func bundleOf(files map[string]string) workspacebundle.Bundle {
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{}}
	for p, data := range files {
		b.Files = append(b.Files, workspacebundle.File{Path: p, Mode: 0644, Data: []byte(data)})
	}
	return b
}

var everything = project.Manifest{Publication: project.Publication{Allow: []string{"**"}}}

// The deny rules fold case, NUL-bearing files are not text, and a file name
// matches only at a path segment.
func TestEligibilityAndMatchingEdges(t *testing.T) {
	b := bundleOf(map[string]string{
		"deploy/Server.PEM": "x\n", "config/.ENV": "x\n", "ops/ID_RSA.txt": "x\n", "ops/.SSH/known.txt": "x\n", "ops/Credentials.yml": "x\n",
		"src/Blob.java": "class Blob {}\x00\n", "src/hero/HeroService.java": "class HeroService {}\n",
	})
	for _, name := range []string{"Server.PEM", "config/.ENV", "ID_RSA.txt", "ops/.SSH/known.txt", "Credentials.yml", "Blob.java", "Service.java", "ro/HeroService.java"} {
		if p := mustBuild(t, Issue{Title: name, Body: name}, b, everything); p != nil {
			t.Fatalf("%q selected %q", name, paths(p))
		}
	}
}

// Symbol search reads non-test source files only.
func TestSymbolSearchSkipsTests(t *testing.T) {
	b := bundleOf(map[string]string{"src/test/java/WidgetsTest.java": "class WidgetsTest { void findWidgets() {} }\n", "pom.xml": "<project/>\n"})
	m := project.Manifest{Publication: project.Publication{Allow: []string{"**"}}, Verification: &project.Verification{TestGlobs: []string{"**/src/test/**"}}}
	if p := mustBuild(t, Issue{Title: "findWidgets is slow", Body: "x"}, b, m); p != nil {
		t.Fatal("a test file was selected as a symbol", paths(p))
	}
}

// Symbol search stops after maxScanBytes, in path order.
func TestSymbolSearchStopsAtTheScanBound(t *testing.T) {
	files := map[string]string{"z/Target.java": "class Target { void computeVillainScore() {} }\n"}
	chunk := strings.Repeat("// filler line\n", maxScanFileBytes/15)
	for i := 0; i*len(chunk) <= maxScanBytes; i++ {
		files[fmt.Sprintf("a/Filler%03d.java", i)] = chunk
	}
	if p := mustBuild(t, Issue{Title: "computeVillainScore", Body: "x"}, bundleOf(files), everything); p != nil {
		t.Fatal("a file beyond the scan bound was read", paths(p))
	}
	delete(files, "a/Filler000.java")
	delete(files, "a/Filler001.java")
	if p := mustBuild(t, Issue{Title: "computeVillainScore", Body: "x"}, bundleOf(files), everything); p == nil {
		t.Fatal("fixture: the target is not found within the bound")
	}
}

// One name selects at most maxMatchesPerName files.
func TestOneNameSelectsAtMostThreeFiles(t *testing.T) {
	files := map[string]string{}
	for _, dir := range []string{"a", "b", "c", "d", "e"} {
		files[dir+"/Hero.java"] = "class Hero {}\n"
		files[dir+"/pom.xml"] = "<project/>\n"
	}
	for _, name := range []string{"Hero", "pom.xml"} {
		p := mustBuild(t, Issue{Title: name, Body: "x"}, bundleOf(files), everything)
		if p == nil || len(p.Files) != maxMatchesPerName {
			t.Fatalf("%s selected %q", name, paths(p))
		}
	}
}

// Build ends with ctx.
func TestBuildHonoursTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if p, err := Build(ctx, Issue{Title: "HeroResource"}, quarkusBundle(), quarkusManifest()); err == nil || p != nil {
		t.Fatal("a cancelled build returned a pack")
	}
}

// At the bundle's documented limits (16,384 files, 64 MiB of source in deep
// module trees) and an issue with the most names considered, a build stays
// well inside preparation's 45-second window.
func TestBuildTimeAtTheLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("large fixture")
	}
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: make([]workspacebundle.File, 0, workspacebundle.MaxFiles)}
	data := []byte(strings.Repeat("class Filler { int value; }\n", 4096/28))
	for i := 0; len(b.Files) < workspacebundle.MaxFiles; i++ {
		dir := fmt.Sprintf("m%02d/sub%02d/src/main/java/p%02d/q%02d", i%16, i%7, i%13, i%11)
		if i < 16 {
			b.Files = append(b.Files, workspacebundle.File{Path: fmt.Sprintf("m%02d/pom.xml", i), Mode: 0644, Data: []byte("<project/>\n")})
			continue
		}
		b.Files = append(b.Files, workspacebundle.File{Path: fmt.Sprintf("%s/Type%05d.java", dir, i), Mode: 0644, Data: data})
	}
	var text strings.Builder
	for i := 0; i < maxTokens; i++ {
		switch i % 4 {
		case 0:
			fmt.Fprintf(&text, "m%02d/sub%02d/src/main/java/Missing%05d.java ", i%16, i%7, i)
		case 1:
			fmt.Fprintf(&text, "Type%05d ", i)
		case 2:
			fmt.Fprintf(&text, "computeMissing%d ", i)
		default:
			fmt.Fprintf(&text, "module-%d ", i)
		}
	}
	start := time.Now()
	p := mustBuild(t, Issue{Title: "limits", Body: text.String()}, b, everything)
	if elapsed := time.Since(start); elapsed > 5*time.Second || p == nil || p.Valid() != nil {
		t.Fatal("build at the limits", elapsed, p == nil)
	}
}

// A declared root module "." never shadows another module, a nested module's
// tests are not the parent's nearby tests, and a path without an extension
// names a file as well as a module directory.
func TestModuleAttributionAndExtensionlessPaths(t *testing.T) {
	b := bundleOf(map[string]string{
		"pom.xml": "<project/>\n", "a/pom.xml": "<project/>\n", "a/src/main/java/Thing.java": "class Thing {}\n",
		"a/src/test/java/ThingTest.java": "class ThingTest {}\n",
		"parent/pom.xml":                 "<project/>\n", "parent/src/main/java/Widget.java": "class Widget {}\n",
		"parent/child/pom.xml": "<project/>\n", "parent/child/src/test/java/WidgetTest.java": "class WidgetTest {}\n",
		"parent/child/src/test/java/WidgetTests.java": "class WidgetTests {}\n", "parent/src/test/java/WidgetIT.java": "class WidgetIT {}\n",
		"scripts/check": "#!/bin/sh\n",
	})
	m := project.Manifest{Publication: project.Publication{Allow: []string{"**"}}, Verification: &project.Verification{TestGlobs: []string{"**/src/test/**"}},
		Tekton: &project.Tekton{Modules: map[string]project.TektonModule{".": {}, "a": {}, "parent": {}, "parent/child": {}}}}
	p := mustBuild(t, Issue{Title: "Thing", Body: "x"}, b, m)
	if p == nil || len(p.Modules) != 1 || p.Modules[0].Path != "a" {
		t.Fatal("root module shadowed a", p)
	}
	p = mustBuild(t, Issue{Title: "Widget", Body: "x"}, b, m)
	if got := paths(p); len(got) != 2 || got[1] != "test:parent/src/test/java/WidgetIT.java" {
		t.Fatalf("nearby tests of parent: %q", got)
	}
	p = mustBuild(t, Issue{Title: "Run scripts/check", Body: "x"}, b, m)
	if got := paths(p); len(got) != 1 || got[0] != "named:scripts/check" {
		t.Fatalf("extensionless path: %q", got)
	}
}
