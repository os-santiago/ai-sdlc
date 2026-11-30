package execution

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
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
	if err := addContextPack(&a, quarkusWorkspace(), policy.ProjectSHA256); err != nil {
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
	if !strings.Contains(string(pod), `"--omit-shell-tool"`) || strings.Contains(scc, `"run_shell",`) || !strings.Contains(scc, `"denyCommands":["*"]`) {
		t.Fatal("the installed tool generation offers a shell", scc)
	}

	// Without the profile's tools there is no pack and no shell omission.
	plain := assignment()
	if err := addRepositoryContext(&plain, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	plain.Tools = nil
	before, _ := json.Marshal(plain)
	if err := addContextPack(&plain, quarkusWorkspace(), policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	if after, _ := json.Marshal(plain); string(after) != string(before) || strings.Contains(string(after), "contextPack") {
		t.Fatal("a generation without tools changed")
	}

	// The pack comes only from the manifest the authorizing policy binds.
	project.SetInstalled(nil)
	stopped := assignment()
	stopped.Tools = a.Tools
	err = addContextPack(&stopped, quarkusWorkspace(), policy.ProjectSHA256)
	var named interface{ AuthorityStep() string }
	if !errors.Is(err, ErrAuthority) || !errors.As(err, &named) || named.AuthorityStep() != "manifest" || stopped.ContextPack != nil {
		t.Fatal("a pack without the bound manifest", err)
	}
}
