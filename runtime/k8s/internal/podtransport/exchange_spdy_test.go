package podtransport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	spdyserver "k8s.io/apimachinery/pkg/util/httpstream/spdy"
	protocol "k8s.io/apimachinery/pkg/util/remotecommand"
)

// spdyExchange is one helper exec served over SPDY V4: the helper's stdin
// (after its EOF) and the streams it answers on.
type spdyExchange struct {
	r    *http.Request
	conn httpstream.Connection
	// netConn is the hijacked connection under conn, to drop it abruptly.
	netConn                net.Conn
	stdin                  []byte
	stdout, stderr, status httpstream.Stream
}

// kubeletSuccess is the status the kubelet writes on the V4 error stream
// when the command exits 0.
const kubeletSuccess = `{"metadata":{},"status":"Success"}`

func kubeletExit(code string) string {
	return `{"metadata":{},"status":"Failure","message":"command terminated with non-zero exit code","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"` + code + `"}]}}`
}

// fallbackServer is an API server whose exec endpoint behaves like
// OpenShift 4.21 without the WebSocket stream translator (#1168): websocket
// decides each WebSocket upgrade (nil refuses it with the container
// runtime's plain 403) and spdy each SPDY one (nil refuses it the same way).
type fallbackServer struct {
	websocket func(*http.Request, *websocket.Conn)
	spdy      func(*spdyExchange)
	// spdyStatus, when set, answers the SPDY upgrade with this Status.
	spdyStatus func(http.ResponseWriter)
	// websocketRaw, when set, handles the WebSocket request itself.
	websocketRaw func(http.ResponseWriter, *http.Request)
	// spdyRaw, when set, handles the SPDY request itself.
	spdyRaw func(http.ResponseWriter, *http.Request)
	// websocketProtocol, when set, upgrades the WebSocket with this
	// subprotocol instead of V5.
	websocketProtocol string
	// websocketNoSubprotocol upgrades the WebSocket without any subprotocol.
	websocketNoSubprotocol bool
	// skipStdin answers without reading stdin, as a helper that exits early.
	skipStdin          bool
	wsCalls, spdyCalls atomic.Int32
	// served tracks the SPDY exec handlers, which outlive the request once
	// the connection is hijacked: the test waits for them before it ends.
	served              sync.WaitGroup
	observe             func(*core.Pod, int32)
	gets                atomic.Int32
	websocketStatusCode int
}

func runtimeRefusal(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	w.Write([]byte("requested protocol(s) are not supported"))
}

