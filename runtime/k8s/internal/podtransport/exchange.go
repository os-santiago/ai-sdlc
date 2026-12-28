package podtransport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	protocol "k8s.io/apimachinery/pkg/util/remotecommand"
	upgrade "k8s.io/client-go/transport/websocket"
)

// exchange implements only the channels needed by fixed helper modes, over
// WebSocket V5 first and SPDY V4 when the WebSocket upgrade is refused (see
// exchangeFixed). client-go owns authentication, and gorilla (WebSocket) and
// client-go's SPDY round tripper own the verified upgrades; the WebSocket
// round tripper is client-go's plus the handshake status (websocketUpgrade).
// client-go's generic remotecommand executors are intentionally not used
// because their status channel is unbounded, they accept clean EOF without an
// explicit status and they discard an output writer's overflow error. Apart from that one SPDY
// attempt after a refused WebSocket upgrade, no fallback or retry exists here;
// only ReadRequest repeats a failed read exchange (see readExchange).
func (s *Session) exchange(ctx context.Context, mode string, input []byte) ([]byte, int, error) {
	limit := modelmailbox.MaxEnvelopeBytes
	if mode == "respond" {
		limit = modelmailbox.MaxReceiptBytes
	} else if mode != "read" {
		return nil, 0, ErrTransport
	}
	return s.exchangeFixed(ctx, helperOperation{
		command:    []string{"/model-mailbox", mode, "--attempt", s.identity.Attempt, "--pod-uid", s.identity.PodUID},
		inputLimit: modelmailbox.MaxEnvelopeBytes, outputLimit: limit, frames: 1024, timeout: 5 * time.Second, stdin: mode == "respond",
	}, input)
}

type helperOperation struct {
	command                         []string
	inputLimit, outputLimit, frames int
	timeout                         time.Duration
	stdin                           bool
}

// Private callers construct fixed helpers. No exported API accepts commands,
// containers, destinations, byte limits or transport settings.
//
// WebSocket V5 is the first choice. Only when its upgrade is refused without
// a Kubernetes Status (nothing ran) does the same exchange make exactly one
// SPDY V4 attempt, within the same deadline, as kubectl's fallback does; once
// SPDY has opened a stream after such a refusal, this Client (and every
// session bound through it) goes straight to SPDY. A failure after a stream opened is never repeated on either
// protocol: the helpers are not idempotent.
func (s *Session) exchangeFixed(ctx context.Context, operation helperOperation, input []byte) ([]byte, int, error) {
	if len(input) > operation.inputLimit || (!operation.stdin && len(input) != 0) {
		return nil, 0, ErrTransport
	}
	if !time.Now().Before(s.expires) {
		return nil, 0, transportError{"expired"}
	}
	ctx, cancel := context.WithDeadline(ctx, minDeadline(time.Now().Add(operation.timeout), s.expires))
	defer cancel()
	container := "mailbox"
	if s.helper != "" {
		container = s.helper
	}
	query := url.Values{"container": {container}, "stdout": {"true"}, "stderr": {"true"}, "tty": {"false"}}
	query["command"] = operation.command
	if operation.stdin {
		query.Set("stdin", "true")
	}
	target := s.podURL() + "/exec?" + query.Encode()
	if !s.client.websocketRefused.Load() {
		raw, code, refused, err := s.exchangeWebSocket(ctx, operation, target, input)
		if !refused {
			return raw, code, err
		}
	}
	return s.exchangeSPDY(ctx, operation, target, input)
}

