package podtransport

import (
	"bytes"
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
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

// answerRespond is a complete respond exchange: it reads the exact response
// from stdin and confirms it with its receipt and a success status.
func answerRespond(t *testing.T, w http.ResponseWriter, r *http.Request, reply modelmailbox.Envelope) {
	conn := upgradeExec(t, w, r)
	if conn == nil {
		return
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(time.Second))
	var input []byte
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if bytes.Equal(frame, []byte{255, 0}) {
			break
		}
		input = append(input, frame[1:]...)
	}
	if e, err := modelmailbox.Decode(input); err != nil || !bytes.Equal(e.Payload, reply.Payload) {
		t.Error("exact input changed")
		return
	}
	_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{1}, receiptBytes(reply)...))
	_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{3}, `{"status":"Success"}`...))
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
}

// The broker's publication bound leaves the transport's before-observation
// room to repeat one transiently failed pod GET (#1016): before, its 5 s left
// none, and one 503 right after a completed model call stopped the call at
// model-publication-before-observation. The respond exchange still runs once.
func TestPublicationRepeatsATransientlyFailedObservationWithinTheBrokerBound(t *testing.T) {
	if modelbroker.PublicationBound < readAttemptBound+2*readAttemptBound+readAttemptBound+250*time.Millisecond {
		t.Fatal("the broker's publication bound leaves no room to repeat the observation")
	}
	for _, kind := range []string{"once", "always", "changed"} {
		t.Run(kind, func(t *testing.T) {
			binding, pod, reply := bindingFixture(t)
			var gets, execs atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/exec") {
					execs.Add(1)
					answerRespond(t, w, r, reply)
					return
				}
				n := gets.Add(1)
				// GET 1 binds; GET 2 is the publication's before-observation.
				if (kind == "once" && n == 2) || (kind == "always" && n >= 2) {
					unavailableExec(w, 503, "ServiceUnavailable")
					return
				}
				p := pod.DeepCopy()
				if kind == "changed" && n >= 2 {
					p.UID = "33333333-3333-4333-8333-333333333333"
				}
				json.NewEncoder(w).Encode(p)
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
			ctx, cancel := context.WithTimeout(context.Background(), modelbroker.PublicationBound)
			defer cancel()
			err = session.Publish(ctx, reply)
			var stage interface{ PublicationStage() string }
			switch kind {
			case "once":
				if err != nil || execs.Load() != 1 || gets.Load() != 4 {
					t.Fatalf("transient observation not repeated: %v execs=%d gets=%d", err, execs.Load(), gets.Load())
				}
			case "always":
				// Nothing was read and nothing was sent: named apart from a
				// refused observation, still ErrTransport.
				if !errors.Is(err, ErrTransport) || !errors.As(err, &stage) || stage.PublicationStage() != "before-observation-unavailable" || execs.Load() != 0 {
					t.Fatalf("unavailable observation: %v execs=%d", err, execs.Load())
				}
			case "changed":
				// A pod that was read and refused is never repeated.
				if !errors.Is(err, ErrTransport) || !errors.As(err, &stage) || stage.PublicationStage() != "before-observation" || execs.Load() != 0 || gets.Load() != 2 {
					t.Fatalf("refused observation: %v execs=%d gets=%d", err, execs.Load(), gets.Load())
				}
			}
		})
	}
}