func (f *fallbackServer) session(t *testing.T, b Binding, pod core.Pod) *Session {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 32) {
			t.Error("credential binding changed")
			w.WriteHeader(401)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/exec") {
			p := pod.DeepCopy()
			if f.observe != nil {
				f.observe(p, f.gets.Add(1))
			}
			json.NewEncoder(w).Encode(p)
			return
		}
		if r.Method != "GET" || r.URL.Query().Get("container") != "mailbox" || r.URL.Query().Get("tty") != "false" {
			t.Error("arbitrary helper transport")
			w.WriteHeader(400)
			return
		}
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			f.wsCalls.Add(1)
			if f.websocketRaw != nil {
				f.websocketRaw(w, r)
				return
			}
			if f.websocketStatusCode != 0 {
				unavailableExec(w, f.websocketStatusCode, http.StatusText(f.websocketStatusCode))
				return
			}
			if f.websocket == nil {
				runtimeRefusal(w)
				return
			}
			subprotocol := protocol.StreamProtocolV5Name
			if f.websocketProtocol != "" {
				subprotocol = f.websocketProtocol
			}
			header := http.Header{}
			if f.websocketProtocol != "" {
				header.Set("Sec-WebSocket-Protocol", subprotocol)
			}
			upgrader := &websocket.Upgrader{Subprotocols: []string{protocol.StreamProtocolV5Name}}
			if f.websocketNoSubprotocol {
				upgrader = &websocket.Upgrader{}
			}
			conn, err := upgrader.Upgrade(w, r, header)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			f.websocket(r, conn)
			return
		}
		f.spdyCalls.Add(1)
		if f.spdyRaw != nil {
			f.spdyRaw(w, r)
			return
		}
		if f.spdyStatus != nil {
			f.spdyStatus(w)
			return
		}
		if f.spdy == nil {
			runtimeRefusal(w)
			return
		}
		f.served.Add(1)
		defer f.served.Done()
		serveSPDY(t, w, r, f.spdy, f.skipStdin)
	}))
	t.Cleanup(server.Close)
	// Cleanups run last-in first-out: every exec handler has returned, and
	// so has reported, before the test completes.
	t.Cleanup(f.served.Wait)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := NewClient(Config{APIServer: server.URL, CA: ca, BearerToken: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	session, err := Bind(context.Background(), client, b)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

// serveSPDY plays the kubelet's V4 exec server: it accepts the streams the
// query asks for, waits until each one's reply is sent, reads stdin to EOF,
// lets answer write the outputs and then closes every stream and the
// connection. Like the kubelet, it answers only once every reply is on the
// wire: the handler hands a stream over before its reply is written, so an
// answer that drops the connection could otherwise leave the client waiting
// for a reply that never comes, until the exchange's deadline (#1746).
//
// It closes the connection only after the client has: the client closes it
// once it has read every stream to its end, so a cleanly finished exchange
// is never mistaken for a dropped connection, whatever the scheduling. A
// client that gave up (its deadline) is not a server failure, so nothing is
// reported once the connection has ended.
func serveSPDY(t *testing.T, w http.ResponseWriter, r *http.Request, answer func(*spdyExchange), skipStdin bool) {
	if _, err := httpstream.Handshake(r, w, []string{protocol.StreamProtocolV4Name}); err != nil {
		t.Errorf("protocol: %v", err)
		return
	}
	type accepted struct {
		stream    httpstream.Stream
		replySent <-chan struct{}
	}
	streams := make(chan accepted, 4)
	capture := &hijackCapture{ResponseWriter: w}
	conn := spdyserver.NewResponseUpgrader().UpgradeResponse(capture, r, func(s httpstream.Stream, replySent <-chan struct{}) error {
		streams <- accepted{s, replySent}
		return nil
	})
	if conn == nil {
		t.Error("upgrade failed")
		return
	}
	defer conn.Close()
	// gone closes once the connection has ended. The server's streams end
	// only after it, so a failure caused by a departed client is never
	// reported.
	gone := conn.CloseChan()
	report := func(format string, args ...any) {
		select {
		case <-gone:
		default:
			t.Errorf(format, args...)
		}
	}
	want := 3
	if r.URL.Query().Get("stdin") == "true" {
		want = 4
	}
	exchange := &spdyExchange{r: r, conn: conn, netConn: capture.conn}
	var stdin httpstream.Stream
	var replies []<-chan struct{}
	for range want {
		select {
		case a := <-streams:
			s := a.stream
			replies = append(replies, a.replySent)
			switch s.Headers().Get(core.StreamType) {
			case core.StreamTypeError:
				exchange.status = s
			case core.StreamTypeStdout:
				exchange.stdout = s
			case core.StreamTypeStderr:
				exchange.stderr = s
			case core.StreamTypeStdin:
				stdin = s
			default:
				report("unexpected stream")
				return
			}
		case <-gone:
			return
		case <-time.After(2 * time.Second):
			report("streams not created")
			return
		}
	}
	for _, sent := range replies {
		select {
		case <-sent:
		case <-gone:
			return
		case <-time.After(2 * time.Second):
			report("stream replies not sent")
			return
		}
	}
	if stdin != nil && !skipStdin {
		raw, err := io.ReadAll(io.LimitReader(stdin, workspacebundle.MaxWireBytes+1))
		if err != nil {
			report("stdin: %v", err)
			return
		}
		exchange.stdin = raw
	}
	answer(exchange)
	exchange.stdout.Close()
	exchange.stderr.Close()
	exchange.status.Close()
	if stdin != nil && skipStdin {
		// The helper is gone without reading stdin. Stdin data frames nobody
		// reads block spdystream's frame pipeline, and with it the read loop
		// that would see the client close; the reset drops them, as the
		// helper's exit does, after the status is on the wire.
		stdin.Reset()
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		report("the client kept the connection after every stream ended")
	}
}

// hijackCapture keeps the connection the SPDY upgrader hijacks.
type hijackCapture struct {
	http.ResponseWriter
	conn net.Conn
}

func (h *hijackCapture) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffered, err := h.ResponseWriter.(http.Hijacker).Hijack()
	h.conn = conn
	return conn, buffered, err
}

func TestImportFallsBackToSPDYWhenTheWebSocketUpgradeIsRefused(t *testing.T) {
	b, pod, source := workspaceBinding(t)
	f := &fallbackServer{}
	f.spdy = func(e *spdyExchange) {
		q := e.r.URL.Query()
		if q.Get("command") == "/executor-control" {
			e.status.Write([]byte(kubeletSuccess))
			return
		}
		expected := []string{"/workspace-transfer", "import", "--pod-uid", b.PodUID, "--source-sha", strings.Repeat("a", 40), "--digest", workspacebundle.Digest(source)}
		if !reflect.DeepEqual(q["command"], expected) || q.Get("stdin") != "true" {
			t.Error("unbound source import")
		}
		if !bytes.Equal(e.stdin, source) {
			t.Error("source changed in transport")
		}
		receipt, _ := json.Marshal(map[string]any{"imported": true, "files": 1, "sourceSHA": strings.Repeat("a", 40), "bundleSHA256": workspacebundle.Digest(source)})
		// Fragments are legal; their cumulative bound applies.
		e.stdout.Write(receipt[:len(receipt)/2])
		e.stdout.Write(receipt[len(receipt)/2:])
		e.status.Write([]byte(kubeletSuccess))
	}
	session := f.session(t, b, pod)
	if err := session.ImportSource(context.Background(), source); err != nil {
		t.Fatalf("import through the SPDY fallback: %v (step %q)", err, ImportStep(err))
	}
	if f.wsCalls.Load() != 1 || f.spdyCalls.Load() != 1 {
		t.Fatalf("websocket %d, spdy %d upgrades; want one each", f.wsCalls.Load(), f.spdyCalls.Load())
	}
	// The refusal is remembered: the next helper goes straight to SPDY.
	if err := session.Start(context.Background()); err != nil {
		t.Fatalf("start over SPDY: %v", err)
	}
	if f.wsCalls.Load() != 1 || f.spdyCalls.Load() != 2 {
		t.Fatalf("websocket %d, spdy %d upgrades after start", f.wsCalls.Load(), f.spdyCalls.Load())
	}
}

func TestExportFallsBackToSPDYWithLargeOutput(t *testing.T) {
	b, pod, _ := workspaceBinding(t)
	// A multi-megabyte bundle crosses many SPDY frames and frame chunks.
	large := make([]byte, 3<<20)
	for i := range large {
		large[i] = byte('a' + i%26)
	}
	bundle := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{{Path: "large.txt", Mode: 0644, Data: large}}}
	out, err := workspacebundle.Encode(bundle)
	if err != nil {
		t.Fatal(err)
	}
	f := &fallbackServer{observe: func(p *core.Pod, n int32) {
		if n >= 2 {
			p.Status.ContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}
		}
	}}
	f.spdy = func(e *spdyExchange) {
		for rest := out; len(rest) > 0; {
			n := min(len(rest), 100_000)
			e.stdout.Write(rest[:n])
			rest = rest[n:]
		}
		e.status.Write([]byte(kubeletSuccess))
	}
	candidate, err := f.session(t, b, pod).ExportCandidate(context.Background())
	if err != nil {
		t.Fatalf("export through the SPDY fallback: %v (step %q)", err, ExportStep(err))
	}
	if !bytes.Equal(candidate.Bytes(), out) {
		t.Fatal("export changed in transport")
	}
}

