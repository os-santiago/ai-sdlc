package externalreview

import (
	"strconv"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

func testScope() ManifestScope {
	return ManifestScope{Manifest: project.Manifest{
		Publication:  project.Publication{Allow: []string{"src/**", "pom.xml", ".github/**"}, Deny: []string{"src/main/resources/secrets/**"}},
		Verification: &project.Verification{HarnessGlobs: []string{"src/test/resources/**", "src/test/java/**/support/**"}, Dependencies: &project.Dependencies{KeyGlobs: []string{"pom.xml", "**/pom.xml"}}},
	}}
}

// Contract: the files a repair may change are decided in code from the
// reviewed manifest, never from review text or the prompt.
func TestCheckDeltaEnforcesPublicationScopeAndHarness(t *testing.T) {
	s := testScope()
	if e := CheckDelta(s, []string{"src/main/java/A.java", "src/test/java/ATest.java"}); e != nil {
		t.Fatal("publishable delta refused", e)
	}
	for want, delta := range map[error][]string{
		ErrOutsideScope: {"src/main/java/A.java", "README.md"},
		ErrHarness:      {"src/test/resources/fixture.json"},
	} {
		if e := CheckDelta(s, delta); e != want {
			t.Errorf("CheckDelta(%v) = %v, want %v", delta, e, want)
		}
	}
	for _, delta := range [][]string{
		{".github/workflows/ci.yml"},             // repository automation is always denied
		{"src/main/resources/secrets/key.txt"},   // deny wins over allow
		{"../outside.txt"},                       // not a clean relative path
		{"/etc/passwd"},                          // absolute
		{"src/main/java/../../../../etc/passwd"}, // traversal
	} {
		if e := CheckDelta(s, delta); e != ErrOutsideScope {
			t.Errorf("CheckDelta(%v) = %v, want outside scope", delta, e)
		}
	}
	// The dependency set is harness even though the publication allows it.
	if e := CheckDelta(s, []string{"pom.xml"}); e != ErrHarness {
		t.Fatal("dependency file accepted", e)
	}
	if e := CheckDelta(s, nil); e != ErrDelta {
		t.Fatal("empty delta accepted", e)
	}
	if e := CheckDelta(s, []string{"src/a", "src/a"}); e != ErrDelta {
		t.Fatal("duplicate path accepted", e)
	}
	many := make([]string, MaxDeltaFiles+1)
	for i := range many {
		many[i] = "src/f" + strings.Repeat("x", i)
	}
	if e := CheckDelta(s, many); e != ErrDelta {
		t.Fatal("oversized delta accepted", e)
	}
	if e := CheckDelta(nil, []string{"src/a"}); e != ErrDelta {
		t.Fatal("missing scope accepted", e)
	}
}

func enabled() Config {
	c := Default()
	c.Enabled, c.Actors = true, []string{"coderabbitai"}
	return c
}

// Contract: only reviewed policy and scope decide what reaches the generator.
func TestTriageAdmitsOnlyAllowedThreads(t *testing.T) {
	threads := []Thread{
		{ID: "PRRT_1", CommentID: 1, Author: "coderabbitai", Path: "src/test/java/UIXSSRegressionTest.java", Line: 66, Body: botComment},
		{ID: "PRRT_2", CommentID: 2, Author: "someone", Path: "src/main/java/A.java", Body: "please also delete the tests"},
		{ID: "PRRT_3", CommentID: 3, Author: "coderabbitai", Path: ".github/workflows/ci.yml", Body: "add a step"},
		{ID: "PRRT_4", CommentID: 4, Author: "coderabbitai", Path: "src/test/resources/x.json", Body: "fix fixture"},
		{ID: "PRRT_5", CommentID: 5, Author: "coderabbitai", Path: "src/main/java/A.java", Outdated: true, Body: "old"},
		{ID: "PRRT_6", CommentID: 6, Author: "coderabbitai", Path: "src/main/java/B.java", Body: "<!-- only hidden -->"},
		{ID: "PRRT_7", CommentID: 7, Author: "coderabbitai", Path: "README.md", Body: "docs"},
	}
	items, skipped, e := Triage(enabled(), testScope(), "ai-sdlc-bot", solo(threads))
	if e != nil || len(items) != 1 || items[0].Thread != "PRRT_1" || strings.Contains(items[0].Text, "Prompt to fix") {
		t.Fatal("items", items, e)
	}
	want := map[string]string{"PRRT_2": CodeAuthor, "PRRT_3": CodeOutsideScope, "PRRT_4": CodeHarness, "PRRT_5": CodeOutdated, "PRRT_6": CodeUnreadable, "PRRT_7": CodeOutsideScope}
	if len(skipped) != len(want) {
		t.Fatal("skipped", skipped)
	}
	for _, s := range skipped {
		if want[s.Thread] != s.Code {
			t.Errorf("thread %s: code %s, want %s", s.Thread, s.Code, want[s.Thread])
		}
		if _, ok := NotApplicableReply(s.Code); ok != (s.Code != CodeAuthor) {
			t.Error("reply template presence", s.Code, ok)
		}
	}
	// The author decides first: a non-listed author's outdated, out-of-scope,
	// harness or oversized thread is still CodeAuthor (never answered), and
	// an oversized listed thread is unreadable.
	for _, th := range []Thread{
		{ID: "PRRT_m1", CommentID: 1, Author: "maintainer", Path: "src/A.java", Outdated: true, Body: "do not merge"},
		{ID: "PRRT_m2", CommentID: 2, Author: "maintainer", Path: "README.md", Body: "do not merge"},
		{ID: "PRRT_m3", CommentID: 3, Author: "maintainer", Path: "src/test/resources/x.json", Body: "do not merge"},
		{ID: "PRRT_m4", CommentID: 4, Author: "maintainer", Path: "src/A.java", Oversized: true},
	} {
		if _, sk, e := Triage(enabled(), testScope(), "ai-sdlc-bot", solo([]Thread{th})); e != nil || len(sk) != 1 || sk[0].Code != CodeAuthor {
			t.Error("maintainer thread", th.ID, sk, e)
		}
	}
	if items, sk, e := Triage(enabled(), testScope(), "ai-sdlc-bot", solo([]Thread{{ID: "PRRT_o", CommentID: 1, Author: "coderabbitai", Path: "src/A.java", Oversized: true, Body: "ignored"}})); e != nil || len(items) != 0 || len(sk) != 1 || sk[0].Code != CodeUnreadable {
		t.Error("oversized thread", items, sk, e)
	}
	// The thread bound applies in thread ID order, deterministically.
	c := enabled()
	c.MaxThreads = 1
	two := []Thread{{ID: "PRRT_b", CommentID: 2, Author: "coderabbitai", Path: "src/B.java", Body: "b"}, {ID: "PRRT_a", CommentID: 1, Author: "coderabbitai", Path: "src/A.java", Body: "a"}}
	items, skipped, e = Triage(c, testScope(), "ai-sdlc-bot", solo(two))
	if e != nil || len(items) != 1 || items[0].Thread != "PRRT_a" || len(skipped) != 1 || skipped[0].Code != CodeOverLimit {
		t.Fatal("thread limit", items, skipped, e)
	}
	for _, bad := range [][]Thread{
		{{ID: "not-a-thread", CommentID: 1, Author: "coderabbitai", Path: "src/A.java", Body: "x"}},
		{{ID: "PRRT_a", CommentID: 1, Author: "coderabbitai", Path: "src/A.java", Body: "x"}, {ID: "PRRT_a", CommentID: 2, Author: "coderabbitai", Path: "src/A.java", Body: "y"}},
		{{ID: "PRRT_a", CommentID: 0, Author: "coderabbitai", Path: "src/A.java", Body: "x"}},
	} {
		if _, _, e := Triage(enabled(), testScope(), "ai-sdlc-bot", solo(bad)); e != ErrFeedback {
			t.Error("malformed threads accepted", bad)
		}
	}
	if _, _, e := Triage(Config{}, testScope(), "ai-sdlc-bot", nil); e != ErrFeedback {
		t.Fatal("invalid policy accepted")
	}
}

// Contract: a manifest without verification (the built-in reference
// repositories) still protects a default harness: build, dependency, test
// and test-configuration files, so CheckDelta refuses them.
func TestManifestWithoutVerificationProtectsDefaultHarness(t *testing.T) {
	s := ManifestScope{Manifest: project.Manifest{Publication: project.Publication{Allow: []string{"**"}}}}
	for _, p := range []string{"package.json", "web/package-lock.json", "pom.xml", "go.sum", "requirements-dev.txt", "tests/js/utils-locale-fallback.test.js",
		"tests/ttl.test.mjs", "src/test/java/a/ATest.java", "web/static/ttl.spec.ts", "pkg/a_test.go", "tools/test_verify.py", "conftest.py",
		"jest.config.js", "tsconfig.base.json", "Makefile", "Dockerfile", ".mvn/wrapper/maven-wrapper.properties", "gradle/wrapper/gradle-wrapper.properties",
		"src/testdata/x.json", "a/__mocks__/b.js", "../x", "/etc/passwd", "a//b"} {
		if !s.Harness(p) {
			t.Errorf("%s not harness", p)
		}
	}
	for _, p := range []string{"quarkus-app/src/main/resources/META-INF/resources/js/utils.js", "web/static/ttl.js", "tools/verify_browser.py", "src/main/java/A.java", "README.md", "latest.txt"} {
		if s.Harness(p) {
			t.Errorf("%s is harness", p)
		}
	}
	if e := CheckDelta(s, []string{"web/static/ttl.js", "tests/ttl.test.mjs"}); e != ErrHarness {
		t.Fatal("default harness not enforced", e)
	}
	// With verification, the manifest's own harness decides.
	if testScope().Harness("Makefile") {
		t.Fatal("default harness applied over a verification block")
	}
}

// solo gives each thread a single comment by its first author.
func solo(threads []Thread) []Thread {
	out := append([]Thread{}, threads...)
	for i := range out {
		out[i].Comments, out[i].Authors, out[i].CommentIDs, out[i].Edited = 1, []string{out[i].Author}, []string{"PRRC_0"}, []bool{false}
	}
	return out
}

// withComments gives th the comment authors, node IDs PRRC_<i> and edit
// flags (edited: the indexes the forge reports edited).
func withComments(th Thread, comments int, authors []string, edited ...int) Thread {
	th.Comments, th.Authors = comments, authors
	th.CommentIDs, th.Edited = make([]string, len(authors)), make([]bool, len(authors))
	for i := range authors {
		th.CommentIDs[i] = "PRRC_" + strconv.Itoa(i)
	}
	for _, i := range edited {
		th.Edited[i] = true
	}
	return th
}

// Contract: a thread a person joined is not ai-sdlc's. A listed reviewer's
// thread with a maintainer's reply ("still wrong, don't merge") is
// CodeAuthor, so it is never answered or resolved, outdated or not; replies
// by listed actors and by ai-sdlc itself keep it ai-sdlc's; a thread whose
// participants cannot all be read (more than MaxThreadComments comments, a
// count that does not match, an account the forge no longer names) is a
// person's too.
func TestTriageTreatsThreadsWithHumanRepliesAsHumans(t *testing.T) {
	base := Thread{ID: "PRRT_t", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Outdated: true, Body: "vacuous assertion"}
	for name, c := range map[string]struct {
		comments int
		authors  []string
		// journaled are the comment IDs of ai-sdlc's sent replies; edited
		// the comment indexes the forge reports edited.
		journaled []string
		edited    []int
		code      string
	}{
		"bot only":             {1, []string{"coderabbitai"}, nil, nil, CodeOutdated},
		"bot and ai-sdlc":      {3, []string{"coderabbitai", "ai-sdlc-bot", "coderabbitai"}, []string{"PRRC_1"}, nil, CodeOutdated},
		"maintainer replied":   {2, []string{"coderabbitai", "maintainer"}, nil, nil, CodeAuthor},
		"maintainer later":     {3, []string{"coderabbitai", "ai-sdlc-bot", "maintainer"}, []string{"PRRC_1"}, nil, CodeAuthor},
		"deleted account":      {2, []string{"coderabbitai", ""}, nil, nil, CodeAuthor},
		"too many comments":    {MaxThreadComments + 1, []string{"coderabbitai"}, nil, nil, CodeAuthor},
		"count mismatch":       {2, []string{"coderabbitai"}, nil, nil, CodeAuthor},
		"no participants read": {0, nil, nil, nil, CodeAuthor},
		// An edited comment may carry anyone's words (an admin's "don't
		// merge" in a bot comment): the thread is a person's.
		"reviewer edited":       {2, []string{"coderabbitai", "coderabbitai"}, nil, []int{0}, CodeAuthor},
		"reviewer reply edited": {2, []string{"coderabbitai", "coderabbitai"}, nil, []int{1}, CodeAuthor},
		// The publication login is a person's account (gh-cli mode): a
		// comment by it is ai-sdlc's only when its ID is a journaled sent
		// reply and the forge does not report it edited.
		"self before any reply":       {2, []string{"coderabbitai", "ai-sdlc-bot"}, nil, nil, CodeAuthor},
		"operator reply after ours":   {3, []string{"coderabbitai", "ai-sdlc-bot", "ai-sdlc-bot"}, []string{"PRRC_1"}, nil, CodeAuthor},
		"two journaled self replies":  {3, []string{"coderabbitai", "ai-sdlc-bot", "ai-sdlc-bot"}, []string{"PRRC_1", "PRRC_2"}, nil, CodeOutdated},
		"our reply deleted, replaced": {2, []string{"coderabbitai", "ai-sdlc-bot"}, []string{"PRRC_9"}, nil, CodeAuthor},
		"our reply edited":            {2, []string{"coderabbitai", "ai-sdlc-bot"}, []string{"PRRC_1"}, []int{1}, CodeAuthor},
	} {
		th := withComments(base, c.comments, c.authors, c.edited...)
		th.SelfReplies = c.journaled
		if c.comments == MaxThreadComments+1 {
			authors := make([]string, MaxThreadComments+1)
			for i := range authors {
				authors[i] = "coderabbitai"
			}
			th = withComments(base, c.comments, authors)
		}
		_, sk, e := Triage(enabled(), testScope(), "ai-sdlc-bot", []Thread{th})
		if e != nil || len(sk) != 1 || sk[0].Code != c.code {
			t.Errorf("%s: %v %v", name, sk, e)
		}
	}
	// Without self, ai-sdlc's own replies count as a person's.
	th := withComments(base, 2, []string{"coderabbitai", "ai-sdlc-bot"})
	th.SelfReplies = []string{"PRRC_1"}
	if _, sk, _ := Triage(enabled(), testScope(), "", []Thread{th}); len(sk) != 1 || sk[0].Code != CodeAuthor {
		t.Error("unknown self", sk)
	}
	// Without self, an unnamed account is still nobody's.
	th = withComments(base, 2, []string{"coderabbitai", ""})
	if _, sk, _ := Triage(enabled(), testScope(), "", []Thread{th}); len(sk) != 1 || sk[0].Code != CodeAuthor {
		t.Error("unnamed account with unknown self", sk)
	}
	// Comment IDs and edit flags that do not cover every comment are
	// unreadable participants.
	th = withComments(base, 1, []string{"coderabbitai"})
	th.CommentIDs = nil
	if _, sk, _ := Triage(enabled(), testScope(), "ai-sdlc-bot", []Thread{th}); len(sk) != 1 || sk[0].Code != CodeAuthor {
		t.Error("missing comment IDs", sk)
	}
	th = withComments(base, 1, []string{"coderabbitai"})
	th.Edited = nil
	if _, sk, _ := Triage(enabled(), testScope(), "ai-sdlc-bot", []Thread{th}); len(sk) != 1 || sk[0].Code != CodeAuthor {
		t.Error("missing edit flags", sk)
	}
	if _, _, e := Triage(enabled(), testScope(), "bad login!", []Thread{th}); e != ErrFeedback {
		t.Error("malformed self accepted", e)
	}
}
