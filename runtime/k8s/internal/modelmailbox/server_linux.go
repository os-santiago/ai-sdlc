package modelmailbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// SCC calls the mailbox with Node's global fetch, whose built-in undici
// dispatcher aborts a request when response headers take longer than 300 s
// (headersTimeout) or when the body is idle for 300 s (bodyTimeout). These
// defaults are not configurable from SCC's settings. When the model answer is
// still pending at keepaliveCommit, the mailbox commits a 200 JSON response
// and sends one whitespace byte every keepaliveInterval until the answer
// arrives; JSON parsers ignore leading whitespace. Answers that arrive earlier
// are delivered exactly as before, with their own status and no padding.
const (
	keepaliveCommit   = 240 * time.Second // safely under undici's 300 s headersTimeout
	keepaliveInterval = 30 * time.Second  // well under undici's 300 s bodyTimeout
)

type Server struct {
	store    *Store
	id       Identity
	wait     time.Duration
	active   chan struct{}
	sequence uint64         // accessed only while holding active
	limits   *RequestLimits // optional for the transport-only conformance fixture
	// commitAfter and keepaliveEvery default to keepaliveCommit and
	// keepaliveInterval; tests shorten them.
	commitAfter    time.Duration
	keepaliveEvery time.Duration
	// tools, when set, enables the generator tool route.
	tools        *ToolLimits
	toolActive   chan struct{}
	toolSequence uint64 // accessed only while holding toolActive
	// surface, when set, restricts each chat request's tools (RestrictTools).
	surface string
	// callLimit, when set, is the generation's call allocation (LimitCalls);
	// callsEnded publishes its end when a request beyond it arrives;
	// callsSignalled records that it succeeded and callsAttempts how often
	// it was tried. All accessed only while holding active.
	callLimit      uint64
	callsEnded     func(ctx context.Context) error
	callsSignalled bool
	callsAttempts  int
}

// maxCallEndAttempts bounds how often the mailbox tries to publish a call
// allocation's end: a failed publication is retried on the agent's next
// request beyond the allocation, at most this many times in total.
const maxCallEndAttempts = 3

// LimitCalls makes the server serve at most calls model requests, the
// generation's call allocation (executor.CallLimit, #957). A request beyond
// it is never published: ended is called until it succeeds (it publishes the executor's
// call budget marker, so the launcher ends the generation on its step budget
// and exports it; a failed publication is retried on later such requests, at
// most maxCallEndAttempts times) and every such request is refused with
// local_call_allocation. It runs with the refused request's context, so a
// cancelled request cuts its retry's pause short.
// The controller's durable ledger still bounds every call; this local bound
// only ends the generation before the ledger would refuse a call, which
// leaves no candidate.
func (s *Server) LimitCalls(calls int, ended func(ctx context.Context) error) error {
	if calls < 1 || calls > MaxRequests || ended == nil {
		return errors.New("invalid mailbox call limit")
	}
	s.callLimit, s.callsEnded = uint64(calls), ended
	return nil
}

// ToolLimits bounds the generator tool route: how many calls the attempt may
// make and how long the helper waits for each answer. The controller applies
// the durable budget; these are local bounds.
type ToolLimits struct {
	MaxCalls int
	Wait     time.Duration
}

// EnableTools turns on POST /v1/ai-sdlc/tools.
func (s *Server) EnableTools(limits ToolLimits) error {
	if limits.MaxCalls < 1 || limits.MaxCalls > MaxToolCalls || limits.Wait < time.Second || limits.Wait > 1800*time.Second {
		return errors.New("invalid mailbox tool limits")
	}
	s.tools = &limits
	s.toolActive = make(chan struct{}, 1)
	return nil
}

func NewServer(store *Store, id Identity, wait time.Duration) (*Server, error) {
	if store == nil || id.Validate() != nil || wait < time.Millisecond || wait > 600*time.Second {
		return nil, errors.New("invalid mailbox server configuration")
	}
	for _, name := range []string{requestFile, responseFile, toolRequestFile, toolResponseFile} {
		if _, err := store.read(name); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("mailbox is not empty; use a new attempt volume")
		}
	}
	return &Server{store: store, id: id, wait: wait, active: make(chan struct{}, 1), commitAfter: keepaliveCommit, keepaliveEvery: keepaliveInterval}, nil
}

