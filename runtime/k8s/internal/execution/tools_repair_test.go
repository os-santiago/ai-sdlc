package execution

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// candidateCluster keeps the candidate diff of each ConfigMap; its runs never
// report, which is enough to observe what a call would build and test.
type candidateCluster struct {
	countingCluster
	candidates []string
	runs       []map[string]any
}

func (c *candidateCluster) Create(ctx context.Context, object map[string]any) (string, string, error) {
	c.runs = append(c.runs, object)
	return c.countingCluster.Create(ctx, object)
}

func (c *candidateCluster) CreateConfigMap(ctx context.Context, object map[string]any) error {
	c.candidates = append(c.candidates, object["data"].(map[string]any)["candidate.diff"].(string))
	return c.countingCluster.CreateConfigMap(ctx, object)
}

type digestJournal struct {
	countingJournal
	digests []string
}

func (j *digestJournal) Begin(ctx context.Context, digest string) (int, error) {
	j.digests = append(j.digests, digest)
	return j.countingJournal.Begin(ctx, digest)
}

func toolBundle(files map[string]string) workspacebundle.Bundle {
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("b", 40), Files: []workspacebundle.File{}}
	for path, data := range files {
		b.Files = append(b.Files, workspacebundle.File{Path: path, Mode: 0644, Data: []byte(data)})
	}
	return b
}

// gitIn runs git in dir, failing the test on an error.
func gitIn(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	out, err := gitTry(t, dir, stdin, args...)
	if err != nil {
		t.Fatal(args, err, out)
	}
	return out
}

// gitTry runs git in dir and returns its combined output and error. The
// environment drops every inherited GIT_* variable, so an inherited GIT_DIR,
// GIT_WORK_TREE or GIT_INDEX_FILE cannot point it at another repository.
func gitTry(t *testing.T, dir, stdin string, args ...string) (string, error) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	command := exec.Command(git, append([]string{"-c", "core.quotePath=false", "-c", "core.autocrlf=false"}, args...)...)
	command.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME="+t.TempDir(), "LC_ALL=C")
	command.Stdin = strings.NewReader(stdin)
	out, err := command.CombinedOutput()
	return string(out), err
}

// checkout commits b as the only commit of a new repository.
func checkout(t *testing.T, b workspacebundle.Bundle) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range b.Files {
		path := filepath.Join(dir, f.Path)
		if os.MkdirAll(filepath.Dir(path), 0o755) != nil || os.WriteFile(path, f.Data, fs.FileMode(f.Mode)) != nil {
			t.Fatal("write", f.Path)
		}
	}
	gitIn(t, dir, "", "init", "-q", "--initial-branch=main")
	gitIn(t, dir, "", "add", "--force", "--all")
	gitIn(t, dir, "", "-c", "user.name=t", "-c", "user.email=t@e", "commit", "-q", "-m", "base")
	return dir
}

// generatorDiff is the diff the generator tools send (generatortools.
// GitCandidate): the workspace against the tree the generation started from.
func generatorDiff(t *testing.T, start workspacebundle.Bundle, workspace map[string]string) string {
	t.Helper()
	dir := checkout(t, start)
	for _, f := range start.Files {
		os.Remove(filepath.Join(dir, f.Path))
	}
	for path, data := range workspace {
		if os.WriteFile(filepath.Join(dir, path), []byte(data), 0o644) != nil {
			t.Fatal("write", path)
		}
	}
	gitIn(t, dir, "", "add", "-A")
	return gitIn(t, dir, "", "diff", "--cached", "--no-color", "--no-ext-diff", "--no-renames", "HEAD")
}

// The quarkus issue 23 shape (#988): attempt 1 changed HeroResource.java and
// its review asked for changes; the repair changes the same file again.
var (
	originalFiles = map[string]string{
		"rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/rest/HeroResource.java": "package hero;\n\nimport a;\n\nclass HeroResource {\n  int a;\n}\n",
		"rest-heroes/pom.xml": "<project/>\n",
	}
	parentFiles = map[string]string{
		"rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/rest/HeroResource.java": "package hero;\n\nimport a;\nimport b;\n\nclass HeroResource {\n  int a;\n  int b;\n}\n",
		"rest-heroes/pom.xml": "<project/>\n",
		"rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/rest/Added.java": "class Added {}\n",
	}
	repairedFiles = map[string]string{
		"rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/rest/HeroResource.java": "package hero;\n\nimport a;\nimport c;\n\nclass HeroResource {\n  int a;\n  int c;\n}\n",
		"rest-heroes/pom.xml": "<project><x/></project>\n",
	}
)

type toolGeneration struct {
	prepared Prepared
	original workspacebundle.Bundle
	start    workspacebundle.Bundle
}