// exchangeWebSocket runs one helper over WebSocket V5. refused reports that
// the upgrade itself was refused without a Kubernetes Status body (a status
// other than 101, a bad handshake, from the kubelet or container runtime):
// nothing ran, so exchangeFixed may make its single SPDY attempt. A Status refusal is the API server's own protocol-independent
// decision (permission, a vanished Pod, throttling) and is never retried.
func (s *Session) exchangeWebSocket(ctx context.Context, operation helperOperation, target string, input []byte) (_ []byte, _ int, refused bool, _ error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, 0, false, ErrTransport
	}
	roundTripper, holder, err := websocketRoundTripper(s.client.config)
	if err != nil {
		return nil, 0, false, ErrTransport
	}
	conn, err := upgrade.Negotiate(roundTripper, holder, request, protocol.StreamProtocolV5Name)
	if err != nil {
		var failure *httpstream.UpgradeFailureError
		if errors.As(err, &failure) {
			var status apierrors.APIStatus
			if !errors.As(failure.Cause, &status) {
				if !errors.Is(failure.Cause, websocket.ErrBadHandshake) || !holder.refusedBeforeSwitching() {
					// A 101 with an empty or unoffered subprotocol ("invalid
					// protocol"), a 101 with wrong upgrade headers (also a bad
					// handshake to gorilla) or any other failure without a
					// Status: the helper may have started, so never fall back.
					return nil, 0, false, ErrTransport
				}
				// OpenShift 4.21 (Kubernetes 1.34) disables the API server's
				// stream translator (feature gate
				// TranslateStreamCloseWebsocketRequests), so the WebSocket
				// reaches the container runtime, which refuses V5 with a plain
				// 403: a bad handshake without a Status (#1168). Only such a
				// refusal (no 101) may fall back; a 101 with another
				// subprotocol may already have started the helper.
				return nil, 0, true, nil
			}
			if apierrors.IsForbidden(failure.Cause) {
				return nil, 0, false, ErrPermission
			}
			// A throttled or unavailable API server is transient; any other
			// refused upgrade (for example a vanished Pod) is not.
			if transientStatus(int(status.Status().Code)) {
				return nil, 0, false, s.interrupted(ctx)
			}
			return nil, 0, false, ErrTransport
		}
		// A certificate or TLS verification failure is a configuration fault,
		// not a transient one; the controller only ever dials https.
		if tlsRefusal(err) {
			return nil, 0, false, ErrTransport
		}
		return nil, 0, false, s.interrupted(ctx)
	}
	raw, code, err := s.streamWebSocket(ctx, operation, conn, input)
	return raw, code, false, err
}

func (s *Session) streamWebSocket(ctx context.Context, operation helperOperation, conn *websocket.Conn, input []byte) ([]byte, int, error) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if conn.SetReadDeadline(deadline) != nil || conn.SetWriteDeadline(deadline) != nil {
		return nil, 0, ErrTransport
	}
	conn.SetReadLimit(int64(max(operation.outputLimit, 8192) + 1))
	written := make(chan error, 1)
	go func() {
		if operation.stdin {
			for remaining := input; len(remaining) > 0; {
				n := min(len(remaining), 16*1024)
				frame := make([]byte, n+1)
				frame[0] = protocol.StreamStdIn
				copy(frame[1:], remaining[:n])
				if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
					written <- err
					return
				}
				remaining = remaining[n:]
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, []byte{protocol.StreamClose, protocol.StreamStdIn}); err != nil {
				written <- err
				return
			}
		}
		written <- nil
	}()
	// Closing the connection unblocks both directions. Join the sole writer on
	// every exit; no goroutine retains credentials or response bytes afterward.
	joined := false
	defer func() {
		conn.Close()
		if !joined {
			<-written
		}
	}()
	// Each channel copies its messages into fixed chunks and joins them once
	// at the end: a growing buffer would briefly hold up to three times a
	// large export, and keeping each message would cost far more than its
	// bytes when messages are tiny.
	limits := map[byte]int{protocol.StreamStdOut: operation.outputLimit, protocol.StreamStdErr: 8192, protocol.StreamErr: 8192}
	stdout, stderr, status := newFrames(operation.outputLimit), newFrames(8192), newFrames(8192)
	buffers := map[byte]*frames{protocol.StreamStdOut: stdout, protocol.StreamStdErr: stderr, protocol.StreamErr: status}
	closed := false
	// operation.frames bounds messages that carry no bytes. Every other
	// message spends at least one byte of a channel limit, so the byte limits
	// already bound them, whatever chunk size the API server relays.
	for empty := 0; empty < operation.frames; {
		kind, reader, err := conn.NextReader()
		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				closed = true
				break
			}
			if errors.Is(err, websocket.ErrReadLimit) {
				return nil, 0, ErrTransport
			}
			return nil, 0, s.interrupted(ctx)
		}
		if kind != websocket.BinaryMessage {
			return nil, 0, ErrTransport
		}
		var channel [1]byte
		if _, err := io.ReadFull(reader, channel[:]); err != nil {
			return nil, 0, s.interrupted(ctx)
		}
		buffer, ok := buffers[channel[0]]
		if !ok {
			return nil, 0, ErrTransport
		}
		remaining := limits[channel[0]] - buffer.Len()
		raw, err := io.ReadAll(io.LimitReader(reader, int64(remaining)+1))
		if err != nil && !errors.Is(err, websocket.ErrReadLimit) {
			return nil, 0, s.interrupted(ctx)
		}
		if err != nil || len(raw) > remaining {
			return nil, 0, ErrTransport
		}
		if len(raw) == 0 {
			empty++
		}
		buffer.add(raw)
	}
	writeErr := <-written
	joined = true
	if ctx.Err() != nil || writeErr != nil {
		return nil, 0, s.interrupted(ctx)
	}
	if !closed {
		return nil, 0, ErrTransport
	}
	return helperResult(stdout, stderr, status)
}

