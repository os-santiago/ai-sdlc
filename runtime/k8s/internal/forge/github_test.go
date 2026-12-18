package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func fixtureCredential() Credential {
	return Credential{Version: 1, Mode: "gh-cli", Host: "github.com", Repository: "example/project", ActorID: 42, ActorLogin: "fixture", Token: "fixture_credential_value_not_a_real_token"}
}
func serverClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c, err := New(fixtureCredential(), "example/project")
	if err != nil {
		t.Fatal(err)
	}
	c.base = server.URL
	return c
}
func issueJSON() string {
	return `{"id":7,"number":3,"title":"fixture issue","body":"test","state":"open","user":{"id":42,"login":"fixture"},"labels":[{"name":"ready"}],"updated_at":"2026-01-01T00:00:00Z"}`
}

func TestCredentialScopeAndBoundedFile(t *testing.T) {
	for _, mutate := range []func(*Credential){func(c *Credential) { c.Mode = "app" }, func(c *Credential) { c.Repository = "other/project" }, func(c *Credential) { c.Host = "other.invalid" }, func(c *Credential) { c.Token += "\nheader" }, func(c *Credential) { c.ActorID = 0 }} {
		c := fixtureCredential()
		mutate(&c)
		if _, err := New(c, "example/project"); err == nil {
			t.Fatal("invalid credential accepted")
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "credential.json")
	raw, _ := json.Marshal(fixtureCredential())
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, "example/project"); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{strings.Repeat(" ", 16385), `{"version":1,"version":1}`} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path, "example/project"); err == nil {
			t.Fatal("invalid file accepted")
		}
	}
}

func TestFixedRepositoryReadsAndIssueIdentity(t *testing.T) {
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, "/repos/example/project/") || r.Header.Get("Authorization") != "Bearer "+fixtureCredential().Token {
			t.Error("request scope/auth mismatch")
		}
		switch r.URL.Path {
		case "/repos/example/project/issues":
			if r.URL.Query().Get("sort") != "created" || r.URL.Query().Get("per_page") != "100" || r.URL.Query().Get("state") != "all" || r.URL.Query().Get("since") != "2026-01-01T00:00:00Z" {
				t.Error("pagination/since missing")
			}
			fmt.Fprint(w, "["+issueJSON()+"]")
		case "/repos/example/project/issues/3":
			fmt.Fprint(w, issueJSON())
		case "/repos/example/project/commits/main":
			fmt.Fprintf(w, `{"sha":%q}`, strings.Repeat("a", 40))
		default:
			fmt.Fprint(w, issueJSON())
		}
	})
	issues, err := c.Issues(context.Background(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 1)
	if err != nil || len(issues) != 1 || !issues[0].HasLabel("ready") {
		t.Fatalf("issues: %v", err)
	}
	if _, err := c.Issue(context.Background(), 3); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Issue(context.Background(), 4); err == nil {
		t.Fatal("wrong issue identity accepted")
	}
	if sha, err := c.BaseSHA(context.Background(), "main"); err != nil || sha != strings.Repeat("a", 40) {
		t.Fatalf("base: %v", err)
	}
}

func TestNullListsAreNotSuccessfulEmptyScans(t *testing.T) {
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "null") })
	if _, err := c.Issues(context.Background(), time.Time{}, 1); err == nil {
		t.Fatal("null issues treated as complete scan")
	}
	if _, _, err := c.LabelActor(context.Background(), 3, "ready"); err == nil {
		t.Fatal("null events treated as authoritative absence")
	}
}

func TestLabelAuthorizationUsesLatestEventAcrossPages(t *testing.T) {
	removed := false
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			events := make([]LabelEvent, 100)
			for i := range events {
				events[i] = LabelEvent{ID: int64(i + 1), Event: "labeled", Actor: Actor{ID: 42, Login: "fixture"}, Label: Label{Name: "ready"}}
			}
			json.NewEncoder(w).Encode(events)
		} else {
			event := "labeled"
			if removed {
				event = "unlabeled"
			}
			json.NewEncoder(w).Encode([]LabelEvent{{ID: 102, Event: event, Actor: Actor{ID: 77, Login: "later"}, Label: Label{Name: "ready"}}, {ID: 101, Event: "labeled", Actor: Actor{ID: 42, Login: "fixture"}, Label: Label{Name: "ready"}}})
		}
	})
	actor, id, err := c.LabelActor(context.Background(), 3, "ready")
	if err != nil || actor.ID != 77 || id != 102 {
		t.Fatalf("latest authorization: %v %d %v", actor, id, err)
	}
	removed = true
	actor, id, err = c.LabelActor(context.Background(), 3, "ready")
	if err != nil || actor.ID != 0 || id != 0 {
		t.Fatal("removed label retained authority")
	}
}

