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
	protocol "k8s.io/apimachinery/pkg/util/remotecommand"
)

// readPrinted runs ReadRequest (or ReadToolRequest) against a pod whose read
// helper exits 0 after printing raw, as a helper with other rules or a pod
// clock behind the controller's would.
func readPrinted(t *testing.T, tool bool, raw func(attempt, pod string) []byte) error {
	t.Helper()
	return readPrintedWhile(t, tool, func() {}, raw)
}

// readPrintedWhile is readPrinted whose helper runs during before answering.
func readPrintedWhile(t *testing.T, tool bool, during func(), raw func(attempt, pod string) []byte) error {
	t.Helper()
	binding, pod, reply := bindingFixture(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/exec") {
			json.NewEncoder(w).Encode(pod)
			return
		}
		conn := upgradeExec(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		during()
		_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{protocol.StreamStdOut}, raw(reply.Attempt, reply.PodUID)...))
		_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{protocol.StreamErr}, `{"status":"Success"}`...))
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if tool {
		_, err = session.ReadToolRequest(ctx)
	} else {
		_, err = session.ReadRequest(ctx)
	}
	return err
}

func printed(change func(*modelmailbox.Envelope)) func(attempt, pod string) []byte {
	return func(attempt, pod string) []byte {
		payload := []byte(`{"model":"fixture-model","messages":[{"role":"user","content":"x"}],"max_tokens":16,"stream":false}`)
		e := modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: attempt, PodUID: pod, Sequence: 1,
			RequestSHA256: modelmailbox.Digest(payload), Payload: payload, ExpiresAt: time.Now().Add(time.Minute).UnixMilli()}
		change(&e)
		raw, _ := json.Marshal(e)
		return append(raw, '\n')
	}
}

func rebind(e *modelmailbox.Envelope, payload string) {
	e.Payload = []byte(payload)
	e.RequestSHA256 = modelmailbox.Digest(e.Payload)
}

// The controller's read names the envelope rule that refused the printed
// request (issue #1842) and keeps every caller's decision: the cause stays
// ErrTransport and no envelope step is transient.
func TestReadRequestNamesTheEnvelopeRule(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  func(attempt, pod string) []byte
		want string
	}{
		"expired":  {printed(func(e *modelmailbox.Envelope) { e.ExpiresAt = time.Now().Add(-90 * time.Second).UnixMilli() }), "envelope-expired"},
		"identity": {printed(func(e *modelmailbox.Envelope) { e.Attempt = "other-attempt" }), "envelope-identity"},
		"version":  {printed(func(e *modelmailbox.Envelope) { e.Version = "ai-sdlc.model-mailbox/v0" }), "envelope-version"},
		"sequence": {printed(func(e *modelmailbox.Envelope) { e.Sequence = modelmailbox.MaxRequests + 1 }), "envelope-sequence"},
		"digest":   {printed(func(e *modelmailbox.Envelope) { e.RequestSHA256 = strings.Repeat("0", 64) }), "envelope-digest"},
		"status":   {printed(func(e *modelmailbox.Envelope) { e.Status = 200 }), "envelope-status"},
		"messages": {printed(func(e *modelmailbox.Envelope) { rebind(e, `{"model":"m","messages":[]}`) }), "envelope-messages"},
		"field":    {printed(func(e *modelmailbox.Envelope) { rebind(e, `{"model":"m","messages":[{}],"url":"x"}`) }), "envelope-field"},
		"fields":   {func(string, string) []byte { return []byte(`{"version":"x"}`) }, "envelope-fields"},
		"encoding": {func(a, p string) []byte {
			return []byte(strings.Replace(string(printed(func(*modelmailbox.Envelope) {})(a, p)), `"status":0`, `"status":"0"`, 1))
		}, "envelope-encoding"},
	} {
		t.Run(name, func(t *testing.T) {
			err := readPrinted(t, false, tc.raw)
			if ReadStep(err) != tc.want || !KnownReadStep(tc.want) || TransientRead(err) || !errors.Is(err, ErrTransport) {
				t.Fatalf("got step %q transient %v (%v), want %q", ReadStep(err), TransientRead(err), err, tc.want)
			}
			var expiry interface {
				ExpiryObservation() (passed, read time.Duration, ok bool)
			}
			timed := false
			if errors.As(err, &expiry) {
				_, _, timed = expiry.ExpiryObservation()
			}
			if timed != (tc.want == "envelope-expired") {
				t.Fatalf("expiry timing present=%v for %s", timed, tc.want)
			}
		})
	}
}

// An expired request keeps, by the controller's clock alone, how long its
// window had passed and how long the read took. A window that ended 90 s
// before a read of well under a second proves the pod clock behind
// (passed > read), the cause the helper's own acceptance implies.
func TestExpiredReadKeepsBoundedTiming(t *testing.T) {
	err := readPrinted(t, false, printed(func(e *modelmailbox.Envelope) { e.ExpiresAt = time.Now().Add(-90 * time.Second).UnixMilli() }))
	var expiry interface {
		ExpiryObservation() (passed, read time.Duration, ok bool)
	}
	if !errors.As(err, &expiry) {
		t.Fatalf("no expiry observation: %v", err)
	}
	passed, read, ok := expiry.ExpiryObservation()
	if !ok || passed < 90*time.Second || passed > 120*time.Second || read <= 0 || read >= passed {
		t.Fatalf("passed %s read %s ok %v", passed, read, ok)
	}
	if strings.Contains(err.Error(), "fixture-model") || strings.Contains(err.Error(), "22222222") {
		t.Fatal("read failure text carries envelope content")
	}
}