// toolGenerationFixture is a generation with build_test whose workspace
// starts from start: a first attempt, a review repair or an external review
// round.
func toolGenerationFixture(t *testing.T, kind string, m project.Manifest) toolGeneration {
	t.Helper()
	original := toolBundle(originalFiles)
	start := original
	if kind != "first" {
		start = toolBundle(parentFiles)
	}
	sortBundle(&original)
	sortBundle(&start)
	originalRaw, _ := workspacebundle.Encode(original)
	startRaw, _ := workspacebundle.Encode(start)
	originalTree, _ := original.TreeDigest()
	startTree, _ := start.TreeDigest()
	profile := executor.Profile{Version: executor.ProfileVersion, Model: "fixture-model", MaxSteps: 8, MaxSeconds: 900, MaxTokens: 2048,
		ADevSHA256: strings.Repeat("a", 64), Tools: &executor.ToolProfile{Calls: 4, Seconds: 600}, MaxRepairs: 1}
	profileRaw, _ := json.Marshal(profile)
	now := time.Now()
	a := executor.Assignment{Version: executor.AssignmentVersion, WorkItemID: "11111111-1111-4111-8111-111111111111", Attempt: 1, Repository: "fixture/product",
		SourceSHA: strings.Repeat("b", 40), TreeSHA256: originalTree, ProfileSHA256: workspacebundle.Digest(profileRaw),
		AuthorityRevision: strings.Repeat("e", 64), IssueNumbers: []int{1}, Title: "Fixture", Body: "Synthetic.", AcceptanceCriteria: []string{"x"},
		ExpiresAt: now.Add(time.Hour).UnixMilli(), Tools: ToolSpecOf(m)}
	switch kind {
	case "repair":
		feedback := "Use c instead of b.\nVERDICT: request_changes"
		a.Attempt, a.TreeSHA256 = 2, startTree
		a.Repair = &repair.Assignment{Reference: repair.Reference{ParentCandidateID: "execution-" + strings.Repeat("1", 64),
			ParentReviewID: "review-" + strings.Repeat("2", 64), VerificationID: "verification-" + strings.Repeat("3", 64),
			FeedbackSHA256: strings.Repeat("4", 64), BehaviorSHA256: strings.Repeat("5", 64),
			ParentTreeSHA256: startTree, OriginalTreeSHA256: originalTree},
			Feedback: feedback, FinalSHA256: authority.Digest([]byte(feedback)), RemainingCalls: 3}
	case "external":
		items := []externalreview.Item{{Thread: "PRRT_a", Path: "rest-heroes/pom.xml", Line: 1, Text: "Add x."}}
		digest, err := externalreview.FeedbackDigest(items)
		if err != nil {
			t.Fatal(err)
		}
		a.Attempt, a.TreeSHA256 = 2, startTree
		a.ExternalReview = &externalreview.Assignment{Items: items, Lineage: externalreview.Lineage{Version: externalreview.LineageVersion,
			PublicationID: "publication-" + strings.Repeat("1", 64), ParentCandidateID: "execution-" + strings.Repeat("2", 64), Round: 1,
			BaseSHA: strings.Repeat("b", 40), ParentHeadSHA: strings.Repeat("d", 40), FeedbackSHA256: digest,
			StartedAt: now.UnixMilli(), DeadlineAt: now.Add(30 * time.Minute).UnixMilli()}}
	}
	raw, _ := json.Marshal(a)
	if _, err := executor.ParseAssignment(raw, workspacebundle.Digest(raw), now); err != nil {
		t.Fatal("fixture assignment", kind, err)
	}
	return toolGeneration{prepared: Prepared{assignment: raw, profile: profileRaw, source: startRaw, originalSource: originalRaw}, original: original, start: start}
}

func sortBundle(b *workspacebundle.Bundle) {
	sort.Slice(b.Files, func(i, j int) bool { return b.Files[i].Path < b.Files[j].Path })
}

// callTool runs one build_test call with diff through the real generatorTools
// hook and returns the published answer, the cluster and the journal.
func callTool(t *testing.T, g toolGeneration, m project.Manifest, diff string) (modelmailbox.Envelope, *candidateCluster, *digestJournal, tektontasks.ToolCall) {
	t.Helper()
	return callToolIn(t, g, m, diff, Placement{})
}

