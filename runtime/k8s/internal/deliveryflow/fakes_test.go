package deliveryflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const (
	testRegistry = "registry.ai-sdlc-delivery.svc.cluster.local:5000"
	testRepo     = "example-org/super-heroes"
	testSHA      = "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567"
	oldImage     = testRegistry + "/rest-villains@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newDigest    = "f05cd7148a30fd9d39ee8d4f7e9dd2fd11ad9e953729238b73eaa44a498c34aa"
	newImage     = testRegistry + "/rest-villains@sha256:" + newDigest
	runUID       = "6f1c1b0e-1d2a-4b3c-8d4e-5f6a7b8c9d0e"
	deployUID    = "7a2b3c4d-5e6f-4a1b-9c2d-3e4f5a6b7c8d"
)

func testDelivery() project.Delivery {
	return project.Delivery{Namespace: "ai-sdlc-production", Registry: testRegistry,
		BaseImage: testRegistry + "/superheroes-jvm-base@sha256:" + strings.Repeat("e", 64), RolloutSeconds: 60, SmokeSeconds: 20,
		Modules: []project.DeliveryModule{
			{Name: "rest-villains", Paths: []string{"rest-villains/**"}, Deployment: "rest-villains", Container: "rest-villains", Port: 8084, Smoke: []string{"/q/health/ready", "/api/villains/random"}},
			{Name: "rest-heroes", Paths: []string{"rest-heroes/**"}, Deployment: "rest-heroes", Container: "rest-heroes", Port: 8083, Smoke: []string{"/q/health/ready", "/api/heroes/random"}},
		}}
}

// memoryJournal is an in-memory Journal with the store's claim and
// at-most-once effect semantics (the DB-backed tests in internal/execution
// exercise the real one).
type memoryJournal struct {
	mu       sync.Mutex
	merges   []string
	sources  map[string]store.MergedBuildSource
	paths    map[string][]string
	pathErr  map[string]error
	runs     []*store.DeliveryRun
	effects  map[string]map[string]*store.DeliveryOutcome // run -> kind -> outcome (nil while in intent)
	intents  map[string]map[string]store.DeliveryIntent
	order    []string // "kind" or "kind=outcome[:diagnostic]"
	lose     func(op string) bool
	enqueued [][]store.DeliveryPlan
	excluded [][]string
	renewErr func() error
	// transientReads fails that many source reads of enqueued merges.
	transientReads int
	// pending and pendingErr answer DeliveryRefreshPending.
	pending    bool
	pendingErr error
	// cleared are the runs an operator cleared (the quarantine clears of
	// 0064); quarantineErr fails DeliveryQuarantines.
	cleared       map[string]bool
	quarantineErr error
	// Approval holds (0065): when each run was held, which an operator
	// approved, and the clock that decides a hold's deadline.
	heldAt   map[string]time.Time
	approved map[string]bool
	now      func() time.Time
	// Failure drills (0066): the armed drills, in arming order, and an
	// error InjectDeliveryDrill returns.
	drills   []*memoryDrill
	drillErr error
}

// memoryDrill is one armed drill: its module, expiry and consuming run.
type memoryDrill struct {
	id, module string
	expires    time.Time
	run        string
}

// arm arms a drill of module that expires after ttl on the journal clock.
func (m *memoryJournal) arm(id, module string, ttl time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drills = append(m.drills, &memoryDrill{id: id, module: module, expires: m.now().Add(ttl)})
}

func (m *memoryJournal) InjectDeliveryDrill(ctx context.Context, run *store.DeliveryRun) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.find(run, "drill")
	if err != nil {
		return "", false, err
	}
	if m.drillErr != nil {
		return "", false, m.drillErr
	}
	effects := m.effects[run.ID]
	smoke, ok := effects[store.EffectSmoke]
	_, soaked := effects[store.EffectSoak]
	_, rolledBack := effects[store.EffectRollback]
	_, drilled := effects[store.EffectDrill]
	if r.Stage != store.StageProductionVerify || !ok || smoke == nil || smoke.Outcome != store.OutcomeSucceeded || soaked || rolledBack || drilled {
		return "", false, store.ErrDelivery
	}
	for _, d := range m.drills {
		if d.module != r.Module || d.run != "" || !m.now().Before(d.expires) {
			continue
		}
		d.run = run.ID
		effects[store.EffectDrill] = &store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: store.DrillSmokeFailed}
		m.order = append(m.order, store.EffectDrill+"=failed:"+store.DrillSmokeFailed)
		return d.id, true, nil
	}
	return "", false, nil
}

