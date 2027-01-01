package podtransport

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	protocol "k8s.io/apimachinery/pkg/util/remotecommand"
)

const testsPodUID = "44444444-4444-4444-8444-444444444444"

func testsFixturePod() (repositorytests.Pod, []byte) {
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{{Path: "go.mod", Mode: 0o644, Data: []byte("module x\n")}}}
	raw, _ := workspacebundle.Encode(b)
	tree, _ := b.TreeDigest()
	return repositorytests.Pod{Namespace: VerifierNamespace,
		MailboxImage: "registry.example/mailbox@sha256:" + strings.Repeat("2", 64), RuntimeClass: executor.DefaultRuntimeClass, WorkItemID: "11111111-1111-4111-8111-111111111111",
		VerificationID: "verification-" + strings.Repeat("9", 64), Run: repositorytests.RunCandidate, SourceSHA: b.SourceSHA, TreeSHA256: tree,
		Verification: project.Verification{Image: "registry.example/go@sha256:" + strings.Repeat("3", 64), Command: []string{"go", "test", "./..."},
			TimeoutSeconds: 30, CPU: "1", Memory: "1Gi", EphemeralStorage: "1Gi", Network: "none", Result: project.Result{ExitCode: true},
			Repeat: 2, TestGlobs: []string{"**/*_test.go"}}}, raw
}

// testsCluster serves one pod whose status the test advances, the deny-all
// policy, the tests log and the two sidecar helpers.
type testsCluster struct {
	mu     sync.Mutex
	pod    core.Pod
	state  string // "pending", "running", "succeeded", "failed"
	log    string
	execs  [][]string
	reply  func(command []string) (string, bool)
	onExec func(command []string)
	// podFault, when set, answers the n-th pod GET (from 1): -1 drops the
	// connection, -2 serves the pod after 3.5 s, -3 answers nothing within
	// request's 5 s bound, another non-zero value is
	// written as the status, 0 serves the pod.
	podFault func(n int) int
	podGets  int
	// services, when set, adds manifest services to the fixture pod; each
	// one's status follows the transfer sidecar's unless service rewrites it.
	services []project.Service
	service  func(status core.ContainerStatus) core.ContainerStatus
	run      string // the fixture pod's run; "" is the candidate
	// edit, when set, rewrites the served pod's status last.
	edit func(pod *core.Pod)
	// plan, when set, rewrites the fixture pod before it is planned.
	plan func(p *repositorytests.Pod)
}

// testsFinishedAt is when the fixture's tests container ends; sidecars the
// kubelet stops afterwards finish one second later.
var testsFinishedAt = meta.NewTime(time.Unix(1_800_000_000, 0))

func (c *testsCluster) status(name, image, id string, state core.ContainerState) core.ContainerStatus {
	s := core.ContainerStatus{Name: name, State: state, Image: image}
	if id != "" {
		s.ContainerID = "containerd://" + strings.Repeat(id, 64)
		s.ImageID = image
	}
	return s
}

func (c *testsCluster) current(t *TestsRun) core.Pod {
	c.mu.Lock()
	defer c.mu.Unlock()
	pod := *t.resources.pod.DeepCopy()
	applyDefaults(&pod.Spec)
	pod.APIVersion, pod.Kind, pod.UID = "v1", "Pod", testsPodUID
	pod.Spec.NodeName = "node"
	init, tests := pod.Spec.InitContainers, pod.Spec.Containers[0]
	completed := core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}
	running := core.ContainerState{Running: &core.ContainerStateRunning{}}
	creating := core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}
	install := c.status("install-runner", init[0].Image, "a", completed)
	install.State.Terminated.ContainerID = install.ContainerID
	switch c.state {
	case "initializing":
		pod.Status.Phase = core.PodPending
		copying := c.status("install-runner", init[0].Image, "a", running)
		pod.Status.InitContainerStatuses = []core.ContainerStatus{copying, c.status("transfer", init[1].Image, "", creating)}
		pod.Status.ContainerStatuses = []core.ContainerStatus{c.status("tests", tests.Image, "", creating)}
	case "stopping":
		pod.Status.Phase = core.PodRunning
		transfer := c.status("transfer", init[1].Image, "b", core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 137, FinishedAt: meta.NewTime(testsFinishedAt.Add(time.Second))}})
		transfer.State.Terminated.ContainerID = transfer.ContainerID
		done := c.status("tests", tests.Image, "c", core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0, FinishedAt: testsFinishedAt}})
		done.State.Terminated.ContainerID = done.ContainerID
		pod.Status.InitContainerStatuses = []core.ContainerStatus{install, transfer}
		pod.Status.ContainerStatuses = []core.ContainerStatus{done}
	case "pending":
		pod.Status.Phase = core.PodPending
		pod.Status.InitContainerStatuses = []core.ContainerStatus{install, c.status("transfer", init[1].Image, "b", running)}
		pod.Status.ContainerStatuses = []core.ContainerStatus{c.status("tests", tests.Image, "", creating)}
	case "transfer-created", "tests-created", "tests-created-error":
		// The kubelet's created-but-not-started status: waiting with the
		// container ID and no reason (the image ID may still be empty).
		created := core.ContainerState{Waiting: &core.ContainerStateWaiting{}}
		pod.Status.Phase = core.PodPending
		pod.Status.InitContainerStatuses = []core.ContainerStatus{install, c.status("transfer", init[1].Image, "b", running)}
		pod.Status.ContainerStatuses = []core.ContainerStatus{c.status("tests", tests.Image, "c", created)}
		if c.state == "transfer-created" {
			pod.Status.InitContainerStatuses[1] = c.status("transfer", init[1].Image, "b", created)
			pod.Status.InitContainerStatuses[1].ImageID = ""
			pod.Status.ContainerStatuses = []core.ContainerStatus{c.status("tests", tests.Image, "", creating)}
		}
		if c.state == "tests-created-error" {
			pod.Status.ContainerStatuses[0].State.Waiting.Reason = "CreateContainerError"
		}
	case "running":
		pod.Status.Phase = core.PodRunning
		pod.Status.InitContainerStatuses = []core.ContainerStatus{install, c.status("transfer", init[1].Image, "b", running)}
		pod.Status.ContainerStatuses = []core.ContainerStatus{c.status("tests", tests.Image, "c", running)}
	case "succeeded", "failed":
		pod.Status.Phase = core.PodSucceeded
		transfer := c.status("transfer", init[1].Image, "b", core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0, FinishedAt: meta.NewTime(testsFinishedAt.Add(time.Second))}})
		transfer.State.Terminated.ContainerID = transfer.ContainerID
		done := c.status("tests", tests.Image, "c", core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0, FinishedAt: testsFinishedAt}})
		done.State.Terminated.ContainerID = done.ContainerID
		if c.state == "failed" {
			pod.Status.Phase = core.PodFailed
			done.State.Terminated.ExitCode = 1
		}
		pod.Status.InitContainerStatuses = []core.ContainerStatus{install, transfer}
		pod.Status.ContainerStatuses = []core.ContainerStatus{done}
	}
	// Manifest services follow the transfer sidecar's state unless the test
	// overrides them.
	for _, sidecar := range init[min(2, len(init)):] {
		status := core.ContainerStatus{Name: sidecar.Name, Image: sidecar.Image, State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}}
		for _, transfer := range pod.Status.InitContainerStatuses {
			if transfer.Name == "transfer" {
				status = transfer
				status.Name, status.Image = sidecar.Name, sidecar.Image
				if status.ImageID != "" {
					status.ImageID = sidecar.Image
				}
				if status.State.Terminated != nil {
					terminated := *status.State.Terminated
					status.State.Terminated = &terminated
				}
			}
		}
		if c.service != nil {
			status = c.service(status)
		}
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, status)
	}
	if c.edit != nil {
		c.edit(&pod)
	}
	return pod
}

