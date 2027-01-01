// Package modelbroker coordinates a bounded provider call and mailbox handoff.
// It has no public route, workload controller, operational role or live wiring.
package modelbroker

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
)

var ErrProvider = errors.New("model provider request failed or exceeded a bound")

// ErrUpstreamRequestTooLarge is the gateway's 413: the request does not fit
// the upstream's request limit, even with its earlier tool results compacted,
// and nothing was answered (issue #1015). It is an ErrProvider.
var ErrUpstreamRequestTooLarge = fmt.Errorf("%w: upstream request too large", ErrProvider)

// ErrUpstreamRateLimited is the gateway's 502 that names an upstream rate
// limit (ModelFailureHeader): the upstream still refused the call with HTTP
// 429 once the gateway's retry window or the call's budget was spent, and
// nothing was answered (issue #1634). It is an ErrProvider.
var ErrUpstreamRateLimited = fmt.Errorf("%w: upstream rate limited", ErrProvider)

// ErrAnswerTruncated is the gateway's 502 that names an answer the upstream
// cut at its token limit (ModelFailureHeader AnswerTruncatedFailure; issue
// #1846): finish_reason "length" (or "max_tokens"). The gateway discarded the
// partial answer and never retries it, since the same request would be cut
// again. It is an ErrProvider, so callers that do not name it (the review
// dispatch) read it as before.
var ErrAnswerTruncated = fmt.Errorf("%w: model answer truncated", ErrProvider)

// ErrGatewayRefused is a gateway answer that names a refusal before the
// call was forwarded (ModelFailureHeader GatewayRefusedFailure on any
// failed status: unauthenticated, still benchmarking, busy, a malformed
// request or one its tool allowlist refuses). The gateway logged a refused
// model-call event, and the model provider never saw the call (issue
// #1747). It is an ErrProvider, so callers that do not name it read it as
// before.
var ErrGatewayRefused = fmt.Errorf("%w: model gateway refused the call", ErrProvider)

// ErrGatewayUnreached is a call whose request was never completely written
// to the gateway (a refused or failed connection, or a deadline or
// cancellation before the request was sent): the gateway cannot have logged
// or forwarded it (issue #1747). It is an ErrProvider, like
// ErrGatewayRefused. A request that was written and then went unanswered
// (the broker's deadline or a cancellation while the gateway waited for the
// upstream) is not: the gateway logs it as abandoned.
var ErrGatewayUnreached = fmt.Errorf("%w: model gateway not reached", ErrProvider)

// ModelFailureHeader names why the loopback gateway failed a call; only
// RateLimitedFailure and AnswerTruncatedFailure on a 502 and
// GatewayRefusedFailure on any failed status are read. Any other value, a repeated header or another status is a
// generic provider failure.
const ModelFailureHeader = "X-AI-SDLC-Model-Failure"

// RateLimitedFailure is the ModelFailureHeader value of ErrUpstreamRateLimited.
const RateLimitedFailure = "upstream-rate-limited"

// AnswerTruncatedFailure is the ModelFailureHeader value of ErrAnswerTruncated.
const AnswerTruncatedFailure = "answer-truncated"

// GatewayRefusedFailure is the ModelFailureHeader value of ErrGatewayRefused.
const GatewayRefusedFailure = "gateway-refused"

// CallSecondsHeader carries the caller's remaining wait to the loopback gateway.
const CallSecondsHeader = "X-AI-SDLC-Call-Seconds"

// MaxProviderTimeoutSeconds bounds an installation-selected completion timeout.
const MaxProviderTimeoutSeconds = 600

// GatewayTimeoutSeconds reads the installation's optional completion timeout.
// Empty keeps the default; any other invalid value is refused.
func GatewayTimeoutSeconds(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 30 || n > MaxProviderTimeoutSeconds || strconv.Itoa(n) != value {
		return 0, ErrProvider
	}
	return n, nil
}

var bearerPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{32,512}$`)

// ProviderConfig comes only from reviewed out-of-band configuration. A request
// cannot supply an endpoint, credential, proxy, redirect or timeout override.
type ProviderConfig struct {
	Endpoint, BearerToken string
	AllowLoopbackHTTP     bool
	// TimeoutSeconds bounds one completion call (0 keeps the 30 s Codex-sized
	// ceiling). Installation-only; omitted from configuration digests when 0.
	TimeoutSeconds int `json:",omitempty"`
}
type Provider struct {
	endpoint, token string
	client          *http.Client
}

func NewProvider(config ProviderConfig) (*Provider, error) {
	if len(config.Endpoint) == 0 || len(config.Endpoint) > 2048 {
		return nil, ErrProvider
	}
	u, err := url.Parse(config.Endpoint)
	if err != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || u.Path != "/v1/chat/completions" || !bearerPattern.MatchString(config.BearerToken) {
		return nil, ErrProvider
	}
	if u.Scheme != "https" {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || !config.AllowLoopbackHTTP || ip == nil || !ip.IsLoopback() {
			return nil, ErrProvider
		}
	}
	total := 30 * time.Second
	if config.TimeoutSeconds != 0 {
		if config.TimeoutSeconds < 30 || config.TimeoutSeconds > MaxProviderTimeoutSeconds {
			return nil, ErrProvider
		}
		total = time.Duration(config.TimeoutSeconds) * time.Second
	}
	transport := &http.Transport{
		Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		DialContext:     (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: -1}).DialContext,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		TLSNextProto:    map[string]func(string, *tls.Conn) http.RoundTripper{},
		// The supervised completion adapter buffers its result for up to 24s.
		// Keep a bounded margin for its response; the entire request still has
		// a 30s ceiling and an earlier caller deadline always takes precedence.
		TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: total - 5*time.Second,
		MaxResponseHeaderBytes: 8192,
	}
	client := &http.Client{Transport: transport, Timeout: total, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Provider{endpoint: u.String(), token: config.BearerToken, client: client}, nil
}

// Fresh HTTP/1 connections, no redirect following, no proxy and no replayable
// request body prevent transport retries. There is exactly one Do call here;
// this does not prove that a failed connection reached or did not reach a server.
func (p *Provider) invoke(ctx context.Context, request []byte, responseLimit int) ([]byte, error) {
	raw, _, err := p.call(ctx, request, responseLimit)
	return raw, err
}

// observedInvoke is invoke, counted in the model call metrics under role
// with only its bounded outcome class and duration.
func (p *Provider) observedInvoke(ctx context.Context, role string, request []byte, responseLimit int) ([]byte, error) {
	started := time.Now()
	raw, outcome, err := p.call(ctx, request, responseLimit)
	metrics.ModelCall(role, outcome, time.Since(started))
	return raw, err
}

// CompleteOnce is one bounded completion call outside the mailbox protocol,
// counted in the model call metrics under role. The caller builds the whole
// request from fixed text and data it already holds, bounds ctx, and must
// treat the response as untrusted model output. Like every call here it is
// never retried. Only the independent reviewer's confirmation of an
// already-satisfied verification decision uses it
// (reviewflow.AlreadySatisfiedReviewer, issue #1102).
//
// The call is deliberately outside the ledger's reservation and call cap
// (Dispatcher.Deliver): a reservation binds a generation allocation — work
// item, pod UID, request sequence and byte bounds — that a verifier-side
// confirmation has none of. It is bounded by construction instead: at most
// one call per already-satisfied verification, inside the caller's own
// deadline, through the same loopback gateway whose single model slot
// serializes every model call (a busy gateway answers 429, which reads as
// a failed call, never a queued one).
func (p *Provider) CompleteOnce(ctx context.Context, role string, request []byte, responseLimit int) ([]byte, error) {
	return p.observedInvoke(ctx, role, request, responseLimit)
}

// failedTransfer classifies a failed request or body read: an explicit
// cancellation of the caller's context, the caller's deadline or a transport
// timeout, otherwise a transport failure.
func failedTransfer(ctx context.Context, err error) string {
	if errors.Is(ctx.Err(), context.Canceled) {
		return metrics.ModelCanceled
	}
	var timeout interface{ Timeout() bool }
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return metrics.ModelTimeout
	}
	return metrics.ModelTransport
}

func statusClass(code int) string {
	switch {
	case code >= 400 && code < 500:
		return metrics.ModelStatus4xx
	case code >= 500 && code < 600:
		return metrics.ModelStatus5xx
	}
	return metrics.ModelStatusOther
}

// call is one bounded gateway request. Its outcome is a fixed class from
// internal/platform/metrics, never response or error text.
func (p *Provider) call(ctx context.Context, request []byte, responseLimit int) ([]byte, string, error) {
	if p == nil || p.client == nil || len(request) == 0 || len(request) > modelmailbox.MaxRequestBytes || responseLimit < 1 || responseLimit > modelmailbox.MaxResponseBytes {
		return nil, metrics.ModelRejected, ErrProvider
	}
	// Whether the whole request reached the gateway's socket: only then can
	// the gateway have logged the call (issue #1747).
	// The transport's writer calls it, possibly after Do returned.
	var written atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) { written.Store(info.Err == nil) }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, p.endpoint, bytes.NewReader(request))
	if err != nil {
		return nil, metrics.ModelRejected, ErrProvider
	}
	req.GetBody = nil
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	// The gateway bounds its upstream call by the time this caller will still
	// wait, so it never keeps working (and holding its single model slot)
	// after the broker has given up on the call.
	if deadline, ok := ctx.Deadline(); ok {
		if seconds := int(time.Until(deadline)/time.Second) - 1; seconds >= 1 {
			req.Header.Set(CallSecondsHeader, strconv.Itoa(seconds))
		}
	}
	response, err := p.client.Do(req)
	if err != nil {
		if !written.Load() {
			return nil, failedTransfer(ctx, err), ErrGatewayUnreached
		}
		return nil, failedTransfer(ctx, err), ErrProvider
	}
	defer response.Body.Close()
	if values := response.Header.Values(ModelFailureHeader); response.StatusCode != http.StatusOK && len(values) == 1 && values[0] == GatewayRefusedFailure {
		return nil, statusClass(response.StatusCode), ErrGatewayRefused
	}
	if response.StatusCode == http.StatusRequestEntityTooLarge {
		return nil, metrics.ModelRequestTooLarge, ErrUpstreamRequestTooLarge
	}
	if response.StatusCode != http.StatusOK {
		if values := response.Header.Values(ModelFailureHeader); response.StatusCode == http.StatusBadGateway && len(values) == 1 {
			switch values[0] {
			case RateLimitedFailure:
				return nil, statusClass(response.StatusCode), ErrUpstreamRateLimited
			case AnswerTruncatedFailure:
				return nil, statusClass(response.StatusCode), ErrAnswerTruncated
			}
		}
		return nil, statusClass(response.StatusCode), ErrProvider
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return nil, metrics.ModelInvalidResponse, ErrProvider
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, int64(responseLimit)+1))
	if err != nil {
		return nil, failedTransfer(ctx, err), ErrProvider
	}
	if len(raw) > responseLimit || !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, metrics.ModelInvalidResponse, ErrProvider
	}
	var completion struct {
		Choices []struct {
			Message struct {
				Role string `json:"role"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(raw, &completion) != nil || len(completion.Choices) == 0 || len(completion.Choices) > 8 {
		return nil, metrics.ModelInvalidResponse, ErrProvider
	}
	for _, choice := range completion.Choices {
		if choice.Message.Role != "assistant" {
			return nil, metrics.ModelInvalidResponse, ErrProvider
		}
	}
	return raw, metrics.ModelSuccess, nil
}

