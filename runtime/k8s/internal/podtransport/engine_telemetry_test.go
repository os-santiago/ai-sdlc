package podtransport

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
	core "k8s.io/api/core/v1"
)

// The engine telemetry helper runs only after the original worker exited,
// with its fixed command, and only a record that validates again here is
// accepted.
func TestEngineTelemetryExportBindsTerminationAndFixedHelper(t *testing.T) {
	line, err := os.ReadFile("../enginetelemetry/testdata/valid-line.json")
	if err != nil {
		t.Fatal(err)
	}
	summary, err := enginetelemetry.Parse(bytes.TrimSuffix(line, []byte("\n")))
	if err != nil {
		t.Fatal(err)
	}
	zero := 0
	var record enginetelemetry.Record
	record.Add(enginetelemetry.Run{Status: enginetelemetry.StatusValid, ObservedExit: &zero, ElapsedMs: 2000, Summary: &summary})
	valid, err := record.Encode()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"valid", "still-running", "forged-exit", "not-json", "oversized", "helper-exit"} {
		t.Run(kind, func(t *testing.T) {
			b, pod, _ := workspaceBinding(t)
			session, calls := workspaceSession(t, b, pod, func(p *core.Pod, n int32) {
				if n >= 2 && kind != "still-running" {
					p.Status.ContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}
				}
			}, func(r *http.Request, conn *websocket.Conn) {
				expected := []string{"/workspace-transfer", "engine-telemetry", "--pod-uid", b.PodUID, "--source-sha", strings.Repeat("a", 40)}
				if !reflect.DeepEqual(r.URL.Query()["command"], expected) || r.URL.Query().Get("stdin") != "" {
					t.Error("unbound engine telemetry helper")
				}
				out := valid
				switch kind {
				case "forged-exit":
					out = bytes.Replace(valid, []byte(`"observedExit":0`), []byte(`"observedExit":7`), 1)
				case "not-json":
					out = []byte("src/Private.java")
				case "oversized":
					out = append(append([]byte{}, valid...), bytes.Repeat([]byte(" "), enginetelemetry.MaxRecordBytes)...)
				case "helper-exit":
					conn.WriteMessage(websocket.BinaryMessage, append([]byte{3}, []byte(`{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"1"}]}}`)...))
					return
				}
				workspaceReply(conn, out, true)
			})
			got, err := session.ExportEngineTelemetry(context.Background())
			if (kind == "valid") != (err == nil) {
				t.Fatalf("unexpected result %v", err)
			}
			if kind == "valid" && (len(got.Runs) != 1 || got.Runs[0].Summary == nil || got.Runs[0].Summary.StepCount != 4) {
				t.Fatal("record changed", got)
			}
			expected := int32(1)
			if kind == "still-running" {
				expected = 0
			}
			if calls.Load() != expected {
				t.Fatal("live writer read or transport retried", calls.Load())
			}
		})
	}
	var session *Session
	if _, err := session.ExportEngineTelemetry(context.Background()); err == nil {
		t.Fatal("nil session read")
	}
}
