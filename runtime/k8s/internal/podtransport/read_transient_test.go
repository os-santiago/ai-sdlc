package podtransport

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	core "k8s.io/api/core/v1"
	protocol "k8s.io/apimachinery/pkg/util/remotecommand"
)

// A failed tool request read is transient only when nothing was observed
// because the path to the pod failed: the exec stream, the API server's relay,
// the helper's own deadline, or a pod GET that could not be read. An invalid
// envelope, another helper exit, a permission refusal or a pod that was read
// but no longer matches the binding is never transient (#1008).
func TestToolReadClassifiesTransientFailures(t *testing.T) {
	type want struct {
		step      string
		transient bool
	}
	cases := map[string]want{
		"drop":          {"helper-transport-exec", true},
		"relay":         {"helper-transport-relay", true},
		"exec-503":      {"helper-transport-exec", true},
		"exit-124":      {"helper-exit-124", true},
		"exit-1":        {"helper-exit-1", false},
		"wrong-kind":    {"envelope-version", false},
		"exec-403":      {"helper-transport", false},
		"exec-404":      {"helper-transport", false},
		"pod-503":       {"before-observation", true},
		"pod-forbidden": {"before-observation", false},
		"pod-changed":   {"before-observation", false},
		"pod-gone":      {"before-observation", false},
	}
	for kind, expected := range cases {
		t.Run(kind, func(t *testing.T) {
			binding, pod, reply := bindingFixture(t)
			var bound atomic.Bool
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/exec") {
					switch {
					case !bound.Load():
					case kind == "pod-503":
						unavailableExec(w, 503, "ServiceUnavailable")
						return
					case kind == "pod-forbidden":
						unavailableExec(w, 403, "Forbidden")
						return
					case kind == "pod-gone":
						unavailableExec(w, 404, "NotFound")
						return
					case kind == "pod-changed":
						changed := pod
						changed.UID = "33333333-3333-4333-8333-333333333333"
						json.NewEncoder(w).Encode(changed)
						return
					}
					json.NewEncoder(w).Encode(pod)
					return
				}
				switch kind {
				case "drop":
					dropExec(t, w, r)
					return
				case "relay":
					relayFailure(t, w, r)
					return
				case "exec-503":
					unavailableExec(w, 503, "ServiceUnavailable")
					return
				case "exec-403":
					unavailableExec(w, 403, "Forbidden")
					return
				case "exec-404":
					unavailableExec(w, 404, "NotFound")
					return
				}
				conn := upgradeExec(t, w, r)
				if conn == nil {
					return
				}
				defer conn.Close()
				status := `{"status":"Success"}`
				switch kind {
				case "exit-124", "exit-1":
					status = `{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"` + strings.TrimPrefix(kind, "exit-") + `"}]}}`
				case "wrong-kind":
					payload := []byte(`{"tool":"a","target":"b","diff":""}`)
					wrong := modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: reply.Attempt, PodUID: reply.PodUID, Sequence: 1,
						RequestSHA256: modelmailbox.Digest(payload), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: payload}
					out, _ := json.Marshal(wrong)
					_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{protocol.StreamStdOut}, out...))
				}
				_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{protocol.StreamErr}, status...))
				_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			}))
			defer server.Close()
			ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			client, err := NewClient(Config{APIServer: server.URL, CA: ca, BearerToken: strings.Repeat("x", 32)})
			if err != nil {
				t.Fatal(err)
			}
			session, err := Bind(context.Background(), client, binding)
			if err != nil {
				t.Fatal(err)
			}
			bound.Store(true)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, err = session.ReadToolRequest(ctx)
			if err == nil || errors.Is(err, modelmailbox.ErrPending) {
				t.Fatalf("read succeeded: %v", err)
			}
			if ReadStep(err) != expected.step || TransientRead(err) != expected.transient {
				t.Fatalf("got step %q transient %v (%v), want %q %v", ReadStep(err), TransientRead(err), err, expected.step, expected.transient)
			}
			// The classification never changes what callers already decide on.
			if !errors.Is(err, ErrTransport) && !errors.Is(err, ErrPermission) {
				t.Fatalf("cause lost: %v", err)
			}
		})
	}
}

