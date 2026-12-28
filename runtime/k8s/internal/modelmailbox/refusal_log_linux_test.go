package modelmailbox

import (
	"bytes"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a log destination safe for the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	var buffer syncBuffer
	flags, writer := log.Flags(), log.Writer()
	log.SetFlags(0)
	log.SetOutput(&buffer)
	t.Cleanup(func() { log.SetOutput(writer); log.SetFlags(flags) })
	return &buffer
}

// A request the mailbox refuses before publication names its rule and its
// counts in the pod log (issue #1842), never its content, and is never
// published.
func TestServerRefusalLogNamesTheRule(t *testing.T) {
	secret := "do-not-log-this-content"
	for name, tc := range map[string]struct{ body, want string }{
		"messages": {`{"model":"m","messages":[` + strings.TrimSuffix(strings.Repeat(`{"role":"user","content":"`+secret+`"},`, MaxRequestMessages+1), ",") + `]}`, "model request refused reason=messages bytes="},
		"field":    {`{"model":"m","messages":[{"content":"` + secret + `"}],"url":"x"}`, "model request refused reason=field bytes="},
		"stream":   {`{"model":"m","messages":[{"content":"` + secret + `"}],"stream":true}`, "model request refused reason=stream bytes="},
		"model":    {`{"model":"","messages":[{"content":"` + secret + `"}]}`, "model request refused reason=model bytes="},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			_, dir, server := setupServer(t, time.Second)
			result(t, send(server, []byte(tc.body)), 400)
			line := logs.String()
			if !strings.Contains(line, tc.want) || strings.Contains(line, secret) || strings.Contains(line, `"m"`) {
				t.Fatalf("log %q, want %q without content", line, tc.want)
			}
			if name == "messages" && !strings.Contains(line, "messages=257") {
				t.Fatalf("log %q lacks the message count", line)
			}
			if _, err := os.Stat(filepath.Join(dir, requestFile)); !os.IsNotExist(err) {
				t.Fatal("refused request was published")
			}
		})
	}
}

func TestRestrictedRefusalLogNamesTheRuleOrProfile(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"profile":  {`{"model":"other","messages":[{}],"max_tokens":2048}`, "reviewed model request rejected reason=profile bytes="},
		"tokens":   {`{"model":"m","messages":[{}],"max_tokens":4096}`, "reviewed model request rejected reason=profile bytes="},
		"messages": {`{"model":"m","messages":[],"max_tokens":2048}`, "reviewed model request rejected reason=messages bytes="},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			store, _ := newTestStore(t)
			server, err := NewRestrictedServer(store, testIdentity, time.Second, RequestLimits{Model: "m", MaxTokens: 2048})
			if err != nil {
				t.Fatal(err)
			}
			httpServer := httptest.NewServer(server)
			defer httpServer.Close()
			result(t, send(httpServer, []byte(tc.body)), 400)
			if line := logs.String(); !strings.Contains(line, tc.want) {
				t.Fatalf("log %q, want %q", line, tc.want)
			}
		})
	}
}

func TestMessageCountIsBounded(t *testing.T) {
	for body, want := range map[string]int{`{"messages":[{},{}]}`: 2, `{"messages":"x"}`: -1, `[]`: -1, `{}`: -1, `{"messages":[]}`: 0, `{"messages":null}`: -1} {
		if got := messageCount([]byte(body)); got != want {
			t.Fatalf("%s: %d, want %d", body, got, want)
		}
	}
}
