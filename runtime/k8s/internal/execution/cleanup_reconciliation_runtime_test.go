package execution_test

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
)

// fakeAPI answers GETs of named objects from objects (404 otherwise) and
// every DELETE with 404 (already gone), recording the requests.
type fakeAPI struct {
	mu       sync.Mutex
	objects  map[string]string
	requests []string
}

func (a *fakeAPI) client(t *testing.T) *podtransport.Client {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.requests = append(a.requests, r.Method+" "+r.URL.Path)
		body, ok := a.objects[r.URL.Path]
		a.mu.Unlock()
		if r.Method == http.MethodGet && ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
			return
		}
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"kind":"Status","code":404}`))
	}))
	t.Cleanup(server.Close)
	client, err := podtransport.NewClient(podtransport.Config{APIServer: server.URL, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), BearerToken: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func (a *fakeAPI) seen(request string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.requests {
		if r == request {
			return true
		}
	}
	return false
}

// Runtime.PollOnce reconciles a settled quarantine before its cleanup: the
// observed absence of the config completes the cleanup and unblocks the
// verifier in one poll.
func TestVerificationPollReconcilesAQuarantineFromAnObservedAbsence(t *testing.T) {
	q := execution.NewQuarantinedVerificationForTest(t)
	db, ctx := q.DB, context.Background()
	q.Settle()
	api := &fakeAPI{objects: map[string]string{}}
	runtime := verificationflow.Runtime{DB: db, Load: q.Policy, Client: api.client(t)}
	if state, err := runtime.PollOnce(ctx); err != nil || state != "" {
		t.Fatal("poll", state, err)
	}
	name := "verify-" + q.ID[13:45] + "-inputs"
	if !api.seen("GET /api/v1/namespaces/ai-sdlc-verifiers/configmaps/" + name) {
		t.Fatal("config not observed", api.requests)
	}
	if blocked, err := db.VerificationCleanupBlocked(ctx); err != nil || blocked {
		t.Fatal("quarantine not reconciled")
	}
}

// The review poll adopts an object carrying the run's identity and deletes
// exactly that UID; an object of another run is never adopted.
func TestReviewPollAdoptsTheRunsObjectAndCompletesCleanup(t *testing.T) {
	q := execution.NewQuarantinedReviewForTest(t)
	db, ctx := q.DB, context.Background()
	q.Settle()
	name := "assignment-" + q.Assignment[:32]
	path := "/api/v1/namespaces/ai-sdlc-reviewers/configmaps/" + name
	uid := store.NewID()
	object := func(assignment string) string {
		return `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"` + name + `","namespace":"ai-sdlc-reviewers","uid":"` + uid + `","labels":{"ai-sdlc.io/work-item":"` + q.WorkItem + `"},"annotations":{"ai-sdlc.io/assignment-sha256":"` + assignment + `"}}}`
	}
	load := func(context.Context) (reviewflow.Configuration, error) {
		return reviewflow.Configuration{}, store.ErrObservationUnavailable
	}
	// Another run's object under the name resolves nothing and is paced.
	api := &fakeAPI{objects: map[string]string{path: object(strings.Repeat("e", 64))}}
	runtime := reviewflow.Runtime{DB: db, Policy: q.Policy, Load: load, Client: api.client(t)}
	if state, err := runtime.PollOnce(ctx); err == nil || state != "cleanup-uncertain" {
		t.Fatal("foreign object adopted", state, err)
	}
	if pending, _, err := db.ReviewReconciliations(ctx, 4); err != nil || len(pending) != 0 {
		t.Fatal("unresolved observation not paced", pending, err)
	}
	q.Settle()
	api = &fakeAPI{objects: map[string]string{path: object(q.Assignment)}}
	runtime.Client = api.client(t)
	if state, err := runtime.PollOnce(ctx); state == "cleanup-uncertain" || state == "cleanup-pending" {
		t.Fatal("quarantine not reconciled", state, err)
	}
	if !api.seen("DELETE " + path) {
		t.Fatal("adopted object not deleted", api.requests)
	}
	if blocked, err := db.ReviewCleanupBlocked(ctx); err != nil || blocked {
		t.Fatal("reconciled quarantine still blocks")
	}
}