func TestTransientReadNeedsANamedTransportStep(t *testing.T) {
	for step, transient := range map[string]bool{
		"helper-transport-exec": true, "helper-transport-relay": true, "helper-transport-deadline": true, "helper-exit-124": true,
		"helper-transport-expired": false, "helper-transport": false, "helper-exit-1": false, "helper-exit-3": false, "envelope": false,
		"envelope-expired": false, "envelope-messages": false, "envelope-size": false, "envelope-identity": false,
	} {
		if got := TransientRead(readFailure(step, ErrTransport)); got != transient {
			t.Fatalf("%s: transient %v", step, got)
		}
	}
	for _, step := range []string{"before-observation", "after-observation"} {
		if !TransientRead(readFailure(step, errPodUnavailable)) || TransientRead(readFailure(step, ErrTransport)) || TransientRead(readFailure(step, ErrPermission)) {
			t.Fatalf("%s: only an unreadable pod is transient", step)
		}
	}
	if TransientRead(ErrTransport) || TransientRead(errPodUnavailable) || TransientRead(ErrWorkerExited) || TransientRead(readFailure("sensitive", errPodUnavailable)) {
		t.Fatal("only a named read failure may be transient")
	}
	if !errors.Is(errPodUnavailable, ErrTransport) {
		t.Fatal("an unreadable pod must stay ErrTransport for every other caller")
	}
}

// A certificate or TLS refusal on the pod GET is a configuration fault, as
// on the exec path (tlsRefusal): the GET is not retried and the failure is
// never an unread pod, so it is not transient and keeps ErrTransport.
func TestPodGetTLSRefusalIsNotTransient(t *testing.T) {
	binding, pod, _ := bindingFixture(t)
	session := (&fallbackServer{}).session(t, binding, pod)
	var hits atomic.Int32
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer untrusted.Close()
	// The client's CA does not trust this server: the pod GET's handshake is
	// refused before any answer exists.
	session.client.base = untrusted.URL
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := session.ReadRequest(ctx)
	if ReadStep(err) != "before-observation" || TransientRead(err) || !errors.Is(err, ErrTransport) {
		t.Fatalf("got %v (step %q transient %v), want a refused observation", err, ReadStep(err), TransientRead(err))
	}
	if hits.Load() != 1 {
		t.Fatalf("a TLS refusal was retried: %d pod GETs", hits.Load())
	}
}

// A worker that exits between the controller's exit check and a tool read
// (live on the SPDY fallback: zero exit right after the last tool answer) is
// observed by the read's before-observation: the read helper never runs, no
// exec is opened, and the result is ErrWorkerExited itself, not a read
// failure with a step. The controller decides on the exit code (#1203).
func TestToolReadObservesAWorkerExitBeforeAnyExec(t *testing.T) {
	binding, pod, _ := bindingFixture(t)
	var exited atomic.Bool
	f := &fallbackServer{
		observe: func(p *core.Pod, _ int32) {
			if !exited.Load() {
				return
			}
			for i := range p.Status.ContainerStatuses {
				if status := &p.Status.ContainerStatuses[i]; status.Name == "worker" {
					status.State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0, ContainerID: status.ContainerID}}
				}
			}
		},
		spdy: func(e *spdyExchange) {
			e.status.Write([]byte(kubeletExit("3")))
		},
	}
	session := f.session(t, binding, pod)
	if _, err := session.ReadToolRequest(context.Background()); !errors.Is(err, modelmailbox.ErrPending) {
		t.Fatalf("running worker: %v", err)
	}
	execs := f.spdyCalls.Load()
	exited.Store(true)
	_, err := session.ReadToolRequest(context.Background())
	if !errors.Is(err, ErrWorkerExited) || ReadStep(err) != "" || TransientRead(err) {
		t.Fatalf("got %v (step %q transient %v), want the observed exit", err, ReadStep(err), TransientRead(err))
	}
	if f.spdyCalls.Load() != execs {
		t.Fatal("the read helper ran after the worker exited")
	}
}