// spdyOnly is a session whose cluster refuses every WebSocket exec upgrade.
func spdyOnly(t *testing.T, answer func(*spdyExchange)) (*Session, *fallbackServer) {
	b, pod, _ := bindingFixture(t)
	f := &fallbackServer{spdy: answer}
	return f.session(t, b, pod), f
}

func fixedHelper(stdin bool, outputLimit int, timeout time.Duration) helperOperation {
	return helperOperation{command: []string{"/model-mailbox", "read"}, inputLimit: 1 << 20, outputLimit: outputLimit, frames: 1024, timeout: timeout, stdin: stdin}
}

func TestSPDYExchangeKeepsTheWebSocketGuarantees(t *testing.T) {
	const limit = 64 * 1024
	cases := map[string]struct {
		answer  func(*spdyExchange)
		stdin   []byte
		timeout time.Duration
		check   func(t *testing.T, raw []byte, code int, err error)
	}{
		"stdin-and-exit-code": {
			stdin: bytes.Repeat([]byte("input"), 10_000),
			answer: func(e *spdyExchange) {
				if !bytes.Equal(e.stdin, bytes.Repeat([]byte("input"), 10_000)) {
					e.status.Write([]byte(kubeletExit("1")))
					return
				}
				e.stdout.Write([]byte("partial"))
				e.status.Write([]byte(kubeletExit("7")))
			},
			check: func(t *testing.T, raw []byte, code int, err error) {
				if err != nil || code != 7 || string(raw) != "partial" {
					t.Fatalf("got %q, %d, %v; want the helper's exit 7 and output", raw, code, err)
				}
			},
		},
		"output-at-limit": {
			answer: func(e *spdyExchange) {
				e.stdout.Write(bytes.Repeat([]byte("x"), limit))
				e.status.Write([]byte(kubeletSuccess))
			},
			check: func(t *testing.T, raw []byte, code int, err error) {
				if err != nil || code != 0 || len(raw) != limit {
					t.Fatalf("got %d bytes, %d, %v", len(raw), code, err)
				}
			},
		},
		"oversized-stdout": {
			answer: func(e *spdyExchange) {
				e.stdout.Write(bytes.Repeat([]byte("x"), limit+1))
				e.status.Write([]byte(kubeletSuccess))
			},
			check: protocolViolation,
		},
		"oversized-stderr": {
			answer: func(e *spdyExchange) {
				e.stderr.Write(bytes.Repeat([]byte("x"), 8193))
				e.status.Write([]byte(kubeletSuccess))
			},
			check: protocolViolation,
		},
		"stderr-on-success": {
			answer: func(e *spdyExchange) {
				e.stderr.Write([]byte("warning"))
				e.status.Write([]byte(kubeletSuccess))
			},
			check: protocolViolation,
		},
		"oversized-status": {
			answer: func(e *spdyExchange) { e.status.Write(bytes.Repeat([]byte("x"), 8193)) },
			check:  protocolViolation,
		},
		"no-status": {
			answer: func(e *spdyExchange) { e.stdout.Write([]byte("output")) },
			check:  protocolViolation,
		},
		"truncated-status": {
			answer: func(e *spdyExchange) { e.status.Write([]byte(`{"status":`)) },
			check:  protocolViolation,
		},
		"deadline": {
			timeout: 300 * time.Millisecond,
			answer:  func(e *spdyExchange) { time.Sleep(1500 * time.Millisecond) },
			check: func(t *testing.T, raw []byte, code int, err error) {
				var failed transportError
				if !errors.As(err, &failed) || failed.cause != "deadline" {
					t.Fatalf("got %v, want the exchange's deadline", err)
				}
			},
		},
	}
	for kind, c := range cases {
		t.Run(kind, func(t *testing.T) {
			session, f := spdyOnly(t, c.answer)
			timeout := c.timeout
			if timeout == 0 {
				timeout = 5 * time.Second
			}
			start := time.Now()
			raw, code, err := session.exchangeFixed(context.Background(), fixedHelper(c.stdin != nil, limit, timeout), c.stdin)
			c.check(t, raw, code, err)
			if time.Since(start) > timeout+time.Second {
				t.Fatalf("exchange took %v", time.Since(start))
			}
			if f.wsCalls.Load() != 1 || f.spdyCalls.Load() != 1 {
				t.Fatalf("websocket %d, spdy %d upgrades; want one each", f.wsCalls.Load(), f.spdyCalls.Load())
			}
		})
	}
}