// The read time covers the whole exchange: the read clock is advanced 400 ms
// while the helper runs, so a read timed from before the exchange sees it and
// one timed from after it would not, which would mistake a window that ended
// during the read for a pod clock behind. No real-clock wait.
func TestExpiredReadTimesTheWholeExchange(t *testing.T) {
	var elapsed atomic.Int64
	base := time.Now()
	previous := readNow
	readNow = func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
	t.Cleanup(func() { readNow = previous })
	expires := base.Add(-time.Second).UnixMilli()
	err := readPrintedWhile(t, false, func() { elapsed.Add(int64(400 * time.Millisecond)) },
		printed(func(e *modelmailbox.Envelope) { e.ExpiresAt = expires }))
	var expiry interface {
		ExpiryObservation() (passed, read time.Duration, ok bool)
	}
	if !errors.As(err, &expiry) {
		t.Fatalf("no expiry observation: %v", err)
	}
	passed, read, ok := expiry.ExpiryObservation()
	if !ok || read != 400*time.Millisecond || passed < 1400*time.Millisecond || passed > 1401*time.Millisecond {
		t.Fatalf("passed %s read %s ok %v: the read must cover the exchange", passed, read, ok)
	}
}

// The verdict compares the window's end with the read's start as wall-clock
// instants: a window that ended after the read started is never "behind",
// however the durations compare, and one that ended before it always is.
func TestExpiredReadVerdictUsesWallClockInstants(t *testing.T) {
	for name, tc := range map[string]struct {
		startAgo, endedAgo time.Duration
		behind             bool
	}{
		"ended during the read": {10 * time.Second, time.Second, false},
		"ended before the read": {time.Second, 10 * time.Second, true},
	} {
		t.Run(name, func(t *testing.T) {
			var elapsed atomic.Int64
			base := time.Now().Add(-tc.startAgo)
			previous := readNow
			readNow = func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
			t.Cleanup(func() { readNow = previous })
			expires := time.Now().Add(-tc.endedAgo).UnixMilli()
			err := readPrintedWhile(t, false, func() { elapsed.Add(int64(20 * time.Second)) },
				printed(func(e *modelmailbox.Envelope) { e.ExpiresAt = expires }))
			var verdict interface{ WindowEndedBeforeRead() bool }
			if !errors.As(err, &verdict) || verdict.WindowEndedBeforeRead() != tc.behind {
				t.Fatalf("%v: want behind=%v", err, tc.behind)
			}
		})
	}
	if (readError{step: "envelope-identity"}).WindowEndedBeforeRead() {
		t.Fatal("a read without expiry timing claimed a verdict")
	}
}

func TestToolReadNamesTheEnvelopeRule(t *testing.T) {
	tool := func(change func(*modelmailbox.Envelope)) func(attempt, pod string) []byte {
		return printed(func(e *modelmailbox.Envelope) {
			e.Kind = "tool-request"
			rebind(e, `{"tool":"build_test","target":"app","diff":""}`)
			change(e)
		})
	}
	for name, tc := range map[string]struct {
		raw  func(attempt, pod string) []byte
		want string
	}{
		"tool-sequence": {tool(func(e *modelmailbox.Envelope) { e.Sequence = modelmailbox.MaxToolCalls + 1 }), "envelope-sequence"},
		"tool-target":   {tool(func(e *modelmailbox.Envelope) { rebind(e, `{"tool":"build_test"}`) }), "envelope-tool"},
		"tool-expired":  {tool(func(e *modelmailbox.Envelope) { e.ExpiresAt = time.Now().Add(-time.Second).UnixMilli() }), "envelope-expired"},
	} {
		t.Run(name, func(t *testing.T) {
			err := readPrinted(t, true, tc.raw)
			if ReadStep(err) != tc.want || TransientRead(err) || !errors.Is(err, ErrTransport) {
				t.Fatalf("got step %q transient %v (%v), want %q", ReadStep(err), TransientRead(err), err, tc.want)
			}
		})
	}
}

// Every rule is a known read step, and nothing else after the envelope prefix.
func TestEnvelopeReadStepsAreClosed(t *testing.T) {
	for _, rule := range modelmailbox.Rules {
		if !KnownReadStep("envelope-" + rule) {
			t.Fatalf("envelope-%s not a known read step", rule)
		}
	}
	for _, bad := range []string{"envelope-", "envelope-other", "envelope-expired-x", "envelope-size|x", "xenvelope-size"} {
		if KnownReadStep(bad) {
			t.Fatalf("%q admitted", bad)
		}
	}
	if !KnownReadStep("envelope") {
		t.Fatal("bare envelope (an unnamed refusal) must stay known")
	}
}
