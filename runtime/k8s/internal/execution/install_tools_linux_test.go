package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// recordingCluster keeps the PipelineRun the controller asks for and refuses
// it, so a call ends at once after proving it passed every controller check.
type recordingCluster struct {
	countingCluster
	runs []map[string]any
}

func (c *recordingCluster) Create(_ context.Context, run map[string]any) (string, string, error) {
	c.runs = append(c.runs, run)
	return "", "", errors.New("fixture: run recorded, not created")
}

// installedGeneratorTools loads what an installation with
// --generation-tool-calls renders (testdata, kept equal to the chart render by
// tools/test_generator_tools_install.py): the execution configuration through
// LoadRuntime and the bound manifest through project.Resolve.
func installedGeneratorTools(t *testing.T) (RuntimeConfig, []byte, []byte, authority.Policy) {
	t.Helper()
	var rendered struct {
		Profile json.RawMessage `json:"profile"`
		Model   json.RawMessage `json:"model"`
	}
	raw, err := os.ReadFile("testdata/generator-tools-install-config.json")
	if err != nil || json.Unmarshal(raw, &rendered) != nil {
		t.Fatal("rendered configuration fixture", err)
	}
	adev, err := os.ReadFile("../../deploy/helm/ai-sdlc-k8s-runtime/files/adev-profile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	image := "quay.io/os-santiago/ai-sdlc@sha256:" + strings.Repeat("a", 64)
	document, _ := json.Marshal(map[string]any{"version": "ai-sdlc.candidate-runtime/v1", "profile": rendered.Profile, "aDev": string(adev),
		"placement": map[string]any{"Namespace": "ai-sdlc-executors", "WorkerImage": image, "MailboxImage": image}, "model": rendered.Model})
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	config, profile, err := LoadRuntime(path)
	if err != nil {
		t.Fatal("the rendered execution configuration does not load", err)
	}
	manifestRaw, err := os.ReadFile("testdata/generator-tools-project.json")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := project.ParseManifest(manifestRaw)
	if err != nil {
		t.Fatal("manifest", err)
	}
	policy := authority.Policy{Repository: parsed.Repository, ProjectSHA256: parsed.Digest()}
	m, err := project.Resolve(policy, parsed.Canonical())
	if err != nil {
		t.Fatal("the bound manifest does not resolve", err)
	}
	project.SetInstalled(&m)
	t.Cleanup(func() { project.SetInstalled(nil) })
	return config, profile, adev, policy
}

func flagValue(t *testing.T, command []string, name string) int {
	t.Helper()
	i := slices.Index(command, name)
	if i < 0 || i+1 >= len(command) {
		t.Fatal("missing flag", name, command)
	}
	value, err := strconv.Atoi(command[i+1])
	if err != nil {
		t.Fatal(name, err)
	}
	return value
}

// An installation rendered with --generation-tool-calls 4 and a manifest
// declaring tekton.tools build_test offers the tool end to end: the assignment
// carries it, the SCC configuration loads the tools server and auto-approves
// it, the mailbox serves POST /v1/ai-sdlc/tools with the workload's flags, and
// the controller admits the relayed call and renders the sandboxed catalog run.
func TestInstalledGeneratorToolsAreOfferedAndAdmitted(t *testing.T) {
	config, profileRaw, adev, policy := installedGeneratorTools(t)
	// The fixture is live-shaped: 600 s model call windows in 900 s with 4
	// calls of 300 s (the installer warns that a second window does not fit).
	// LoadRuntime, which every component runs, must keep accepting it.
	if config.Profile.Tools == nil || *config.Profile.Tools != (executor.ToolProfile{Calls: 4, Seconds: 300}) ||
		config.Profile.CallSeconds != 600 || config.Profile.MaxSeconds != 900 {
		t.Fatal("profile tool budget", config.Profile.Tools, config.Profile.CallSeconds, config.Profile.MaxSeconds)
	}
	profileDigest := workspacebundle.Digest(profileRaw)

	// Preparation: the assignment's tools, exactly as prepare computes them.
	a := executor.Assignment{Version: executor.AssignmentVersion, WorkItemID: "11111111-1111-4111-8111-111111111111", Attempt: 1,
		Repository: policy.Repository, SourceSHA: strings.Repeat("b", 40), TreeSHA256: profileDigest, ProfileSHA256: profileDigest,
		AuthorityRevision: strings.Repeat("e", 64), IssueNumbers: []int{1}, Title: "Fixture", Body: "Synthetic.", AcceptanceCriteria: []string{"x"},
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	if err := addRepositoryContext(&a, policy.ProjectSHA256); err != nil {
		t.Fatal(err)
	}
	a.Tools = toolsForProfile(profileRaw, profileDigest, a.Tools)
	if a.Tools == nil || len(a.Tools.Tools) != 1 || a.Tools.Tools[0].Name != "build_test" ||
		!slices.Equal(a.Tools.Tools[0].Targets, []string{"rest-heroes", "rest-villains"}) {
		t.Fatal("assignment tools", a.Tools)
	}
	assignmentRaw, _ := json.Marshal(a)
	if _, err := executor.ParseAssignment(assignmentRaw, workspacebundle.Digest(assignmentRaw), time.Now()); err != nil {
		t.Fatal("assignment", err)
	}

	// Workload: the SCC configuration and the mailbox flags.
	w, err := executor.Compile(config.Placement.Namespace, config.Placement.WorkerImage, config.Placement.MailboxImage, "ai-sdlc-offline",
		assignmentRaw, profileRaw, adev, time.Now())
	if err != nil {
		t.Fatal("workload", err)
	}
	var scc struct {
		Permissions struct {
			AutoApprove []string `json:"autoApprove"`
		} `json:"permissions"`
		MCP struct {
			Servers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal([]byte(w.ConfigMap["data"].(map[string]any)["scc-config.json"].(string)), &scc); err != nil {
		t.Fatal(err)
	}
	server, ok := scc.MCP.Servers[executor.ToolServerName]
	if !ok || server.Command != "/executor" || len(server.Args) == 0 || server.Args[0] != "tools-mcp" ||
		!slices.Contains(scc.Permissions.AutoApprove, "mcp__"+executor.ToolServerName+"__build_test") {
		t.Fatal("SCC does not offer the tool", scc)
	}
	var pod struct {
		Spec struct {
			Containers []struct {
				Name    string   `json:"name"`
				Command []string `json:"command"`
			} `json:"containers"`
		} `json:"spec"`
	}
	encodedPod, _ := json.Marshal(w.Pod)
	if err := json.Unmarshal(encodedPod, &pod); err != nil {
		t.Fatal(err)
	}
	var mailboxCommand []string
	for _, c := range pod.Spec.Containers {
		if c.Name == "mailbox" {
			mailboxCommand = c.Command
		}
	}
	calls, wait := flagValue(t, mailboxCommand, "--tool-calls"), flagValue(t, mailboxCommand, "--tool-wait-seconds")
	if calls != 4 || wait != 300 {
		t.Fatal("mailbox tool flags", mailboxCommand)
	}

	// Mailbox: the route the tools server posts to, enabled as the
	// model-mailbox command enables it from those flags.
	attempt := mailboxCommand[slices.Index(mailboxCommand, "--attempt")+1]
	id := modelmailbox.Identity{Attempt: attempt, PodUID: "22222222-2222-4222-8222-222222222222"}
	store, err := modelmailbox.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	mailbox, err := modelmailbox.NewRestrictedServer(store, id, config.Profile.CallWindow(),
		modelmailbox.RequestLimits{Model: config.Profile.Model, MaxTokens: config.Profile.MaxTokens})
	if err != nil {
		t.Fatal(err)
	}
	if err := mailbox.EnableTools(modelmailbox.ToolLimits{MaxCalls: calls, Wait: time.Duration(wait) * time.Second}); err != nil {
		t.Fatal("mailbox refuses the installed tool limits", err)
	}
	httpServer := httptest.NewServer(mailbox)
	t.Cleanup(httpServer.Close)
	// Cleanups run in reverse: a failed assertion cancels the waiting call
	// first, so closing the server does not wait out the tool window.
	callCtx, cancelCall := context.WithCancel(context.Background())
	t.Cleanup(cancelCall)
	call := `{"tool":"build_test","target":"rest-villains","diff":"--- a/rest-villains/A\n+++ b/rest-villains/A\n@@ -1 +1 @@\n-a\n+b\n"}`
	answered := make(chan int, 1)
	go func() {
		request, err := http.NewRequestWithContext(callCtx, http.MethodPost, httpServer.URL+"/v1/ai-sdlc/tools", bytes.NewReader([]byte(call)))
		if err != nil {
			answered <- 0
			return
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			answered <- 0
			return
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		answered <- response.StatusCode
	}()
	var request modelmailbox.Envelope
	for deadline := time.Now().Add(5 * time.Second); ; {
		if request, err = store.ReadToolRequest(id); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the mailbox did not admit the tool call", err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Controller: the relayed call passes authorization and reaches the
	// cluster as the reviewed, sandboxed catalog run.
	load := func(context.Context) (PreparationInputs, Placement, error) {
		return PreparationInputs{Policy: policy, Profile: profileRaw, ADev: adev}, config.Placement, nil
	}
	session := &fakeToolSession{requests: []modelmailbox.Envelope{request}}
	cluster, journal := &recordingCluster{}, &countingJournal{}
	hook, err := generatorTools(context.Background(), Prepared{assignment: assignmentRaw, profile: profileRaw}, load, session,
		func() (tektontasks.Cluster, error) { return cluster, nil }, journal, nil)
	if err != nil || hook == nil {
		t.Fatal("the controller offers no tools", err)
	}
	if err := hook(context.Background()); err != nil {
		t.Fatal(err)
	}
	if journal.begun != 1 || cluster.configMaps != 1 || len(cluster.runs) != 1 || len(session.published) != 1 {
		t.Fatal("the admitted call did not reach the cluster", journal.begun, cluster.configMaps, len(cluster.runs), len(session.published))
	}
	encoded, _ := json.Marshal(cluster.runs[0])
	for _, want := range []string{`"name":"ai-sdlc-maven-build-test"`, `"value":"rest-villains"`, `"value":"postgres"`,
		`"serviceAccountName":"ai-sdlc-ci-runner"`, `"ai-sdlc-candidate-`} {
		if !bytes.Contains(encoded, []byte(want)) {
			t.Fatal("rendered run lacks", want, string(encoded))
		}
	}
	// Candidate code runs only in build-test, under the literal class and
	// priority the ai-sdlc-ci admission policy requires (not whatever a
	// constant says).
	var run struct {
		Spec struct {
			TaskRunSpecs []struct {
				PipelineTaskName string `json:"pipelineTaskName"`
				PodTemplate      struct {
					RuntimeClassName  string `json:"runtimeClassName"`
					PriorityClassName string `json:"priorityClassName"`
				} `json:"podTemplate"`
			} `json:"taskRunSpecs"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(encoded, &run); err != nil {
		t.Fatal(err)
	}
	sandboxed := false
	for _, spec := range run.Spec.TaskRunSpecs {
		if spec.PipelineTaskName == "build-test" {
			sandboxed = spec.PodTemplate.RuntimeClassName == "ai-sdlc-offline" && spec.PodTemplate.PriorityClassName == "ai-sdlc-ci-candidate"
		} else if spec.PodTemplate.RuntimeClassName != "" {
			t.Fatal("a fetch task got a runtime class", spec.PipelineTaskName)
		}
	}
	if !sandboxed {
		t.Fatal("build-test is not under ai-sdlc-offline with the candidate priority", string(encoded))
	}
	// The refused fixture run is answered with the fixed failure, through
	// the real mailbox, to the waiting generator.
	if session.published[0].Status != 500 {
		t.Fatal("answer status", session.published[0].Status)
	}
	if err := store.WriteToolResponse(id, session.published[0]); err != nil {
		t.Fatal(err)
	}
	if status := <-answered; status != 500 {
		t.Fatal("generator received", status)
	}
}