// helperResult interprets one completed exchange: its explicit, strictly
// decoded status, the helper's stdout and its stderr (which must be empty on
// success). Both protocols carry the same metav1.Status on their error
// channel.
func helperResult(stdout, stderr, status *frames) ([]byte, int, error) {
	var result meta.Status
	if status.Len() == 0 || authority.DecodeStrict(status.Bytes(), &result) != nil {
		return nil, 0, ErrTransport
	}
	if result.Status == meta.StatusSuccess && result.Reason == "" && result.Details == nil && (result.Code == 0 || result.Code == 200) {
		if stderr.Len() != 0 {
			return nil, 0, ErrTransport
		}
		return stdout.Bytes(), 0, nil
	}
	if result.Status == meta.StatusFailure && result.Reason == protocol.NonZeroExitCodeReason && result.Details != nil && len(result.Details.Causes) == 1 && result.Details.Causes[0].Type == protocol.ExitCodeCauseType {
		code, err := strconv.ParseUint(result.Details.Causes[0].Message, 10, 8)
		if err == nil && code > 0 {
			return stdout.Bytes(), int(code), nil
		}
	}
	// From Kubernetes 1.30 the API server's stream translator (when enabled)
	// upgrades the client's WebSocket before it dials the kubelet. A failed
	// relay hop arrives as this well-formed status after a 101, not as a
	// refused upgrade. Over SPDY the API server proxies the upgrade itself, so
	// a failed hop is a refused upgrade instead.
	if result.Status == meta.StatusFailure && result.Reason == meta.StatusReasonInternalError && result.Code == http.StatusInternalServerError {
		return nil, 0, transportError{"relay"}
	}
	return nil, 0, ErrTransport
}

func (s *Session) requestWorkerActive(ctx context.Context) error {
	if s == nil {
		return ErrTransport
	}
	observed, err := s.inspect(ctx, true)
	if err != nil {
		return err
	}
	if observed.workerExitCode != nil {
		return ErrWorkerExited
	}
	return nil
}