// RequestLimits is a local request constraint, never a durable provider quota.
type RequestLimits struct {
	Model     string
	MaxTokens int
}

func NewRestrictedServer(store *Store, id Identity, wait time.Duration, limits RequestLimits) (*Server, error) {
	if len(limits.Model) == 0 || len(limits.Model) > 128 || limits.MaxTokens < 1 || limits.MaxTokens > 8192 {
		return nil, errors.New("invalid mailbox request limits")
	}
	server, err := NewServer(store, id, wait)
	if err != nil {
		return nil, err
	}
	server.limits = &limits
	return server, nil
}
func (limits RequestLimits) Validate(raw []byte) error {
	if err := ValidateRequest(raw); err != nil {
		return err // names its rule (RefusalRule)
	}
	fields, err := objectFields(raw)
	if err != nil {
		return err
	}
	var model string
	var maximum int
	if json.Unmarshal(fields["model"], &model) != nil || model != limits.Model || json.Unmarshal(fields["max_tokens"], &maximum) != nil || maximum < 1 || maximum > limits.MaxTokens {
		return errors.New("model request exceeds reviewed profile")
	}
	return nil
}

func failure(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"type": "mailbox", "message": code}})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/healthz" && r.URL.RawQuery == "" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"mailbox-only"}`))
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/v1/ai-sdlc/tools" && r.URL.RawQuery == "" && s.tools != nil {
		s.serveTool(w, r)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.URL.RawQuery != "" {
		failure(w, 404, "unsupported_route")
		return
	}
	select {
	case s.active <- struct{}{}:
		defer func() { <-s.active }()
	default:
		failure(w, 429, "request_already_pending")
		return
	}
	if s.callLimit != 0 && s.sequence >= s.callLimit {
		// The request is never published, whether or not its end is.
		if !s.callsSignalled && s.callsAttempts < maxCallEndAttempts {
			s.callsAttempts++
			if err := s.callsEnded(r.Context()); err != nil {
				log.Printf("model call allocation marker not published calls=%d attempt=%d", s.callLimit, s.callsAttempts)
			} else {
				s.callsSignalled = true
				log.Printf("model call allocation ended calls=%d", s.callLimit)
			}
		}
		failure(w, 429, "local_call_allocation")
		return
	}
	if s.sequence >= MaxRequests {
		failure(w, 429, "local_request_limit")
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		failure(w, 415, "json_required")
		return
	}
	// The agent resends its whole conversation each call, so a request may
	// exceed MaxRequestBytes; it is compacted to fit before validation, and
	// refused only when it cannot fit. Logs name sizes and counts only.
	r.Body = http.MaxBytesReader(w, r.Body, MaxClientRequestBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		log.Print("model request refused reason=request-too-large")
		failure(w, 413, "request_too_large")
		return
	}
	received := len(body)
	body, compacted, err := CompactRequest(body)
	if err != nil {
		log.Printf("model request refused reason=request-too-large bytes=%d", received)
		failure(w, 413, "request_too_large")
		return
	}
	if compacted > 0 {
		log.Printf("model request compacted toolResults=%d bytes=%d compactedBytes=%d", compacted, received, len(body))
	}
	// A refusal log names only its rule and counts, never the request.
	if s.limits != nil {
		if err := s.limits.Validate(body); err != nil {
			log.Printf("reviewed model request rejected reason=%s bytes=%d messages=%d", refusalLogRule(err), len(body), messageCount(body))
			failure(w, 400, "reviewed_profile_rejected")
			return
		}
	}
	if err := ValidateRequest(body); err != nil {
		log.Printf("model request refused reason=%s bytes=%d messages=%d", refusalLogRule(err), len(body), messageCount(body))
		failure(w, 400, "invalid_chat_request")
		return
	}
	if s.surface != "" {
		// After validation, before the digest: the published request is
		// exactly what the model is offered.
		restricted, err := restrictTools(body, s.surface)
		if err != nil {
			log.Print("model request with a withheld tool rejected")
			failure(w, 400, "withheld_tool")
			return
		}
		body = restricted
	}
	s.sequence++
	request := Envelope{Version: Version, Kind: "request", Attempt: s.id.Attempt, PodUID: s.id.PodUID, Sequence: s.sequence, RequestSHA256: Digest(body), Payload: body, ExpiresAt: time.Now().Add(s.wait).UnixMilli()}
	if err := s.store.publish(requestFile, request); err != nil {
		log.Print(err) // fixed operation and errno only; never payloads
		failure(w, 502, "mailbox_unavailable")
		return
	}
	log.Printf("model request published sequence=%d", s.sequence)
	defer s.store.remove(requestFile)
	defer s.store.remove(responseFile)
	ctx, cancel := context.WithTimeout(r.Context(), s.wait)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	commit := time.NewTimer(s.commitAfter)
	defer commit.Stop()
	var keepalive <-chan time.Time
	controller := http.NewResponseController(w)
	committed := false
	// After the keepalive commit the client already holds a 200, so a failure
	// can no longer change the status. The connection is aborted mid-body
	// instead (no final chunk): fetch rejects the body read ("terminated"),
	// which SCC classifies as a retryable transport failure, the same retry
	// class as the 502/504 it receives before the commit. A 200 error JSON
	// body would instead be a non-retryable "No choices in response".
	abort := func(code string) {
		log.Printf("model response aborted after keepalive commit sequence=%d reason=%s", request.Sequence, code)
		panic(http.ErrAbortHandler) // deferred cleanup still runs
	}
	// fail reports a failure with its real status while the status is open.
	fail := func(status int, code string) {
		if committed {
			abort(code)
		}
		failure(w, status, code)
	}
	for {
		select {
		case <-ctx.Done():
			if r.Context().Err() != nil {
				// The client left (for example its own timer ended); the log
				// must not blame the exchange deadline.
				fail(504, "client_gone")
				return
			}
			fail(504, "mailbox_deadline")
			return
		case <-commit.C:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			committed = true
			if !writeKeepalive(w, controller) {
				abort("keepalive_write")
			}
			log.Printf("model response keepalive committed sequence=%d", request.Sequence)
			ticker := time.NewTicker(s.keepaliveEvery)
			defer ticker.Stop()
			keepalive = ticker.C
		case <-keepalive:
			if !writeKeepalive(w, controller) {
				abort("keepalive_write")
			}
		case <-tick.C:
			raw, err := s.store.read(responseFile)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrPending) {
				continue
			}
			if err != nil {
				fail(502, "unsafe_response")
				return
			}
			response, err := Decode(raw)
			if err != nil || response.Validate(s.id, "response") != nil || response.Sequence != request.Sequence || response.RequestSHA256 != request.RequestSHA256 || response.ExpiresAt != request.ExpiresAt {
				fail(502, "response_mismatch")
				return
			}
			if s.surface != "" && response.Status == http.StatusOK && checkResponseTools(response.Payload, s.surface) != nil {
				// Second layer behind the gateway adapters: SCC runs any tool
				// it registers, so an answer naming a withheld tool never
				// reaches it. Model output is never logged.
				log.Printf("model response proposing a withheld tool refused sequence=%d", request.Sequence)
				fail(502, "withheld_tool_proposal")
				return
			}
			if response.Status == http.StatusOK && Digest(response.Payload) == TruncatedTurnDigest {
				// The model's answer was cut at its token limit and the broker
				// handed a bounded truncated turn instead (issue #1846).
				log.Printf("model response truncated turn sequence=%d", request.Sequence)
			}
			if committed {
				if response.Status != http.StatusOK {
					abort("status_after_commit")
				}
				_, _ = w.Write(response.Payload)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(response.Status)
			_, _ = w.Write(response.Payload)
			return
		}
	}
}