// callToolIn is callTool under an installation's executor placement.
func callToolIn(t *testing.T, g toolGeneration, m project.Manifest, diff string, placement Placement) (modelmailbox.Envelope, *candidateCluster, *digestJournal, tektontasks.ToolCall) {
	t.Helper()
	call := tektontasks.ToolCall{Tool: "build_test", Target: "rest-heroes", Diff: diff}
	payload, _ := json.Marshal(call)
	digest := m.Digest()
	load := func(context.Context) (PreparationInputs, Placement, error) {
		return PreparationInputs{Policy: authority.Policy{Repository: "fixture/product", ProjectSHA256: digest}}, placement, nil
	}
	request := toolRequest(1, string(payload))
	// The fixture's runs never finish: the call ends at its deadline.
	request.ExpiresAt = time.Now().Add(toolAnswerMargin + 300*time.Millisecond).UnixMilli()
	session := &fakeToolSession{requests: []modelmailbox.Envelope{request}}
	cluster, journal := &candidateCluster{}, &digestJournal{}
	hook, err := generatorTools(context.Background(), g.prepared, load, session, func() (tektontasks.Cluster, error) { return cluster, nil }, journal, nil)
	if err != nil || hook == nil {
		t.Fatal("hook", err)
	}
	if err := hook(context.Background()); err != nil || len(session.published) != 1 {
		t.Fatal("call", err, len(session.published))
	}
	return session.published[0], cluster, journal, call
}

func buildTestManifest() project.Manifest {
	return project.Manifest{Version: project.ManifestVersion, Repository: "fixture/product", BaseBranch: "main", Tekton: &project.Tekton{
		Modules: map[string]project.TektonModule{"rest-heroes": {Services: []string{"none"}}},
		Tools:   []project.TektonTool{{Name: "build_test", Pipeline: project.TektonMavenBuildTest}}}}
}

// In a repair or external review child, build_test sends the cumulative
// change against the original source, so the catalog's apply on the base
// commit takes it even where the repair edits a file the parent candidate
// already changed (#988). The journal binds the call as the generator sent
// it, and the candidate is the same for the same call.
func TestRepairToolCallsSendTheCumulativeDeltaAgainstTheBase(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	m := buildTestManifest()
	project.SetInstalled(&m)
	for _, kind := range []string{"repair", "external"} {
		g := toolGenerationFixture(t, kind, m)
		diff := generatorDiff(t, g.start, repairedFiles)
		base := checkout(t, g.original)
		// The defect: the start-tree diff alone is refused by git apply on
		// the base commit.
		if _, err := gitTry(t, base, diff, "apply", "--check", "-"); err == nil {
			t.Fatal(kind, "fixture: the start-tree diff applies to the base")
		}
		_, cluster, journal, call := callTool(t, g, m, diff)
		if len(cluster.candidates) != 1 || len(journal.digests) != 1 || journal.digests[0] != call.Digest() {
			t.Fatal(kind, "candidate or journal", len(cluster.candidates), journal.digests)
		}
		sent := cluster.candidates[0]
		if sent == diff {
			t.Fatal(kind, "the start-tree diff was sent unchanged")
		}
		// As the apply-candidate task applies it.
		gitIn(t, base, sent, "-c", "core.symlinks=false", "apply", "--index", "--whitespace=nowarn", "--check", "-")
		gitIn(t, base, sent, "-c", "core.symlinks=false", "apply", "--index", "--whitespace=nowarn", "-")
		for path, data := range repairedFiles {
			if got, err := os.ReadFile(filepath.Join(base, path)); err != nil || string(got) != data {
				t.Fatal(kind, "applied tree", path, string(got), err)
			}
		}
		if _, err := os.Stat(filepath.Join(base, "rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/rest/Added.java")); !os.IsNotExist(err) {
			t.Fatal(kind, "a file the repair deleted survived", err)
		}
		// The same delta capture records: the change from the original
		// source to the repair's workspace.
		current, err := candidate.ApplyGitDiff(g.start, diff)
		if err != nil {
			t.Fatal(err)
		}
		if want, _ := candidate.Patch(g.original, current, tektontasks.MaxCandidateBytes); sent != want {
			t.Fatal(kind, "sent candidate", sent, want)
		}
		if _, again, _, _ := callTool(t, g, m, diff); len(again.candidates) != 1 || again.candidates[0] != sent {
			t.Fatal(kind, "the candidate is not deterministic")
		}
		// Without edits yet, the run tests the parent candidate's tree.
		if _, empty, _, _ := callTool(t, g, m, ""); len(empty.candidates) != 1 || !strings.Contains(empty.candidates[0], "+import b;") {
			t.Fatal(kind, "an empty diff did not test the starting tree", empty.candidates)
		}
		// A diff that is not against the starting tree is refused before
		// any journal entry, ConfigMap or run.
		stale := generatorDiff(t, g.original, repairedFiles)
		answer, refusedCluster, refusedJournal, _ := callTool(t, g, m, stale)
		if answer.Status != 400 || !strings.Contains(string(answer.Payload), "does not apply to the tree this generation started from") ||
			refusedCluster.configMaps != 0 || refusedCluster.created != 0 || refusedJournal.begun != 0 {
			t.Fatal(kind, "stale diff", answer.Status, refusedCluster.configMaps, refusedJournal.begun)
		}
		// The prepared starting tree must be the assignment's; a mismatch is
		// the controller's fault, not the generator's.
		tampered := g
		tampered.prepared.source = tampered.prepared.originalSource
		if answer, refusedCluster, _, _ := callTool(t, tampered, m, diff); answer.Status != 500 || refusedCluster.configMaps != 0 {
			t.Fatal(kind, "starting tree that is not the assignment's", answer.Status)
		}
	}
}

