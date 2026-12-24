package podtransport

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// writeToken replaces the token file the way the kubelet's atomic writer
// does: a new file renamed over the old one.
func writeToken(t *testing.T, path, token string) {
	t.Helper()
	next := path + ".next"
	if err := os.WriteFile(next, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
}

// The execution controller reads its projected service account token once
// per generation. The kubelet rotates the file at 80% of the token's
// lifetime, so with expirationSeconds 3600 the token read can expire 12
// minutes later, during the generation: in the D1 first run every
// PipelineRun read of the third build_test call was refused, the passing
// build was reported as a 600 s timeout, and the timeout answer itself
// could not be published (#1703). A client with a TokenFile carries the
// file's current token on every request, client-go and helper requests
// alike.
func TestClientCarriesTheRotatedProjectedToken(t *testing.T) {
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	var accepted atomic.Value
	accepted.Store(first)
	var refused atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+accepted.Load().(string) {
			refused.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "Unauthorized", "code": 401})
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/apis/tekton.dev/v1/namespaces/"+tektontasks.Namespace+"/pipelineruns/run-1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "tekton.dev/v1", "kind": "PipelineRun",
			"metadata": map[string]any{"name": "run-1", "namespace": tektontasks.Namespace, "uid": "u-1"},
			"status":   map[string]any{"conditions": []any{map[string]any{"type": "Succeeded", "status": "True", "reason": "Succeeded"}}}})
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, first)
	client, err := NewClient(Config{APIServer: server.URL, CA: ca, BearerToken: first, TokenFile: path})
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := client.TektonCluster()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := cluster.Get(ctx, "run-1"); err != nil {
		t.Fatal("first token", err)
	}
	// The kubelet rotates the file; the API server stops accepting the
	// token read at construction.
	writeToken(t, path, second+"\n")
	accepted.Store(second)
	if _, err := cluster.Get(ctx, "run-1"); err != nil || refused.Load() != 0 {
		t.Fatal("rotated token not used by the client-go request", err, refused.Load())
	}
	if client.bearer() != second {
		t.Fatal("rotated token not used by helper requests")
	}
	// An unreadable or malformed file keeps the provisioned token.
	for _, content := range []string{"", "short", strings.Repeat("c", 40) + "\r\nInjected: header", strings.Repeat("d", maxTokenBytes+1)} {
		writeToken(t, path, content)
		if client.bearer() != first {
			t.Fatal("malformed token file used", len(content))
		}
	}
	if err := os.Remove(path); err != nil || client.bearer() != first {
		t.Fatal("missing token file", err)
	}
}

// Without a TokenFile the client keeps the provisioned token, as before; a
// TokenFile needs a provisioned token to fall back to.
func TestClientTokenFileConfiguration(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	token := strings.Repeat("x", 32)
	static, err := NewClient(Config{APIServer: server.URL, CA: ca, BearerToken: token})
	if err != nil || static.bearer() != token || static.config.BearerToken != token || static.config.WrapTransport != nil {
		t.Fatal("static token", err)
	}
	path := filepath.Join(t.TempDir(), "token")
	if _, err := NewClient(Config{APIServer: server.URL, CA: ca, TokenFile: path}); err == nil {
		t.Fatal("token file without a provisioned token accepted")
	}
	if _, err := NewClient(Config{APIServer: server.URL, CA: ca, BearerToken: token, TokenFile: "/" + strings.Repeat("p", 4096)}); err == nil {
		t.Fatal("unbounded token file path accepted")
	}
}
