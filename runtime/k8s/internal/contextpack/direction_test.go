package contextpack

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// A directory's files are listed together even when a sibling file sorts
// after its subdirectories: a Go root module (go.mod, internal/..., main.go),
// a Node package (src/..., tsconfig.json) and a Maven module with a file
// after src/ all get a valid pack with their listing (issue #1002 audit B1).
func TestListingKeepsEachDirectoryTogether(t *testing.T) {
	for name, c := range map[string]struct {
		files  map[string]string
		issue  string
		module string
		want   []string
	}{
		"go root module": {
			files: map[string]string{"go.mod": "module x\n", "main.go": "package main\n", "internal/hero/hero.go": "package hero\n", "internal/hero/hero_test.go": "package hero\n"},
			issue: "Fix internal/hero/hero.go", module: ".",
			want: []string{"go.mod", "main.go", "internal/hero/hero.go", "internal/hero/hero_test.go"},
		},
		"node package": {
			files: map[string]string{"packages/web/package.json": "{}\n", "packages/web/src/app.ts": "export {}\n", "packages/web/tsconfig.json": "{}\n",
				"packages/web/src/lib/util.ts": "export {}\n"},
			issue: "Fix app.ts", module: "packages/web",
			want: []string{"packages/web/package.json", "packages/web/tsconfig.json", "packages/web/src/app.ts", "packages/web/src/lib/util.ts"},
		},
		"maven file after src": {
			files: map[string]string{"rest/pom.xml": "<project/>\n", "rest/src/main/java/a/A.java": "class A {}\n", "rest/version.txt": "1\n"},
			issue: "Fix A.java", module: "rest",
			want: []string{"rest/pom.xml", "rest/version.txt", "rest/src/main/java/a/A.java"},
		},
	} {
		p := mustBuild(t, Issue{Title: c.issue, Body: "x"}, bundleOf(c.files), everything)
		if p == nil || p.Valid() != nil || len(p.Modules) != 1 || p.Modules[0].Path != c.module {
			t.Fatalf("%s: no valid pack with its module: %+v", name, p)
		}
		if got := listed(p.Modules[0]); !slices.Equal(got, c.want) {
			t.Fatalf("%s: listing %q, want %q", name, got, c.want)
		}
	}
}

// A pack that breaks an invariant degrades to the largest valid pack, and
// fails loudly when even its files are invalid; it never becomes "no pack".
func TestSettleDegradesOrFails(t *testing.T) {
	broken := func() *Pack {
		return &Pack{Version: VersionMap, Files: []File{{Path: "a/B.java", Reason: ReasonNamed, Bytes: 4, Content: "abc\n"}},
			Modules: []Module{{Path: "a", Build: "a/pom.xml", Dirs: []Dir{{Path: "a/x", Files: []Entry{{Name: "X.java"}}}, {Path: "a", Files: []Entry{{Name: "pom.xml"}}}}}},
			Layout:  []LayoutModule{{Path: "c"}}}
	}
	p, err := settle(broken())
	if err != nil || p == nil || p.Valid() != nil || len(p.Modules) != 1 || p.Modules[0].Path != "a" || p.Modules[0].Dirs != nil || len(p.Files) != 1 {
		t.Fatal("broken listing not degraded", p, err)
	}
	analogs := broken()
	analogs.Modules[0].Dirs = analogs.Modules[0].Dirs[1:]
	analogs.Analogs = []Analog{{Target: "a/A", Reference: "b/B"}} // without a direction
	if p, err := settle(analogs); err != nil || p.Analogs != nil || p.Layout != nil || p.Modules[0].Build != "a/pom.xml" {
		t.Fatal("degraded further than needed", p, err)
	}
	files := broken()
	files.Files[0].Reason = "model"
	if p, err := settle(files); !errors.Is(err, ErrInvalid) || p != nil {
		t.Fatal("an invalid file was not an error", p, err)
	}
	modulesOnly := broken()
	modulesOnly.Files = []File{}
	modulesOnly.Modules[0].Path = "../a"
	if p, err := settle(modulesOnly); !errors.Is(err, ErrInvalid) || p != nil {
		t.Fatal("an empty degraded pack was not an error", p, err)
	}
}

func roles(p *Pack) (string, string) {
	if p == nil || len(p.Modules) == 0 {
		return "", ""
	}
	return p.Modules[0].Path, p.Direction
}