func protocolViolation(t *testing.T, raw []byte, code int, err error) {
	t.Helper()
	var failed transportError
	if err != ErrTransport || errors.As(err, &failed) || raw != nil || code != 0 {
		t.Fatalf("got %q, %d, %v; want a plain protocol violation", raw, code, err)
	}
}

// Only a WebSocket upgrade refused without a Status may make the single SPDY
// attempt. A Status refusal, a stream that failed after the upgrade and a
// failed SPDY attempt are never repeated: the helpers are not idempotent.
func TestSPDYFallbackHappensOnlyOnceAndOnlyForARefusedUpgrade(t *testing.T) {
	statusExit := func(e *spdyExchange) { e.status.Write([]byte(kubeletSuccess)) }
	cases := map[string]struct {
		server          *fallbackServer
		ws, spdy        int32
		permission      bool
		upgradeRefusal  bool
		refusedRecorded bool
		// transient: a throttled or unavailable API server is an interrupted
		// exchange (transportError "exec"), never a plain transport fault.
		transient bool
	}{
		"websocket-capable": {server: &fallbackServer{
			websocket: func(_ *http.Request, conn *websocket.Conn) {
				conn.SetReadDeadline(time.Now().Add(time.Second))
				for {
					if _, frame, err := conn.ReadMessage(); err != nil || bytes.Equal(frame, []byte{protocol.StreamClose, protocol.StreamStdIn}) {
						break
					}
				}
				conn.WriteMessage(websocket.BinaryMessage, append([]byte{protocol.StreamErr}, kubeletSuccess...))
				conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			},
			spdy: statusExit,
		}, ws: 1},
		"websocket-dropped-after-upgrade": {server: &fallbackServer{
			websocket: func(_ *http.Request, conn *websocket.Conn) { conn.NetConn().Close() },
			spdy:      statusExit,
		}, ws: 1, transient: true},
		"websocket-forbidden-status": {server: &fallbackServer{websocketStatusCode: 403, spdy: statusExit}, ws: 1, permission: true},
		"websocket-not-found-status": {server: &fallbackServer{websocketStatusCode: 404, spdy: statusExit}, ws: 1},
		"websocket-unavailable":      {server: &fallbackServer{websocketStatusCode: 503, spdy: statusExit}, ws: 1, transient: true},
		"spdy-dropped-after-upgrade": {server: &fallbackServer{spdy: func(e *spdyExchange) {
			e.stdout.Write([]byte("partial"))
			e.stdout.Reset()
		}}, ws: 1, spdy: 1, refusedRecorded: true},
		"spdy-refused":   {server: &fallbackServer{}, ws: 1, spdy: 1, upgradeRefusal: true},
		"spdy-forbidden": {server: &fallbackServer{spdyStatus: func(w http.ResponseWriter) { unavailableExec(w, 403, "Forbidden") }}, ws: 1, spdy: 1, permission: true},
		// k8s.io/streaming (1.36+) no longer decodes a refused upgrade's
		// Status; the exchange does (#1382). A Status other than Forbidden is
		// not a permission refusal, and a 403 without a Status is a refused
		// upgrade, as before.
		"spdy-not-found-status": {server: &fallbackServer{spdyStatus: func(w http.ResponseWriter) { unavailableExec(w, 404, "NotFound") }}, ws: 1, spdy: 1},
		"spdy-unavailable":      {server: &fallbackServer{spdyStatus: func(w http.ResponseWriter) { unavailableExec(w, 503, "ServiceUnavailable") }}, ws: 1, spdy: 1, transient: true},
		"spdy-throttled":        {server: &fallbackServer{spdyStatus: func(w http.ResponseWriter) { unavailableExec(w, 429, "TooManyRequests") }}, ws: 1, spdy: 1, transient: true},
		"spdy-forbidden-plain": {server: &fallbackServer{spdyStatus: func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte("forbidden"))
		}}, ws: 1, spdy: 1, upgradeRefusal: true},
	}
	for kind, c := range cases {
		t.Run(kind, func(t *testing.T) {
			b, pod, _ := bindingFixture(t)
			f := c.server
			session := f.session(t, b, pod)
			_, _, err := session.exchangeFixed(context.Background(), fixedHelper(true, 1024, 2*time.Second), []byte("not idempotent"))
			if kind == "websocket-capable" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrTransport) && !errors.Is(err, ErrPermission) {
				t.Fatalf("got %v", err)
			}
			if c.permission != errors.Is(err, ErrPermission) {
				t.Fatalf("permission refusal %v", err)
			}
			var failed transportError
			if transient := errors.As(err, &failed) && failed.cause == "exec"; c.transient != transient {
				t.Fatalf("transient %v: got %v", c.transient, err)
			}
			if c.upgradeRefusal != (helperStep(err) == "helper-upgrade") {
				t.Fatalf("got %v, step %q", err, helperStep(err))
			}
			if f.wsCalls.Load() != c.ws || f.spdyCalls.Load() != c.spdy {
				t.Fatalf("websocket %d, spdy %d upgrades; want %d, %d", f.wsCalls.Load(), f.spdyCalls.Load(), c.ws, c.spdy)
			}
			if session.client.websocketRefused.Load() != c.refusedRecorded {
				t.Fatal("websocket refusal recorded wrongly")
			}
		})
	}
}

