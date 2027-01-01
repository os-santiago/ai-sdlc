package tektontasks

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A build_test run that stopped at dependency resolution for a candidate
// that changes no build POM names the incomplete offline cache as an
// infrastructure condition (issue #1332), with the fixed note first; a POM
// change, a resolved build or a compiler error never does.
func TestCacheIncompleteNoteOnlyWithoutAPOMChange(t *testing.T) {
	run := func(summary, diff string) ToolResult {
		t.Helper()
		cluster := &fakeCluster{reads: []map[string]any{summaryStatus(summary, diff), summaryStatus(testCompileSummary, testSection)}}
		ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
		defer cancel()
		result, err := InvokeTool(ctx, cluster, &memJournal{}, &ToolBudget{MaxCalls: 4, MaxSeconds: 600}, manifest(), ToolCall{Tool: "build_test", Target: "rest-villains", Diff: diff}, sha, "", time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	result := run(missingSummary, testSection)
	if !result.CacheIncomplete || !strings.HasPrefix(strings.TrimPrefix(result.Text(), VerificationNote+"\n"), CacheIncompleteNote+"\n") {
		t.Fatal("no cache-incomplete framing", result.Text())
	}
	for name, tc := range map[string]struct{ summary, diff string }{
		"pom change":          {missingSummary, pomSection},
		"pom and test change": {missingSummary, pomSection + testSection},
		"resolved":            {failingSummary, testSection},
		"compiler errors too": {strings.Replace(testCompileSummary, `"missingDependencies":false`, `"missingDependencies":true`, 1), testSection},
	} {
		if result := run(tc.summary, tc.diff); result.CacheIncomplete || strings.Contains(result.Text(), CacheIncompleteNote) {
			t.Fatal(name, result.Text())
		}
	}
}

func TestChangesBuildPOM(t *testing.T) {
	for diff, want := range map[string]bool{
		"diff --git a/pom.xml b/pom.xml\n":                                       true,
		"diff --git a/rest-heroes/pom.xml b/rest-heroes/pom.xml\n":               true,
		"diff --git a/src/test/resources/pom.xml b/src/test/resources/pom.xml\n": false,
		"diff --git a/README.md b/README.md\n+pom.xml\n":                         false,
		"": false,
	} {
		if changesBuildPOM(diff) != want {
			t.Error(diff)
		}
	}
}