func (s *Session) ReadRequest(ctx context.Context) (modelmailbox.Envelope, error) {
	if err := s.requestWorkerActive(ctx); err != nil {
		return modelmailbox.Envelope{}, readFailure("before-observation", err)
	}
	readStarted := readNow()
	raw, code, err := s.readExchange(ctx)
	if err != nil {
		return modelmailbox.Envelope{}, readFailure(transportStep(err), err)
	}
	// Validate the helper result before observing a concurrent worker exit.
	// An invalid envelope cannot be hidden behind a later zero exit.
	pending := code == 3 && len(raw) == 0
	var e modelmailbox.Envelope
	if !pending {
		if code != 0 {
			return e, readFailure("helper-exit-"+strconv.Itoa(code), ErrTransport)
		}
		e, err = modelmailbox.Decode(raw)
		if err == nil {
			err = e.Validate(s.identity, "request")
		}
		if err != nil {
			return modelmailbox.Envelope{}, envelopeFailure(err, e, readStarted)
		}
	}
	if err = s.requestWorkerActive(ctx); err != nil {
		// Preserve a validated observed request so the controller can reject
		// unhanded sequences/rebinding even when the writer has just exited.
		return e, readFailure("after-observation", err)
	}
	if pending {
		return modelmailbox.Envelope{}, modelmailbox.ErrPending
	}
	return e, nil
}

// readExchange runs the fixed read helper, repeating it after a transient
// transport failure (an exec error, a failed relay to the kubelet or the
// 5-second read deadline). Batteries
// 36, 37 and 39 lost whole attempts at model-mailbox-read-helper-transport and
// execution-read-helper-transport although the work was fine.
//
// Repeating is safe: the read helper only reads the pending request file and
// has no stdin, and the drive acknowledges a request (publishes its response)
// only after ReadRequest has returned, so no attempt reads after an
// acknowledgement. The respond exchange is never repeated.
//
// As with retryTransient, the window bounds only when another attempt may
// start, never an attempt: another starts while observeRetryWindow lasts or
// until minReadAttempts were made, and only while a whole attempt plus the
// after-observation still fit before the session expiry and ctx's deadline.
// A session expiry, a permission refusal, another refused upgrade (including
// a 5xx without a Status body, refused on both protocols), a certificate
// failure, a protocol violation or a cancelled ctx stops at once.
func (s *Session) readExchange(ctx context.Context) ([]byte, int, error) {
	last := time.Now().Add(observeRetryWindow)
	for attempts := 1; ; attempts++ {
		raw, code, err := s.exchange(ctx, "read", nil)
		var failed transportError
		if err == nil || !errors.As(err, &failed) || !failed.transient() {
			return raw, code, err
		}
		limit := s.expires
		if deadline, ok := ctx.Deadline(); ok {
			limit = minDeadline(limit, deadline)
		}
		more := time.Now().Before(last) || attempts < minReadAttempts
		if !more || time.Until(limit) < 2*readAttemptBound+250*time.Millisecond || !retryRemoval(ctx) {
			return raw, code, err
		}
	}
}

// transportError is a helper exchange interrupted by its cause: "exec" (the
// exec upgrade or stream failed, or the API server answered the upgrade with
// a 429/5xx Status), "relay" (the API server accepted the upgrade but its hop
// to the kubelet failed: an InternalError 500 status), "deadline" (the
// exchange's own deadline or the caller's ended first) or "expired" (the
// session's assignment expired) or "upgrade" (both the WebSocket and the SPDY
// upgrade were refused without a Kubernetes Status, so no exec stream could be
// opened to the helper; it is not transient). It unwraps to ErrTransport, so
// every caller decides exactly as before.
type transportError struct{ cause string }

func (e transportError) Error() string { return "helper exchange failed: " + e.cause }
func (e transportError) Unwrap() error { return ErrTransport }
func (e transportError) transient() bool {
	return e.cause == "exec" || e.cause == "relay" || e.cause == "deadline"
}

// tlsRefusal reports a certificate or TLS verification failure.
func tlsRefusal(err error) bool {
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var hostname x509.HostnameError
	var verification *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	return errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &hostname) || errors.As(err, &verification) || errors.As(err, &record)
}