// The issue's directional cues choose the target, in both directions: "to"
// and "in" mark the module to change, "like", "following", "as" and "from"
// the one to follow; a named module beats one only holding a selected file.
// Without cues the pair is undirected and its files are only "sibling"
// (issue #1002 audit B2).
func TestDirectionalCuesChooseTheTarget(t *testing.T) {
	b, m := superHeroesBundle(), superHeroesManifest()
	for _, c := range []struct{ title, body, target string }{
		{"Following the rest-villains fix, add the same picture validation to rest-heroes", "", "rest-heroes"},
		{"Following the rest-heroes fix, add the same picture validation to rest-villains", "", "rest-villains"},
		{"Port VillainPictureValidationTests to rest-heroes", "", "rest-heroes"},
		{"Port HeroResourceTests to rest-villains", "", "rest-villains"},
		{"Validate rest-heroes pictures the way Villain does", "", "rest-heroes"},
		{"Validate rest-villains pictures the way Hero does", "", "rest-villains"},
		{"Picture validation", "rest-villains has it. Add it to rest-heroes as well.", "rest-heroes"},
		{"Picture validation for rest-villains", "Similar to rest-heroes.", "rest-villains"},
		// D02: "similar to", "according to" and "as in" follow, not change.
		{"Picture validation for rest-heroes", "Similar to rest-villains.", "rest-heroes"},
		{"Picture validation for rest-heroes", "According to rest-villains.", "rest-heroes"},
		{"Change rest-heroes", "Do what was done as in rest-villains.", "rest-heroes"},
		{"Picture validation", "Do in rest-heroes what was done as in rest-villains", "rest-heroes"},
		{"fix(security): validate hero picture URLs in the rest-heroes API", "rest-villains already rejects these. Follow the same approach as the rest-villains fix.", "rest-heroes"},
	} {
		p := mustBuild(t, Issue{Title: c.title, Body: c.body}, b, m)
		if target, direction := roles(p); target != c.target || direction != DirectionDirected || p.Valid() != nil {
			t.Fatalf("%q: target %q (%s), want %q", c.title, target, direction, c.target)
		}
		for _, f := range p.Files {
			side := strings.HasPrefix(f.Path, c.target+"/")
			if (f.Reason == ReasonCounterpart && !side) || (f.Reason == ReasonAnalog && side) || f.Reason == ReasonSibling {
				t.Fatalf("%q: %s file in the wrong module: %s", c.title, f.Reason, f.Path)
			}
		}
	}
	// Weak cues ("in", "for") never pick a target alone: "the fix in X" is
	// as often about the reference (issue #1002 re-audit B2').
	for _, c := range []struct{ title, body, target string }{
		{"Picture validation", "Use the code in `rest-villains` as the model and change `rest-heroes`.", "rest-heroes"},
		{"Bring rest-heroes in line with rest-villains", "", "rest-heroes"},
		{"Bring rest-villains in line with rest-heroes", "", "rest-villains"},
		// D01: the title's strong cue outweighs one in the body.
		{"Add picture validation to rest-heroes", "Then port it to rest-villains too.", "rest-heroes"},
		{"Add picture validation to rest-villains", "Then port it to rest-heroes too.", "rest-villains"},
		// D04: a cue does not cross a sentence boundary.
		{"Picture validation", "It works like this. rest-heroes must change, following rest-villains.", "rest-heroes"},
		// D05: a cue more than three words back does not count.
		{"Picture validation", "Move to Java records first, rest-villains style, then change rest-heroes.", "rest-heroes"},
		// "in line with X" follows X.
		{"Make rest-heroes in line with rest-villains", "", "rest-heroes"},
		// A weak cue breaks a tie between strong candidates.
		{"Picture validation", "Add it to rest-heroes and to rest-villains, starting in rest-villains.", "rest-villains"},
		// D06: fillers do not use up the cue window.
		{"Picture validation", "The check in rest-villains: add it to the existing current rest-heroes too.", "rest-heroes"},
	} {
		p := mustBuild(t, Issue{Title: c.title, Body: c.body}, b, m)
		if target, direction := roles(p); target != c.target || direction != DirectionDirected {
			t.Fatalf("%q %q: target %q (%s), want %q", c.title, c.body, target, direction, c.target)
		}
	}
	for _, title := range []string{"Align picture validation between rest-heroes and rest-villains", "rest-heroes and rest-villains disagree on pictures",
		"The approach used in rest-villains should be applied; rest-heroes lacks it.",
		"rest-heroes lacks the check that was added in rest-villains.",
		"rest-villains lacks the check that was added in rest-heroes.",
		// Only a weak cue for rest-heroes: no confident direction.
		"Validate hero picture URLs in the rest-heroes API; rest-villains already rejects these",
		// D07: strong cues tie and no weak cue breaks it.
		"Add picture validation to rest-heroes and to rest-villains",
		// Weak cues on both sides never direct.
		"The bug in rest-villains also happens in rest-heroes",
		"The bug in rest-heroes also happens in rest-villains"} {
		p := mustBuild(t, Issue{Title: title, Body: "x"}, b, m)
		if _, direction := roles(p); direction != DirectionUndirected || p.Valid() != nil {
			t.Fatalf("%q: direction %q", title, direction)
		}
		if slices.ContainsFunc(p.Files, func(f File) bool { return f.Reason == ReasonAnalog || f.Reason == ReasonCounterpart }) ||
			!slices.ContainsFunc(p.Files, func(f File) bool { return f.Reason == ReasonSibling }) {
			t.Fatalf("%q: undirected reasons %q", title, paths(p))
		}
	}
}