func TestRedirectRateLimitOversizeAndMalformedFailClosed(t *testing.T) {
	noRetryPause(t)
	var destinationCalls int
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { destinationCalls++ }))
	defer destination.Close()
	for _, mode := range []string{"redirect", "rate", "oversize", "malformed", "pr"} {
		t.Run(mode, func(t *testing.T) {
			c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "redirect":
					http.Redirect(w, r, destination.URL, 302)
				case "rate":
					w.Header().Set("Retry-After", "90")
					w.WriteHeader(429)
					fmt.Fprint(w, fixtureCredential().Token)
				case "oversize":
					fmt.Fprint(w, strings.Repeat("x", 2*1024*1024+1))
				case "malformed":
					fmt.Fprint(w, `{"broken":`)
				case "pr":
					fmt.Fprint(w, strings.TrimSuffix(issueJSON(), "}")+`,"pull_request":{"url":"ignored"}}`)
				}
			})
			_, err := c.Issue(context.Background(), 3)
			if err == nil || strings.Contains(err.Error(), fixtureCredential().Token) {
				t.Fatal("unsafe API failure")
			}
			if mode == "rate" {
				var api *APIError
				if !errors.As(err, &api) || api.RetryAfter != 90*time.Second {
					t.Fatal("rate delay not retained")
				}
			}
		})
	}
	if destinationCalls != 0 {
		t.Fatal("credential forwarded on redirect")
	}
}

// truncatedBody answers 200 with a body whose read fails midway.
type truncatedBody struct{}

func (truncatedBody) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(io.MultiReader(strings.NewReader(`{"id":`), errReader{})), Request: r}, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset by peer") }

type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: f.err}
}

// A non-API failure unwraps to a typed class whose text names no URL, query
// or credential, so intake can say why a scan stopped (#1108).
func TestNonAPIFailuresAreClassifiedWithoutTheRequest(t *testing.T) {
	noRetryPause(t)
	for _, tc := range []struct {
		name  string
		setup func(*Client)
		body  string
		want  error
	}{
		// A freed httptest port can be handed to another server under parallel
		// load, so refusal is a deterministic transport error, not a dead URL.
		{"connection-refused", func(c *Client) {
			c.http.Transport = failingTransport{&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
		}, "", ErrTransport},
		{"dns", func(c *Client) {
			c.http.Transport = failingTransport{&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "api.github.com", IsNotFound: true}}}
		}, "", ErrDNS},
		{"dial", func(c *Client) {
			c.http.Transport = failingTransport{&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("network is unreachable")}}
		}, "", ErrTransport},
		{"oversize", nil, strings.Repeat("x", 2*1024*1024+1), ErrBound},
		{"body-cut-short", func(c *Client) { c.http.Transport = truncatedBody{} }, "", ErrTransport},
		{"malformed", nil, `{"broken":`, ErrInvalidResponse},
		{"invalid-snapshot", nil, `{"id":7,"number":3}`, ErrInvalidResponse},
		{"pr", nil, strings.TrimSuffix(issueJSON(), "}") + `,"pull_request":{"url":"ignored"}}`, ErrInvalidResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := serverClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tc.body) })
			if tc.setup != nil {
				tc.setup(c)
			}
			_, err := c.Issue(context.Background(), 3)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error %v is not %v", err, tc.want)
			}
			for _, leak := range []string{"http", "127.0.0.1", "api.github.com", "example/project", fixtureCredential().Token} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("classified error %q names %q", err, leak)
				}
			}
		})
	}
	// A page that exceeds its bound is a bound failure, not a decode failure.
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
		issues := make([]json.RawMessage, 101)
		for i := range issues {
			issues[i] = json.RawMessage(issueJSON())
		}
		json.NewEncoder(w).Encode(issues)
	})
	if _, err := c.Issues(context.Background(), time.Time{}, 1); !errors.Is(err, ErrBound) {
		t.Fatalf("oversized page: %v", err)
	}
}