// refusalLogRule is a refusal's rule for a log line: its RefusalRule, or
// "profile" for a request outside the reviewed model or max_tokens.
func refusalLogRule(err error) string {
	if rule := RefusalRule(err); rule != "" {
		return rule
	}
	return "profile"
}

// messageCount is how many messages a chat request carries, for a refusal
// log line only: -1 when its messages member is not a readable array.
func messageCount(raw []byte) int {
	fields, err := objectFields(raw)
	if err != nil {
		return -1
	}
	var messages []json.RawMessage
	if json.Unmarshal(fields["messages"], &messages) != nil || messages == nil {
		return -1 // missing, null or not an array; [] is a readable zero
	}
	return len(messages)
}

// writeKeepalive sends one insignificant JSON whitespace byte and flushes it,
// resetting the client's body idle timer. It reports false when the client is
// gone or the writer cannot flush; the caller then aborts the connection so a
// whitespace-only body never ends cleanly.
func writeKeepalive(w http.ResponseWriter, controller *http.ResponseController) bool {
	if _, err := w.Write([]byte{' '}); err != nil {
		return false
	}
	return controller.Flush() == nil
}

// Listen binds exclusively to IPv4 loopback. No user-supplied bind address,
// upstream URL, headers or credentials are accepted by this component.
func (s *Server) Listen(ctx context.Context) error {
	base, err := net.Listen("tcp4", "127.0.0.1:8091")
	if err != nil {
		return errors.New("cannot bind mailbox loopback listener")
	}
	listener := &boundedListener{Listener: base, slots: make(chan struct{}, 8), done: make(chan struct{})}
	server := &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: s.wait + 5*time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 8192}
	go func() { <-ctx.Done(); _ = server.Close() }()
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type boundedListener struct {
	net.Listener
	slots chan struct{}
	done  chan struct{}
	once  sync.Once
}