// interrupted names why an exchange ended without a complete answer. A
// cancelled ctx is not a transport cause and keeps the plain ErrTransport.
// The connection's own deadline equals ctx's, so a read that timed out just
// before ctx's timer fired is a deadline too. ctx.Err() and the clock are
// read once: read again, a timer firing between two reads turned a deadline
// into a plain cancellation (#1731 audit).
func (s *Session) interrupted(ctx context.Context) error {
	deadline, bounded := ctx.Deadline()
	ended, now := ctx.Err(), time.Now()
	switch {
	case !now.Before(s.expires):
		return transportError{"expired"}
	case errors.Is(ended, context.DeadlineExceeded), ended == nil && bounded && !now.Before(deadline):
		return transportError{"deadline"}
	case ended != nil:
		return ErrTransport
	}
	return transportError{"exec"}
}

// transportStep is the read step of a failed read exchange: its cause when
// it has one, otherwise the plain helper-transport (a Status refusal of the
// upgrade, a permission refusal, a protocol violation or a cancelled ctx).
func transportStep(err error) string {
	var failed transportError
	if errors.As(err, &failed) {
		return "helper-transport-" + failed.cause
	}
	return "helper-transport"
}

// readError names the bounded mailbox read step that failed. It unwraps to
// the original error (ErrWorkerExited, ErrTransport, ErrPermission), so every
// caller decides exactly as before; the step only refines the stop diagnostic.
type readError struct {
	step   string
	cause  error
	expiry *expiryObservation // envelope-expired only
}

func (e readError) Error() string    { return "mailbox read failed at " + e.step }
func (e readError) Unwrap() error    { return e.cause }
func (e readError) ReadStep() string { return e.step }

// TransientRead reports whether this failed read observed nothing because
// the path to the pod failed transiently, so the same idempotent read may be
// made again on a later poll (see TransientRead).
func (e readError) TransientRead() bool {
	switch e.step {
	case "helper-transport-exec", "helper-transport-relay", "helper-transport-deadline", "helper-exit-124":
		return true
	case "before-observation", "after-observation":
		return errors.Is(e.cause, errPodUnavailable)
	}
	return false
}

// TransientRead reports whether err is a mailbox read failure of the
// transport class: the exec upgrade or stream failed, the API server's relay
// to the kubelet failed, the exchange's deadline ended (after readExchange's
// own repeats, where they apply), the helper hit its own 5-second limit or a
// termination signal (exit 124), or the pod observation before or after the
// read could not be read at all. Such a read returned no request, so the caller may treat it as
// "not observed" and read again later.
//
// Everything else is not transient and must stop the caller at once: an
// invalid or misbound envelope, any other helper exit, a permission refusal,
// a refused upgrade or protocol violation (plain helper-transport, or
// helper-transport-upgrade when both protocols refused it), an expired
// session, a cancelled ctx, and a pod observation that was read but
// failed validation (identity, spec, restarts or images). An observed worker
// exit is not a read failure at all (ErrWorkerExited).
func TransientRead(err error) bool {
	var failed readError
	return errors.As(err, &failed) && readSteps.MatchString(failed.step) && failed.TransientRead()
}

// podUnavailable is a pod observation whose GET failed (transport error or
// a 429/5xx answer, after retryTransient's repeats) in a live session: no
// pod state was read. It unwraps to ErrTransport, so every caller decides as
// before; only TransientRead tells it apart from a refused observation.
type podUnavailable struct{}

func (podUnavailable) Error() string { return "pod observation unavailable" }
func (podUnavailable) Unwrap() error { return ErrTransport }

var errPodUnavailable error = podUnavailable{}

// envelopeFailure is the read failure of an envelope the helper printed but
// Decode or Validate refused: step envelope-<rule> (bare envelope for an
// unnamed refusal). The read helper already ran the same checks on the pod's
// clock and exits 1 on any refusal, so only a time-dependent rule (the
// window) or a helper built from other rules can refuse here. An expired
// window also keeps how long it had passed and how long the read took, by
// the controller's clock alone (see ExpiryObservation).
func envelopeFailure(err error, e modelmailbox.Envelope, started time.Time) error {
	rule := modelmailbox.RefusalRule(err)
	failure := readError{step: "envelope", cause: ErrTransport}
	if rule != "" {
		failure.step += "-" + rule
	}
	if rule == modelmailbox.RuleExpired {
		now := readNow()
		// The verdict compares two wall-clock instants (ExpiresAt carries no
		// monotonic reading), so a wall-clock step during the read cannot
		// turn a window that ended in flight into one that ended before it.
		ended := time.UnixMilli(e.ExpiresAt)
		failure.expiry = &expiryObservation{passed: now.Sub(ended), read: now.Sub(started), endedBeforeRead: ended.Before(started.Round(0))}
	}
	return failure
}