// A cluster that refuses the exec upgrade on both protocols names it:
// source-helper-upgrade, export-helper-upgrade and the read's
// helper-transport-upgrade, instead of a bare source or helper-transport.
func TestARefusedUpgradeOnBothProtocolsIsNamed(t *testing.T) {
	b, pod, source := workspaceBinding(t)
	imports := &fallbackServer{}
	err := imports.session(t, b, pod).ImportSource(context.Background(), source)
	if ImportStep(err) != "helper-upgrade" || !KnownImportStep(ImportStep(err)) || !errors.Is(err, ErrTransport) || errors.Is(err, ErrPermission) {
		t.Fatalf("import got %v (step %q)", err, ImportStep(err))
	}
	reads := &fallbackServer{}
	if _, err = reads.session(t, b, pod).ReadRequest(context.Background()); ReadStep(err) != "helper-transport-upgrade" || TransientRead(err) {
		t.Fatalf("read got %v (step %q)", err, ReadStep(err))
	}
	exports := &fallbackServer{observe: func(p *core.Pod, n int32) {
		if n >= 2 {
			p.Status.ContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}
		}
	}}
	if _, err = exports.session(t, b, pod).ExportCandidate(context.Background()); ExportStep(err) != "helper-upgrade" || !KnownExportStep(ExportStep(err)) {
		t.Fatalf("export got %v (step %q)", err, ExportStep(err))
	}
	// Each exchange made one WebSocket and one SPDY attempt; none repeated.
	for _, f := range []*fallbackServer{imports, reads, exports} {
		if f.wsCalls.Load() != 1 || f.spdyCalls.Load() != 1 {
			t.Fatalf("websocket %d, spdy %d upgrades", f.wsCalls.Load(), f.spdyCalls.Load())
		}
	}
}

