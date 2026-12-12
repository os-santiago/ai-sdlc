package reviewflow

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const quotaRefusal = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"configmaps \"assignment-x\" is forbidden: exceeded quota: reviewer-bounds, requested: configmaps=1, used: configmaps=4, limited: configmaps=4","reason":"Forbidden","code":403}`

// refusedCreateError is the error a real ConfigMap create returns when the
// API server answers the POST with status and body.
func refusedCreateError(t *testing.T, status int, body string) error {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/networkpolicies"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"kind":"NetworkPolicyList","apiVersion":"networking.k8s.io/v1","items":[{"metadata":{"name":"deny-all","namespace":"ai-sdlc-verifiers"},"spec":{"podSelector":{},"policyTypes":["Ingress","Egress"]}}]}`))
		case r.Method == http.MethodPost:
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		default:
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	client, err := podtransport.NewClient(podtransport.Config{APIServer: server.URL, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), BearerToken: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{{Path: "go.mod", Mode: 0o644, Data: []byte("module x\n")}}}
	raw, _ := workspacebundle.Encode(b)
	tree, _ := b.TreeDigest()
	p := repositorytests.Pod{Namespace: podtransport.VerifierNamespace,
		MailboxImage: "registry.example/mailbox@sha256:" + strings.Repeat("2", 64), RuntimeClass: executor.DefaultRuntimeClass, WorkItemID: "11111111-1111-4111-8111-111111111111",
		VerificationID: "verification-" + strings.Repeat("9", 64), Run: repositorytests.RunCandidate, SourceSHA: b.SourceSHA, TreeSHA256: tree,
		Verification: project.Verification{Image: "registry.example/go@sha256:" + strings.Repeat("3", 64), Command: []string{"go", "test", "./..."},
			TimeoutSeconds: 30, CPU: "1", Memory: "1Gi", EphemeralStorage: "1Gi", Network: "none", Result: project.Result{ExitCode: true},
			Repeat: 2, TestGlobs: []string{"**/*_test.go"}}}
	run, err := podtransport.PlanTestsRun(client, p, podtransport.RuntimeClassAdmission{}, raw, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	_, err = run.CreateConfig(context.Background())
	return err
}

type fakeLedger struct {
	cancelErr, ackErr error
	begun, cancelled  []store.ReviewEffect
	ackedUIDs         []string
}

func (l *fakeLedger) BeginReviewEffect(_ context.Context, c store.ReviewClaim, kind string) (store.ReviewEffect, error) {
	e := store.ReviewEffect{Claim: c, Kind: kind, Token: store.NewID(), Name: "assignment-" + strings.Repeat("d", 32)}
	l.begun = append(l.begun, e)
	return e, nil
}
func (l *fakeLedger) CancelUnsentReviewEffect(_ context.Context, e store.ReviewEffect) error {
	l.cancelled = append(l.cancelled, e)
	return l.cancelErr
}
func (l *fakeLedger) AcknowledgeReviewEffect(_ context.Context, _ store.ReviewEffect, uid, _ string) error {
	l.ackedUIDs = append(l.ackedUIDs, uid)
	return l.ackErr
}

func liveClaim() store.ReviewClaim {
	return store.ReviewClaim{ID: "review-" + strings.Repeat("9", 64), Token: store.NewID(), Until: time.Now().Add(time.Minute).Truncate(time.Millisecond)}
}

func pass(context.Context) error { return nil }

const fixtureUID = "55555555-5555-4555-8555-555555555555"

// Review parity with verification (issue #1188): a refused review create is
// recorded as not sent and its stop names the reason.
func TestARefusedReviewCreateIsRecordedAsNotSentAndNamesItsReason(t *testing.T) {
	refusal := refusedCreateError(t, 403, quotaRefusal)
	for _, kind := range []string{"config", "pod"} {
		ledger := &fakeLedger{}
		err := runEffect(context.Background(), ledger, liveClaim(), kind, pass, func(context.Context) (string, string, error) { return "", "", refusal })
		stage := refusedStage(kind, err)
		if stage != kind+"-refused-quota" || DiagnosticStage(ControllerError{Stage: stage}) != stage {
			t.Fatal(kind, stage)
		}
		if len(ledger.cancelled) != 1 || ledger.cancelled[0] != ledger.begun[0] || len(ledger.ackedUIDs) != 0 {
			t.Fatal("refusal not recorded as not sent", ledger.cancelled, ledger.ackedUIDs)
		}
	}
	// A failed no-send record keeps the plain stop.
	ledger := &fakeLedger{cancelErr: errors.New("ledger down")}
	err := runEffect(context.Background(), ledger, liveClaim(), "config", pass, func(context.Context) (string, string, error) { return "", "", refusal })
	if err == nil || refusedStage("config", err) != "config" || len(ledger.cancelled) != 1 {
		t.Fatal("failed no-send record", err)
	}
	// Ambiguous answers are never refusals; a pod the create named is
	// acknowledged instead.
	for _, status := range []int{409, 500} {
		ambiguous := refusedCreateError(t, status, `{"kind":"Status"}`)
		ledger := &fakeLedger{}
		err := runEffect(context.Background(), ledger, liveClaim(), "config", pass, func(context.Context) (string, string, error) { return "", "", ambiguous })
		if err == nil || refusedStage("config", err) != "config" || len(ledger.cancelled) != 0 {
			t.Fatal(status, err)
		}
	}
	ledger = &fakeLedger{}
	if err := runEffect(context.Background(), ledger, liveClaim(), "pod", pass, func(context.Context) (string, string, error) { return fixtureUID, "", refusal }); err == nil || len(ledger.cancelled) != 0 || len(ledger.ackedUIDs) != 1 {
		t.Fatal("named pod not acknowledged", err)
	}
	for _, stage := range []string{"config-refused-sensitive", "import-refused-quota", "pod-refused-"} {
		if DiagnosticStage(ControllerError{Stage: stage}) != "unknown" {
			t.Fatal("unbounded refusal stage", stage)
		}
	}
	if refusedStage("config", refusedCreate{"sensitive"}) != "config" {
		t.Fatal("unknown reason carried")
	}
}

