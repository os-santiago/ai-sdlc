package podtransport

import (
	"context"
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
