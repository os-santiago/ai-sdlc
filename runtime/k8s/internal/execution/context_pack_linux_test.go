package execution

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/contextpack"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// quarkusWorkspace is a bundle shaped like the installed fixture's repository,
// with files outside its publication scope.
func quarkusWorkspace() workspacebundle.Bundle {
	files := map[string]string{
		"pom.xml":                 "<project/>\n",
		"rest-villains/pom.xml":   "<project/>\n",
		"rest-villains/README.md": "VillainResource docs\n",
		"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/VillainResource.java":      "class VillainResource {}\n",
		"rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/service/VillainService.java":    "class VillainService {}\n",
		"rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainResourceTests.java": "class VillainResourceTests {}\n",
		"rest-villains/src/main/resources/application.properties":                                          "quarkus.datasource.password=not-for-the-model\n",
		".github/workflows/VillainResource.yml":                                                            "on: push\n",
	}
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("b", 40), Files: []workspacebundle.File{}}
	for p, data := range files {
		b.Files = append(b.Files, workspacebundle.File{Path: p, Mode: 0644, Data: []byte(data)})
	}
	return b
}

// With the installed generator tools, preparation adds the context pack from
// the verified workspace within the manifest's publication scope, and the
// workload offers no shell; without tools neither changes.
func TestInstalledGeneratorToolsGetAContextPackAndNoShell(t *testing.T) {
	config, profileRaw, adev, policy := installedGeneratorTools(t)
	profileDigest := workspacebundle.Digest(profileRaw)
	assignment := func() executor.Assignment {
		return executor.Assignment{Version: executor.AssignmentVersion, WorkItemID: "11111111-1111-4111-8111-111111111111", Attempt: 1,
			Repository: policy.Repository, SourceSHA: strings.Repeat("b", 40), TreeSHA256: profileDigest, ProfileSHA256: profileDigest,
			AuthorityRevision: strings.Repeat("e", 64), IssueNumbers: []int{1}, Title: "VillainResource returns 500 for an unknown id",
			Body: "Look at application.properties and .github/workflows/VillainResource.yml too.", AcceptanceCriteria: []string{"404 for an unknown id"},
			ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	}
	a := assignment()
	if err := addRepositoryContext(&a, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	a.Tools = toolsForProfile(profileRaw, profileDigest, a.Tools)
	if err := addContextPack(context.Background(), &a, quarkusWorkspace(), contextpack.Focus{}, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	if a.ContextPack == nil {
		t.Fatal("no context pack")
	}
	var packed []string
	for _, f := range a.ContextPack.Files {
		packed = append(packed, f.Reason+":"+f.Path)
	}
	want := []string{"symbol:rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/VillainResource.java",
		"test:rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainResourceTests.java"}
	if !slices.Equal(packed, want) || len(a.ContextPack.Modules) != 1 || a.ContextPack.Modules[0].Path != "rest-villains" {
		t.Fatalf("pack %q %+v", packed, a.ContextPack.Modules)
	}
	raw, _ := json.Marshal(a)
	if strings.Contains(string(raw), "not-for-the-model") {
		t.Fatal("a file outside the publication scope was packed")
	}
	if _, err := executor.ParseAssignment(raw, workspacebundle.Digest(raw), time.Now()); err != nil {
		t.Fatal("assignment", err)
	}
	w, err := executor.Compile(config.Placement.Namespace, config.Placement.WorkerImage, config.Placement.MailboxImage, "ai-sdlc-offline", raw, profileRaw, adev, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pod, _ := json.Marshal(w.Pod)
	scc := w.ConfigMap["data"].(map[string]any)["scc-config.json"].(string)
	if !strings.Contains(string(pod), `"--tool-surface","ci"`) || strings.Contains(scc, `"run_shell",`) || !strings.Contains(scc, `"denyCommands":["*"]`) {
		t.Fatal("the installed tool generation offers a shell", scc)
	}

	// Without the profile's tools there is no pack and no shell omission.
	plain := assignment()
	if err := addRepositoryContext(&plain, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	plain.Tools = nil
	before, _ := json.Marshal(plain)
	if err := addContextPack(context.Background(), &plain, quarkusWorkspace(), contextpack.Focus{}, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	if after, _ := json.Marshal(plain); string(after) != string(before) || strings.Contains(string(after), "contextPack") {
		t.Fatal("a generation without tools changed")
	}

	// The pack comes only from the manifest the authorizing policy binds.
	project.SetInstalled(nil)
	stopped := assignment()
	stopped.Tools = a.Tools
	err = addContextPack(context.Background(), &stopped, quarkusWorkspace(), contextpack.Focus{}, policy.ProjectSHA256)
	var named interface{ AuthorityStep() string }
	if !errors.Is(err, ErrAuthority) || !errors.As(err, &named) || named.AuthorityStep() != "manifest" || stopped.ContextPack != nil {
		t.Fatal("a pack without the bound manifest", err)
	}
}

// packManifestFixture binds a manifest with Maven modules and a build_test
// tool to the fixture's policy, and gives the preparation profile a tool
// budget, so prepare offers generator tools.
func packManifestFixture(t *testing.T) func(*fixture) {
	return func(f *fixture) {
		m := project.Manifest{Version: project.ManifestVersion, Repository: f.Material.Policy.Repository, BaseBranch: "main",
			Publication: project.Publication{Allow: []string{"src/**"}, MaxChangedFiles: 8, MaxChangedBytes: 65536, MaxFileBytes: 32768},
			Tekton: &project.Tekton{Modules: map[string]project.TektonModule{"src": {Services: []string{}}},
				Tools: []project.TektonTool{{Name: "build_test", Pipeline: "maven-build-test"}}}}
		f.manifest = &m
		t.Cleanup(func() { project.SetInstalled(nil) })
		f.Material.Policy.ProjectSHA256 = m.Digest()
		f.command.AuthorityRevision = f.Material.Policy.Revision()
		f.seedReadiness(t)
		f.profileSeconds = 600
		f.profileTools = &executor.ToolProfile{Calls: 1, Seconds: 120}
		f.sourceOverride = &workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: f.command.SourceSHA, Files: []workspacebundle.File{
			{Path: "src/pom.xml", Mode: 0644, Data: []byte("<project/>\n")},
			{Path: "src/main/java/Document.java", Mode: 0644, Data: []byte("class Document {}\n")},
			{Path: "src/test/java/DocumentTest.java", Mode: 0644, Data: []byte("class DocumentTest {}\n")},
			{Path: "README.md", Mode: 0644, Data: []byte("Document outside the publication scope\n")},
		}}
	}
}

// prepare itself adds the pack to the assignment it persists, from the
// verified source, for a generation offered tools.
func TestPreparationAddsTheContextPack(t *testing.T) {
	f := newPreparationFixture(t, packManifestFixture(t))
	p, err := prepare(context.Background(), f.db, f.load, f.claim, f.source)
	if err != nil {
		t.Fatal(err)
	}
	raw := p.Assignment()
	a, err := executor.ParseAssignment(raw, workspacebundle.Digest(raw), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if a.Tools == nil || a.ContextPack == nil {
		t.Fatal("prepared tool generation without a pack", a.Tools)
	}
	var packed []string
	for _, f := range a.ContextPack.Files {
		packed = append(packed, f.Reason+":"+f.Path)
	}
	if !slices.Equal(packed, []string{"symbol:src/main/java/Document.java", "test:src/test/java/DocumentTest.java"}) {
		t.Fatalf("pack %q", packed)
	}
	// The module map lists the module's build file, roots and in-scope files
	// with their sizes; the out-of-scope README is neither listed nor counted.
	pack := a.ContextPack
	if pack.Version != contextpack.VersionMap || len(pack.Modules) != 1 || pack.Modules[0].Path != "src" || pack.Modules[0].Build != "src/pom.xml" ||
		!slices.Equal(pack.Modules[0].Roots, []string{"src/main/java", "src/test/java"}) || pack.Modules[0].MoreFiles != 0 || len(pack.Modules[0].Dirs) != 3 ||
		pack.Modules[0].Dirs[1].Path != "src/main/java" || pack.Modules[0].Dirs[1].Files[0] != (contextpack.Entry{Name: "Document.java", Bytes: len("class Document {}\n")}) {
		t.Fatalf("module map %+v", pack.Modules)
	}
	if raw, _ := json.Marshal(pack); strings.Contains(string(raw), "README") {
		t.Fatal("an out-of-scope file reached the map")
	}
}

// The pack and the tree digest come from the same bundle: a delta applied to
// the source (a repair) is what the pack describes, and the digest prepare
// checks against the repair's parent tree is that bundle's.
func TestBindWorkspacePacksTheTreeItBinds(t *testing.T) {
	_, profileRaw, _, policy := installedGeneratorTools(t)
	digest := workspacebundle.Digest(profileRaw)
	a := executor.Assignment{Repository: policy.Repository, Title: "VillainResource", Body: "x", AcceptanceCriteria: []string{"x"}, ProfileSHA256: digest}
	if err := addRepositoryContext(&a, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	a.Tools = toolsForProfile(profileRaw, digest, a.Tools)
	repaired := quarkusWorkspace()
	for i := range repaired.Files {
		if strings.HasSuffix(repaired.Files[i].Path, "/VillainResource.java") {
			repaired.Files[i].Data = []byte("class VillainResource { /* candidate */ }\n")
		}
	}
	if err := bindWorkspace(context.Background(), &a, repaired, contextpack.Focus{}, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	tree, _ := repaired.TreeDigest()
	if a.TreeSHA256 != tree || a.ContextPack == nil || a.ContextPack.Files[0].Content != "class VillainResource { /* candidate */ }\n" {
		t.Fatal("pack and tree from different bundles", a.TreeSHA256 == tree, a.ContextPack)
	}
}

// A repair's pack starts from its focus: the paths its review items name
// (here a test the parent candidate created, which the issue never names) and
// the files its parent changed, as they are in the workspace it receives.
func TestRepairPackStartsFromItemsAndParentChanges(t *testing.T) {
	_, profileRaw, _, policy := installedGeneratorTools(t)
	digest := workspacebundle.Digest(profileRaw)
	const created = "rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainEscapingTests.java"
	const changed = "rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/service/VillainService.java"
	a := executor.Assignment{Repository: policy.Repository, Title: "Escape villain names", Body: "Names are not escaped.", AcceptanceCriteria: []string{"escaped"}, ProfileSHA256: digest,
		ExternalReview: &externalreview.Assignment{Items: []externalreview.Item{{Thread: "PRRT_1", Path: created, Line: 3, Text: "Assert the escaped VillainResource output."}}}}
	if err := addRepositoryContext(&a, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	a.Tools = toolsForProfile(profileRaw, digest, a.Tools)
	workspace := quarkusWorkspace()
	workspace.Files = append(workspace.Files, workspacebundle.File{Path: created, Mode: 0644, Data: []byte("class VillainEscapingTests {}\n")})
	after := workspacebundle.File{Path: changed, Mode: 0644, Data: []byte("class VillainService { /* candidate */ }\n")}
	delta := candidate.Delta{Changes: []candidate.Change{{Path: "rest-villains/src/main/java/Removed.java"}, {Path: created, After: &workspace.Files[len(workspace.Files)-1]}, {Path: changed, After: &after}}}
	focus := repairFocus(a, delta)
	if !slices.Equal(focus.Paths, []string{created}) || !slices.Equal(focus.Changed, []string{created, changed}) || focus.Text != "Assert the escaped VillainResource output." {
		t.Fatalf("focus %+v", focus)
	}
	if err := bindWorkspace(context.Background(), &a, workspace, focus, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	var packed []string
	for _, f := range a.ContextPack.Files {
		packed = append(packed, f.Reason+":"+f.Path)
	}
	want := []string{"feedback:" + created,
		"feedback:rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/VillainResource.java",
		"changed:" + changed,
		"test:rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainResourceTests.java"}
	if !slices.Equal(packed, want) {
		t.Fatalf("pack %q", packed)
	}

	// A review repair's focus is its authenticated feedback text.
	reviewed := executor.Assignment{Repair: &repair.Assignment{Feedback: "VillainService.java still returns 500.\nVERDICT: request_changes"}}
	if f := repairFocus(reviewed, candidate.Delta{}); f.Text != reviewed.Repair.Feedback || len(f.Paths) != 0 || len(f.Changed) != 0 {
		t.Fatalf("review focus %+v", f)
	}
	// A verification repair's focus is its failure summary.
	failed := executor.Assignment{Repair: &repair.Assignment{VerificationFailure: &failuresummary.Summary{FailingTests: []string{"io.example.VillainResourceTests.unknownId"},
		CompilerErrors: []failuresummary.Location{{Path: changed, Line: 3, Column: 7}}}}}
	if f := repairFocus(failed, candidate.Delta{}); len(f.Paths) != 0 || !slices.Equal(f.Located, []string{changed}) || f.Text != "io.example.VillainResourceTests.unknownId" {
		t.Fatalf("verification focus %+v", f)
	}
	// A generation that is not a repair has no focus.
	if f := repairFocus(executor.Assignment{}, delta); len(f.Paths) != 0 || f.Text != "" || !slices.Equal(f.Changed, []string{created, changed}) {
		t.Fatalf("plain focus %+v", f)
	}
}

// A pack the selection cannot make valid stops at the named step
// "context-pack"; a cancelled preparation stays a plain authority stop.
func TestInvalidContextPackStopsAtANamedStep(t *testing.T) {
	var named interface{ AuthorityStep() string }
	err := contextPackStop(contextpack.ErrInvalid)
	if !errors.Is(err, ErrAuthority) || !errors.As(err, &named) || named.AuthorityStep() != "context-pack" {
		t.Fatal("invalid pack stop", err)
	}
	err = contextPackStop(context.Canceled)
	if err != ErrAuthority || errors.As(err, &named) {
		t.Fatal("cancelled preparation stop", err)
	}
}
