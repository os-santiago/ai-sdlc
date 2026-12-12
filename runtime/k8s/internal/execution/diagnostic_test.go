package execution

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
)

func TestDiagnosticStageNeverLogsUnderlyingContent(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("private credential and model output"), "authority-or-storage"},
		{ControllerError{"private credential and model output"}, "unknown"},
		{ControllerError{"model-private credential and model output"}, "model-unknown"},
		{fmt.Errorf("private wrapper: %w", ControllerError{"model-publication-helper-transport"}), "model-publication-helper-transport"},
		{ControllerError{"cleanup"}, "cleanup"},
		{ControllerError{"readiness-toolchain-dynamic"}, "readiness-toolchain-dynamic"},
		{ControllerError{"readiness-toolchain-private path"}, "unknown"},
		{ControllerError{"readiness-init-terminated"}, "readiness-init-terminated"},
		{ControllerError{"readiness-init-unstable"}, "readiness-init-unstable"},
		{ControllerError{"readiness-containers-before-init"}, "readiness-containers-before-init"},
		{ControllerError{"readiness-request"}, "readiness-request"},
		{ControllerError{"readiness-deadline"}, "readiness-deadline"},
		{ControllerError{"readiness-bind-unstable"}, "readiness-bind-unstable"},
		{ControllerError{"readiness-init-created"}, "readiness-init-created"},
		{ControllerError{"readiness-containers-created"}, "readiness-containers-created"},
		{ControllerError{"readiness-containers-unstable"}, "readiness-containers-unstable"},
		{ControllerError{"readiness-uid"}, "readiness-uid"},
		{ControllerError{"readiness-init-private"}, "unknown"},
		{ControllerError{"sandbox-runtime-class"}, "sandbox-runtime-class"},
		{ControllerError{"sandbox-runtime-class-timeout"}, "unknown"},
		{ControllerError{"source"}, "source"},
		{ControllerError{"source-helper-upgrade"}, "source-helper-upgrade"},
		{ControllerError{"source-helper-transport"}, "source-helper-transport"},
		{ControllerError{"source-helper-exit-1"}, "source-helper-exit-1"},
		{ControllerError{"source-receipt"}, "source-receipt"},
		{ControllerError{"source-helper-exit-256"}, "unknown"},
		{ControllerError{"source-private detail"}, "unknown"},
		{ControllerError{"export-helper-upgrade"}, "export-helper-upgrade"},
		{ControllerError{"execution-read-helper-transport-upgrade"}, "execution-read-helper-transport-upgrade"},
	} {
		if got := DiagnosticStage(tc.err); got != tc.want {
			t.Fatalf("unexpected category %q", got)
		}
	}
}

func TestCleanupFailurePreservesPrimaryDiagnostic(t *testing.T) {
	primary := ControllerError{"model-publication-helper-transport"}
	combined := cleanupFailure{cause: primary}
	if DiagnosticStage(combined) != "model-publication-helper-transport" || !CleanupPending(combined) {
		t.Fatal("cleanup hid primary handoff failure")
	}
	if !errors.Is(combined, primary) {
		t.Fatal("primary error chain lost")
	}
	if DiagnosticStage(cleanupFailure{}) != "cleanup" || !CleanupPending(cleanupFailure{}) {
		t.Fatal("cleanup-only diagnostic")
	}
	if CleanupPending(primary) || CleanupPending(nil) {
		t.Fatal("unexpected cleanup failure")
	}
	for _, err := range []error{errors.New("secret-canary"), ControllerError{"secret-canary"}} {
		value := cleanupFailure{cause: fmt.Errorf("secret-wrapper: %w", err)}
		if got := DiagnosticStage(value); got != "unknown" && got != "authority-or-storage" {
			t.Fatal("underlying sensitive error leaked", got)
		}
	}
}

// A stopped model call carries its request's sequence, how long the
// controller held it and what was left of its window, through the cleanup
// wrapper, for the log line only (#1016). Its stage and cleanup flag are
// unchanged, and no other stop carries a request.
func TestModelRequestStopNamesTheRequestOnly(t *testing.T) {
	observed := time.Now()
	request := modelmailbox.Envelope{Sequence: 7, ExpiresAt: observed.Add(300 * time.Second).UnixMilli(), Payload: []byte("private model request")}
	stop := newModelRequestStop(request, observed, observed.Add(115500*time.Millisecond))
	stop.stop = ControllerError{"model-publication-before-observation"}
	for _, err := range []error{*stop, cleanupFailure{cause: *stop}} {
		sequence, held, left, ok := ModelRequestDiagnostic(err)
		if !ok || sequence != 7 || held != 115 || left != 184 {
			t.Fatal("request diagnostic", sequence, held, left, ok)
		}
		if DiagnosticStage(err) != "model-publication-before-observation" || strings.Contains(err.Error(), "private") {
			t.Fatal("stage or content changed", err)
		}
		var stopped ControllerError
		if !errors.As(err, &stopped) || stopped.Stage != "model-publication-before-observation" {
			t.Fatal("controller error chain lost")
		}
	}
	if !CleanupPending(cleanupFailure{cause: *stop}) || CleanupPending(*stop) {
		t.Fatal("cleanup flag changed")
	}
	// A window that had already passed is reported negative, as observed.
	late := newModelRequestStop(request, observed, observed.Add(301*time.Second))
	if _, _, left, ok := ModelRequestDiagnostic(*late); !ok || left != -1 {
		t.Fatal("passed window", left, ok)
	}
	for _, err := range []error{ControllerError{"model-provider"}, workerFailure{code: 1}, modelRequestStop{sequence: 0}, modelRequestStop{sequence: modelmailbox.MaxRequests + 1}} {
		if _, _, _, ok := ModelRequestDiagnostic(err); ok {
			t.Fatal("request diagnostic without a valid request", err)
		}
	}
}

func TestDiagnosticStageNamesTheRuntimeClassReason(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }))
	defer server.Close()
	client, err := podtransport.NewClient(podtransport.Config{APIServer: server.URL, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), BearerToken: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	_, check := client.CheckRuntimeClass(context.Background(), "kata")
	stopped := podtransport.WithRuntimeClassReason(ControllerError{"sandbox-runtime-class"}, check)
	if got := DiagnosticStage(stopped); got != "sandbox-runtime-class-not-found" {
		t.Fatal(got)
	}
	var controlled ControllerError
	if !errors.As(stopped, &controlled) || controlled.Stage != "sandbox-runtime-class" {
		t.Fatal("stop changed")
	}
	if sandboxState(check) != "sandbox-runtime-class-unavailable" {
		t.Fatal("missing class named unknown")
	}
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) })
	_, check = client.CheckRuntimeClass(context.Background(), "kata")
	if sandboxState(check) != "sandbox-runtime-class-unknown" || DiagnosticStage(podtransport.WithRuntimeClassReason(ControllerError{"sandbox-runtime-class"}, check)) != "sandbox-runtime-class-server-error" {
		t.Fatal("transient class failure not named unknown", check)
	}
}