func testsServer(t *testing.T, c *testsCluster) *TestsRun {
	t.Helper()
	p, source := testsFixturePod()
	p.Verification.Services = c.services
	if c.run != "" {
		p.Run = c.run
	}
	if c.plan != nil {
		c.plan(&p)
	}
	var run *TestsRun
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/networkpolicies"):
			policy := networking.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "deny-all", Namespace: VerifierNamespace}, Spec: networking.NetworkPolicySpec{PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress, networking.PolicyTypeEgress}}}
			writeResource(w, 200, networking.NetworkPolicyList{Items: []networking.NetworkPolicy{policy}})
		case strings.HasSuffix(r.URL.Path, "/log"):
			if r.URL.Query().Get("container") != "tests" {
				t.Error("log of another container")
			}
			_, _ = w.Write([]byte(c.log))
		case strings.HasSuffix(r.URL.Path, "/exec"):
			if r.URL.Query().Get("container") != "transfer" {
				t.Error("helper outside the transfer sidecar")
			}
			command := r.URL.Query()["command"]
			c.mu.Lock()
			c.execs = append(c.execs, command)
			c.mu.Unlock()
			conn, err := (&websocket.Upgrader{Subprotocols: []string{protocol.StreamProtocolV5Name}}).Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			if r.URL.Query().Get("stdin") == "true" {
				sourceInput(t, conn)
			}
			if c.onExec != nil {
				c.onExec(command)
			}
			out, ok := c.reply(command)
			workspaceReply(conn, []byte(out), ok)
		default:
			if c.podFault != nil {
				c.mu.Lock()
				c.podGets++
				n := c.podGets
				c.mu.Unlock()
				switch fault := c.podFault(n); {
				case fault == -2:
					time.Sleep(3500 * time.Millisecond) // slow but valid answer
				case fault == -3:
					time.Sleep(6 * time.Second) // past request's 5 s bound: the attempt times out
					return
				case fault == -1:
					if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
						_ = conn.Close()
					}
					return
				case fault != 0:
					w.WriteHeader(fault)
					return
				}
			}
			writeResource(w, 200, c.current(run))
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{APIServer: server.URL, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), BearerToken: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	run, err = PlanTestsRun(client, p, RuntimeClassAdmission{}, source, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func honestReply(p repositorytests.Pod, source []byte) func([]string) (string, bool) {
	return func(command []string) (string, bool) {
		if command[1] == "import" {
			raw, _ := json.Marshal(map[string]any{"imported": true, "files": 1, "sourceSHA": p.SourceSHA, "bundleSHA256": workspacebundle.Digest(source)})
			return string(raw), true
		}
		return "", true
	}
}

func TestTestsRunImportsReadiesAndReadsOneResult(t *testing.T) {
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: honestReply(p, source), log: `{"exitCode":0}` + "\n" + `{"exitCode":0}` + "\n"}
	c.onExec = func(command []string) {
		if command[1] == "ready" {
			c.mu.Lock()
			c.state = "succeeded"
			c.mu.Unlock()
		}
	}
	run := testsServer(t, c)
	if _, _, err := run.ReadResult(context.Background(), testsPodUID); err == nil {
		t.Fatal("a result read before Prepare")
	}
	if err := run.Prepare(context.Background(), testsPodUID); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"/workspace-transfer", "import", "--pod-uid", testsPodUID, "--source-sha", p.SourceSHA, "--digest", workspacebundle.Digest(source)},
		{"/workspace-transfer", "ready", "--pod-uid", testsPodUID, "--source-sha", p.SourceSHA, "--tree-sha256", p.TreeSHA256},
	}
	if !reflect.DeepEqual(c.execs, want) {
		t.Fatal("helpers", c.execs)
	}
	got, raw, err := run.ReadResult(context.Background(), testsPodUID)
	if err != nil || len(got) != 2 || got[1].ExitCode != 0 || string(raw) != c.log {
		t.Fatal("result", got, string(raw), err)
	}
	if run.Prepare(context.Background(), testsPodUID) == nil {
		t.Fatal("a second Prepare ran helpers again")
	}
}

func TestTestsRunToleratesInitCopyAndSidecarStopOrder(t *testing.T) {
	p, source := testsFixturePod()
	c := &testsCluster{state: "initializing", reply: honestReply(p, source), log: strings.Repeat(`{"exitCode":0}`+"\n", 2)}
	run := testsServer(t, c)
	go func() {
		time.Sleep(400 * time.Millisecond)
		c.mu.Lock()
		c.state = "pending"
		c.mu.Unlock()
		time.Sleep(400 * time.Millisecond)
		c.mu.Lock()
		c.state = "running"
		c.mu.Unlock()
	}()
	if err := run.Prepare(context.Background(), testsPodUID); err != nil {
		t.Fatal("the init copy or a waiting sidecar failed Prepare", err)
	}
	c.mu.Lock()
	c.state = "stopping"
	c.mu.Unlock()
	go func() {
		time.Sleep(400 * time.Millisecond)
		c.mu.Lock()
		c.state = "succeeded"
		c.mu.Unlock()
	}()
	if _, _, err := run.ReadResult(context.Background(), testsPodUID); err != nil {
		t.Fatal("a sidecar stopped before the phase changed failed the run", err)
	}
}