func noRetryPause(t *testing.T) {
	t.Helper()
	previous := getRetryDelays
	getRetryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { getRetryDelays = previous })
}

// A transient GitHub answer (500/502/503/504) or a dropped connection is read
// again, at most twice; a success after it is the result. Rate limits and
// other refusals are not repeated.
func TestTransientReadsAreRetriedBoundedly(t *testing.T) {
	noRetryPause(t)
	for _, tc := range []struct {
		name     string
		failures []int
		wantErr  bool
		calls    int
	}{
		{"one-503-then-ok", []int{503}, false, 2},
		{"500-and-502-then-ok", []int{500, 502}, false, 3},
		{"three-504", []int{504, 504, 504}, true, 3},
		{"429-not-retried", []int{429}, true, 1},
		{"403-not-retried", []int{403}, true, 1},
		{"404-not-retried", []int{404}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls <= len(tc.failures) {
					w.WriteHeader(tc.failures[calls-1])
					return
				}
				fmt.Fprint(w, issueJSON())
			})
			issue, err := c.Issue(context.Background(), 3)
			if (err != nil) != tc.wantErr || calls != tc.calls {
				t.Fatalf("err %v after %d calls; want error %v after %d", err, calls, tc.wantErr, tc.calls)
			}
			if !tc.wantErr && issue.Number != 3 {
				t.Fatalf("issue %+v", issue)
			}
		})
	}
}

type countingTransport struct {
	calls int
	fail  int
	next  http.RoundTripper
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls++
	if c.calls <= c.fail {
		return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: errors.New("connection reset by peer")}
	}
	return c.next.RoundTrip(r)
}

func TestDroppedConnectionIsRetriedButDNSIsNot(t *testing.T) {
	noRetryPause(t)
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, issueJSON()) })
	transport := &countingTransport{fail: 1, next: http.DefaultTransport}
	c.http.Transport = transport
	if _, err := c.Issue(context.Background(), 3); err != nil || transport.calls != 2 {
		t.Fatalf("err %v after %d calls", err, transport.calls)
	}
	dns := serverClient(t, func(w http.ResponseWriter, r *http.Request) {})
	dns.http.Transport = failingTransport{&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "api.github.com", IsNotFound: true}}}
	if _, err := dns.Issue(context.Background(), 3); !errors.Is(err, ErrDNS) {
		t.Fatalf("dns error %v", err)
	}
}

// The caller's context bounds the pause: a cancelled scan returns the last
// failure instead of waiting for the next attempt.
func TestRetryPauseEndsWithTheContext(t *testing.T) {
	previous := getRetryDelays
	getRetryDelays = []time.Duration{time.Hour}
	t.Cleanup(func() { getRetryDelays = previous })
	calls := 0
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(503) })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Issue(ctx, 3)
	var api *APIError
	if !errors.As(err, &api) || api.Status != 503 || calls != 1 || time.Since(start) > 10*time.Second {
		t.Fatalf("err %v after %d calls in %s", err, calls, time.Since(start))
	}
}

// Failures a repeat cannot fix are answered by a single request.
func TestPermanentFailuresAreReadOnce(t *testing.T) {
	noRetryPause(t)
	for _, tc := range []struct {
		name string
		body string
		want error
	}{
		{"oversize", strings.Repeat("x", 2*1024*1024+1), ErrBound},
		{"malformed", `{"broken":`, ErrInvalidResponse},
		{"invalid-snapshot", `{"id":7,"number":3}`, ErrInvalidResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := serverClient(t, func(w http.ResponseWriter, r *http.Request) { calls++; fmt.Fprint(w, tc.body) })
			if _, err := c.Issue(context.Background(), 3); !errors.Is(err, tc.want) || calls != 1 {
				t.Fatalf("err %v after %d calls", err, calls)
			}
		})
	}
	t.Run("dns", func(t *testing.T) {
		c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {})
		transport := &countingTransport{fail: 0, next: failingTransport{&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "api.github.com", IsNotFound: true}}}}
		c.http.Transport = transport
		if _, err := c.Issue(context.Background(), 3); !errors.Is(err, ErrDNS) || transport.calls != 1 {
			t.Fatalf("err %v after %d calls", err, transport.calls)
		}
	})
}
