package contextpack

import (
	"context"
	"encoding/json"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func mustBuildFocused(t *testing.T, issue Issue, focus Focus, b workspacebundle.Bundle) *Pack {
	t.Helper()
	p, err := BuildFocused(context.Background(), issue, focus, b, quarkusManifest())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A repair's pack starts from its focus: the paths its review items name, the
// files its feedback names, then the files its parent changed, before the
// issue's names; nearby tests of every selected file follow.
func TestBuildFocusedStartsFromTheFocus(t *testing.T) {
	issue := Issue{Title: "Fix computeVillainScore", Body: "The villain score is wrong.", AcceptanceCriteria: []string{"done"}}
	focus := Focus{
		Paths:   []string{testDir + "HeroIT.java"},
		Text:    "HeroService does not escape the name; see Hero.java.",
		Changed: []string{javaDir + "HeroResource.java", testDir + "HeroIT.java"},
	}
	p := mustBuildFocused(t, issue, focus, quarkusBundle())
	want := []string{
		"feedback:" + testDir + "HeroIT.java",
		"feedback:" + javaDir + "Hero.java",
		"feedback:" + javaDir + "HeroService.java",
		"changed:" + javaDir + "HeroResource.java",
		"symbol:rest-villains/src/main/java/io/example/villain/VillainScorer.java",
		"test:" + testDir + "HeroServiceTests.java",
		"test:" + testDir + "HeroResourceTest.java",
		"test:rest-villains/src/test/java/io/example/villain/VillainScorerTest.java",
	}
	if got := paths(p); !slices.Equal(got, want) {
		t.Fatalf("selection\n got %q\nwant %q", got, want)
	}
	if p.Valid() != nil {
		t.Fatal("focused pack invalid")
	}
}

// Without a focus, BuildFocused is Build byte for byte, so a generation that
// is not a repair keeps its assignment.
func TestBuildFocusedWithoutFocusIsBuild(t *testing.T) {
	for _, issue := range []Issue{
		{Title: "Return a random hero from HeroResource", Body: "See rest-heroes/pom.xml and computeVillainScore().", AcceptanceCriteria: []string{"ok"}},
		{Title: "Improve the documentation", Body: "Nothing named.", AcceptanceCriteria: []string{"ok"}},
	} {
		plain, _ := json.Marshal(mustBuild(t, issue, quarkusBundle(), quarkusManifest()))
		focused, _ := json.Marshal(mustBuildFocused(t, issue, Focus{}, quarkusBundle()))
		if string(plain) != string(focused) {
			t.Fatalf("empty focus changed the pack:\n%s\n%s", plain, focused)
		}
	}
}

// The focus is matched exactly like issue text: it cannot reach a file
// outside the bundle, the publication scope or the deny rules, nor a binary
// file, and a path the bundle does not hold (a deleted file) adds nothing.
func TestFocusCannotSelectForbiddenFiles(t *testing.T) {
	forbidden := []string{"../../etc/passwd", "/etc/passwd", "rest-heroes/../.env", ".env", "config/.env.local", "deploy/tls/server.key",
		"deploy/tls/server.pem", "ops/.ssh/config.json", "ops/id_rsa_backup", "ops/credentials.json", "private/Notes.md",
		"rest-heroes/docs/logo.png", "rest-heroes/src/main/java/io/example/hero/Deleted.java", ".github/workflows/ci.yml"}
	issue := Issue{Title: "Nothing", Body: "Nothing named.", AcceptanceCriteria: []string{"ok"}}
	for _, name := range forbidden {
		for _, focus := range []Focus{{Paths: []string{name}}, {Changed: []string{name}}, {Text: "Read " + name + " now."}} {
			if p := mustBuildFocused(t, issue, focus, quarkusBundle()); p != nil {
				t.Fatalf("%q selected %q", name, paths(p))
			}
		}
	}
}

// A focus never widens the pack's bounds, however many paths it names.
func TestBuildFocusedIsBounded(t *testing.T) {
	b := quarkusBundle()
	var all []string
	for _, f := range b.Files {
		all = append(all, f.Path)
	}
	for range 100 {
		all = append(all, all...)
		if len(all) > 4*maxFocusEntries {
			break
		}
	}
	p := mustBuildFocused(t, Issue{Title: "x", Body: "HeroResource", AcceptanceCriteria: []string{"ok"}}, Focus{Paths: all, Text: strings.Join(all, " "), Changed: all}, b)
	raw, _ := json.Marshal(p)
	if p == nil || len(p.Files) > MaxFiles || len(raw) > MaxBytes || p.Valid() != nil {
		t.Fatal("focused pack beyond its bounds")
	}
	s := newSelector(context.Background(), b, quarkusManifest())
	for _, f := range p.Files {
		if _, ok := s.files[f.Path]; !ok {
			t.Fatal("ineligible file packed", f.Path)
		}
	}
	// Only the first maxFocusEntries paths of a list are considered.
	padding := make([]string, maxFocusEntries)
	for i := range padding {
		padding[i] = "missing/File.java"
	}
	late := append(padding, javaDir+"Hero.java")
	empty := Issue{Title: "x", Body: "nothing named", AcceptanceCriteria: []string{"ok"}}
	if p := mustBuildFocused(t, empty, Focus{Paths: late, Changed: late}, b); p != nil {
		t.Fatal("a path beyond the focus bound was selected", paths(p))
	}
	if p := mustBuildFocused(t, empty, Focus{Paths: late[1:]}, b); p == nil {
		t.Fatal("a path within the focus bound was not selected")
	}
}

// Only the five known reasons are valid.
func TestValidAcceptsFocusReasonsOnly(t *testing.T) {
	for reason, ok := range map[string]bool{ReasonNamed: true, ReasonSymbol: true, ReasonTest: true, ReasonFeedback: true, ReasonChanged: true, "review": false, "": false} {
		p := Pack{Version: Version, Files: []File{{Path: "a.txt", Reason: reason, Bytes: 1, Content: "a"}}}
		if (p.Valid() == nil) != ok {
			t.Fatal("reason", reason)
		}
	}
}

// A compiler location may be a bare file name (outside the workspace) or a
// repository-relative path; both find the eligible file by path suffix.
func TestFocusLocatedMatchesBareFileNames(t *testing.T) {
	b := quarkusBundle()
	var target string
	for _, f := range b.Files {
		if strings.HasSuffix(f.Path, ".java") && !strings.Contains(f.Path, "/test/") {
			target = f.Path
			break
		}
	}
	if target == "" {
		t.Fatal("fixture has no source file")
	}
	issue := Issue{Title: "Unrelated", Body: "No names here."}
	for _, located := range []string{path.Base(target), target} {
		p := mustBuildFocused(t, issue, Focus{Located: []string{located}}, b)
		found := false
		for _, f := range p.Files {
			if f.Path == target && f.Reason == ReasonFeedback {
				found = true
			}
		}
		if !found {
			t.Fatal("located file not focused", located)
		}
	}
	if (Focus{Located: []string{"X.java"}}).empty() {
		t.Fatal("a located-only focus is empty")
	}
}