func TestAReviewEffectIsBoundedByTheClaim(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	claim := liveClaim()
	var deadline time.Time
	if err := runEffect(parent, &fakeLedger{}, claim, "config", pass, func(ctx context.Context) (string, string, error) {
		deadline, _ = ctx.Deadline()
		return fixtureUID, "", nil
	}); err != nil || !deadline.Equal(claim.Until) {
		t.Fatal("effect not bounded by the claim", deadline, claim.Until, err)
	}
	claim.Until = time.Now().Add(-time.Second)
	sent := false
	_ = runEffect(parent, &fakeLedger{}, claim, "config", pass, func(ctx context.Context) (string, string, error) {
		sent = ctx.Err() == nil
		return "", "", ctx.Err()
	})
	if sent {
		t.Fatal("create sent after the claim ended")
	}
}

type fakeReconciler struct {
	pending    []store.ReviewReconciliation
	skipped    []string
	listErr    error
	resolveErr map[string]error
	resolved   map[string]string
	paced      []store.ReviewClaim
}

func (f *fakeReconciler) ReviewReconciliations(_ context.Context, limit int) ([]store.ReviewReconciliation, []string, error) {
	if limit != reconcileEffectsLimit {
		return nil, nil, errors.New("limit")
	}
	return f.pending, f.skipped, f.listErr
}
func (f *fakeReconciler) ResolveReviewEffect(_ context.Context, r store.ReviewReconciliation, uid string) error {
	if err := f.resolveErr[r.Effect.Kind]; err != nil {
		return err
	}
	f.resolved[r.Effect.Kind] = uid
	return nil
}
func (f *fakeReconciler) PaceReviewReconciliation(_ context.Context, c store.ReviewClaim) error {
	f.paced = append(f.paced, c)
	return nil
}

type observation struct {
	uid     string
	present bool
	err     error
}
type fakeObserver struct {
	answers    map[string]observation
	identities [][2]string
}

func (o *fakeObserver) ObserveReview(_ context.Context, kind, _, workItem, assignment string) (string, bool, error) {
	o.identities = append(o.identities, [2]string{workItem, assignment})
	a := o.answers[kind]
	return a.uid, a.present, a.err
}

func TestReviewReconcileEffectsResolvesFromObservationAndPacesTheRest(t *testing.T) {
	var logs bytes.Buffer
	flags, output := log.Flags(), log.Writer()
	log.SetFlags(0)
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetFlags(flags); log.SetOutput(output) })
	claim := liveClaim()
	work, assignment := "11111111-1111-4111-8111-111111111111", strings.Repeat("d", 64)
	item := func(kind string) store.ReviewReconciliation {
		return store.ReviewReconciliation{Effect: store.ReviewEffect{Claim: claim, Kind: kind, Token: store.NewID()}, WorkItem: work, Assignment: assignment}
	}
	ledger := &fakeReconciler{pending: []store.ReviewReconciliation{item("config"), item("pod")}, skipped: []string{claim.ID}, resolved: map[string]string{}}
	observer := &fakeObserver{answers: map[string]observation{"config": {present: false}, "pod": {uid: fixtureUID, present: true}}}
	reconcileEffects(context.Background(), ledger, observer, &verificationflow.SkipPacer{})
	if uid, ok := ledger.resolved["config"]; !ok || uid != "" || ledger.resolved["pod"] != fixtureUID || len(ledger.paced) != 0 {
		t.Fatal("observations not resolved", ledger.resolved, ledger.paced)
	}
	for _, identity := range observer.identities {
		if identity != [2]string{work, assignment} {
			t.Fatal("observation not bound to the run", identity)
		}
	}
	want := "review cleanup reconciliation: skipped=1 malformed request=" + claim.ID + "\n" +
		"review cleanup reconciliation: effect=config outcome=absent\n" +
		"review cleanup reconciliation: effect=pod outcome=observed\n"
	if logs.String() != want {
		t.Fatalf("log:\n%s", logs.String())
	}
	logs.Reset()
	ledger = &fakeReconciler{pending: []store.ReviewReconciliation{item("config"), item("pod")}, resolveErr: map[string]error{"pod": errors.New("raced")}, resolved: map[string]string{}}
	observer = &fakeObserver{answers: map[string]observation{"config": {err: podtransport.ErrTransport}, "pod": {present: false}}}
	reconcileEffects(context.Background(), ledger, observer, &verificationflow.SkipPacer{})
	if len(ledger.resolved) != 0 || len(ledger.paced) != 2 || !strings.Contains(logs.String(), "effect=config outcome=unresolved") || !strings.Contains(logs.String(), "effect=pod outcome=unresolved") {
		t.Fatal("unresolved observations not paced", ledger.paced, logs.String())
	}
	logs.Reset()
	observer = &fakeObserver{}
	reconcileEffects(context.Background(), &fakeReconciler{pending: []store.ReviewReconciliation{item("config")}, listErr: errors.New("db"), resolved: map[string]string{}}, observer, &verificationflow.SkipPacer{})
	if len(observer.identities) != 0 || logs.Len() != 0 {
		t.Fatal("failed listing acted")
	}
}