func (l *boundedListener) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &boundedConn{Conn: conn, release: func() { <-l.slots }}, nil
}
func (l *boundedListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type boundedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *boundedConn) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }

// serveTool relays one generator tool call: it bounds the request, publishes
// it for the execution controller, and returns the controller's bounded
// answer. It authorizes nothing; the controller checks the call against the
// project manifest and the generation's tool budget.
func (s *Server) serveTool(w http.ResponseWriter, r *http.Request) {
	select {
	case s.toolActive <- struct{}{}:
		defer func() { <-s.toolActive }()
	default:
		failure(w, 429, "tool_call_already_pending")
		return
	}
	if s.toolSequence >= uint64(s.tools.MaxCalls) {
		failure(w, 429, "local_tool_limit")
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		failure(w, 415, "json_required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxToolRequestBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		failure(w, 413, "request_too_large")
		return
	}
	if ValidateToolRequest(body) != nil {
		failure(w, 400, "invalid_tool_request")
		return
	}
	// A build can outlast the model call window the server was sized for.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(s.tools.Wait + 5*time.Second))
	s.toolSequence++
	request := Envelope{Version: Version, Kind: "tool-request", Attempt: s.id.Attempt, PodUID: s.id.PodUID, Sequence: s.toolSequence,
		RequestSHA256: Digest(body), Payload: body, ExpiresAt: time.Now().Add(s.tools.Wait).UnixMilli()}
	if err := s.store.publish(toolRequestFile, request); err != nil {
		log.Print(err)
		failure(w, 502, "mailbox_unavailable")
		return
	}
	log.Printf("tool request published sequence=%d", s.toolSequence)
	defer s.store.remove(toolRequestFile)
	defer s.store.remove(toolResponseFile)
	ctx, cancel := context.WithTimeout(r.Context(), s.tools.Wait)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			failure(w, 504, "tool_deadline")
			return
		case <-tick.C:
			raw, err := s.store.read(toolResponseFile)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrPending) {
				continue
			}
			if err != nil {
				failure(w, 502, "unsafe_response")
				return
			}
			response, err := Decode(raw)
			if err != nil || response.Validate(s.id, "tool-response") != nil || response.Sequence != request.Sequence ||
				response.RequestSHA256 != request.RequestSHA256 || response.ExpiresAt != request.ExpiresAt {
				failure(w, 502, "response_mismatch")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(response.Status)
			_, _ = w.Write(response.Payload)
			return
		}
	}
}
