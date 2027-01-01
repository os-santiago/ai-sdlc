package podtransport

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidateformat"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
)

func asFormatRun(p *repositorytests.Pod) {
	p.Run, p.VerificationID, p.FormatID = repositorytests.RunFormat, "", "format-"+strings.Repeat("4", 64)
	p.Verification.Format = &project.Format{Command: []string{"gofmt", "-w", "."}, TimeoutSeconds: 20}
}

func formatLog() string {
	r := candidateformat.Result{Version: candidateformat.ResultVersion, Idempotent: true, Removed: []string{}, Changes: []candidateformat.Change{{Path: "go.mod", Data: []byte("module y\n")}}}
	return string(r.Encode()) + "\n"
}

func TestFormatRunImportsAndReadsExactlyOneFormatResult(t *testing.T) {
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: honestReply(p, source), log: formatLog(), plan: asFormatRun}
	run := testsServer(t, c)
	if run.timeout != 40*time.Second || run.runs != 1 || run.services != 0 || run.analysis != 0 {
		t.Fatal("format run window", run.timeout, run.runs)
	}
	if _, pod := run.Names(); pod != "format-"+strings.Repeat("4", 32) {
		t.Fatal("pod name", pod)
	}
	if _, err := run.ReadFormatResult(context.Background(), testsPodUID); err == nil {
		t.Fatal("a result read before Prepare")
	}
	if err := run.Prepare(context.Background(), testsPodUID); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.state = "succeeded"
	c.mu.Unlock()
	if _, _, err := run.ReadResult(context.Background(), testsPodUID); err == nil {
		t.Fatal("a format run read as test results")
	}
	r, err := run.ReadFormatResult(context.Background(), testsPodUID)
	if err != nil || len(r.Changes) != 1 || string(r.Changes[0].Data) != "module y\n" {
		t.Fatal("result", r, err)
	}
}

func TestFormatRunRefusesAmbiguousOrFailedResults(t *testing.T) {
	for name, log := range map[string]string{
		"two lines":  formatLog() + formatLog(),
		"no newline": strings.TrimSuffix(formatLog(), "\n"),
		"carriage":   strings.TrimSuffix(formatLog(), "\n") + "\r\n",
		"not json":   "ok\n",
		"tests line": `{"exitCode":0}` + "\n",
		"oversized":  strings.Repeat("x", candidateformat.MaxResultBytes+2),
	} {
		t.Run(name, func(t *testing.T) {
			p, source := testsFixturePod()
			c := &testsCluster{state: "running", reply: honestReply(p, source), log: log, plan: asFormatRun}
			run := testsServer(t, c)
			if err := run.Prepare(context.Background(), testsPodUID); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			c.state = "succeeded"
			c.mu.Unlock()
			if _, err := run.ReadFormatResult(context.Background(), testsPodUID); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: honestReply(p, source), log: formatLog(), plan: asFormatRun}
	run := testsServer(t, c)
	if err := run.Prepare(context.Background(), testsPodUID); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.state = "failed"
	c.mu.Unlock()
	if _, err := run.ReadFormatResult(context.Background(), testsPodUID); err == nil {
		t.Fatal("a failed pod's log accepted")
	}
}

// The cleanup handle names only the namespace and the two objects, and an
// object already gone (404, or 409 on the UID precondition) counts as
// deleted, so a retried leftover leaves the set.
func TestFormatRunCleanupHandleIsSmallAndTreatsGoneAsDeleted(t *testing.T) {
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: honestReply(p, source), log: formatLog(), plan: asFormatRun}
	run := testsServer(t, c)
	h := run.Cleanup()
	configName, podName := run.Names()
	r := h.resources
	if r.config.Name != configName || r.pod.Name != podName || r.binding.Namespace != run.resources.binding.Namespace ||
		len(r.config.Data) != 0 || len(r.pod.Spec.Containers) != 0 || len(r.binding.Assignment) != 0 {
		t.Fatal("the handle must keep only the names", r.config.Name, r.pod.Name)
	}
	for status, gone := range map[int]bool{404: true, 409: true, 403: false, 422: false} {
		client, stop := overlayClient(t, func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodDelete || !strings.HasSuffix(req.URL.Path, "/pods/"+podName) {
				w.WriteHeader(500)
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{}`))
		})
		h.resources.client = client
		err := h.DeletePod(context.Background(), testsPodUID)
		stop()
		if (err == nil) != gone {
			t.Fatal("status", status, err)
		}
	}
	if (RunCleanup{}).DeleteConfig(context.Background(), testsPodUID) == nil {
		t.Fatal("an empty handle deleted nothing")
	}
}
