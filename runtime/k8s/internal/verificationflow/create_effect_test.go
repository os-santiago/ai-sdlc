package verificationflow

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// quotaRefusal is the beta's refused verification ConfigMap (issue #1186).
const quotaRefusal = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"configmaps \"verify-x-inputs\" is forbidden: exceeded quota: verifier-bounds, requested: configmaps=1, used: configmaps=4, limited: configmaps=4","reason":"Forbidden","code":403}`

// refusedCreateError is the error a real repository-tests ConfigMap create
// returns when the API server answers the POST with status and body.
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

// fakeLedger records the ledger calls a create makes.
type fakeLedger struct {
	beginErr, cancelErr, ackErr error
	begun, cancelled, acked     []store.VerificationEffect
	ackedUIDs                   []string
}

func (l *fakeLedger) BeginVerificationEffect(_ context.Context, c store.VerificationClaim, kind string) (store.VerificationEffect, error) {
	e := store.VerificationEffect{Claim: c, Kind: kind, Token: store.NewID(), Name: "verify-" + strings.Repeat("9", 32) + "-inputs"}
	l.begun = append(l.begun, e)
	return e, l.beginErr
}
func (l *fakeLedger) CancelUnsentVerificationEffect(_ context.Context, e store.VerificationEffect) error {
	l.cancelled = append(l.cancelled, e)
	return l.cancelErr
}
func (l *fakeLedger) AcknowledgeVerificationEffect(_ context.Context, e store.VerificationEffect, uid string) error {
	l.acked = append(l.acked, e)
	l.ackedUIDs = append(l.ackedUIDs, uid)
	return l.ackErr
}

func liveClaim() store.VerificationClaim {
	return store.VerificationClaim{ID: "verification-" + strings.Repeat("9", 64), Token: store.NewID(), Until: time.Now().Add(time.Minute).Truncate(time.Millisecond)}
}

func pass() error { return nil }

const fixtureUID = "55555555-5555-4555-8555-555555555555"

// The controller wiring of issue #1186, without a cluster: a definitive
// refusal of a real create is recorded as not sent through the ledger, and
// the stop names its reason.
func TestARefusedCreateIsRecordedAsNotSentAndNamesItsReason(t *testing.T) {
	refusal := refusedCreateError(t, 403, quotaRefusal)
	if reason, ok := podtransport.CreateRefusal(refusal); !ok || reason != "quota" {
		t.Fatal("fixture is not a quota refusal", refusal)
	}
	ledger := &fakeLedger{}
	recorded := ""
	err := createEffect(context.Background(), ledger, liveClaim(), "config", pass, func(context.Context) (string, error) { return "", refusal }, func(uid string) { recorded = uid })
	if got := createStage("config", err); got != "config-refused-quota" {
		t.Fatal(got)
	}
	if len(ledger.cancelled) != 1 || ledger.cancelled[0] != ledger.begun[0] || len(ledger.acked) != 0 || recorded != "" {
		t.Fatal("refusal not recorded as not sent", ledger.cancelled, ledger.acked)
	}
	if DiagnosticStage(ControllerError{createStage("config", err)}) != "config-refused-quota" {
		t.Fatal("diagnostic")
	}
	// A refusal whose no-send record fails stays a plain create stop: the
	// effect is left for the settled reconciliation.
	ledger = &fakeLedger{cancelErr: errors.New("ledger down")}
	err = createEffect(context.Background(), ledger, liveClaim(), "config", pass, func(context.Context) (string, error) { return "", refusal }, func(string) {})
	if got := createStage("config", err); got != "config-create" || len(ledger.cancelled) != 1 {
		t.Fatal(got)
	}
}

func TestAnAmbiguousCreateFailureIsNeverRecordedAsNotSent(t *testing.T) {
	for _, status := range []int{409, 500, 504} {
		ambiguous := refusedCreateError(t, status, `{"kind":"Status"}`)
		ledger := &fakeLedger{}
		err := createEffect(context.Background(), ledger, liveClaim(), "config", pass, func(context.Context) (string, error) { return "", ambiguous }, func(string) {})
		if got := createStage("config", err); got != "config-create" || len(ledger.cancelled) != 0 || len(ledger.acked) != 0 {
			t.Fatal(status, got, ledger.cancelled)
		}
	}
	// A create that named its object, though a later check failed, is
	// acknowledged so cleanup deletes exactly that UID, even if the failure
	// also classifies as a refusal.
	refusal := refusedCreateError(t, 403, quotaRefusal)
	for _, failure := range []error{errors.New("later check"), refusal} {
		ledger := &fakeLedger{}
		recorded := ""
		err := createEffect(context.Background(), ledger, liveClaim(), "candidate", pass, func(context.Context) (string, error) { return fixtureUID, failure }, func(uid string) { recorded = uid })
		if got := createStage("candidate", err); got != "candidate-create" || len(ledger.cancelled) != 0 || len(ledger.ackedUIDs) != 1 || ledger.ackedUIDs[0] != fixtureUID || recorded != fixtureUID {
			t.Fatal(got, ledger.cancelled, ledger.ackedUIDs, recorded)
		}
	}
}

// Issue #1188: every create is bounded by the claim's Until, even when the
// caller's context (the repository-tests path, bounded only by the command's
// expiry) outlives it; a renewed claim bounds the create by its new Until.
func TestACreateIsBoundedByTheClaim(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	claim := liveClaim()
	ledger := &fakeLedger{}
	var deadline time.Time
	var bounded bool
	err := createEffect(parent, ledger, claim, "config", pass, func(ctx context.Context) (string, error) {
		deadline, bounded = ctx.Deadline()
		return fixtureUID, nil
	}, func(string) {})
	if err != nil || !bounded || !deadline.Equal(claim.Until) || len(ledger.ackedUIDs) != 1 {
		t.Fatal("create not bounded by the claim", deadline, claim.Until, err)
	}
	// A process frozen past its claim cannot send: the create's context is
	// already done when apply starts.
	ended := claim
	ended.Until = time.Now().Add(-time.Second)
	sent := false
	_ = createEffect(parent, &fakeLedger{}, ended, "config", pass, func(ctx context.Context) (string, error) {
		if ctx.Err() == nil {
			sent = true
		}
		return "", ctx.Err()
	}, func(string) {})
	if sent {
		t.Fatal("create sent after the claim ended")
	}
	// A shorter caller bound still wins.
	short, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	limit, _ := short.Deadline()
	_ = createEffect(short, &fakeLedger{}, claim, "config", pass, func(ctx context.Context) (string, error) {
		deadline, _ = ctx.Deadline()
		return fixtureUID, nil
	}, func(string) {})
	if !deadline.Equal(limit) {
		t.Fatal("caller bound lost", deadline, limit)
	}
}

func TestACreateFencedAfterIntentIsCancelledUnsent(t *testing.T) {
	calls := 0
	fence := func() error {
		calls++
		if calls == 2 {
			return errors.New("revoked")
		}
		return nil
	}
	ledger := &fakeLedger{}
	applied := false
	err := createEffect(context.Background(), ledger, liveClaim(), "config", fence, func(context.Context) (string, error) { applied = true; return fixtureUID, nil }, func(string) {})
	if createStage("config", err) != "config-fence" || applied || len(ledger.cancelled) != 1 {
		t.Fatal("fenced create", err, applied, ledger.cancelled)
	}
	if err = createEffect(context.Background(), &fakeLedger{beginErr: errors.New("x")}, liveClaim(), "config", pass, func(context.Context) (string, error) { applied = true; return "", nil }, func(string) {}); createStage("config", err) != "config-ledger" || applied {
		t.Fatal("ledger failure", err)
	}
	if err = createEffect(context.Background(), &fakeLedger{ackErr: errors.New("x")}, liveClaim(), "config", pass, func(context.Context) (string, error) { return fixtureUID, nil }, func(string) {}); createStage("config", err) != "config-acknowledge" {
		t.Fatal("acknowledge failure", err)
	}
}

// fakeReconciler serves a fixed listing and records resolutions and pacing.
type fakeReconciler struct {
	pending    []store.VerificationEffect
	skipped    []string
	listErr    error
	resolveErr map[string]error // by kind
	resolved   map[string]string
	paced      []store.VerificationClaim
}

func (f *fakeReconciler) VerificationReconciliations(_ context.Context, limit int) ([]store.VerificationEffect, []string, error) {
	if limit != reconcileEffectsLimit {
		return nil, nil, errors.New("limit")
	}
	return f.pending, f.skipped, f.listErr
}
func (f *fakeReconciler) ResolveVerificationEffect(_ context.Context, e store.VerificationEffect, uid string) error {
	if err := f.resolveErr[e.Kind]; err != nil {
		return err
	}
	f.resolved[e.Kind] = uid
	return nil
}
func (f *fakeReconciler) PaceVerificationReconciliation(_ context.Context, c store.VerificationClaim) error {
	f.paced = append(f.paced, c)
	return nil
}

// fakeObserver answers each kind as configured.
type fakeObserver struct {
	answers  map[string]observation
	commands []string
}
type observation struct {
	uid     string
	present bool
	err     error
}

func (o *fakeObserver) ObserveVerification(_ context.Context, command, kind, _ string) (string, bool, error) {
	o.commands = append(o.commands, command)
	a := o.answers[kind]
	return a.uid, a.present, a.err
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	flags, output := log.Flags(), log.Writer()
	log.SetFlags(0)
	log.SetOutput(&buffer)
	t.Cleanup(func() { log.SetFlags(flags); log.SetOutput(output) })
	return &buffer
}

func TestReconcileEffectsResolvesFromObservationAndPacesTheRest(t *testing.T) {
	logs := captureLog(t)
	claim := liveClaim()
	effect := func(kind string) store.VerificationEffect {
		return store.VerificationEffect{Claim: claim, Kind: kind, Token: store.NewID(), Name: "verify-" + strings.Repeat("9", 32) + "-" + kind}
	}
	ledger := &fakeReconciler{pending: []store.VerificationEffect{effect("config"), effect("baseline"), effect("candidate"), effect("reference")}, skipped: []string{claim.ID, claim.ID},
		resolveErr: map[string]error{"reference": errors.New("raced")}, resolved: map[string]string{}}
	observer := &fakeObserver{answers: map[string]observation{
		"config":    {present: false},
		"baseline":  {uid: fixtureUID, present: true},
		"candidate": {err: podtransport.ErrTransport},
		"reference": {present: false},
	}}
	pacer := &SkipPacer{}
	reconcileEffects(context.Background(), ledger, observer, pacer)
	if uid, ok := ledger.resolved["config"]; !ok || uid != "" {
		t.Fatal("absence not resolved", ledger.resolved)
	}
	if ledger.resolved["baseline"] != fixtureUID {
		t.Fatal("observed object not adopted", ledger.resolved)
	}
	if _, ok := ledger.resolved["candidate"]; ok || len(ledger.paced) != 2 {
		t.Fatal("unresolved observations not paced", ledger.paced)
	}
	for _, command := range observer.commands {
		if command != claim.ID {
			t.Fatal("observation not bound to the request", command)
		}
	}
	want := "verification cleanup reconciliation: skipped=2 malformed request=" + claim.ID + "\n" +
		"verification cleanup reconciliation: effect=config outcome=absent\n" +
		"verification cleanup reconciliation: effect=baseline outcome=observed\n" +
		"verification cleanup reconciliation: effect=candidate outcome=unresolved\n" +
		"verification cleanup reconciliation: effect=reference outcome=unresolved\n"
	if logs.String() != want {
		t.Fatalf("log:\n%s", logs.String())
	}
	// The same request's malformed rows are not logged again within the
	// window; another request's are.
	logs.Reset()
	other := "verification-" + strings.Repeat("8", 64)
	reconcileEffects(context.Background(), &fakeReconciler{skipped: []string{claim.ID, other}, resolved: map[string]string{}}, &fakeObserver{}, pacer)
	if logs.String() != "verification cleanup reconciliation: skipped=1 malformed request="+other+"\n" {
		t.Fatalf("malformed log not paced:\n%s", logs.String())
	}
	// A failed listing observes nothing.
	logs.Reset()
	failed := &fakeReconciler{pending: []store.VerificationEffect{effect("config")}, listErr: errors.New("db"), resolved: map[string]string{}}
	observer = &fakeObserver{}
	reconcileEffects(context.Background(), failed, observer, pacer)
	if len(observer.commands) != 0 || len(failed.resolved) != 0 || len(failed.paced) != 0 || logs.Len() != 0 {
		t.Fatal("failed listing acted", logs.String())
	}
}

func TestTheMalformedRowLogIsPacedPerRequest(t *testing.T) {
	var p SkipPacer
	now := time.Now()
	a, b := "verification-"+strings.Repeat("a", 64), "review-"+strings.Repeat("b", 64)
	if !p.Due(a, now) || p.Due(a, now.Add(SkipLogWindow-time.Second)) || !p.Due(b, now.Add(time.Second)) {
		t.Fatal("pacing within the window")
	}
	if !p.Due(a, now.Add(SkipLogWindow)) {
		t.Fatal("not logged again after the window")
	}
	lines := (&SkipPacer{}).LogSkipped("review", []string{"", b, ""}, now)
	if len(lines) != 2 || lines[0] != "review cleanup reconciliation: skipped=2 malformed request=unknown" || lines[1] != "review cleanup reconciliation: skipped=1 malformed request="+b {
		t.Fatal(lines)
	}
	// Memory is bounded: past the limit unknown requests are still logged.
	var full SkipPacer
	for i := 0; i < skipPacerLimit+10; i++ {
		if !full.Due(strconv.Itoa(i), now) {
			t.Fatal("first sighting not logged", i)
		}
	}
	if len(full.last) != skipPacerLimit {
		t.Fatal("unbounded memory", len(full.last))
	}
}