// GatewayProfile reads the per-call timeout the loopback gateway derived from
// its startup benchmark. It is available only after the gateway is ready, and
// the caller must still bound it by the installation ceiling.
func (p *Provider) GatewayProfile(ctx context.Context) (int, error) {
	if p == nil || !strings.HasPrefix(p.endpoint, "http://127.0.0.1:") {
		return 0, ErrProvider
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(p.endpoint, "/v1/chat/completions")+"/v1/gateway/profile", nil)
	if e != nil {
		return 0, ErrProvider
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	response, e := p.client.Do(req)
	if e != nil {
		return 0, ErrProvider
	}
	defer response.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(response.Body, 65))
	if e != nil || response.StatusCode != 200 || len(raw) > 64 {
		return 0, ErrProvider
	}
	var profile struct {
		TimeoutSeconds int `json:"timeoutSeconds"`
	}
	if authority.DecodeStrict(raw, &profile) != nil || profile.TimeoutSeconds < 30 || profile.TimeoutSeconds > MaxProviderTimeoutSeconds-30 {
		return 0, ErrProvider
	}
	return profile.TimeoutSeconds, nil
}

// CheckGateway checks only the trusted loopback sidecar. It neither reserves
// nor invokes a model completion, and never follows redirects.
func (p *Provider) CheckGateway(ctx context.Context) error {
	if p == nil || !strings.HasPrefix(p.endpoint, "http://127.0.0.1:") {
		return ErrProvider
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(p.endpoint, "/v1/chat/completions")+"/readyz", nil)
	if e != nil {
		return ErrProvider
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	response, e := p.client.Do(req)
	if e != nil {
		return ErrProvider
	}
	defer response.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(response.Body, 65))
	if e != nil || response.StatusCode != 200 || len(raw) > 64 {
		return ErrProvider
	}
	var ready map[string]bool
	if authority.DecodeStrict(raw, &ready) != nil || len(ready) != 1 || !ready["ready"] {
		return ErrProvider
	}
	return nil
}