func TestImportStepsAreBounded(t *testing.T) {
	for _, step := range []string{"input", "before", "helper-upgrade", "helper-transport", "helper-exit", "helper-exit-1", "helper-exit-255", "receipt", "after"} {
		if !KnownImportStep(step) {
			t.Errorf("%s not known", step)
		}
	}
	for _, step := range []string{"", "helper", "helper-exit-0", "helper-exit-256", "unavailable", "rate-limited", "preflight-authority", "helper-upgrade-x"} {
		if KnownImportStep(step) {
			t.Errorf("%s known", step)
		}
	}
}

// The exchange's deadline bounds the SPDY upgrade itself and the stream
// creation, not only the dial: client-go would otherwise wait for the
// upgrade answer and each stream reply without a bound.
func TestSPDYUpgradeAndStreamCreationKeepTheDeadline(t *testing.T) {
	stall := func(answer101 bool) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			conn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			if answer101 {
				buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: SPDY/3.1\r\nX-Stream-Protocol-Version: " + protocol.StreamProtocolV4Name + "\r\n\r\n")
				buffered.Flush()
			}
			time.Sleep(3 * time.Second)
		}
	}
	for kind, raw := range map[string]func(http.ResponseWriter, *http.Request){"upgrade": stall(false), "streams": stall(true)} {
		t.Run(kind, func(t *testing.T) {
			b, pod, _ := bindingFixture(t)
			f := &fallbackServer{spdyRaw: raw}
			session := f.session(t, b, pod)
			start := time.Now()
			_, _, err := session.exchangeFixed(context.Background(), fixedHelper(false, 1024, 300*time.Millisecond), nil)
			var failed transportError
			if !errors.As(err, &failed) || failed.cause != "deadline" {
				t.Fatalf("got %v, want the exchange's deadline", err)
			}
			if elapsed := time.Since(start); elapsed > 1300*time.Millisecond {
				t.Fatalf("stalled %s returned after %v", kind, elapsed)
			}
			if f.wsCalls.Load() != 1 || f.spdyCalls.Load() != 1 {
				t.Fatalf("websocket %d, spdy %d upgrades", f.wsCalls.Load(), f.spdyCalls.Load())
			}
		})
	}
}