// readNow is the clock that times an expired read (ExpiryObservation);
// tests replace it. Validation itself always uses the real clock.
var readNow = time.Now

// expiryObservation times an expired envelope on the controller's clock:
// passed is how long before the refusal its window ended, read how long the
// read (all its attempts) took up to the refusal.
type expiryObservation struct {
	passed, read    time.Duration
	endedBeforeRead bool
}

// WindowEndedBeforeRead reports, for an envelope-expired read, whether its
// window ended (on the controller's wall clock) before the read started. The
// helper accepted the envelope on the pod's clock during the read, so true
// proves the pod clock behind the controller's. false does not prove the
// cause: the request aged in the mailbox, or the pod clock is behind by less
// than the read took.
func (e readError) WindowEndedBeforeRead() bool { return e.expiry != nil && e.expiry.endedBeforeRead }

// ExpiryObservation reports, for an envelope-expired read, how long before
// the refusal the window ended and how long the read took. The helper
// accepted the envelope on the pod's clock during the read, so a window that
// ended before the read started (passed > read) proves the pod clock behind
// the controller's (see WindowEndedBeforeRead, which decides that on wall-clock
// instants alone); otherwise the window ended while the read was in flight.
// ok is false for every other failure.
func (e readError) ExpiryObservation() (passed, read time.Duration, ok bool) {
	if e.expiry == nil {
		return 0, 0, false
	}
	return e.expiry.passed, e.expiry.read, true
}

func readFailure(step string, err error) error {
	if errors.Is(err, ErrWorkerExited) {
		// An observed exit is not a read failure; callers handle it.
		return err
	}
	return readError{step: step, cause: err}
}

var readSteps = regexp.MustCompile(`^(before-observation|helper-transport(-(exec|relay|deadline|expired|upgrade))?|envelope(-(` + strings.Join(modelmailbox.Rules, "|") + `))?|after-observation|helper-exit-([1-9][0-9]?|1[0-9][0-9]|2[0-4][0-9]|25[0-5]))$`)

// ReadStep returns the failed mailbox read step, or "" for any other error.
func ReadStep(err error) string {
	var failed readError
	if errors.As(err, &failed) && readSteps.MatchString(failed.step) {
		return failed.step
	}
	return ""
}

// KnownReadStep reports whether step is one ReadStep can return.
func KnownReadStep(step string) bool { return readSteps.MatchString(step) }