// A first attempt starts from the base revision: its candidate is the
// generator's diff, byte for byte, and the journal binds the same call.
func TestFirstAttemptToolCallsSendTheGeneratorDiffUnchanged(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	m := buildTestManifest()
	project.SetInstalled(&m)
	g := toolGenerationFixture(t, "first", m)
	diff := generatorDiff(t, g.start, repairedFiles)
	_, cluster, journal, call := callTool(t, g, m, diff)
	if len(cluster.candidates) != 1 || cluster.candidates[0] != diff || journal.digests[0] != call.Digest() {
		t.Fatal("first attempt candidate changed", cluster.candidates)
	}
	if _, empty, _, _ := callTool(t, g, m, ""); len(empty.candidates) != 0 || empty.created != 1 {
		t.Fatal("a first attempt without changes runs the base revision without a candidate", empty.candidates, empty.created)
	}
	// Without prepared trees (never the case for a first attempt) nothing
	// changes either: the trees are read only for repairs.
	g.prepared.source, g.prepared.originalSource = nil, nil
	if _, bare, _, _ := callTool(t, g, m, diff); len(bare.candidates) != 1 || bare.candidates[0] != diff {
		t.Fatal("first attempt read the prepared trees")
	}
	if candidate.MaxGitDiffBytes != tektontasks.MaxCandidateBytes {
		t.Fatal("the tool diff bound differs from the catalog's candidate bound")
	}
}

// A generator build_test PipelineRun runs build-test under the installation's
// configured sandbox class, the one the CI admission policy is templated
// with: ai-sdlc-offline on kind (no class configured), the platform class on
// OpenShift (#1172: a hardcoded ai-sdlc-offline was refused there).
func TestGeneratorToolRunsUnderTheConfiguredSandboxRuntimeClass(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	m := buildTestManifest()
	project.SetInstalled(&m)
	for _, tc := range []struct {
		name      string
		placement Placement
		want      string
	}{
		{"kind", Placement{}, executor.DefaultRuntimeClass},
		{"kind explicit", Placement{RuntimeClass: "ai-sdlc-offline"}, "ai-sdlc-offline"},
		{"openshift", Placement{RuntimeClass: "kata"}, "kata"},
	} {
		g := toolGenerationFixture(t, "first", m)
		_, cluster, _, _ := callToolIn(t, g, m, generatorDiff(t, g.start, repairedFiles), tc.placement)
		if len(cluster.runs) == 0 {
			t.Fatal(tc.name, "no PipelineRun")
		}
		for _, run := range cluster.runs {
			specs, _ := run["spec"].(map[string]any)["taskRunSpecs"].([]any)
			if len(specs) != 1 {
				t.Fatal(tc.name, "taskRunSpecs", specs)
			}
			spec := specs[0].(map[string]any)
			pod := spec["podTemplate"].(map[string]any)
			if spec["pipelineTaskName"] != "build-test" || pod["runtimeClassName"] != tc.want {
				t.Fatal(tc.name, "build-test runtime class", spec["pipelineTaskName"], pod["runtimeClassName"], "want", tc.want)
			}
		}
	}
	if executor.DefaultRuntimeClass != "ai-sdlc-offline" {
		t.Fatal("the kind default class changed", executor.DefaultRuntimeClass)
	}
}

// A placement whose class is not a valid RuntimeClass name offers no tools.
func TestGeneratorToolsRefuseAnInvalidSandboxRuntimeClass(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	m := buildTestManifest()
	project.SetInstalled(&m)
	g := toolGenerationFixture(t, "first", m)
	digest := m.Digest()
	load := func(context.Context) (PreparationInputs, Placement, error) {
		return PreparationInputs{Policy: authority.Policy{Repository: "fixture/product", ProjectSHA256: digest}}, Placement{RuntimeClass: "Not_A_Class"}, nil
	}
	if _, err := generatorTools(context.Background(), g.prepared, load, &fakeToolSession{}, func() (tektontasks.Cluster, error) { return &candidateCluster{}, nil }, &digestJournal{}, nil); !errors.Is(err, ErrAuthority) {
		t.Fatal("invalid runtime class", err)
	}
}
