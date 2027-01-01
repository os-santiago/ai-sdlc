package execution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// The generator can exit between the drive cycle's exit check and the tool
// read's own before-observation (live: a zero exit right after the last tool
// answer stopped the run as execution-tool-read, logged step=unnamed). The
// read helper never ran, so nothing was observed: the drive must decide on
// the exit code on its next cycle exactly as for the model read, never stop
// as a failed tool read, and the log must name the case.
func TestToolReadWorkerExitDefersToTheDriveExit(t *testing.T) {
	for name, tc := range map[string]struct {
		code    int32
		nonzero bool
	}{"zero exit completes": {0, false}, "nonzero exit is the worker's failure": {7, true}} {
		t.Run(name, func(t *testing.T) {
			lines := captureReadLog(t)
			model := &driverSession{exitAfter: 1, code: tc.code}
			tools := &scriptedToolSession{script: []error{podtransport.ErrWorkerExited}}
			d := &toolDispatch{session: tools, run: func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error) {
				t.Fatal("a tool ran without a read")
				return tektontasks.ToolResult{}, nil
			}}
			err := driveGeneration(context.Background(), model, func(context.Context) error { return nil },
				func(context.Context, modelmailbox.Envelope) error { return nil }, d.poll)
			var failure nonzeroWorkerExit
			switch {
			case tc.nonzero && (!errors.As(err, &failure) || failure.code != tc.code):
				t.Fatalf("nonzero exit not reported as the worker's: %v", err)
			case !tc.nonzero && err != nil:
				t.Fatalf("a zero exit during the tool read stopped the run: %v", err)
			}
			if tools.reads != 1 || model.exits != 2 {
				t.Fatalf("reads %d exits %d", tools.reads, model.exits)
			}
			got := strings.Join(lines(), "\n")
			if !strings.Contains(got, "step=worker-exited") || strings.Contains(got, "unnamed") || strings.Contains(got, "stopping") {
				t.Fatalf("log does not name the deferred exit: %q", got)
			}
		})
	}
}

// Every failed read the tolerance logs is named: its step, worker-exited, or
// unclassified for an error without a read classification.
func TestReadLogStepNamesEveryFailure(t *testing.T) {
	for err, want := range map[error]string{
		transientExec:                    transientExec.step,
		podtransport.ErrWorkerExited:     "worker-exited",
		errors.New("other"):              "unclassified",
		fakeReadError{"sensitive", true}: "unclassified",
	} {
		if got := readLogStep(err); got != want {
			t.Fatalf("%v: step %q, want %q", err, got, want)
		}
	}
	lines := captureReadLog(t)
	if (&readTolerance{path: "generator tool read"}).tolerate(errors.New("other"), controllerNow()) {
		t.Fatal("an unclassified failure was tolerated")
	}
	if got := strings.Join(lines(), "\n"); !strings.Contains(got, "step=unclassified transient=false") {
		t.Fatalf("log %q", got)
	}
}
