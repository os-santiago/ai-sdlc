package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidateformat"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

func formatSettings(script string) project.Verification {
	v := settings()
	v.Format = &project.Format{Command: []string{"/bin/sh", "-c", script}, TimeoutSeconds: 10}
	return v
}

func runFormat(t *testing.T, script string) candidateformat.Result {
	t.Helper()
	p := newTestsPod(t, formatSettings(script))
	p.ready(t)
	var out bytes.Buffer
	if err := formatCandidate(context.Background(), p.args()[:4], &out, p.parent, p.uidPath); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSuffix(out.String(), "\n")
	if strings.Contains(line, "\n") {
		t.Fatal("more than one line", out.String())
	}
	r, err := candidateformat.ParseResult([]byte(line))
	if err != nil {
		t.Fatal("result line", err, line)
	}
	return r
}

func TestFormatEntrypointReportsTrackedChangesAndIdempotence(t *testing.T) {
	// The formatter rewrites a tracked file and writes build output, which
	// is never read.
	r := runFormat(t, "sed -i 's/module x/module y/' go.mod && mkdir -p target && echo built > target/out")
	if r.ExitCode != 0 || r.TimedOut || !r.Idempotent || r.Truncated || len(r.Removed) != 0 || len(r.Changes) != 1 ||
		r.Changes[0].Path != "go.mod" || string(r.Changes[0].Data) != "module y\n" {
		t.Fatalf("result %+v", r)
	}
	// A formatter that changes its own output on every run is not idempotent.
	r = runFormat(t, "echo '// again' >> go.mod")
	if r.ExitCode != 0 || r.Idempotent || len(r.Changes) != 1 {
		t.Fatalf("non-idempotent %+v", r)
	}
	// A formatter with nothing to change is stable without a second run.
	r = runFormat(t, "true")
	if r.ExitCode != 0 || !r.Idempotent || len(r.Changes) != 0 {
		t.Fatalf("unchanged %+v", r)
	}
}

func TestFormatEntrypointReportsFailuresAndRemovedFiles(t *testing.T) {
	if r := runFormat(t, "sed -i 's/x/y/' go.mod; exit 3"); r.ExitCode != 3 || len(r.Changes) != 0 || r.Idempotent {
		t.Fatalf("failed formatter %+v", r)
	}
	if r := runFormat(t, "rm go.mod"); len(r.Removed) != 1 || r.Removed[0] != "go.mod" || r.Idempotent {
		t.Fatalf("removed file %+v", r)
	}
	// A formatter that moves the workspace away and puts a symbolic link
	// (or another directory) in its place is never read: every tracked
	// file counts as removed, which the controller refuses.
	if r := runFormat(t, "sed -i 's/module x/module y/' go.mod && cd .. && mv repository other && ln -s other repository"); len(r.Removed) != 1 || len(r.Changes) != 0 || r.Idempotent {
		t.Fatalf("replaced workspace by a symlink %+v", r)
	}
	if r := runFormat(t, "sed -i 's/module x/module y/' go.mod && cd .. && mv repository other && cp -r other repository"); len(r.Removed) != 1 || len(r.Changes) != 0 {
		t.Fatalf("replaced workspace by a copy %+v", r)
	}
	// A symbolic link replacing a tracked file is never followed.
	if r := runFormat(t, "rm go.mod && ln -s /etc/hostname go.mod"); len(r.Removed) != 1 || len(r.Changes) != 0 {
		t.Fatalf("symlink %+v", r)
	}
}

func TestFormatEntrypointRequiresAFormatterAndTheMarker(t *testing.T) {
	p := newTestsPod(t, settings())
	p.ready(t)
	if err := formatCandidate(context.Background(), p.args()[:4], &bytes.Buffer{}, p.parent, p.uidPath); failureCode(err) != "settings" {
		t.Fatal("settings without a formatter accepted", err)
	}
	p = newTestsPod(t, formatSettings("true"))
	p.ready(t)
	if err := formatCandidate(context.Background(), p.args(), &bytes.Buffer{}, p.parent, p.uidPath); failureCode(err) != "usage" {
		t.Fatal("extra argument accepted", err)
	}
}