func newJournal() *memoryJournal {
	return &memoryJournal{sources: map[string]store.MergedBuildSource{}, paths: map[string][]string{}, pathErr: map[string]error{},
		effects: map[string]map[string]*store.DeliveryOutcome{}, intents: map[string]map[string]store.DeliveryIntent{}}
}

func (m *memoryJournal) addMerge(id string, paths []string, err error) {
	m.merges = append(m.merges, id)
	m.sources[id] = store.MergedBuildSource{Version: "ai-sdlc.merged-build-source/v1", MergeID: id, MergeRecordSHA256: strings.Repeat("b", 64),
		Repository: testRepo, IssueNumber: 51, SourceSHA: testSHA, MergedAt: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	m.paths[id], m.pathErr[id] = paths, err
}

func (m *memoryJournal) UndeliveredMerges(ctx context.Context, repository string, since time.Time, limit int, exclude ...string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.excluded = append(m.excluded, exclude)
	var out []string
	for _, id := range m.merges {
		if !slices.ContainsFunc(m.runs, func(r *store.DeliveryRun) bool { return r.MergeID == id }) && !slices.Contains(exclude, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

func (m *memoryJournal) ReadDeliverySource(ctx context.Context, mergeID string) (store.MergedBuildSource, []string, error) {
	if m.transientReads > 0 && slices.ContainsFunc(m.runs, func(r *store.DeliveryRun) bool { return r.MergeID == mergeID }) {
		m.transientReads--
		return store.MergedBuildSource{}, nil, store.ErrDelivery
	}
	return m.sources[mergeID], m.paths[mergeID], m.pathErr[mergeID]
}

func (m *memoryJournal) EnqueueDelivery(ctx context.Context, source store.MergedBuildSource, plans []store.DeliveryPlan) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enqueued = append(m.enqueued, plans)
	for _, plan := range plans {
		run := &store.DeliveryRun{ID: store.DeliveryRunID(source.MergeID, plan.Module), MergeID: source.MergeID, Module: plan.Module, Repository: source.Repository,
			IssueNumber: source.IssueNumber, SourceSHA: source.SourceSHA, MergeRecordSHA256: source.MergeRecordSHA256, MergedAt: source.MergedAt,
			State: store.DeliveryQueued, Stage: store.StageBuild, Reason: plan.Reason}
		if plan.Reason != "" {
			run.State = store.DeliveryStopped
		}
		m.runs = append(m.runs, run)
	}
	return nil
}

func (m *memoryJournal) ClaimDelivery(ctx context.Context, lease time.Duration) (store.DeliveryRun, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.runs {
		if r.State == store.DeliveryQueued && !m.blocked(r.Repository, r.Module) {
			r.State, r.Token = store.DeliveryClaimed, fmt.Sprintf("00000000-0000-4000-8000-%012d", len(m.order))
			// The claim supersedes older runs of the module held for approval.
			for _, h := range m.runs {
				if h.State == store.DeliveryAwaitingApproval && h.Repository == r.Repository && h.Module == r.Module && h.MergedAt.Before(r.MergedAt) {
					h.State, h.Reason = store.DeliveryStopped, "superseded"
				}
			}
			return *r, true, nil
		}
	}
	return store.DeliveryRun{}, false, nil
}

func (m *memoryJournal) find(run *store.DeliveryRun, op string) (*store.DeliveryRun, error) {
	if m.lose != nil && m.lose(op) {
		return nil, store.ErrDeliveryClaimLost
	}
	for _, r := range m.runs {
		if r.ID == run.ID && r.State == store.DeliveryClaimed && r.Token == run.Token {
			return r, nil
		}
	}
	return nil, store.ErrDeliveryClaimLost
}

func (m *memoryJournal) RenewDelivery(ctx context.Context, run *store.DeliveryRun, lease time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.renewErr != nil {
		if err := m.renewErr(); err != nil {
			return err
		}
	}
	_, err := m.find(run, "renew")
	return err
}

func (m *memoryJournal) AdvanceDelivery(ctx context.Context, run *store.DeliveryRun, stage string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.find(run, "advance")
	if err != nil {
		return err
	}
	r.Stage, run.Stage = stage, stage
	return nil
}

func (m *memoryJournal) BeginDeliveryEffect(ctx context.Context, run *store.DeliveryRun, kind string, intent store.DeliveryIntent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.find(run, "begin:"+kind); err != nil {
		return err
	}
	if m.effects[run.ID] == nil {
		m.effects[run.ID], m.intents[run.ID] = map[string]*store.DeliveryOutcome{}, map[string]store.DeliveryIntent{}
	}
	if _, ok := m.effects[run.ID][kind]; ok {
		return store.ErrDeliveryEffectRecorded
	}
	m.effects[run.ID][kind], m.intents[run.ID][kind] = nil, intent
	m.order = append(m.order, kind)
	return nil
}

func (m *memoryJournal) CompleteDeliveryEffect(ctx context.Context, run *store.DeliveryRun, kind string, o store.DeliveryOutcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.find(run, "complete:"+kind); err != nil {
		return err
	}
	current, ok := m.effects[run.ID][kind]
	if !ok || current != nil || (o.Outcome == store.OutcomeFailed) != (o.Diagnostic != "") {
		return store.ErrDelivery
	}
	m.effects[run.ID][kind] = &o
	entry := kind + "=" + o.Outcome
	if o.Diagnostic != "" {
		entry += ":" + o.Diagnostic
	}
	m.order = append(m.order, entry)
	return nil
}

func (m *memoryJournal) FinishDelivery(ctx context.Context, run *store.DeliveryRun, state, reason, cause string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.find(run, "finish")
	if err != nil {
		return err
	}
	if state == store.DeliverySucceeded && r.Stage != store.StageProductionVerify {
		return store.ErrDelivery
	}
	r.State, r.Reason, r.Cause = state, reason, cause
	run.State, run.Reason, run.Cause = state, reason, cause
	return nil
}

func (m *memoryJournal) RecoverDeliveries(ctx context.Context) (int, error) { return 0, nil }

func (m *memoryJournal) DeliveryRefreshPending(ctx context.Context, run *store.DeliveryRun) (bool, error) {
	if m.pendingErr != nil {
		return false, m.pendingErr
	}
	return m.pending, nil
}

// blocked is the memory form of the journal's blocking quarantine: a
// quarantined run of the module that no clear covers and no later run of
// the module succeeded after (the runs are in finish order here).
func (m *memoryJournal) blocked(repository, module string) bool {
	return len(m.blocking(repository, module)) > 0
}

func (m *memoryJournal) blocking(repository, module string) []*store.DeliveryRun {
	var out []*store.DeliveryRun
	for i, r := range m.runs {
		if r.Repository != repository || r.Module != module || r.State != store.DeliveryQuarantined {
			continue
		}
		covered := false
		for _, later := range m.runs[i:] {
			if later.Repository == repository && later.Module == module && (m.cleared[later.ID] || (later.State == store.DeliverySucceeded && later != r)) {
				covered = true
			}
		}
		if !covered {
			out = append([]*store.DeliveryRun{r}, out...)
		}
	}
	return out
}

func (m *memoryJournal) DeliveryQuarantines(ctx context.Context, repository string) ([]store.DeliveryQuarantine, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.quarantineErr != nil {
		return nil, m.quarantineErr
	}
	modules := map[string]bool{}
	var names []string
	for _, r := range m.runs {
		if r.Repository == repository && !modules[r.Module] {
			modules[r.Module] = true
			names = append(names, r.Module)
		}
	}
	slices.Sort(names)
	var out []store.DeliveryQuarantine
	for _, module := range names {
		held := 0
		for _, r := range m.runs {
			if r.Repository == repository && r.Module == module && r.State == store.DeliveryQueued {
				held++
			}
		}
		// The newest blocking quarantine of the module only.
		for _, r := range m.blocking(repository, module)[:min(1, len(m.blocking(repository, module)))] {
			out = append(out, store.DeliveryQuarantine{RunID: r.ID, MergeID: r.MergeID, Module: r.Module, IssueNumber: r.IssueNumber, SourceSHA: r.SourceSHA,
				Reason: r.Reason, Cause: r.Cause, Held: held})
		}
	}
	return out, nil
}

func (m *memoryJournal) HoldDelivery(ctx context.Context, run *store.DeliveryRun) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.find(run, "hold")
	if err != nil {
		return err
	}
	if _, ok := m.effects[run.ID][store.EffectApproval]; !ok || r.Stage != store.StageDeploy {
		return store.ErrDelivery
	}
	if m.heldAt == nil {
		m.heldAt = map[string]time.Time{}
	}
	m.heldAt[run.ID] = m.now()
	r.State, r.Token = store.DeliveryAwaitingApproval, ""
	run.State, run.Token = r.State, ""
	m.order = append(m.order, "hold")
	return nil
}

func (m *memoryJournal) ResumeDelivery(ctx context.Context, lease, timeout time.Duration) (store.DeliveryRun, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.runs {
		if r.State != store.DeliveryAwaitingApproval || m.blocked(r.Repository, r.Module) {
			continue
		}
		approval := store.ApprovalExpired
		switch {
		case m.approved[r.ID]:
			approval = store.ApprovalApproved
		case m.now().Sub(m.heldAt[r.ID]) < timeout:
			continue
		}
		r.State, r.Token = store.DeliveryClaimed, fmt.Sprintf("00000000-0000-4000-8000-%012d", len(m.order))
		resumed := *r
		resumed.Approval, resumed.Image = approval, m.intents[r.ID][store.EffectApproval].Image
		return resumed, true, nil
	}
	return store.DeliveryRun{}, false, nil
}

func (m *memoryJournal) DeliveryApprovals(ctx context.Context, repository string) ([]store.DeliveryApprovalHold, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.DeliveryApprovalHold
	for _, r := range m.runs {
		if r.Repository != repository || r.State != store.DeliveryAwaitingApproval {
			continue
		}
		h := store.DeliveryApprovalHold{RunID: r.ID, MergeID: r.MergeID, Module: r.Module, IssueNumber: r.IssueNumber, SourceSHA: r.SourceSHA,
			Image: m.intents[r.ID][store.EffectApproval].Image, Since: m.heldAt[r.ID]}
		if m.approved[r.ID] {
			at := m.heldAt[r.ID]
			h.ApprovedAt = &at
		}
		out = append(out, h)
	}
	return out, nil
}

// approve records an operator's approval of a held run, idempotently; it
// reports whether the run was held.
func (m *memoryJournal) approve(runID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.approved == nil {
		m.approved = map[string]bool{}
	}
	for _, r := range m.runs {
		if r.ID == runID && (r.State == store.DeliveryAwaitingApproval || m.approved[runID]) {
			m.approved[runID] = true
			return true
		}
	}
	return false
}

// clear records an operator's clear of a quarantined run, idempotently.
func (m *memoryJournal) clear(runID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cleared == nil {
		m.cleared = map[string]bool{}
	}
	m.cleared[runID] = true
}

func (m *memoryJournal) run(module string) *store.DeliveryRun {
	for _, r := range m.runs {
		if r.Module == module {
			return r
		}
	}
	return nil
}

// fakePipelines records created runs and serves a scripted outcome.
type fakePipelines struct {
	created   []map[string]any
	createErr error
	getErr    error
	// status is the finished run's object (nil keeps it running).
	status func(name string) map[string]any
}

func (p *fakePipelines) Create(ctx context.Context, object map[string]any) (string, string, error) {
	if p.createErr != nil {
		return "", "", p.createErr
	}
	p.created = append(p.created, object)
	return object["metadata"].(map[string]any)["name"].(string), runUID, nil
}

func (p *fakePipelines) Get(ctx context.Context, name string) (map[string]any, error) {
	if p.getErr != nil {
		return nil, p.getErr
	}
	if p.status == nil {
		return map[string]any{"metadata": map[string]any{"name": name, "uid": runUID}}, nil
	}
	return p.status(name), nil
}

func finishedRun(name, succeeded, commit, image string, exitCode int) map[string]any {
	summary, _ := json.Marshal(map[string]any{"module": "rest-villains", "mavenExitCode": exitCode, "reports": 0, "tests": 0, "failures": 0, "errors": 0,
		"skipped": 0, "failingTests": []string{}, "compilerErrors": []string{}, "missingDependencies": false, "truncated": false})
	results := []any{map[string]any{"name": "commit", "value": commit}, map[string]any{"name": "summary", "value": string(summary)}}
	if image != "" {
		// The image pipeline's SBOM results (oci-image-append attach and sbom
		// steps): the controller does not read them yet and must accept them.
		results = append(results, map[string]any{"name": "image", "value": image},
			map[string]any{"name": "sbom", "value": strings.SplitN(image, "@", 2)[0] + "@sha256:" + strings.Repeat("e", 64)},
			map[string]any{"name": "sbom-sha256", "value": "sha256:" + strings.Repeat("9", 64)},
			map[string]any{"name": "sbom-components", "value": "381"})
	}
	return map[string]any{"metadata": map[string]any{"name": name, "uid": runUID},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Succeeded", "status": succeeded}}, "results": results}}
}

type fakeRegistry struct {
	facts    ImageFacts
	err      error
	failures int
	calls    []string
}

func (r *fakeRegistry) Inspect(ctx context.Context, image, tag string) (ImageFacts, error) {
	r.calls = append(r.calls, image+"|"+tag)
	if r.failures > 0 {
		r.failures--
		return ImageFacts{}, ErrRegistry
	}
	return r.facts, r.err
}

// fakeCluster is one Deployment whose rollout follows the patched image
// after a scripted number of observations.
type fakeCluster struct {
	deployment Deployment
	// running is the image digest the ready pods run.
	running string
	patches [][]byte
	// patchErr returns the error of the n-th patch (0-based), if any.
	patchErr func(n int) error
	// apply decides whether a patch takes effect (default: yes).
	apply func(n int) bool
	// rollout decides, per observation of the patched image, whether pods
	// run it yet; failed makes the Deployment report a progress deadline.
	rollout func(image string) (ready bool, failed bool)
	getErr  error
	// onList runs on every pod list (a concurrent writer, for example).
	onList   func()
	listErr  error
	extraPod *Pod
	// pods, when set, replaces the scripted pod list (the soak tests
	// change restart counts and readiness over time).
	pods func() []Pod
	// answer rewrites the object a successful patch answers with.
	answer func(Deployment) Deployment
}

func newCluster() *fakeCluster {
	return &fakeCluster{deployment: Deployment{UID: deployUID, Generation: 3, ObservedGeneration: 3, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1,
		AvailableReplicas: 1, Selector: map[string]string{"app.kubernetes.io/name": "rest-villains"},
		Containers: []Container{{Name: "sidecar", Image: "busybox"}, {Name: "rest-villains", Image: oldImage}}}, running: digestOf(oldImage)}
}

func (c *fakeCluster) GetDeployment(ctx context.Context, namespace, name string) (Deployment, error) {
	if c.getErr != nil {
		return Deployment{}, c.getErr
	}
	d := c.deployment
	d.Containers = slices.Clone(d.Containers)
	return d, nil
}

func (c *fakeCluster) PatchDeployment(ctx context.Context, namespace, name string, patch []byte) (Deployment, error) {
	n := len(c.patches)
	c.patches = append(c.patches, patch)
	// A scripted fault (and its side effects, such as a concurrent writer)
	// happens before the API server evaluates the test operations.
	var injected error
	if c.patchErr != nil {
		injected = c.patchErr(n)
	}
	if errors.Is(injected, ErrPrecondition) {
		return Deployment{}, injected
	}
	var tests []map[string]any
	_ = json.Unmarshal(patch, &tests)
	for _, op := range tests {
		if op["op"] != "test" {
			continue
		}
		path := op["path"].(string)
		var actual any
		switch {
		case path == "/metadata/uid":
			actual = c.deployment.UID
		case path == "/metadata/generation":
			actual = float64(c.deployment.Generation)
		case strings.HasSuffix(path, "/name"):
			actual = c.deployment.Containers[containerIndex(path)].Name
		case strings.HasSuffix(path, "/image"):
			actual = c.deployment.Containers[containerIndex(path)].Image
		}
		if actual != op["value"] {
			return Deployment{}, ErrPrecondition
		}
	}
	if c.apply != nil && !c.apply(n) {
		return Deployment{}, injected
	}
	c.applyPatch(patch)
	if injected != nil {
		return Deployment{}, injected
	}
	d, _ := c.GetDeployment(ctx, namespace, name)
	if c.answer != nil {
		d = c.answer(d)
	}
	return d, nil
}

func (c *fakeCluster) applyPatch(patch []byte) {
	var ops []map[string]any
	_ = json.Unmarshal(patch, &ops)
	for _, op := range ops {
		if op["op"] == "replace" {
			c.deployment.Containers[containerIndex(op["path"].(string))].Image = op["value"].(string)
			c.deployment.Generation++
		}
	}
}

func (c *fakeCluster) ListPods(ctx context.Context, namespace string, selector map[string]string) ([]Pod, error) {
	if c.onList != nil {
		c.onList()
	}
	if c.listErr != nil {
		return nil, c.listErr
	}
	if c.pods != nil {
		return c.pods(), nil
	}
	if c.extraPod != nil {
		return append(c.basePods(), *c.extraPod), nil
	}
	return c.basePods(), nil
}

func (c *fakeCluster) basePods() []Pod {
	return []Pod{{Name: "rest-villains-1", Ready: true, Containers: []PodContainer{{Name: "rest-villains", ImageID: "docker.io/x@sha256:" + c.running, Ready: true}}},
		{Name: "rest-villains-0", Ready: false, Terminating: true, Containers: []PodContainer{{Name: "rest-villains", ImageID: "sha256:" + strings.Repeat("9", 64)}}}}
}

// observe advances the fake rollout: called from the clock on every sleep.
func (c *fakeCluster) observe() {
	image := c.deployment.Containers[1].Image
	ready, failed := true, false
	if c.rollout != nil {
		ready, failed = c.rollout(image)
	}
	c.deployment.ProgressDeadlineExceeded = failed
	if ready && !failed {
		c.deployment.ObservedGeneration = c.deployment.Generation
		c.running = digestOf(image)
	} else {
		c.deployment.ObservedGeneration = c.deployment.Generation
		c.deployment.UpdatedReplicas = 0
		return
	}
	c.deployment.UpdatedReplicas = c.deployment.Replicas
}

type fakeProber struct {
	status func(url string, image string) int
	urls   []string
	image  func() string
}

func (p *fakeProber) Get(ctx context.Context, url string) (int, error) {
	p.urls = append(p.urls, url)
	if p.status == nil {
		return 200, nil
	}
	return p.status(url, p.image()), nil
}

var errAmbiguous = errors.New("connection reset")

// containerIndex parses /spec/template/spec/containers/<index>/<field>.
func containerIndex(path string) int {
	rest := strings.TrimPrefix(path, "/spec/template/spec/containers/")
	n, _ := strconv.Atoi(rest[:strings.Index(rest, "/")])
	return n
}