// A 101 with another subprotocol is not a refused upgrade: the helper may
// already run, so no SPDY attempt follows.
func TestAWebSocketWithAnotherSubprotocolNeverFallsBack(t *testing.T) {
	b, pod, _ := bindingFixture(t)
	f := &fallbackServer{websocketProtocol: protocol.StreamProtocolV4Name, websocket: func(*http.Request, *websocket.Conn) { time.Sleep(50 * time.Millisecond) },
		spdy: func(e *spdyExchange) { e.status.Write([]byte(kubeletSuccess)) }}
	session := f.session(t, b, pod)
	_, _, err := session.exchangeFixed(context.Background(), fixedHelper(true, 1024, 2*time.Second), []byte("not idempotent"))
	if !errors.Is(err, ErrTransport) || helperStep(err) == "helper-upgrade" {
		t.Fatalf("got %v", err)
	}
	if f.wsCalls.Load() != 1 || f.spdyCalls.Load() != 0 || session.client.websocketRefused.Load() {
		t.Fatalf("websocket %d, spdy %d upgrades", f.wsCalls.Load(), f.spdyCalls.Load())
	}
}

// A 101 without a subprotocol is client-go's "invalid protocol" upgrade
// failure without a Status: it must stop as a transport fault, never panic
// and never fall back, since the helper may have started.
func TestAWebSocketWithoutSubprotocolNeverFallsBack(t *testing.T) {
	b, pod, _ := bindingFixture(t)
	f := &fallbackServer{websocketNoSubprotocol: true, websocket: func(*http.Request, *websocket.Conn) { time.Sleep(50 * time.Millisecond) },
		spdy: func(e *spdyExchange) { e.status.Write([]byte(kubeletSuccess)) }}
	session := f.session(t, b, pod)
	_, _, err := session.exchangeFixed(context.Background(), fixedHelper(true, 1024, 2*time.Second), []byte("not idempotent"))
	if !errors.Is(err, ErrTransport) || helperStep(err) == "helper-upgrade" {
		t.Fatalf("got %v", err)
	}
	if f.wsCalls.Load() != 1 || f.spdyCalls.Load() != 0 || session.client.websocketRefused.Load() {
		t.Fatalf("websocket %d, spdy %d upgrades", f.wsCalls.Load(), f.spdyCalls.Load())
	}
}