func TestTestsRunRefusesAmbiguousResultsAndFailedPods(t *testing.T) {
	for name, log := range map[string]string{
		"one line":      `{"exitCode":0}` + "\n",
		"three lines":   strings.Repeat(`{"exitCode":0}`+"\n", 3),
		"no newline":    `{"exitCode":0}` + "\n" + `{"exitCode":0}`,
		"not a result":  `{"exitCode":0}` + "\nok\n",
		"carriage":      `{"exitCode":0}` + "\r\n" + `{"exitCode":0}` + "\n",
		"empty line":    `{"exitCode":0}` + "\n\n",
		"oversized":     strings.Repeat("x", 2*(repositorytests.MaxResultBytes+1)+1),
		"missing field": `{"exitCode":0}` + "\n" + `{"tests":{}}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			p, source := testsFixturePod()
			c := &testsCluster{state: "running", reply: honestReply(p, source), log: log}
			run := testsServer(t, c)
			if err := run.Prepare(context.Background(), testsPodUID); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			c.state = "succeeded"
			c.mu.Unlock()
			if _, _, err := run.ReadResult(context.Background(), testsPodUID); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: honestReply(p, source), log: `{"exitCode":0}` + "\n"}
	run := testsServer(t, c)
	if err := run.Prepare(context.Background(), testsPodUID); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.state = "failed"
	c.mu.Unlock()
	if _, _, err := run.ReadResult(context.Background(), testsPodUID); err == nil {
		t.Fatal("a failed pod's log accepted")
	}
}

// Issue #1303: a runner that stopped repeating after a killed repetition
// writes fewer lines; they are accepted only when the last one, and no
// other, carries the runner's kill mark.
func TestTestsRunAcceptsFewerLinesOnlyAfterAKill(t *testing.T) {
	read := func(log string) ([]repositorytests.Run, error) {
		p, source := testsFixturePod()
		c := &testsCluster{state: "running", reply: honestReply(p, source), log: log}
		run := testsServer(t, c)
		if err := run.Prepare(context.Background(), testsPodUID); err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		c.state = "succeeded"
		c.mu.Unlock()
		got, _, err := run.ReadResult(context.Background(), testsPodUID)
		return got, err
	}
	for log, kill := range map[string]string{
		`{"exitCode":124,"timedOut":true}` + "\n":                           repositorytests.VerificationTimeout,
		`{"exitCode":137,"outOfMemory":true}` + "\n":                        repositorytests.VerificationOutOfMemory,
		`{"exitCode":0}` + "\n" + `{"exitCode":124,"timedOut":true}` + "\n": repositorytests.VerificationTimeout,
	} {
		if got, err := read(log); err != nil || got[len(got)-1].InfrastructureKill() != kill {
			t.Fatal("refused", log, err)
		}
	}
	for name, log := range map[string]string{
		"one line without a kill":   `{"exitCode":124}` + "\n",
		"kill before the last line": `{"exitCode":124,"timedOut":true}` + "\n" + `{"exitCode":0}` + "\n",
		"mark on another exit code": `{"exitCode":1,"timedOut":true}` + "\n",
		// One line more than the repetitions, each valid, the last one
		// killed: only the upper bound on the line count refuses it.
		"runs+1 lines ending in a kill":                strings.Repeat(`{"exitCode":0}`+"\n", 2) + `{"exitCode":124,"timedOut":true}` + "\n",
		"runs+1 lines ending in an out-of-memory kill": strings.Repeat(`{"exitCode":0}`+"\n", 2) + `{"exitCode":137,"outOfMemory":true}` + "\n",
	} {
		if _, err := read(log); err == nil {
			t.Fatal("accepted", name)
		}
	}
	// The fixture repeats twice: runs+1 is three lines.
	if p, _ := testsFixturePod(); repositorytests.Repetitions(p.Run, p.Verification) != 2 {
		t.Fatal("fixture repetitions", repositorytests.Repetitions(p.Run, p.Verification))
	}
}

func TestTestsRunRefusesABadImportAndNeverReadiesIt(t *testing.T) {
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: func(command []string) (string, bool) {
		if command[1] == "import" {
			raw, _ := json.Marshal(map[string]any{"imported": true, "files": 2, "sourceSHA": p.SourceSHA, "bundleSHA256": workspacebundle.Digest(source)})
			return string(raw), true
		}
		return "", true
	}}
	run := testsServer(t, c)
	if run.Prepare(context.Background(), testsPodUID) == nil {
		t.Fatal("a wrong receipt accepted")
	}
	if len(c.execs) != 1 {
		t.Fatal("ready ran after a refused import", c.execs)
	}
}

func TestPlanTestsRunRefusesAnotherTreeOrNamespace(t *testing.T) {
	p, source := testsFixturePod()
	client, _ := NewClient(Config{APIServer: "https://127.0.0.1:1", CA: nil, BearerToken: strings.Repeat("x", 32)})
	if client == nil {
		client = &Client{}
	}
	other := p
	other.TreeSHA256 = strings.Repeat("f", 64)
	if _, err := PlanTestsRun(client, other, RuntimeClassAdmission{}, source, time.Now().Add(time.Minute)); err == nil {
		t.Fatal("a bundle for another tree accepted")
	}
	other = p
	other.Namespace = "default"
	if _, err := PlanTestsRun(client, other, RuntimeClassAdmission{}, source, time.Now().Add(time.Minute)); err == nil {
		t.Fatal("a namespace without the deny-all policy accepted")
	}
	if _, err := PlanTestsRun(client, p, RuntimeClassAdmission{}, source, time.Now().Add(-time.Second)); err == nil {
		t.Fatal("an expired run accepted")
	}
}

func TestTestsRunNamesTheStepThatStopped(t *testing.T) {
	p, source := testsFixturePod()
	honest := honestReply(p, source)
	step := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !errors.Is(err, ErrTransport) || TestsStep(err) != want || !KnownTestsStep(want) {
			t.Fatal("step", TestsStep(err), "want", want, err)
		}
	}
	t.Run("observe-uid", func(t *testing.T) {
		run := testsServer(t, &testsCluster{state: "running", reply: honest})
		_, err := run.Status(context.Background(), "not-a-uid")
		step(t, err, "observe-uid")
	})
	t.Run("observe-phase", func(t *testing.T) {
		run := testsServer(t, &testsCluster{state: "failed", reply: honest})
		_, err := run.Status(context.Background(), testsPodUID)
		step(t, err, "observe-phase")
	})
	t.Run("import-before-state", func(t *testing.T) {
		run := testsServer(t, &testsCluster{state: "pending", reply: honest})
		step(t, run.Import(context.Background(), testsPodUID), "import-before-state")
		// Import runs at most once.
		step(t, run.Import(context.Background(), testsPodUID), "import-repeat")
	})
	t.Run("import-before-observe-phase", func(t *testing.T) {
		run := testsServer(t, &testsCluster{state: "failed", reply: honest})
		step(t, run.Import(context.Background(), testsPodUID), "import-before-observe-phase")
	})
	t.Run("import-receipt", func(t *testing.T) {
		run := testsServer(t, &testsCluster{state: "running", reply: func(command []string) (string, bool) {
			if command[1] == "import" {
				return `{"imported":false}`, true
			}
			return "", true
		}})
		step(t, run.Import(context.Background(), testsPodUID), "import-receipt")
	})
	t.Run("import-after-state", func(t *testing.T) {
		c := &testsCluster{state: "running", reply: honest}
		c.onExec = func(command []string) {
			c.mu.Lock()
			c.state = "pending"
			c.mu.Unlock()
		}
		run := testsServer(t, c)
		step(t, run.Import(context.Background(), testsPodUID), "import-after-state")
	})
	// Output from ready exceeds its zero output bound: the exchange fails.
	t.Run("ready-transfer-request", func(t *testing.T) {
		run := testsServer(t, &testsCluster{state: "running", reply: func(command []string) (string, bool) {
			if command[1] == "ready" {
				return "unexpected", true
			}
			return honest(command)
		}})
		step(t, run.Import(context.Background(), testsPodUID), "ready-transfer-request")
	})
	t.Run("ready-after-observe-phase", func(t *testing.T) {
		c := &testsCluster{state: "running", reply: honest}
		c.onExec = func(command []string) {
			if command[1] == "ready" {
				c.mu.Lock()
				c.state = "failed"
				c.mu.Unlock()
			}
		}
		run := testsServer(t, c)
		step(t, run.Import(context.Background(), testsPodUID), "ready-after-observe-phase")
	})
}

func TestTestsStepsAreBounded(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for want, err := range map[string]error{
		"import-transfer-permission":     testsFailure(exchangeStep("import-transfer", context.Background(), ErrPermission), ErrPermission),
		"import-transfer-timeout":        testsFailure(exchangeStep("import-transfer", canceled, ErrTransport), ErrTransport),
		"ready-transfer-request":         testsFailure(exchangeStep("ready-transfer", context.Background(), ErrTransport), ErrTransport),
		"import-before-observe-request":  importFailure("import-before", testsFailure(requestStep("observe", ErrTransport), ErrTransport)),
		"ready-after-observe-permission": importFailure("ready-after", testsFailure(requestStep("observe", ErrPermission), ErrPermission)),
	} {
		if TestsStep(err) != want {
			t.Fatal("step", TestsStep(err), want)
		}
	}
	// Import still stops with ErrTransport, as it always has.
	if err := importFailure("ready-after", testsFailure("observe-permission", ErrPermission)); !errors.Is(err, ErrTransport) || errors.Is(err, ErrPermission) {
		t.Fatal("import stop changed", err)
	}
	if err := testsFailure("observe-permission", ErrPermission); !errors.Is(err, ErrPermission) {
		t.Fatal("observation cause lost", err)
	}
	for _, step := range []string{"", "observe", "observe-other", "import-before-observe-uid-x", "ready-transfer-exit", "candidate-observe-request", "import-transfer"} {
		if KnownTestsStep(step) || TestsStep(testsFailure(step, ErrTransport)) != "" {
			t.Fatal("unbounded step accepted", step)
		}
	}
}

func TestTestsRunAcceptsTheKubeletCreatedState(t *testing.T) {
	p, source := testsFixturePod()
	c := &testsCluster{state: "transfer-created", reply: honestReply(p, source), log: strings.Repeat(`{"exitCode":0}`+"\n", 2)}
	run := testsServer(t, c)
	for _, state := range []string{"transfer-created", "tests-created"} {
		c.mu.Lock()
		c.state = state
		c.mu.Unlock()
		if status, err := run.Status(context.Background(), testsPodUID); err != nil || status.Ready || status.Succeeded {
			t.Fatal("created container refused or taken as ready", state, err)
		}
	}
	go func() {
		time.Sleep(400 * time.Millisecond)
		c.mu.Lock()
		c.state = "running"
		c.mu.Unlock()
	}()
	if err := run.Prepare(context.Background(), testsPodUID); err != nil {
		t.Fatal("a created tests container failed Prepare", err)
	}
	// A waiting container with an ID and a reason is a failed start.
	c2 := &testsCluster{state: "tests-created-error", reply: honestReply(p, source)}
	run2 := testsServer(t, c2)
	if _, err := run2.Status(context.Background(), testsPodUID); !errors.Is(err, ErrTransport) || TestsStep(err) != "observe-container" {
		t.Fatal("failed start accepted", err)
	}
}

// One dropped connection or 429/5xx answer while observing the pod is
// repeated within the observation's bound (evaluation battery 28 stopped a
// verification at baseline-observe-request); a refusal is not, and a
// persistent failure is still named observe-request.
func TestTestsRunObservationRetriesTransientFailures(t *testing.T) {
	p, source := testsFixturePod()
	honest := honestReply(p, source)
	for _, which := range []string{"dropped", "503", "429", "slow", "timeout", "forbidden", "always-dropped"} {
		t.Run(which, func(t *testing.T) {
			c := &testsCluster{state: "running", reply: honest, podFault: func(n int) int {
				switch {
				case which == "slow" && n == 1:
					return -2
				case which == "timeout" && n == 1:
					return -3
				case which == "always-dropped", which == "dropped" && n == 1:
					return -1
				case which == "503" && n == 1:
					return 503
				case which == "429" && n == 1:
					return 429
				case which == "forbidden":
					return 403
				}
				return 0
			}}
			run := testsServer(t, c)
			started := time.Now()
			status, err := run.Status(context.Background(), testsPodUID)
			if time.Since(started) > observeRetryWindow+6*time.Second {
				t.Fatal("observation exceeded its bound")
			}
			switch which {
			case "forbidden":
				if TestsStep(err) != "observe-permission" || c.podGets != 1 {
					t.Fatalf("refusal retried or misnamed: %q gets=%d", TestsStep(err), c.podGets)
				}
			case "always-dropped":
				if TestsStep(err) != "observe-request" || c.podGets < 2 {
					t.Fatalf("persistent failure %q gets=%d", TestsStep(err), c.podGets)
				}
			case "timeout":
				// A timed-out attempt used up the window on its own; the
				// read still gets another attempt (battery 29).
				if err != nil || !status.Ready || c.podGets != 2 {
					t.Fatalf("timed-out read not retried: %v gets=%d", err, c.podGets)
				}
			case "slow":
				// A slow answer within request's own 5 s bound is not cut
				// short by the retry window.
				if err != nil || !status.Ready || c.podGets != 1 {
					t.Fatalf("slow valid answer refused: %v gets=%d", err, c.podGets)
				}
			default:
				if err != nil || !status.Ready {
					t.Fatalf("transient failure not retried: %v", err)
				}
			}
		})
	}
}

// An empty tree stays an empty, encodable tree after planning: the copy
// must not turn its file list into nil.
func TestPlanTestsRunTreeKeepsAnEmptyTree(t *testing.T) {
	p, _ := testsFixturePod()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	client, err := NewClient(Config{APIServer: server.URL, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), BearerToken: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	tree := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: p.SourceSHA, Files: []workspacebundle.File{}}
	digest, err := tree.TreeDigest()
	if err != nil {
		t.Fatal(err)
	}
	p.TreeSHA256 = digest
	run, err := PlanTestsRunTree(client, p, RuntimeClassAdmission{}, tree, time.Now().Add(time.Minute))
	if err != nil || run.tree.Files == nil {
		t.Fatal("empty tree lost", err)
	}
	if _, err := workspacebundle.Encode(run.tree); err != nil {
		t.Fatal("planned empty tree no longer encodes", err)
	}
}

// Each refused container status names its role and condition (issue 950):
// the stop stays observe-container, and the detail never carries the pod's
// own names, reasons or messages.
func TestTestsRunNamesTheRefusedContainerAndCondition(t *testing.T) {
	p, source := testsFixturePod()
	honest := honestReply(p, source)
	// status returns the named status of the served pod.
	status := func(pod *core.Pod, name string) *core.ContainerStatus {
		for i := range pod.Status.InitContainerStatuses {
			if pod.Status.InitContainerStatuses[i].Name == name {
				return &pod.Status.InitContainerStatuses[i]
			}
		}
		for i := range pod.Status.ContainerStatuses {
			if pod.Status.ContainerStatuses[i].Name == name {
				return &pod.Status.ContainerStatuses[i]
			}
		}
		t.Fatal("no status", name)
		return nil
	}
	terminate := func(name string, exit int32, reason string) func(*core.Pod) {
		return func(pod *core.Pod) {
			s := status(pod, name)
			s.State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: exit, Reason: reason, Message: "free text " + reason, ContainerID: s.ContainerID}}
		}
	}
	message := func(name string, exit int32, text string) func(*core.Pod) {
		return func(pod *core.Pod) {
			s := status(pod, name)
			s.State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: exit, Reason: "Error", Message: text, ContainerID: s.ContainerID}}
		}
	}
	cases := []struct {
		name, state string
		edit        func(*core.Pod)
		services    bool
		detail      string
	}{
		{"tests OOM-killed", "running", terminate("tests", 137, "OOMKilled"), false, "tests:oom-killed"},
		{"tests OOM-killed, exit code 1", "running", terminate("tests", 1, "OOMKilled"), false, "tests:oom-killed"},
		{"tests SIGTERM", "running", terminate("tests", 143, "Error"), false, "tests:signal"},
		{"tests SIGKILL", "running", terminate("tests", 137, "Error"), false, "tests:signal"},
		{"tests failed", "running", terminate("tests", 1, "Error"), false, "tests:exit-nonzero"},
		{"tests other container's exit", "running", func(pod *core.Pod) {
			terminate("tests", 0, "Completed")(pod)
			status(pod, "tests").State.Terminated.ContainerID = "containerd://" + strings.Repeat("d", 64)
		}, false, "tests:unexpected-state"},
		// Another container's signal or OOM kill is never this one's.
		{"tests other container's signal", "running", func(pod *core.Pod) {
			terminate("tests", 137, "Error")(pod)
			status(pod, "tests").State.Terminated.ContainerID = "containerd://" + strings.Repeat("d", 64)
		}, false, "tests:unexpected-state"},
		{"tests other container's OOM kill", "running", func(pod *core.Pod) {
			terminate("tests", 137, "OOMKilled")(pod)
			status(pod, "tests").State.Terminated.ContainerID = ""
		}, false, "tests:unexpected-state"},
		{"install-runner other container's failure", "running", func(pod *core.Pod) {
			terminate("install-runner", 1, "Error")(pod)
			status(pod, "install-runner").State.Terminated.ContainerID = "containerd://" + strings.Repeat("e", 64)
		}, false, "install-runner:unexpected-state"},
		{"tests failed start", "tests-created-error", nil, false, "tests:unexpected-state"},
		{"tests restarted", "running", func(pod *core.Pod) { status(pod, "tests").RestartCount = 1 }, false, "tests:restarted"},
		// A restart names its own previous termination's OOM kill or signal,
		// only when that termination carries an earlier instance's ID.
		{"transfer restarted after an OOM kill", "running", func(pod *core.Pod) {
			s := status(pod, "transfer")
			s.RestartCount = 1
			s.LastTerminationState = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled", ContainerID: "containerd://" + strings.Repeat("e", 64)}}
		}, false, "transfer:restarted-oom-killed"},
		{"transfer restarted after a signal", "running", func(pod *core.Pod) {
			s := status(pod, "transfer")
			s.RestartCount = 1
			s.LastTerminationState = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 143, Reason: "Error", ContainerID: "containerd://" + strings.Repeat("e", 64)}}
		}, false, "transfer:restarted-signal"},
		{"transfer restarted after a failure", "running", func(pod *core.Pod) {
			s := status(pod, "transfer")
			s.RestartCount = 1
			s.LastTerminationState = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "Error", ContainerID: "containerd://" + strings.Repeat("e", 64)}}
		}, false, "transfer:restarted"},
		{"transfer previous OOM kill without an identity", "running", func(pod *core.Pod) {
			status(pod, "transfer").LastTerminationState = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}}
		}, false, "transfer:restarted"},
		{"transfer previous OOM kill of the current instance", "running", func(pod *core.Pod) {
			s := status(pod, "transfer")
			s.LastTerminationState = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled", ContainerID: s.ContainerID}}
		}, false, "transfer:restarted"},
		{"tests start error", "running", terminate("tests", 128, "StartError"), false, "tests:unexpected-state"},
		{"tests exit code above the signal range", "running", terminate("tests", 255, "Error"), false, "tests:exit-nonzero"},
		{"transfer waiting with an error", "running", func(pod *core.Pod) {
			s := status(pod, "transfer")
			s.ContainerID, s.ImageID = "", ""
			s.State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "free text"}}
		}, false, "transfer:unexpected-state"},
		{"install-runner image mismatch", "running", func(pod *core.Pod) {
			status(pod, "install-runner").ImageID = "registry.example/mailbox@sha256:" + strings.Repeat("f", 64)
		}, false, "install-runner:image-mismatch"},
		{"install-runner failed", "running", terminate("install-runner", 1, "Error"), false, "install-runner:exit-nonzero"},
		// The runner's own failure code (issue 958), only when the message is
		// exactly one of the container's codes.
		{"tests runner code", "running", message("tests", 1, repositorytests.RunnerFailureServicesNotReady), false, "tests:exit-nonzero:services-not-ready"},
		{"tests runner code with a newline", "running", message("tests", 1, "services-not-ready\n"), false, "tests:exit-nonzero"},
		{"tests install code", "running", message("tests", 1, repositorytests.RunnerFailureInstallCopy), false, "tests:exit-nonzero"},
		{"tests runner code on a signal", "running", message("tests", 137, repositorytests.RunnerFailureRunError), false, "tests:signal"},
		{"install-runner runner code", "running", message("install-runner", 1, repositorytests.RunnerFailureInstallDestination), false, "install-runner:exit-nonzero:install-destination"},
		{"install-runner tests code", "running", message("install-runner", 1, repositorytests.RunnerFailureTreeNotReady), false, "install-runner:exit-nonzero"},
		{"install-runner running after the pod started", "running", func(pod *core.Pod) {
			status(pod, "install-runner").State = core.ContainerState{Running: &core.ContainerStateRunning{}}
		}, false, "install-runner:unexpected-state"},
		{"install-runner no container ID pattern", "running", func(pod *core.Pod) {
			status(pod, "install-runner").ContainerID = "other://x"
		}, false, "install-runner:unexpected-state"},
		{"unknown container", "running", func(pod *core.Pod) {
			status(pod, "transfer").Name = "Injected: free text"
		}, false, "unknown:unexpected-state"},
		{"duplicate container", "running", func(pod *core.Pod) {
			status(pod, "transfer").Name = "install-runner"
		}, false, "install-runner:unexpected-state"},
		{"service restarted", "running", func(pod *core.Pod) {
			for i := range pod.Status.InitContainerStatuses {
				if strings.HasPrefix(pod.Status.InitContainerStatuses[i].Name, repositorytests.ServiceContainerPrefix) {
					pod.Status.InitContainerStatuses[i].RestartCount = 2
				}
			}
		}, true, "service:restarted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &testsCluster{state: tc.state, reply: honest, edit: tc.edit}
			if tc.services {
				c.services = fixtureServices()
			}
			run := testsServer(t, c)
			_, err := run.Status(context.Background(), testsPodUID)
			if !errors.Is(err, ErrTransport) || TestsStep(err) != "observe-container" || TestsDetail(err) != tc.detail || !KnownTestsDetail(tc.detail) {
				t.Fatal("detail", TestsStep(err), TestsDetail(err), "want", tc.detail, err)
			}
			if strings.Contains(err.Error(), "free text") || strings.Contains(err.Error(), "Injected") {
				t.Fatal("pod text in the error", err)
			}
		})
	}
	// The detail follows the observation into the import step that saw it.
	t.Run("import-before", func(t *testing.T) {
		run := testsServer(t, &testsCluster{state: "running", reply: honest, edit: terminate("tests", 137, "OOMKilled")})
		err := run.Import(context.Background(), testsPodUID)
		if TestsStep(err) != "import-before-observe-container" || TestsDetail(err) != "tests:oom-killed" {
			t.Fatal("import detail", TestsStep(err), TestsDetail(err), err)
		}
	})
}

// With restartPolicy Never a failed tests or install-runner container fails
// the pod in the same status update: the observe-phase stop names it.
func TestTestsRunNamesTheContainerThatFailedThePod(t *testing.T) {
	p, source := testsFixturePod()
	honest := honestReply(p, source)
	tests := func(pod *core.Pod) *core.ContainerStatus { return &pod.Status.ContainerStatuses[0] }
	install := func(pod *core.Pod) *core.ContainerStatus { return &pod.Status.InitContainerStatuses[0] }
	for _, tc := range []struct {
		name   string
		edit   func(*core.Pod)
		detail string
	}{
		{"tests OOM-killed", func(pod *core.Pod) {
			tests(pod).State.Terminated.ExitCode, tests(pod).State.Terminated.Reason = 137, "OOMKilled"
		}, "tests:oom-killed"},
		{"tests failed", nil, "tests:exit-nonzero"},
		{"tests killed by a signal", func(pod *core.Pod) { tests(pod).State.Terminated.ExitCode = 143 }, "tests:signal"},
		{"tests other container's OOM kill", func(pod *core.Pod) {
			tests(pod).State.Terminated.ExitCode, tests(pod).State.Terminated.Reason = 137, "OOMKilled"
			tests(pod).State.Terminated.ContainerID = "containerd://" + strings.Repeat("d", 64)
		}, ""},
		{"install-runner failed", func(pod *core.Pod) {
			tests(pod).State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}
			tests(pod).ContainerID, tests(pod).ImageID = "", ""
			install(pod).State.Terminated.ExitCode = 2
		}, "install-runner:exit-nonzero"},
		{"tests runner code", func(pod *core.Pod) {
			tests(pod).State.Terminated.Message = repositorytests.RunnerFailureTreeNotReady
		}, "tests:exit-nonzero:tree-not-ready"},
		{"tests forged code", func(pod *core.Pod) { tests(pod).State.Terminated.Message = "tree-not-ready; rm -rf" }, "tests:exit-nonzero"},
		{"install-runner runner code", func(pod *core.Pod) {
			tests(pod).State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}
			tests(pod).ContainerID, tests(pod).ImageID = "", ""
			install(pod).State.Terminated.ExitCode = 1
			install(pod).State.Terminated.Message = repositorytests.RunnerFailureInstallCopy
		}, "install-runner:exit-nonzero:install-copy"},
		{"tests reported twice", func(pod *core.Pod) {
			pod.Status.InitContainerStatuses[1] = *tests(pod)
		}, ""},
		{"no failed container", func(pod *core.Pod) { tests(pod).State.Terminated.ExitCode = 0 }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := testsServer(t, &testsCluster{state: "failed", reply: honest, edit: tc.edit})
			_, err := run.Status(context.Background(), testsPodUID)
			if !errors.Is(err, ErrTransport) || TestsStep(err) != "observe-phase" || TestsDetail(err) != tc.detail {
				t.Fatal("phase detail", TestsStep(err), TestsDetail(err), "want", tc.detail, err)
			}
		})
	}
	// A pod in an unknown phase is not classified.
	run := testsServer(t, &testsCluster{state: "failed", reply: honest, edit: func(pod *core.Pod) { pod.Status.Phase = core.PodUnknown }})
	if _, err := run.Status(context.Background(), testsPodUID); TestsStep(err) != "observe-phase" || TestsDetail(err) != "" {
		t.Fatal("unknown phase classified", TestsDetail(err))
	}
	// The detail follows the observation into the import step.
	run = testsServer(t, &testsCluster{state: "failed", reply: honest})
	if err := run.Import(context.Background(), testsPodUID); TestsStep(err) != "import-before-observe-phase" || TestsDetail(err) != "tests:exit-nonzero" {
		t.Fatal("import phase detail", TestsStep(err), TestsDetail(err))
	}
}

func TestTestsDetailsAreBounded(t *testing.T) {
	for _, tc := range []struct {
		terminated *core.ContainerStateTerminated
		want       string
	}{
		{nil, "unexpected-state"},
		{&core.ContainerStateTerminated{ExitCode: 0}, "unexpected-state"},
		{&core.ContainerStateTerminated{ExitCode: 0, Reason: "OOMKilled"}, "oom-killed"},
		{&core.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}, "oom-killed"},
		{&core.ContainerStateTerminated{ExitCode: 129}, "signal"},
		{&core.ContainerStateTerminated{ExitCode: 128}, "exit-nonzero"},
		{&core.ContainerStateTerminated{ExitCode: 192}, "signal"},
		{&core.ContainerStateTerminated{ExitCode: 193}, "exit-nonzero"},
		{&core.ContainerStateTerminated{ExitCode: 255}, "exit-nonzero"},
		{&core.ContainerStateTerminated{ExitCode: 128, Reason: "StartError"}, "unexpected-state"},
		{&core.ContainerStateTerminated{ExitCode: 128, Reason: "ContainerCannotRun"}, "unexpected-state"},
		{&core.ContainerStateTerminated{ExitCode: 1, Reason: "oomkilled"}, "exit-nonzero"},
		{&core.ContainerStateTerminated{ExitCode: -1}, "exit-nonzero"},
	} {
		if got := terminatedCondition(tc.terminated); got != tc.want {
			t.Fatal("condition", tc.terminated, got, "want", tc.want)
		}
	}
	id := "containerd://" + strings.Repeat("c", 64)
	for _, tc := range []struct {
		status core.ContainerStatus
		want   string
	}{
		{core.ContainerStatus{ContainerID: id, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 137, ContainerID: id}}}, "signal"},
		{core.ContainerStatus{ContainerID: id, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 137, ContainerID: "containerd://" + strings.Repeat("d", 64)}}}, "unexpected-state"},
		{core.ContainerStatus{ContainerID: id, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "OOMKilled"}}}, "unexpected-state"},
		{core.ContainerStatus{State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1}}}, "unexpected-state"},
		{core.ContainerStatus{ContainerID: id, State: core.ContainerState{Running: &core.ContainerStateRunning{}}}, "unexpected-state"},
	} {
		if got := statusCondition(tc.status); got != tc.want {
			t.Fatal("status condition", tc.status, got, "want", tc.want)
		}
	}
	for name, role := range map[string]string{"install-runner": "install-runner", "transfer": "transfer", "tests": "tests", "service-postgres": "service", "other": "unknown", "": "unknown"} {
		if got := containerRole(name); got != role {
			t.Fatal("role", name, got)
		}
	}
	// Only observe-container and observe-service steps (also around the
	// import) carry a detail, and only a known one.
	for _, tc := range []struct {
		err  error
		want string
	}{
		{testsError{step: "observe-container", cause: ErrTransport, detail: "tests:oom-killed"}, "tests:oom-killed"},
		{testsError{step: "ready-after-observe-service", cause: ErrTransport, detail: "service:signal"}, "service:signal"},
		{importFailure("import-after", containerFailure("transfer", "restarted")), "transfer:restarted"},
		{testsError{step: "observe-phase", cause: ErrTransport, detail: "tests:oom-killed"}, "tests:oom-killed"},
		{testsError{step: "observe-progress", cause: ErrTransport, detail: "tests:oom-killed"}, ""},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "transfer:restarted-signal"}, "transfer:restarted-signal"},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "tests:OOMKilled"}, ""},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "postgres:restarted"}, ""},
		{testsError{step: "observe-container", cause: ErrTransport}, ""},
		{testsFailure("observe-container", ErrTransport), ""},
		{errors.New("tests:oom-killed"), ""},
		{testsError{step: "observe-phase", cause: ErrTransport, detail: "tests:exit-nonzero:services-not-ready"}, "tests:exit-nonzero:services-not-ready"},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "install-runner:exit-nonzero:install-copy"}, "install-runner:exit-nonzero:install-copy"},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "tests:exit-nonzero:install-copy"}, ""},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "install-runner:exit-nonzero:run-error"}, ""},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "service:exit-nonzero:run-error"}, ""},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "tests:signal:run-error"}, ""},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "tests:exit-nonzero:"}, ""},
		{testsError{step: "observe-container", cause: ErrTransport, detail: "tests:exit-nonzero:other"}, ""},
	} {
		if got := TestsDetail(tc.err); got != tc.want {
			t.Fatal("detail", tc.err, got, "want", tc.want)
		}
	}
}

// The runner's termination message (issue 958) refines exit-nonzero only
// when it is exactly one of the container's enumerated codes; repository
// code can write that file, so anything else is dropped, never echoed.
func TestRunnerConditionAcceptsOnlyEnumeratedCodes(t *testing.T) {
	id := "containerd://" + strings.Repeat("c", 64)
	terminated := func(exit int32, message string) core.ContainerStatus {
		return core.ContainerStatus{ContainerID: id, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: exit, Reason: "Error", Message: message, ContainerID: id}}}
	}
	for _, role := range []string{containerTests, containerInstallRunner} {
		codes := repositorytests.RunnerFailureCodes(role)
		if len(codes) == 0 {
			t.Fatal("no codes", role)
		}
		for _, code := range codes {
			want := conditionExitNonzero + ":" + code
			if got := runnerCondition(role, terminated(1, code)); got != want || !KnownTestsDetail(role+":"+got) {
				t.Fatal("valid code", role, code, got)
			}
		}
	}
	for name, tc := range map[string]struct {
		role   string
		status core.ContainerStatus
		want   string
	}{
		"empty":                         {containerTests, terminated(1, ""), conditionExitNonzero},
		"off-enum":                      {containerTests, terminated(1, "kubeconfig leaked"), conditionExitNonzero},
		"other role's code":             {containerTests, terminated(1, repositorytests.RunnerFailureInstallSource), conditionExitNonzero},
		"trailing newline":              {containerTests, terminated(1, repositorytests.RunnerFailureRunError+"\n"), conditionExitNonzero},
		"multi-line":                    {containerTests, terminated(1, repositorytests.RunnerFailureRunError+"\n"+repositorytests.RunnerFailureRunCopy), conditionExitNonzero},
		"leading space":                 {containerTests, terminated(1, " "+repositorytests.RunnerFailureRunError), conditionExitNonzero},
		"upper case":                    {containerTests, terminated(1, strings.ToUpper(repositorytests.RunnerFailureRunError)), conditionExitNonzero},
		"oversized":                     {containerTests, terminated(1, repositorytests.RunnerFailureRunError+strings.Repeat("x", 4096)), conditionExitNonzero},
		"prefix of a code":              {containerTests, terminated(1, "tree"), conditionExitNonzero},
		"signal keeps signal":           {containerTests, terminated(143, repositorytests.RunnerFailureRunError), conditionSignal},
		"other container's termination": {containerTests, core.ContainerStatus{ContainerID: id, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Message: repositorytests.RunnerFailureRunError, ContainerID: "containerd://" + strings.Repeat("d", 64)}}}, conditionUnexpectedState},
		"transfer never refined":        {containerTransfer, terminated(1, repositorytests.RunnerFailureRunError), conditionExitNonzero},
		"service never refined":         {containerService, terminated(1, repositorytests.RunnerFailureRunError), conditionExitNonzero},
	} {
		if got := runnerCondition(tc.role, tc.status); got != tc.want {
			t.Fatal(name, got, "want", tc.want)
		}
	}
}

// A repository-tests pod resolves names only through loopback (issue
// 1198). The API server keeps a stated DNS policy, so the exact
// comparison must expect None and the loopback nameserver, and refuse a pod
// that would use the cluster resolver.
func TestTestsPodComparisonKeepsLoopbackNameResolution(t *testing.T) {
	p, _ := testsFixturePod()
	w, err := repositorytests.CompilePod(p)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(w.Pod)
	var template core.Pod
	if json.Unmarshal(raw, &template) != nil {
		t.Fatal("template")
	}
	if template.Spec.DNSPolicy != core.DNSNone || template.Spec.DNSConfig == nil ||
		len(template.Spec.DNSConfig.Nameservers) != 1 || template.Spec.DNSConfig.Nameservers[0] != repositorytests.OfflineNameserver ||
		len(template.Spec.DNSConfig.Searches) != 0 || len(template.Spec.DNSConfig.Options) != 0 {
		t.Fatal("compiled pod name resolution", template.Spec.DNSPolicy, template.Spec.DNSConfig)
	}
	// The live pod as the API server returns it: the defaults the transport
	// expects, with the stated policy and nameserver unchanged.
	live := admittedPod(template, RuntimeClassAdmission{}, testsPodUID)
	live.Spec.DNSPolicy = core.DNSNone
	live.Spec.DNSConfig = &core.PodDNSConfig{Nameservers: []string{"127.0.0.1"}}
	if !exactPodTemplate(live, template, testsPodUID, RuntimeClassAdmission{}) {
		t.Fatal("the live pod with its stated DNS policy is refused")
	}
	for label, mutate := range map[string]func(*core.Pod){
		"cluster resolver": func(p *core.Pod) { p.Spec.DNSPolicy = core.DNSClusterFirst; p.Spec.DNSConfig = nil },
		"other nameserver": func(p *core.Pod) { p.Spec.DNSConfig = &core.PodDNSConfig{Nameservers: []string{"172.30.0.10"}} },
		"added search":     func(p *core.Pod) { p.Spec.DNSConfig.Searches = []string{"svc.cluster.local"} },
	} {
		changed := *live.DeepCopy()
		mutate(&changed)
		if exactPodTemplate(changed, template, testsPodUID, RuntimeClassAdmission{}) {
			t.Fatal("accepted a pod with", label)
		}
	}
}

// Issue #1868: a pod's result log of project.MaxVerificationRepeat lines at
// repositorytests.MaxResultBytes stays within the explicit log bound, and
// that bound below the kubelet's default log rotation size.
func TestTheResultLogBoundFitsTheKubeletsLogRotation(t *testing.T) {
	if need := project.MaxVerificationRepeat * (repositorytests.MaxResultBytes + 1); need > maxResultLogBytes {
		t.Fatalf("a result set needs %d bytes, the log bound is %d", need, maxResultLogBytes)
	}
	if maxResultLogBytes >= kubeletDefaultContainerLogMaxBytes {
		t.Fatal("the log bound reaches the kubelet's default log rotation size")
	}
}

// caseBoundLine is a result line with repositorytests.MaxTests tests, each
// with a class, padded with JSON whitespace to exactly size bytes.
func caseBoundLine(t *testing.T, size int) string {
	t.Helper()
	r := repositorytests.Run{ExitCode: 1, Tests: map[string]string{}, Classes: map[string]string{}}
	for i := 0; i < repositorytests.MaxTests; i++ {
		test := fmt.Sprintf("%064x", i)
		r.Tests[test], r.Classes[test] = repositorytests.Fail, fmt.Sprintf("%016x", i)
	}
	line := string(r.Encode())
	if len(line) > size {
		t.Fatal("cannot pad", len(line), "to", size)
	}
	return "{" + strings.Repeat(" ", size-len(line)) + line[1:]
}

// Collect reads a result set at the case bound, every line at its largest
// size that ParseRun accepts, and refuses it when one line is a byte longer.
func TestTestsRunCollectsResultLinesAtTheCaseBound(t *testing.T) {
	p, _ := testsFixturePod()
	want := repositorytests.Repetitions(p.Run, p.Verification)
	for name, c := range map[string]struct {
		last   int
		accept bool
	}{
		"at the bound":   {repositorytests.MaxResultBytes, true},
		"a byte over it": {repositorytests.MaxResultBytes + 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			log := strings.Repeat(caseBoundLine(t, repositorytests.MaxResultBytes)+"\n", want-1) + caseBoundLine(t, c.last) + "\n"
			_, source := testsFixturePod()
			cluster := &testsCluster{state: "running", reply: honestReply(p, source), log: log}
			run := testsServer(t, cluster)
			if err := run.Prepare(context.Background(), testsPodUID); err != nil {
				t.Fatal(err)
			}
			cluster.mu.Lock()
			cluster.state = "succeeded"
			cluster.mu.Unlock()
			runs, raw, err := run.ReadResult(context.Background(), testsPodUID)
			if c.accept != (err == nil) {
				t.Fatal("accepted:", err == nil)
			}
			if c.accept && (len(runs) != want || len(runs[want-1].Tests) != repositorytests.MaxTests || string(raw) != log) {
				t.Fatal(len(runs), len(raw))
			}
		})
	}
}
