package contextpack

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// siblingBundle is two sibling modules, svc-alphas (target) and svc-betas
// (reference), plus the given reference files below src/main/java.
func siblingBundle(reference map[string]string) map[string]string {
	files := map[string]string{"svc-alphas/pom.xml": "<project/>\n", "svc-betas/pom.xml": "<project/>\n",
		"svc-alphas/src/main/java/x/AlphaClient.java": "class AlphaClient {}\n"}
	for name, data := range reference {
		files["svc-betas/src/main/java/x/"+name] = data
	}
	return files
}

func analogs(p *Pack) []string {
	var out []string
	if p == nil {
		return nil
	}
	for _, f := range p.Files {
		if f.Reason == ReasonAnalog {
			out = append(out, f.Path)
		}
	}
	return out
}

const zephyrIssue = "Add zephyrword handling to svc-alphas like svc-betas"

// The analog ranking reads at most maxAnalogScanBytes of reference contents,
// in path order: a content-only match beyond the budget is not seen.
func TestAnalogScanBudget(t *testing.T) {
	filler := strings.Repeat("// filler line of text\n", maxScanFileBytes/23-1)
	build := func(fillers int) *Pack {
		reference := map[string]string{"ZTarget.java": "class ZTarget { void zephyrword() {} }\n"}
		for i := range fillers {
			reference[fmt.Sprintf("AFiller%02d.java", i)] = filler
		}
		return mustBuild(t, Issue{Title: zephyrIssue, Body: "x"}, bundleOf(siblingBundle(reference)), everything)
	}
	within := maxAnalogScanBytes/len(filler) - 1
	if got := analogs(build(within)); !slices.Equal(got, []string{"svc-betas/src/main/java/x/ZTarget.java"}) {
		t.Fatalf("within the budget: %q", got)
	}
	if got := analogs(build(within + 2)); len(got) != 0 {
		t.Fatalf("beyond the budget: %q", got)
	}
}

// A word in more than half of the reference contents counts nothing.
func TestAnalogRarityCut(t *testing.T) {
	common := map[string]string{"One.java": "class One { int zephyrword; }\n", "Two.java": "class Two { int zephyrword; }\n"}
	if got := analogs(mustBuild(t, Issue{Title: zephyrIssue, Body: "x"}, bundleOf(siblingBundle(common)), everything)); len(got) != 0 {
		t.Fatalf("a word in every file ranked: %q", got)
	}
	common["Three.java"], common["Four.java"] = "class Three {}\n", "class Four {}\n"
	if got := analogs(mustBuild(t, Issue{Title: zephyrIssue, Body: "x"}, bundleOf(siblingBundle(common)), everything)); len(got) != 2 {
		t.Fatalf("a word in half of the files did not rank: %q", got)
	}
}

// The namesake pair is a pair of non-test source files only.
func TestNamesakePairIsNotATest(t *testing.T) {
	files := map[string]string{"svc-alphas/pom.xml": "<project/>\n", "svc-betas/pom.xml": "<project/>\n",
		"svc-alphas/src/test/java/x/Alpha.java": "class Alpha {}\n", "svc-betas/src/test/java/x/Beta.java": "class Beta {}\n"}
	m := everything
	p := mustBuild(t, Issue{Title: "Change svc-alphas like svc-betas", Body: "x"}, bundleOf(files), m)
	if p == nil || slices.ContainsFunc(p.Files, func(f File) bool { return f.Reason == ReasonCounterpart || f.Reason == ReasonAnalog }) {
		t.Fatalf("a test pair was taken as the namesake: %q", paths(p))
	}
	files["svc-alphas/src/main/java/x/Alpha.java"], files["svc-betas/src/main/java/x/Beta.java"] = "class Alpha {}\n", "class Beta {}\n"
	p = mustBuild(t, Issue{Title: "Change svc-alphas like svc-betas", Body: "x"}, bundleOf(files), m)
	if got := paths(p); len(got) < 2 || got[0] != "counterpart:svc-alphas/src/main/java/x/Alpha.java" || got[1] != "analog:svc-betas/src/main/java/x/Beta.java" {
		t.Fatalf("namesake pair %q", got)
	}
}

// Words shorter than four letters never rank a file.
func TestAnalogMinimumWordLength(t *testing.T) {
	reference := map[string]string{"TagFilter.java": "class TagFilter { String tag; }\n"}
	if got := analogs(mustBuild(t, Issue{Title: "Add tag support to svc-alphas like svc-betas", Body: "tag tag tag"}, bundleOf(siblingBundle(reference)), everything)); len(got) != 0 {
		t.Fatalf("a three-letter word ranked: %q", got)
	}
	if got := words("tag tags tagging"); !slices.Equal(got, []string{"tag", "tagging"}) {
		t.Fatalf("words %q", got)
	}
}

// At most maxSiblings reference modules are compared with the target.
func TestAtMostTwoSiblings(t *testing.T) {
	files := map[string]string{}
	for _, word := range []string{"alpha", "beta", "gamma", "delta"} {
		title := strings.ToUpper(word[:1]) + word[1:]
		files["m-"+word+"s/pom.xml"] = "<project/>\n"
		files["m-"+word+"s/src/main/java/x/"+title+".java"] = "class " + title + " {}\n"
		files["m-"+word+"s/src/main/java/x/"+title+"Cache.java"] = "class " + title + "Cache { void zephyrword() {} }\n"
	}
	p := mustBuild(t, Issue{Title: "Add zephyrword caching to m-alphas like m-betas, m-gammas or m-deltas", Body: "x"}, bundleOf(files), everything)
	if target, direction := roles(p); target != "m-alphas" || direction != DirectionDirected {
		t.Fatalf("target %q %s", target, direction)
	}
	for _, f := range p.Files {
		if strings.HasPrefix(f.Path, "m-deltas/") {
			t.Fatal("a third reference module was compared", f.Path)
		}
	}
	for _, a := range p.Analogs {
		if !strings.HasPrefix(a.Reference, "m-betas/") && !strings.HasPrefix(a.Reference, "m-gammas/") {
			t.Fatal("analog pair beyond the first two references", a)
		}
	}
	if !slices.ContainsFunc(p.Analogs, func(a Analog) bool { return strings.HasPrefix(a.Reference, "m-gammas/") }) {
		t.Fatal("the second reference module was not compared", p.Analogs)
	}
}