// The same cues work for any sibling naming, here Spring services.
func TestDirectionalCuesForServices(t *testing.T) {
	files := map[string]string{
		"order-service/pom.xml": "<project/>\n", "payment-service/pom.xml": "<project/>\n",
		"order-service/src/main/java/com/shop/order/Order.java":             "class Order {}\n",
		"order-service/src/main/java/com/shop/order/OrderClient.java":       "class OrderClient { @Retry void call() {} }\n",
		"payment-service/src/main/java/com/shop/payment/Payment.java":       "class Payment {}\n",
		"payment-service/src/main/java/com/shop/payment/PaymentClient.java": "class PaymentClient { void call() {} }\n",
	}
	for _, c := range []struct{ title, target, reference string }{
		{"order-service has retry; add it to payment-service", "payment-service", "order-service"},
		{"payment-service has retry; add it to order-service", "order-service", "payment-service"},
	} {
		p := mustBuild(t, Issue{Title: c.title, Body: "Retry the client calls."}, bundleOf(files), everything)
		if target, direction := roles(p); target != c.target || direction != DirectionDirected || len(p.Analogs) == 0 ||
			!strings.HasPrefix(p.Analogs[0].Reference, c.reference+"/") {
			t.Fatalf("%q: target %q (%s), analogs %v", c.title, target, direction, p.Analogs)
		}
	}
}

// A bare name resolves to the one nested module it is the last segment of
// (api-client for packages/api-client), and siblings pair inside the same
// parent; a name shared by two module directories resolves to neither.
func TestBareNamesResolveNestedModules(t *testing.T) {
	files := map[string]string{
		"packages/api-client/package.json": "{}\n", "packages/api-client/src/client.ts": "export const client = 1\n",
		"packages/api-server/package.json": "{}\n", "packages/api-server/src/server.ts": "export const server = 1\n",
		"packages/api-server/src/retry.ts": "export const retry = 1\n",
		"apps/web/package.json":            "{}\n", "legacy/web/package.json": "{}\n", "apps/web/index.ts": "x\n", "legacy/web/index.ts": "x\n",
	}
	p := mustBuild(t, Issue{Title: "Add retries to api-client like api-server", Body: "x"}, bundleOf(files), everything)
	if target, direction := roles(p); target != "packages/api-client" || direction != DirectionDirected || len(p.Modules) < 2 || p.Modules[1].Path != "packages/api-server" {
		t.Fatalf("nested modules %+v", p)
	}
	if p := mustBuild(t, Issue{Title: "Fix web", Body: "x"}, bundleOf(files), everything); p != nil {
		t.Fatal("an ambiguous bare name resolved", p.Modules)
	}
}

// Every renamed path is looked up among eligible files only: a reference
// file whose counterpart exists only as a binary or out-of-scope file pairs
// with nothing (issue #1002 audit N1).
func TestPairsNeverReachIneligibleCounterparts(t *testing.T) {
	b, m := superHeroesBundle(), superHeroesManifest()
	s := newSelector(t.Context(), b, m)
	sib := s.pair("rest-heroes", "rest-villains", "villains", "heroes")
	for _, a := range sib.pairs {
		if _, ok := s.files[a.Target]; !ok {
			t.Fatal("pair with an ineligible target", a)
		}
		if _, ok := s.files[a.Reference]; !ok {
			t.Fatal("pair with an ineligible reference", a)
		}
	}
	if _, ok := sib.counterpart["rest-villains/src/main/resources/villain-extra.txt"]; ok {
		t.Fatal("the eligible reference paired with a binary counterpart")
	}
	if !s.all["rest-heroes/src/main/resources/hero-extra.txt"] {
		t.Fatal("fixture: the binary counterpart is in the bundle")
	}
}

// A module whose own directory is src (a manifest module "src" with
// src/pom.xml) has its source roots directly below it: src/main/java.
func TestSourceRootsOfASrcModule(t *testing.T) {
	files := map[string]string{"src/pom.xml": "<project/>\n", "src/main/java/Document.java": "class Document {}\n",
		"src/test/java/DocumentTest.java": "class DocumentTest {}\n", "src/main/resources/application.properties": "x=1\n",
		"src/main/resources/deep/a/b/c.txt": "x\n"}
	p := mustBuild(t, Issue{Title: "Document", Body: "x"}, bundleOf(files), everything)
	if p == nil || len(p.Modules) != 1 || p.Modules[0].Path != "src" ||
		!slices.Equal(p.Modules[0].Roots, []string{"src/main/java", "src/main/resources", "src/test/java"}) || p.Modules[0].MoreFiles != 1 {
		t.Fatalf("roots of the src module: %+v", p)
	}
	if got := listed(p.Modules[0]); !slices.Equal(got, []string{"src/pom.xml", "src/main/java/Document.java", "src/main/resources/application.properties",
		"src/test/java/DocumentTest.java"}) {
		t.Fatalf("listing %q", got)
	}
}
