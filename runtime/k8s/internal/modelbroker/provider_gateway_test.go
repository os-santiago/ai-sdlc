package modelbroker

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func gatewayProvider(t *testing.T, endpoint string) *Provider {
	t.Helper()
	provider, err := NewProvider(ProviderConfig{Endpoint: endpoint + "/v1/chat/completions", BearerToken: strings.Repeat("x", 32), AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

// The gateway names a call it refused before forwarding it (issue #1747)
// with ModelFailureHeader GatewayRefusedFailure on any failed status: only
// that exact single value is ErrGatewayRefused, which is still an
// ErrProvider for callers that do not name it, and it takes precedence over
// the status's own reading (a refused 413 is not a request the upstream
// cannot take). A success, another value or a repeated header is not a
// refusal.
func TestProviderNamesOnlyTheGatewaysRefusal(t *testing.T) {
	cases := []struct {
		status  int
		headers []string
		refused bool
	}{
		{401, []string{GatewayRefusedFailure}, true},
		{429, []string{GatewayRefusedFailure}, true},
		{503, []string{GatewayRefusedFailure}, true},
		{400, []string{GatewayRefusedFailure}, true},
		{404, []string{GatewayRefusedFailure}, true},
		{502, []string{GatewayRefusedFailure}, true},
		{413, []string{GatewayRefusedFailure}, true},
		{429, nil, false},
		{503, nil, false},
		{429, []string{"gateway-refused-x"}, false},
		{429, []string{"Gateway-Refused"}, false},
		{429, []string{"gateway_refused"}, false},
		{429, []string{GatewayRefusedFailure, GatewayRefusedFailure}, false},
		{502, []string{RateLimitedFailure}, false},
	}
	for _, c := range cases {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			for _, value := range c.headers {
				w.Header().Add(ModelFailureHeader, value)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, `{"error":{"message":"completion gateway busy"}}`)
		}))
		provider := gatewayProvider(t, server.URL)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := provider.invoke(ctx, []byte(`{}`), 1024)
		cancel()
		server.Close()
		if !errors.Is(err, ErrProvider) || errors.Is(err, ErrGatewayRefused) != c.refused || errors.Is(err, ErrGatewayUnreached) {
			t.Fatalf("status %d headers %q: %v", c.status, c.headers, err)
		}
		if c.refused && (errors.Is(err, ErrUpstreamRequestTooLarge) || errors.Is(err, ErrUpstreamRateLimited)) {
			t.Fatalf("status %d: refusal read as an upstream failure: %v", c.status, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("status %d: call repeated", c.status)
		}
	}
	// A success carrying the header is a success.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ModelFailureHeader, GatewayRefusedFailure)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer server.Close()
	if _, err := gatewayProvider(t, server.URL).invoke(context.Background(), []byte(`{}`), 1024); err != nil {
		t.Fatal("success read as a refusal", err)
	}
}

// A request that never reached the gateway (issue #1747) is
// ErrGatewayUnreached: a refused connection, and a deadline or cancellation
// before the request was written. The gateway logged nothing for it.
func TestProviderNamesACallThatNeverReachedTheGateway(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + listener.Addr().String()
	listener.Close()
	if _, err := gatewayProvider(t, closed).invoke(context.Background(), []byte(`{}`), 1024); !errors.Is(err, ErrGatewayUnreached) || !errors.Is(err, ErrProvider) {
		t.Fatal("refused connection", err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()
	provider := gatewayProvider(t, server.URL)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := provider.invoke(cancelled, []byte(`{}`), 1024); !errors.Is(err, ErrGatewayUnreached) {
		t.Fatal("cancelled before the request", err)
	}
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	if _, err := provider.invoke(expired, []byte(`{}`), 1024); !errors.Is(err, ErrGatewayUnreached) {
		t.Fatal("deadline before the request", err)
	}
	if calls.Load() != 0 {
		t.Fatal("an unreached call reached the gateway")
	}
}

// A request the gateway received in full and then never answered is not
// unreached (issue #1747): the broker's cancellation or deadline while the
// gateway waits for the upstream, and a gateway that closes the connection
// without an answer, stay the generic provider failure. The gateway logs
// the first as abandoned.
func TestProviderReadsAnUnansweredDeliveredCallAsTheProviders(t *testing.T) {
	for _, end := range []string{"cancel", "deadline", "close"} {
		t.Run(end, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(entered)
				if end == "close" {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						conn.Close()
					}
					return
				}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer server.Close()
			provider := gatewayProvider(t, server.URL)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if end == "deadline" {
				ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
			}
			done := make(chan error, 1)
			go func() { _, err := provider.invoke(ctx, []byte(`{"messages":[]}`), 1024); done <- err }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("gateway not reached")
			}
			if end == "cancel" {
				cancel()
			}
			select {
			case err := <-done:
				if !errors.Is(err, ErrProvider) || errors.Is(err, ErrGatewayUnreached) || errors.Is(err, ErrGatewayRefused) {
					t.Fatal("delivered call misnamed", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("call did not end")
			}
		})
	}
}

// Issue #1747: only a gateway refusal or an unreached gateway names the
// generation's stop gateway; every other provider failure keeps its own.
func TestGeneratorCallStageNamesTheGatewayApart(t *testing.T) {
	for err, want := range map[error]string{
		ErrGatewayRefused:                       "gateway",
		ErrGatewayUnreached:                     "gateway",
		ErrUpstreamRequestTooLarge:              "provider-request-too-large",
		ErrUpstreamRateLimited:                  "provider-rate-limited",
		ErrProvider:                             "provider",
		errors.New("model gateway not reached"): "provider",
	} {
		if got := generatorCallStage(err); got != want || !ModelFailureStage(got) || SafeFailureStage(got) != got {
			t.Fatalf("%v: %q, want %q", err, got, want)
		}
	}
}
