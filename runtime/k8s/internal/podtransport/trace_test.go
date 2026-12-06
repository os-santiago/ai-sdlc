package podtransport

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	core "k8s.io/api/core/v1"
)

// The trace helper runs only after the original worker exited, with its fixed
// command, and only a trace in the steptrace grammar is accepted.
func TestTraceExportBindsTerminationAndFixedHelper(t *testing.T) {
	for _, kind := range []string{"valid", "step-budget", "still-running", "malformed", "content", "oversized", "helper-exit"} {
		t.Run(kind, func(t *testing.T) {
			b, pod, _ := workspaceBinding(t)
			session, calls := workspaceSession(t, b, pod, func(p *core.Pod, n int32) {
				if n >= 2 && kind != "still-running" {
					code := int32(0)
					if kind == "step-budget" {
						code = 25
					}
					p.Status.ContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: code}}
				}
			}, func(r *http.Request, conn *websocket.Conn) {
				expected := []string{"/workspace-transfer", "trace", "--pod-uid", b.PodUID, "--source-sha", strings.Repeat("a", 40)}
				if !reflect.DeepEqual(r.URL.Query()["command"], expected) || r.URL.Query().Get("stdin") != "" {
					t.Error("unbound trace helper")
				}
				out := []byte("2:rk12ef00")
				switch kind {
				case "malformed":
					out = []byte("2:rk12")
				case "content":
					out = []byte("1:src/Private.java")
				case "oversized":
					out = []byte("64:" + strings.Repeat("rk00", 80))
				case "helper-exit":
					conn.WriteMessage(websocket.BinaryMessage, append([]byte{3}, []byte(`{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"1"}]}}`)...))
					return
				}
				workspaceReply(conn, out, true)
			})
			trace, err := session.ExportTrace(context.Background())
			success := kind == "valid" || kind == "step-budget"
			if success != (err == nil) {
				t.Fatalf("unexpected trace result %v", err)
			}
			if success && (trace.Total != 2 || len(trace.Steps) != 2 || trace.Steps[1].OK) {
				t.Fatal("trace changed", trace)
			}
			expected := int32(1)
			if kind == "still-running" {
				expected = 0
			}
			if calls.Load() != expected {
				t.Fatal("live writer traced or transport retried", calls.Load())
			}
		})
	}
}

func TestTraceExportRefusesReviewSessions(t *testing.T) {
	var session *Session
	if _, err := session.ExportTrace(context.Background()); err == nil {
		t.Fatal("nil session traced")
	}
}