func TestSPDYConnectionLossAndEarlyHelperExit(t *testing.T) {
	t.Run("connection-lost-before-status", func(t *testing.T) {
		session, f := spdyOnly(t, func(e *spdyExchange) {
			e.stdout.Write([]byte("partial"))
			e.netConn.Close()
		})
		_, _, err := session.exchangeFixed(context.Background(), fixedHelper(false, 1024, 2*time.Second), nil)
		var failed transportError
		if !errors.As(err, &failed) || failed.cause != "exec" {
			t.Fatalf("got %v, want the transient exec cause", err)
		}
		if f.spdyCalls.Load() != 1 {
			t.Fatal("repeated")
		}
	})
	t.Run("exit-before-reading-stdin", func(t *testing.T) {
		b, pod, _ := bindingFixture(t)
		f := &fallbackServer{skipStdin: true, spdy: func(e *spdyExchange) {
			e.status.Write([]byte(kubeletExit("1")))
		}}
		session := f.session(t, b, pod)
		raw, code, err := session.exchangeFixed(context.Background(), fixedHelper(true, 1024, 2*time.Second), bytes.Repeat([]byte("x"), 1<<20))
		if err != nil || code != 1 || raw != nil {
			t.Fatalf("got %q, %d, %v; want the helper's exit 1", raw, code, err)
		}
		if f.spdyCalls.Load() != 1 {
			t.Fatal("repeated")
		}
	})
}

// rawAnswer hijacks the request, writes answer verbatim and then holds the
// connection open for hold.
func rawAnswer(t *testing.T, answer string, hold time.Duration) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		buffered.WriteString(answer)
		buffered.Flush()
		time.Sleep(hold)
	}
}

// gorilla reports a 101 with a wrong Sec-WebSocket-Accept as a bad
// handshake too; it is not a refusal, so it never falls back.
func TestABadHandshakeAfter101NeverFallsBack(t *testing.T) {
	b, pod, _ := bindingFixture(t)
	f := &fallbackServer{
		websocketRaw: rawAnswer(t, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: wrong\r\nSec-WebSocket-Protocol: "+protocol.StreamProtocolV5Name+"\r\n\r\n", 100*time.Millisecond),
		spdy:         func(e *spdyExchange) { e.status.Write([]byte(kubeletSuccess)) },
	}
	session := f.session(t, b, pod)
	_, _, err := session.exchangeFixed(context.Background(), fixedHelper(true, 1024, 2*time.Second), []byte("not idempotent"))
	if !errors.Is(err, ErrTransport) || helperStep(err) == "helper-upgrade" {
		t.Fatalf("got %v", err)
	}
	if f.wsCalls.Load() != 1 || f.spdyCalls.Load() != 0 || session.client.websocketRefused.Load() {
		t.Fatalf("websocket %d, spdy %d upgrades", f.wsCalls.Load(), f.spdyCalls.Load())
	}
}

// A refusal without a Status whose body stalls until the exchange's
// deadline was cut by the deadline, not refused.
func TestASPDYRefusalCutByTheDeadlineIsNamedDeadline(t *testing.T) {
	b, pod, _ := bindingFixture(t)
	f := &fallbackServer{spdyRaw: rawAnswer(t, "HTTP/1.1 503 Service Unavailable\r\nContent-Type: text/plain\r\nContent-Length: 1000\r\n\r\npartial", 3*time.Second)}
	session := f.session(t, b, pod)
	start := time.Now()
	_, _, err := session.exchangeFixed(context.Background(), fixedHelper(false, 1024, 300*time.Millisecond), nil)
	var failed transportError
	if !errors.As(err, &failed) || failed.cause != "deadline" {
		t.Fatalf("got %v, want the exchange's deadline", err)
	}
	if time.Since(start) > 1300*time.Millisecond {
		t.Fatalf("returned after %v", time.Since(start))
	}
}
