package podtransport

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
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

// The no-change trace helper (issue #1331) runs only after the original
// worker exited, with its fixed command, and only the steptrace no-change
// form is accepted.
func TestNoChangeTraceExportBindsTerminationAndFixedHelper(t *testing.T) {
	for _, kind := range []string{"valid", "still-running", "plain-trace", "too-many-refusals", "content", "oversized", "helper-exit"} {
		t.Run(kind, func(t *testing.T) {
			b, pod, _ := workspaceBinding(t)
			session, calls := workspaceSession(t, b, pod, func(p *core.Pod, n int32) {
				if n >= 2 && kind != "still-running" {
					p.Status.ContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 10}}
				}
			}, func(r *http.Request, conn *websocket.Conn) {
				expected := []string{"/workspace-transfer", "no-change-trace", "--pod-uid", b.PodUID, "--source-sha", strings.Repeat("a", 40)}
				if !reflect.DeepEqual(r.URL.Query()["command"], expected) || r.URL.Query().Get("stdin") != "" {
					t.Error("unbound no-change trace helper")
				}
				out := []byte("2:rk12ef00;1")
				switch kind {
				case "plain-trace":
					out = []byte("2:rk12ef00")
				case "too-many-refusals":
					out = []byte("2:rk12ef00;2")
				case "content":
					out = []byte("2:rk12ef00;Access denied")
				case "oversized":
					out = []byte("64:" + strings.Repeat("ef00", 64) + ";1" + strings.Repeat("0", 10))
				case "helper-exit":
					conn.WriteMessage(websocket.BinaryMessage, append([]byte{3}, []byte(`{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"1"}]}}`)...))
					return
				}
				workspaceReply(conn, out, true)
			})
			trace, err := session.ExportNoChangeTrace(context.Background())
			if (kind == "valid") != (err == nil) {
				t.Fatalf("unexpected no-change trace result %v", err)
			}
			if kind == "valid" && (trace.Total != 2 || len(trace.Steps) != 2 || trace.Refused != 1) {
				t.Fatal("no-change trace changed", trace)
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
	var session *Session
	if _, err := session.ExportNoChangeTrace(context.Background()); err == nil {
		t.Fatal("nil session traced")
	}
}

// The exploration trace helper (issue #1845) runs only after the original
// worker exited, with its fixed command, and only the steptrace exploration
// form is accepted.
func TestExplorationTraceExportBindsTerminationAndFixedHelper(t *testing.T) {
	for _, kind := range []string{"valid", "still-running", "plain-trace", "no-change-form", "previous-form", "bad-flag", "too-many-repeats", "content", "oversized", "helper-exit", "helper-exit-with-output", "review-session"} {
		t.Run(kind, func(t *testing.T) {
			b, pod, _ := workspaceBinding(t)
			session, calls := workspaceSession(t, b, pod, func(p *core.Pod, n int32) {
				if n >= 2 && kind != "still-running" {
					p.Status.ContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 25}}
				}
			}, func(r *http.Request, conn *websocket.Conn) {
				expected := []string{"/workspace-transfer", "exploration-trace", "--pod-uid", b.PodUID, "--source-sha", strings.Repeat("a", 40)}
				if !reflect.DeepEqual(r.URL.Query()["command"], expected) || r.URL.Query().Get("stdin") != "" {
					t.Error("unbound exploration trace helper")
				}
				out := []byte("2:rk12rk12~1~1")
				switch kind {
				case "plain-trace":
					out = []byte("2:rk12rk12")
				case "no-change-form":
					out = []byte("2:rk12rk12;0")
				case "previous-form":
					out = []byte("2:rk12rk12~1")
				case "bad-flag":
					out = []byte("2:rk12rk12~1~2")
				case "too-many-repeats":
					out = []byte("2:rk12rk12~3~0")
				case "content":
					out = []byte("2:rk12rk12~abcdefabcdef~0")
				case "oversized":
					out = []byte("64:" + strings.Repeat("rk00", 64) + "~1~1" + strings.Repeat("0", 10))
				case "helper-exit-with-output":
					// A valid answer followed by a nonzero exit is void (G8):
					// a complete, closed exchange, so only the exit code
					// refuses it.
					conn.WriteMessage(websocket.BinaryMessage, append([]byte{1}, []byte("2:rk12rk12~1~1")...))
					conn.WriteMessage(websocket.BinaryMessage, append([]byte{3}, []byte(`{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"1"}]}}`)...))
					conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
					return
				case "helper-exit":
					conn.WriteMessage(websocket.BinaryMessage, append([]byte{3}, []byte(`{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"1"}]}}`)...))
					conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
					return
				}
				workspaceReply(conn, out, true)
			})
			if kind == "review-session" {
				// A review session has no trace (G7): refused before any
				// exchange, although the helper would answer validly.
				session.reviewProfile = &executor.Profile{}
			}
			trace, err := session.ExportExplorationTrace(context.Background())
			if (kind == "valid") != (err == nil) {
				t.Fatalf("unexpected exploration trace result %v", err)
			}
			if kind == "valid" && (trace.Total != 2 || len(trace.Steps) != 2 || trace.RepeatReads != 1 || !trace.GuardStop) {
				t.Fatal("exploration trace changed", trace)
			}
			expected := int32(1)
			if kind == "still-running" || kind == "review-session" {
				expected = 0
			}
			if calls.Load() != expected {
				t.Fatal("live writer traced or transport retried", calls.Load())
			}
		})
	}
	var session *Session
	if _, err := session.ExportExplorationTrace(context.Background()); err == nil {
		t.Fatal("nil session traced")
	}
	// A review session has no trace (G7): refused before any exchange.
	if _, err := (&Session{reviewProfile: &executor.Profile{}}).ExportExplorationTrace(context.Background()); err == nil {
		t.Fatal("review session traced")
	}
}