// Publish implements modelbroker.Publisher. Success confirms exclusive helper
// publication through its exact receipt; it never claims application receipt.
func (s *Session) Publish(ctx context.Context, e modelmailbox.Envelope) (err error) {
	stage := "envelope"
	defer func() {
		if err != nil {
			err = publicationError{stage: stage, cause: err}
		}
	}()
	if e.Validate(s.identity, "response") != nil {
		return ErrTransport
	}
	e.Payload = append([]byte(nil), e.Payload...)
	stage = "encoding"
	raw, err := json.Marshal(e)
	if err != nil || len(raw) > modelmailbox.MaxEnvelopeBytes {
		return ErrTransport
	}
	stage = "before-observation"
	// One observation that also reports a terminated worker: publication is
	// refused exactly as before, and an exit of the pinned worker instance
	// (for example 124 when the launcher's run budget ended while this call
	// was in flight) is named by its bounded exit code. A retry of this read
	// must leave the respond exchange and the after-observation their time, or
	// a clean refusal before anything was sent would become an ambiguous one.
	//
	// A pod that could not be read at all (errPodUnavailable, after those
	// repeats) is named before-observation-unavailable: nothing was observed
	// and nothing was sent. A pod that was read and refused (a changed or
	// restarted instance, an unpinned terminal ID, a permission refusal) keeps
	// before-observation.
	observed, err := s.inspect(withReadReserve(ctx, 2*readAttemptBound), true)
	if err != nil {
		if errors.Is(err, errPodUnavailable) {
			stage = "before-observation-unavailable"
		}
		return err
	}
	if observed.workerExitCode != nil {
		if observed.workerTerminalID != observed.instances["worker"].ID {
			return ErrTransport
		}
		return workerExitedError{code: *observed.workerExitCode, cause: ErrTransport}
	}
	stage = "helper-transport"
	receipt, code, err := s.exchange(ctx, "respond", raw)
	if err != nil {
		return err
	}
	stage = "helper-exit"
	if code != 0 {
		// The mailbox helper's bounded exit code (1-255) names the cause class:
		// 124 its 5 s deadline or a termination signal, 3 a vanished staging
		// file, 1 any other refusal (see executor-failure-diagnostics.md).
		if code > 0 && code <= 255 {
			stage = "helper-exit-" + strconv.Itoa(code)
		}
		return ErrTransport
	}
	stage = "receipt"
	if modelmailbox.ValidatePublicationReceipt(receipt, e) != nil {
		return ErrTransport
	}
	stage = "after-observation"
	if _, err := s.observe(ctx, true); err != nil {
		return err
	}
	return nil
}

// workerExitedError is a refused publication because the pinned worker
// instance has already exited. It unwraps to ErrTransport.
type workerExitedError struct {
	code  int32
	cause error
}

func (e workerExitedError) Error() string { return "worker exited before publication" }
func (e workerExitedError) WorkerExitCode() (int32, bool) {
	return e.code, e.code >= 0 && e.code <= 255
}
func (e workerExitedError) Unwrap() error { return e.cause }

// Only fixed publication boundaries are surfaced; never helper stderr or API
// exception text. Unwrap preserves the existing error classification.
type publicationError struct {
	stage string
	cause error
}

func (e publicationError) Error() string            { return "mailbox publication failed at " + e.stage }
func (e publicationError) Unwrap() error            { return e.cause }
func (e publicationError) PublicationStage() string { return e.stage }

// frames accumulates one channel's messages in fixed-size chunks: memory
// stays close to the bytes received however small the messages are (a
// helper flushing one byte per message would otherwise make each message
// cost hundreds of bytes), and no buffer is regrown.
type frames struct {
	chunk int
	parts [][]byte
	size  int
}

func newFrames(limit int) *frames {
	return &frames{chunk: min(max(limit, 1), 1<<20)}
}

func (f *frames) add(p []byte) {
	for len(p) > 0 {
		if len(f.parts) == 0 || len(f.parts[len(f.parts)-1]) == cap(f.parts[len(f.parts)-1]) {
			f.parts = append(f.parts, make([]byte, 0, f.chunk))
		}
		last := &f.parts[len(f.parts)-1]
		n := min(len(p), cap(*last)-len(*last))
		*last = append(*last, p[:n]...)
		p = p[n:]
		f.size += n
	}
}
func (f *frames) Len() int { return f.size }

// Bytes joins the chunks into one exact allocation and releases them.
func (f *frames) Bytes() []byte {
	if f.size == 0 {
		return nil
	}
	joined := make([]byte, 0, f.size)
	for _, p := range f.parts {
		joined = append(joined, p...)
	}
	f.parts = nil
	return joined
}

// helperStep names a failed helper exchange for a stage's step list:
// helper-upgrade when no exec stream could be opened on either protocol
// (#1168), otherwise helper-transport.
func helperStep(err error) string {
	var failed transportError
	if errors.As(err, &failed) && failed.cause == "upgrade" {
		return "helper-upgrade"
	}
	return "helper-transport"
}
