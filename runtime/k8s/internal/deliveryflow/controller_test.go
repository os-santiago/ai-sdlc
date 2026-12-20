package deliveryflow

import (
	"context"

	"encoding/json"
	"errors"
	"fmt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type harness struct {
	journal   *memoryJournal
	pipelines *fakePipelines
	registry  *fakeRegistry
	cluster   *fakeCluster
	prober    *fakeProber
	installed Installed
	clock     time.Time
	c         *Controller
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{journal: newJournal(), pipelines: &fakePipelines{}, registry: &fakeRegistry{facts: ImageFacts{TagDigest: "sha256:" + newDigest, Revision: testSHA}},
		cluster: newCluster(), prober: &fakeProber{}, clock: time.Date(2026, 12, 2, 12, 5, 0, 0, time.UTC)}
	h.installed = Installed{Repository: testRepo, Environment: "ai-sdlc-production", Delivery: testDelivery()}
	h.prober.image = func() string { return h.cluster.running }
	h.pipelines.status = func(name string) map[string]any { return finishedRun(name, "True", testSHA, newImage, 0) }
	h.journal.now = func() time.Time { return h.clock }
	h.c = &Controller{Journal: h.journal, Load: func() (Installed, error) { return h.installed, nil }, Pipelines: h.pipelines, Registry: h.registry,
		Cluster: h.cluster, Prober: h.prober, Settings: Settings{Registry: testRegistry, RegistryAddress: "10.96.200.50:5000", RuntimeClass: "ai-sdlc-offline", Poll: 5 * time.Second},
		Now: func() time.Time { return h.clock },
		Sleep: func(ctx context.Context, d time.Duration) error {
			h.clock = h.clock.Add(d)
			h.cluster.observe()
			return nil
		}}
	return h
}

// deliverVillains records one merge that changed only rest-villains and
// delivers it.
func (h *harness) deliverVillains(t *testing.T) (string, *store.DeliveryRun) {
	t.Helper()
	h.journal.addMerge("merge-"+strings.Repeat("a", 64), []string{"rest-villains/src/main/java/Villain.java"}, nil)
	state, err := h.c.PollOnce(context.Background())
	if err != nil && !errors.Is(err, ErrDeliveryFlow) {
		t.Fatal(err)
	}
	return state, h.journal.run("rest-villains")
}

func (h *harness) order() string { return strings.Join(h.journal.order, ",") }

func TestDeliveryBuildsReleasesDeploysAndVerifies(t *testing.T) {
	h := newHarness(t)
	state, run := h.deliverVillains(t)
	if state != "delivery-succeeded" || run.State != store.DeliverySucceeded || run.Stage != store.StageProductionVerify {
		t.Fatal(state, run)
	}
	if h.journal.run("rest-heroes") != nil {
		t.Fatal("an unchanged module was delivered")
	}
	if got := h.order(); got != "pipeline-run,pipeline-run=succeeded,release,release=succeeded,patch,patch=succeeded,rollout,rollout=succeeded,smoke,smoke=succeeded" {
		t.Fatal("effects", got)
	}
	// The PipelineRun is the reviewed image pipeline at the merged revision.
	if len(h.pipelines.created) != 1 {
		t.Fatal("pipeline runs", h.pipelines.created)
	}
	created := h.pipelines.created[0]
	spec := created["spec"].(map[string]any)
	params := map[string]string{}
	for _, p := range spec["params"].([]any) {
		params[p.(map[string]any)["name"].(string)] = p.(map[string]any)["value"].(string)
	}
	if spec["pipelineRef"].(map[string]any)["name"] != "ai-sdlc-maven-image" || params["repository"] != testRepo || params["revision"] != testSHA ||
		params["module"] != "rest-villains" || params["path"] != "rest-villains" || params["base-image"] != testDelivery().BaseImage || params["registry-address"] != "10.96.200.50:5000" ||
		created["metadata"].(map[string]any)["name"] != PipelineRunName(run.ID) || created["metadata"].(map[string]any)["namespace"] != "ai-sdlc-ci" {
		t.Fatal("pipeline run", created)
	}
	template := spec["taskRunTemplate"].(map[string]any)
	sandboxed := spec["taskRunSpecs"].([]any)[0].(map[string]any)
	cache := spec["workspaces"].([]any)[1].(map[string]any)["persistentVolumeClaim"].(map[string]any)
	if template["serviceAccountName"] != "ai-sdlc-ci-runner" || template["podTemplate"].(map[string]any)["automountServiceAccountToken"] != false ||
		sandboxed["pipelineTaskName"] != "build-test" || sandboxed["podTemplate"].(map[string]any)["runtimeClassName"] != "ai-sdlc-offline" ||
		sandboxed["podTemplate"].(map[string]any)["priorityClassName"] != "ai-sdlc-ci-candidate" || cache["readOnly"] != true ||
		sandboxed["podTemplate"].(map[string]any)["dnsPolicy"] != "None" ||
		fmt.Sprint(sandboxed["podTemplate"].(map[string]any)["dnsConfig"]) != "map[nameservers:[127.0.0.1]]" {
		t.Fatal("pipeline run pods", spec)
	}
	// The registry is asked for the module's revision tag and the image.
	if !slices.Equal(h.registry.calls, []string{newImage + "|" + testSHA}) {
		t.Fatal("registry", h.registry.calls)
	}
	// One conditional patch of the named container only.
	if len(h.cluster.patches) != 1 {
		t.Fatal("patches", len(h.cluster.patches))
	}
	var ops []map[string]any
	if err := json.Unmarshal(h.cluster.patches[0], &ops); err != nil {
		t.Fatal(err)
	}
	want := `[{"op":"test","path":"/metadata/uid","value":"` + deployUID + `"},{"op":"test","path":"/metadata/generation","value":3},{"op":"test","path":"/spec/template/spec/containers/1/name","value":"rest-villains"},` +
		`{"op":"test","path":"/spec/template/spec/containers/1/image","value":"` + oldImage + `"},{"op":"replace","path":"/spec/template/spec/containers/1/image","value":"` + newImage + `"}]`
	if string(h.cluster.patches[0]) != want {
		t.Fatal("patch", string(h.cluster.patches[0]))
	}
	// Smoke checks go through the Service DNS name on the module port.
	if !slices.Contains(h.prober.urls, "http://rest-villains.ai-sdlc-production.svc.cluster.local:8084/q/health/ready") ||
		!slices.Contains(h.prober.urls, "http://rest-villains.ai-sdlc-production.svc.cluster.local:8084/api/villains/random") {
		t.Fatal("smoke", h.prober.urls)
	}
	// The unsigned release record binds the merge, the run and the image.
	record := h.journal.effects[run.ID][store.EffectRelease].Record
	var release Release
	if err := json.Unmarshal(record, &release); err != nil || release.Version != ReleaseVersion || release.Signed || release.Image != newImage ||
		release.SourceSHA != testSHA || release.RevisionLabel != testSHA || release.MergeRecordSHA256 != strings.Repeat("b", 64) || release.PipelineRun != PipelineRunName(run.ID) {
		t.Fatal("release record", string(record), err)
	}
	// Idle afterwards: the merge has its run.
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-idle" {
		t.Fatal(state, err)
	}
}

// A change to both modules delivers both; a change only to a shared file
// delivers every module; a change to one delivers only it.
func TestModuleSelectionFollowsChangedPaths(t *testing.T) {
	d := testDelivery()
	for _, c := range []struct {
		paths []string
		want  []string
	}{
		{[]string{"rest-heroes/pom.xml"}, []string{"rest-heroes"}},
		{[]string{"rest-heroes/pom.xml", "rest-villains/pom.xml"}, []string{"rest-villains", "rest-heroes"}},
		{[]string{"pom.xml"}, []string{"rest-villains", "rest-heroes"}},
	} {
		var got []string
		for _, plan := range Plan(d, c.paths, "", false) {
			if plan.Reason != "" {
				t.Fatal("selected module stopped", plan)
			}
			got = append(got, plan.Module)
		}
		if !slices.Equal(got, c.want) {
			t.Fatal(c.paths, got)
		}
	}
}

// A run whose module list does not fit the run-start attribute (64
// characters, sorted names joined by ":") is a recorded stop.
func TestModulePlanTooLongStops(t *testing.T) {
	d := testDelivery()
	long := strings.Repeat("m", 30)
	d.Modules = append(d.Modules, project.DeliveryModule{Name: long + "1", Paths: []string{"x/**"}}, project.DeliveryModule{Name: long + "2", Paths: []string{"y/**"}})
	plans := Plan(d, []string{"pom.xml"}, "", false)
	if len(plans) != 4 {
		t.Fatal(plans)
	}
	for _, plan := range plans {
		if plan.Reason != "module-plan-too-long" {
			t.Fatal(plan)
		}
	}
	// One module of them still fits.
	if plans := Plan(d, []string{"x/a"}, "", false); len(plans) != 1 || plans[0].Reason != "" {
		t.Fatal(plans)
	}
	if !ModulePlanFits([]project.DeliveryModule{{Name: strings.Repeat("a", 32)}, {Name: strings.Repeat("b", 31)}}) ||
		ModulePlanFits([]project.DeliveryModule{{Name: strings.Repeat("a", 32)}, {Name: strings.Repeat("b", 32)}}) {
		t.Fatal("64-character bound")
	}
}

// A merge without verified changed paths (unreadable lineage, or an empty
// list) is a recorded stop of every module, never "deliver everything".
func TestMissingChangedPathsStopInsteadOfDeliveringEverything(t *testing.T) {
	for name, merge := range map[string]func(*memoryJournal){
		"unverified": func(j *memoryJournal) {
			j.addMerge("merge-"+strings.Repeat("c", 64), nil, store.ErrDeliveryChangedPaths)
		},
		"empty": func(j *memoryJournal) { j.addMerge("merge-"+strings.Repeat("c", 64), []string{}, nil) },
		"nil":   func(j *memoryJournal) { j.addMerge("merge-"+strings.Repeat("c", 64), nil, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			merge(h.journal)
			if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-idle" {
				t.Fatal(state, err)
			}
			if len(h.journal.runs) != 2 {
				t.Fatal("every declared module must be recorded", h.journal.runs)
			}
			for _, r := range h.journal.runs {
				if r.State != store.DeliveryStopped || r.Reason != "no-changed-paths" {
					t.Fatal("not a recorded stop", r)
				}
			}
			if len(h.pipelines.created) != 0 {
				t.Fatal("built without changed paths")
			}
		})
	}
	// Plan alone: no paths, or the error, stop every module.
	for _, plans := range [][]store.DeliveryPlan{Plan(testDelivery(), nil, "", false), Plan(testDelivery(), []string{}, "", false), Plan(testDelivery(), []string{"x"}, "", true)} {
		if len(plans) != 2 || plans[0].Reason != "no-changed-paths" || plans[1].Reason != "no-changed-paths" {
			t.Fatal(plans)
		}
	}
}

// The controller refuses to deliver when the manifest's namespace is not the
// policy environment, or its registry is not the pinned one: at enqueue and
// again at claim time.
func TestScopeRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*harness)
		reason string
	}{
		"environment": {func(h *harness) { h.installed.Environment = "ai-sdlc-staging" }, "environment-mismatch"},
		"registry":    {func(h *harness) { h.installed.Delivery.Registry = "registry.example.net:5000" }, "registry-mismatch"},
		"pinned":      {func(h *harness) { h.c.Settings.Registry = "registry.example.net:5000" }, "registry-mismatch"},
		"unpinned":    {func(h *harness) { h.c.Settings.Registry = "" }, "registry-mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			c.change(h)
			_, run := h.deliverVillains(t)
			if run == nil || run.State != store.DeliveryStopped || run.Reason != c.reason || len(h.pipelines.created) != 0 || len(h.registry.calls) != 0 {
				t.Fatal(run, h.pipelines.created)
			}
		})
		t.Run(name+"-at-claim", func(t *testing.T) {
			h := newHarness(t)
			h.journal.addMerge("merge-"+strings.Repeat("a", 64), []string{"rest-villains/x"}, nil)
			if err := h.c.enqueue(context.Background(), h.installed); err != nil {
				t.Fatal(err)
			}
			c.change(h)
			if _, err := h.c.PollOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			run := h.journal.run("rest-villains")
			if run.State != store.DeliveryStopped || run.Reason != c.reason || len(h.pipelines.created) != 0 {
				t.Fatal(run)
			}
		})
	}
	// A module removed from the manifest after it was queued.
	h := newHarness(t)
	h.journal.addMerge("merge-"+strings.Repeat("a", 64), []string{"rest-villains/x"}, nil)
	if err := h.c.enqueue(context.Background(), h.installed); err != nil {
		t.Fatal(err)
	}
	h.installed.Delivery.Modules = h.installed.Delivery.Modules[1:]
	if _, err := h.c.PollOnce(context.Background()); err != nil || h.journal.run("rest-villains").Reason != "module-unknown" {
		t.Fatal(h.journal.run("rest-villains"), err)
	}
}

// A frozen authority policy claims nothing, as intake observes nothing: a
// queued run stays queued (never stopped or lost) across polls, a merge
// found during the freeze is still recorded, and the next poll after the
// policy is unfrozen delivers.
func TestFrozenPolicyClaimsNothingUntilUnfrozen(t *testing.T) {
	for name, queuedBefore := range map[string]bool{"queued before the freeze": true, "merged during the freeze": false} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.journal.addMerge("merge-"+strings.Repeat("a", 64), []string{"rest-villains/src/main/java/Villain.java"}, nil)
			if queuedBefore {
				if err := h.c.enqueue(context.Background(), h.installed); err != nil {
					t.Fatal(err)
				}
			}
			h.installed.Frozen = true
			for poll := 0; poll < 3; poll++ {
				state, err := h.c.PollOnce(context.Background())
				run := h.journal.run("rest-villains")
				if err != nil || state != "delivery-policy-frozen" || run == nil || run.State != store.DeliveryQueued || run.Token != "" {
					t.Fatal(poll, state, err, run)
				}
			}
			if h.order() != "" || len(h.pipelines.created) != 0 || len(h.registry.calls) != 0 {
				t.Fatal("a frozen policy sent an effect", h.order(), h.pipelines.created)
			}
			h.installed.Frozen = false
			state, err := h.c.PollOnce(context.Background())
			if run := h.journal.run("rest-villains"); err != nil || state != "delivery-succeeded" || run.State != store.DeliverySucceeded {
				t.Fatal("the queued run is not delivered once unfrozen", state, err, run)
			}
		})
	}
	// The freeze is checked before the dependency-refresh readiness, so a
	// frozen controller reads nothing from the cluster either.
	h := newHarness(t)
	h.c.Settings.DependencyRefresh = true
	h.c.TaskEgress = func(context.Context) (string, error) { t.Fatal("frozen controller read the Task"); return "", nil }
	h.installed.Frozen = true
	if state, run := h.deliverVillains(t); state != "delivery-policy-frozen" || run == nil || run.State != store.DeliveryQueued {
		t.Fatal(state, run)
	}
}

// A freeze set after a run was claimed is read again at the deploy
// boundary: the policy is reloaded right before the production patch, so
// the run stops with the patch recorded not-sent and nothing is patched,
// rolled out or probed. The same boundary stops an approved hold resumed
// under a freeze set since the poll's read.
func TestFreezeSetAfterClaimStopsBeforeThePatch(t *testing.T) {
	h := newHarness(t)
	h.pipelines.status = func(name string) map[string]any {
		// The freeze lands while the build is observed.
		h.installed.Frozen = true
		return finishedRun(name, "True", testSHA, newImage, 0)
	}
	state, run := h.deliverVillains(t)
	if state != "delivery-stopped-policy-frozen" || run == nil || run.State != store.DeliveryStopped ||
		run.Reason != "policy-frozen" || run.Stage != store.StageDeploy {
		t.Fatal(state, run)
	}
	if got := h.order(); got != releasedOrder+",patch,patch=not-sent" {
		t.Fatal("effects", got)
	}
	if len(h.cluster.patches) != 0 || len(h.prober.urls) != 0 {
		t.Fatal("a frozen policy sent the production patch", h.cluster.patches, h.prober.urls)
	}
	// The stop is terminal: nothing claims the run again, frozen or not.
	h.installed.Frozen = false
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-idle" {
		t.Fatal(state, err)
	}

	// An approved run resumed while the poll read an unfrozen policy hits
	// the same boundary when the freeze lands before the patch.
	h = newHarness(t).gated()
	_, run = h.deliverVillains(t)
	if !h.journal.approve(run.ID) {
		t.Fatal("not held")
	}
	reads := 0
	h.c.Load = func() (Installed, error) {
		reads++
		inst := h.installed
		inst.Frozen = reads > 1 // frozen on every re-read after the poll's
		return inst, nil
	}
	state, err := h.c.PollOnce(context.Background())
	if err != nil || state != "delivery-stopped-policy-frozen" || run.State != store.DeliveryStopped || run.Reason != "policy-frozen" {
		t.Fatal(state, err, run)
	}
	if len(h.cluster.patches) != 0 || !strings.HasSuffix(h.order(), ",patch,patch=not-sent") {
		t.Fatal("resume under freeze", h.order(), h.cluster.patches)
	}
}

// A policy that cannot be re-read at the deploy boundary sends nothing and
// closes the patch intent not-sent, so recovery stops the lapsed run as
// expired rather than quarantining an open intent as uncertain.
func TestPolicyReloadFailureBeforeThePatchSendsNothing(t *testing.T) {
	h := newHarness(t)
	reads := 0
	h.c.Load = func() (Installed, error) {
		reads++
		if reads > 1 {
			return Installed{}, errors.New("policy unavailable")
		}
		return h.installed, nil
	}
	state, run := h.deliverVillains(t)
	if state != "delivery-claim-lost" || run == nil || run.Stage != store.StageDeploy {
		t.Fatal(state, run)
	}
	if got := h.order(); got != releasedOrder+",patch,patch=not-sent" {
		t.Fatal("effects", got)
	}
	if len(h.cluster.patches) != 0 || len(h.prober.urls) != 0 {
		t.Fatal("a failed policy reload sent the production patch", h.cluster.patches, h.prober.urls)
	}
}

// A freeze longer than the delivery window loses no merge: the run
// recorded while frozen is still claimed and delivered once the policy is
// unfrozen, however old the merge is by then.
func TestFreezeLongerThanTheWindowLosesNoMerge(t *testing.T) {
	h := newHarness(t)
	h.c.Settings.Window = time.Hour
	h.installed.Frozen = true
	state, run := h.deliverVillains(t)
	if state != "delivery-policy-frozen" || run == nil || run.State != store.DeliveryQueued {
		t.Fatal(state, run)
	}
	// The freeze outlasts the window.
	h.clock = h.clock.Add(2 * time.Hour)
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-policy-frozen" ||
		h.journal.run("rest-villains").State != store.DeliveryQueued {
		t.Fatal(state, err)
	}
	h.installed.Frozen = false
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-succeeded" ||
		h.journal.run("rest-villains").State != store.DeliverySucceeded {
		t.Fatal("a freeze longer than the window lost the merge", state, err)
	}
}

func TestBuildOutcomes(t *testing.T) {
	for name, c := range map[string]struct {
		status func(name string) map[string]any
		reason string
	}{
		"maven failed": {func(n string) map[string]any { return finishedRun(n, "False", testSHA, "", 1) }, "build-failed"},
		"push failed":  {func(n string) map[string]any { return finishedRun(n, "False", testSHA, "", 0) }, "image-push-failed"},
		"other commit": {func(n string) map[string]any { return finishedRun(n, "True", strings.Repeat("d", 40), newImage, 0) }, "build-failed"},
		"foreign registry": {func(n string) map[string]any {
			return finishedRun(n, "True", testSHA, "evil.example/rest-villains@sha256:"+newDigest, 0)
		}, "image-push-failed"},
		"other module": {func(n string) map[string]any {
			return finishedRun(n, "True", testSHA, testRegistry+"/rest-heroes@sha256:"+newDigest, 0)
		}, "image-push-failed"},
		"other run":                      {func(n string) map[string]any { return finishedRun("other", "True", testSHA, newImage, 0) }, "build-failed"},
		"never finishes":                 {nil, "build-timeout"},
		"maven failed but run succeeded": {func(n string) map[string]any { return finishedRun(n, "True", testSHA, newImage, 1) }, "build-failed"},
		"run failed with an image":       {func(n string) map[string]any { return finishedRun(n, "False", testSHA, newImage, 0) }, "image-push-failed"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.pipelines.status = c.status
			_, run := h.deliverVillains(t)
			if run.State != store.DeliveryFailed || run.Reason != c.reason || run.Stage != store.StageBuild || len(h.registry.calls) != 0 || len(h.cluster.patches) != 0 {
				t.Fatal(run, h.order())
			}
		})
	}
	h := newHarness(t)
	h.pipelines.createErr = apierrors.NewForbidden(schema.GroupResource{Group: "tekton.dev", Resource: "pipelineruns"}, "x", errors.New("admission denied"))
	if _, run := h.deliverVillains(t); run.Reason != "build-failed" || h.order() != "pipeline-run,pipeline-run=failed:build-failed" {
		t.Fatal(run, h.order())
	}
	// A lost create answer is reconciled by the run's deterministic name.
	h = newHarness(t)
	h.pipelines.createErr, h.pipelines.created = errAmbiguous, nil
	h.pipelines.status = func(name string) map[string]any {
		run := finishedRun(name, "True", testSHA, newImage, 0)
		run["metadata"].(map[string]any)["labels"] = map[string]any{"ai-sdlc.io/delivery-run": strings.TrimPrefix(h.journal.runs[0].ID, "delivery-")[:40], "ai-sdlc.io/revision": testSHA}
		run["spec"] = map[string]any{"pipelineRef": map[string]any{"name": ImagePipeline}}
		return run
	}
	if _, run := h.deliverVillains(t); run.State != store.DeliverySucceeded {
		t.Fatal("a created run whose answer was lost", run, h.order())
	}
	h = newHarness(t)
	h.pipelines.createErr = errAmbiguous
	h.pipelines.getErr = apierrors.NewNotFound(schema.GroupResource{Group: "tekton.dev", Resource: "pipelineruns"}, "x")
	if _, run := h.deliverVillains(t); run.Reason != "build-failed" {
		t.Fatal("a create that did not happen", run, h.order())
	}
	h = newHarness(t)
	h.pipelines.createErr = errAmbiguous
	h.pipelines.status = func(name string) map[string]any { return map[string]any{"metadata": map[string]any{"name": name}} }
	if _, run := h.deliverVillains(t); run.State != store.DeliveryQuarantined || run.Reason != "uncertain" || h.journal.effects[run.ID][store.EffectPipelineRun] != nil {
		t.Fatal("an unowned object under the name", run, h.order())
	}
}

// The release requires the registry's tag digest to equal the pipeline
// result and the image's revision label to equal the merged commit.
func TestReleaseRefusesAMismatchedImage(t *testing.T) {
	for name, c := range map[string]struct {
		facts  ImageFacts
		err    error
		reason string
	}{
		"digest":      {ImageFacts{TagDigest: "sha256:" + strings.Repeat("0", 64), Revision: testSHA}, nil, "digest-mismatch"},
		"no digest":   {ImageFacts{TagDigest: "", Revision: testSHA}, nil, "digest-mismatch"},
		"revision":    {ImageFacts{TagDigest: "sha256:" + newDigest, Revision: strings.Repeat("d", 40)}, nil, "revision-mismatch"},
		"no label":    {ImageFacts{TagDigest: "sha256:" + newDigest}, nil, "revision-mismatch"},
		"unavailable": {ImageFacts{}, ErrRegistry, "registry-unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.registry.facts, h.registry.err = c.facts, c.err
			_, run := h.deliverVillains(t)
			if run.State != store.DeliveryFailed || run.Reason != c.reason || run.Stage != store.StageRelease || len(h.cluster.patches) != 0 ||
				!strings.HasSuffix(h.order(), "release,release=failed:"+c.reason) {
				t.Fatal(run, h.order())
			}
		})
	}
}

// A Deployment that changed since it was observed is never overwritten, and
// nothing is rolled back; neither is one whose previous digest is unknown.
func TestPatchPreconditionFailureStopsWithoutRollback(t *testing.T) {
	for name, change := range map[string]func(*harness){
		"refused":           func(h *harness) { h.cluster.patchErr = func(int) error { return ErrPrecondition } },
		"container missing": func(h *harness) { h.cluster.deployment.Containers = h.cluster.deployment.Containers[:1] },
		"already released":  func(h *harness) { h.cluster.deployment.Containers[1].Image = newImage },
		"absent": func(h *harness) {
			h.cluster.getErr = apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "deployments"}, "rest-villains")
		},
		"changed since observed": func(h *harness) {
			h.cluster.patchErr = func(int) error { h.cluster.deployment.Generation++; return nil }
		},
		"tag without a pod digest": func(h *harness) {
			h.cluster.deployment.Containers[1].Image = "registry.example/rest-villains:stable"
			h.cluster.running = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			change(h)
			_, run := h.deliverVillains(t)
			if run.State != store.DeliveryFailed || run.Reason != "patch-precondition" || !strings.HasSuffix(h.order(), "patch,patch=failed:patch-precondition") ||
				len(h.cluster.patches) > 1 {
				t.Fatal(run, h.order())
			}
		})
	}
}

// A lost patch response is resolved by reading the Deployment back.
func TestAmbiguousPatchIsReadBack(t *testing.T) {
	// A lost answer is never resolved by a later read: applied or not, the
	// intent stays open and the run is quarantined for a person.
	for name, apply := range map[string]bool{"applied": true, "not applied": false} {
		h := newHarness(t)
		h.cluster.patchErr = func(int) error { return errAmbiguous }
		h.cluster.apply = func(int) bool { return apply }
		if _, run := h.deliverVillains(t); run.State != store.DeliveryQuarantined || run.Reason != "uncertain" || h.journal.effects[run.ID][store.EffectPatch] != nil ||
			len(h.cluster.patches) != 1 {
			t.Fatal(name, run, h.order())
		}
	}
	// An answer whose object is not what the patch produced is uncertain too.
	h := newHarness(t)
	h.cluster.patchErr = func(int) error { h.cluster.deployment.UID = "11111111-2222-4333-8444-555555555555"; return nil }
	if _, run := h.deliverVillains(t); run.State != store.DeliveryFailed || run.Reason != "patch-precondition" {
		t.Fatal("a replaced object", run, h.order())
	}
}

// A rollout that does not finish within rolloutSeconds is rolled back once,
// conditionally, and the recovery is verified.
func TestRolloutTimeoutRollsBackOnce(t *testing.T) {
	h := newHarness(t)
	h.cluster.rollout = func(image string) (bool, bool) { return image != newImage, false }
	_, run := h.deliverVillains(t)
	if run.State != store.DeliveryFailed || run.Reason != "rolled-back" || run.Cause != "rollout-timeout" || run.Stage != store.StageDeploy {
		t.Fatal(run, h.order())
	}
	if got := h.order(); got != "pipeline-run,pipeline-run=succeeded,release,release=succeeded,patch,patch=succeeded,rollout,rollout=failed:rollout-timeout,rollback,rollback=succeeded,recovery,recovery=succeeded" {
		t.Fatal(got)
	}
	if len(h.cluster.patches) != 2 || h.cluster.deployment.Containers[1].Image != oldImage {
		t.Fatal("not rolled back to the observed image")
	}
	want := `[{"op":"test","path":"/metadata/uid","value":"` + deployUID + `"},{"op":"test","path":"/metadata/generation","value":4},{"op":"test","path":"/spec/template/spec/containers/1/name","value":"rest-villains"},` +
		`{"op":"test","path":"/spec/template/spec/containers/1/image","value":"` + newImage + `"},{"op":"replace","path":"/spec/template/spec/containers/1/image","value":"` + oldImage + `"}]`
	if string(h.cluster.patches[1]) != want {
		t.Fatal("rollback patch", string(h.cluster.patches[1]))
	}
	// A progress deadline is a failed rollout, at once.
	h = newHarness(t)
	h.cluster.rollout = func(image string) (bool, bool) { return image != newImage, image == newImage }
	if _, run := h.deliverVillains(t); run.Reason != "rolled-back" || run.Cause != "rollout-failed" {
		t.Fatal(run, h.order())
	}
}

// Failed smoke checks roll back once; the recovery passes them again.
func TestSmokeFailureRollsBackOnce(t *testing.T) {
	h := newHarness(t)
	h.prober.status = func(url, image string) int {
		if image == newDigest && strings.HasSuffix(url, "/random") {
			return 500
		}
		return 200
	}
	_, run := h.deliverVillains(t)
	if run.State != store.DeliveryFailed || run.Reason != "rolled-back" || run.Cause != "smoke-failed" || run.Stage != store.StageProductionVerify {
		t.Fatal(run, h.order())
	}
	if !strings.HasSuffix(h.order(), "smoke,smoke=failed:smoke-failed,rollback,rollback=succeeded,recovery,recovery=succeeded") || len(h.cluster.patches) != 2 {
		t.Fatal(h.order())
	}
	if h.cluster.running != digestOf(oldImage) {
		t.Fatal("production does not run the previous image")
	}
}

// A rollback that cannot be applied, or whose recovery fails, quarantines.
func TestRollbackFailureQuarantines(t *testing.T) {
	failingSmoke := func(url, image string) int {
		if image == newDigest {
			return 503
		}
		return 200
	}
	for name, c := range map[string]struct {
		change func(*harness)
		reason string
		suffix string
	}{
		"rollback refused": {func(h *harness) {
			h.cluster.patchErr = func(n int) error {
				if n == 1 {
					return ErrPrecondition
				}
				return nil
			}
		}, "rollback-uncertain", "rollback,rollback=failed:patch-precondition"},
		"changed meanwhile": {func(h *harness) {
			h.prober.status = func(url, image string) int {
				h.cluster.deployment.Containers[1].Image = "someone/else@sha256:" + strings.Repeat("7", 64)
				return 503
			}
		}, "rollback-uncertain", "rollback,rollback=failed:patch-precondition"},
		"rollback lost": {func(h *harness) {
			h.cluster.patchErr = func(n int) error {
				if n == 1 {
					h.cluster.getErr = errors.New("unreachable")
					return errAmbiguous
				}
				return nil
			}
		}, "rollback-uncertain", "smoke=failed:smoke-failed,rollback"},
		"recovery rollout": {func(h *harness) {
			h.cluster.rollout = func(image string) (bool, bool) { return image == newImage, false }
		}, "rollback-uncertain", "recovery,recovery=failed:rollout-timeout"},
		"recovery smoke": {func(h *harness) {
			h.prober.status = func(url, image string) int { return 503 }
		}, "recovery-failed", "recovery,recovery=failed:smoke-failed"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.prober.status = failingSmoke
			c.change(h)
			_, run := h.deliverVillains(t)
			if run.State != store.DeliveryQuarantined || run.Reason != c.reason || run.Cause != "smoke-failed" || !strings.HasSuffix(h.order(), c.suffix) {
				t.Fatal(run, h.order())
			}
			if strings.Count(h.order(), "rollback,") > 1 || len(h.cluster.patches) > 2 {
				t.Fatal("more than one rollback", h.order())
			}
		})
	}
}

// The journal refuses a second rollback of the same run: the controller
// never sends one.
func TestSecondRollbackIsRefusedByTheJournal(t *testing.T) {
	h := newHarness(t)
	h.prober.status = func(url, image string) int { return 503 }
	_, run := h.deliverVillains(t)
	claimed := *run
	claimed.State = store.DeliveryClaimed
	h.journal.run("rest-villains").State = store.DeliveryClaimed
	if err := h.journal.BeginDeliveryEffect(context.Background(), &claimed, store.EffectRollback, store.DeliveryIntent{}); !errors.Is(err, store.ErrDeliveryEffectRecorded) {
		t.Fatal(err)
	}
}

// A lost claim stops the delivery before its next effect.
func TestLostClaimSendsNothingMore(t *testing.T) {
	h := newHarness(t)
	h.journal.lose = func(op string) bool { return op == "begin:patch" }
	state, run := h.deliverVillains(t)
	if state != "delivery-claim-lost" || len(h.cluster.patches) != 0 || run.State != store.DeliveryClaimed {
		t.Fatal(state, run, h.order())
	}
	h = newHarness(t)
	h.pipelines.status = nil
	h.journal.lose = func(op string) bool { return op == "renew" }
	if state, _ := h.deliverVillains(t); state != "delivery-claim-lost" || len(h.registry.calls) != 0 {
		t.Fatal(state, h.order())
	}
}

// An unverifiable merge record is left out of the next polls for an hour,
// so it never holds back later merges, and is retried afterwards.
func TestUnverifiableMergeDoesNotBlockLaterMerges(t *testing.T) {
	h := newHarness(t)
	bad := "merge-" + strings.Repeat("9", 64)
	h.journal.addMerge(bad, nil, store.ErrDeliveryUnverified)
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-idle" {
		t.Fatal(state, err)
	}
	h.journal.addMerge("merge-"+strings.Repeat("a", 64), []string{"rest-villains/x"}, nil)
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-succeeded" {
		t.Fatal(state, err)
	}
	if last := h.journal.excluded[len(h.journal.excluded)-1]; !slices.Equal(last, []string{bad}) {
		t.Fatal("not excluded", h.journal.excluded)
	}
	h.clock = h.clock.Add(2 * time.Hour)
	if _, err := h.c.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if last := h.journal.excluded[len(h.journal.excluded)-1]; len(last) != 0 {
		t.Fatal("not retried after an hour", last)
	}
	// A failed read (the database) is retried on the next poll, never left
	// out for an hour.
	h = newHarness(t)
	h.journal.addMerge("merge-"+strings.Repeat("8", 64), nil, store.ErrDelivery)
	for i := 0; i < 2; i++ {
		if _, err := h.c.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if last := h.journal.excluded[len(h.journal.excluded)-1]; len(last) != 0 {
		t.Fatal("a transient read failure was left out", last)
	}
}

// The registry address for CI pods comes from the pinned registry only.
func TestRegistryAddressResolution(t *testing.T) {
	lookup := func(addresses ...string) func(context.Context, string) ([]string, error) {
		return func(_ context.Context, host string) ([]string, error) {
			if host != "registry.ai-sdlc-delivery.svc.cluster.local" {
				return nil, errors.New("unexpected host")
			}
			return addresses, nil
		}
	}
	if got, err := ResolveRegistryAddress(context.Background(), testRegistry, lookup("10.96.200.50")); err != nil || got != "10.96.200.50:5000" {
		t.Fatal(got, err)
	}
	for _, bad := range [][]string{{}, {"fd00::1"}, {"10.96.200.50", "10.96.200.51"}} {
		if _, err := ResolveRegistryAddress(context.Background(), testRegistry, lookup(bad...)); err == nil {
			t.Fatal("ambiguous or missing address accepted", bad)
		}
	}
	if got, err := ResolveRegistryAddress(context.Background(), "10.96.200.50:5000", nil); err != nil || got != "10.96.200.50:5000" {
		t.Fatal(got, err)
	}
	// Without an override, the controller resolves and refuses failures.
	h := newHarness(t)
	h.c.Settings.RegistryAddress = ""
	h.c.Lookup = lookup()
	if _, run := h.deliverVillains(t); run.Reason != "registry-unavailable" || len(h.pipelines.created) != 0 {
		t.Fatal(run)
	}
	h = newHarness(t)
	h.c.Settings.RegistryAddress = ""
	h.c.Lookup = lookup("10.96.200.50")
	if _, run := h.deliverVillains(t); run.State != store.DeliverySucceeded {
		t.Fatal(run, h.order())
	}
}

// The registry adapter refuses any image outside the pinned registry.
func TestHTTPRegistryRefusesForeignReferences(t *testing.T) {
	r := HTTPRegistry{Registry: testRegistry}
	for _, image := range []string{"evil.example:5000/rest-villains@sha256:" + newDigest, testRegistry + ".evil.example/x@sha256:" + newDigest, testRegistry + "/x:latest"} {
		if _, err := r.Inspect(context.Background(), image, testSHA); !errors.Is(err, ErrRegistry) {
			t.Fatal("foreign reference inspected", image, err)
		}
	}
	if _, err := (HTTPRegistry{}).Inspect(context.Background(), newImage, testSHA); !errors.Is(err, ErrRegistry) {
		t.Fatal("unpinned registry used")
	}
	if _, err := r.Inspect(context.Background(), newImage, "latest"); !errors.Is(err, ErrRegistry) {
		t.Fatal("a mutable tag is inspected")
	}
}

func TestImageRequestValidation(t *testing.T) {
	good := ImageRequest{Name: PipelineRunName(store.DeliveryRunID("merge-"+strings.Repeat("a", 64), "rest-villains")), RunID: store.DeliveryRunID("merge-"+strings.Repeat("a", 64), "rest-villains"),
		Repository: testRepo, Revision: testSHA, Module: "rest-villains", BaseImage: testDelivery().BaseImage, Registry: testRegistry,
		RegistryAddress: "10.96.200.50:5000", RuntimeClass: "ai-sdlc-offline"}
	if _, err := good.PipelineRun(); err != nil {
		t.Fatal(err)
	}
	// A root module builds "." into the image its name names.
	root := good
	root.Module, root.Path = "otel-example-quarkus", "."
	run, err := root.PipelineRun()
	if err != nil {
		t.Fatal("a root module is refused", err)
	}
	params := map[string]any{}
	for _, p := range run["spec"].(map[string]any)["params"].([]any) {
		params[p.(map[string]any)["name"].(string)] = p.(map[string]any)["value"]
	}
	if params["module"] != "otel-example-quarkus" || params["path"] != "." ||
		run["metadata"].(map[string]any)["labels"].(map[string]any)["ai-sdlc.io/target"] != "otel-example-quarkus" {
		t.Fatal("root module run", params)
	}
	// A RuntimeClass name is a DNS-1123 subdomain, as the installer, the
	// chart schema and the executor accept it (#1172): a dotted or long
	// class must not pass the installer and fail the build.
	for _, class := range []string{"kata", "kata.local", "kata-mshv-vm-isolation", strings.Repeat("a", 63) + "." + strings.Repeat("b", 17)} {
		dotted := good
		dotted.RuntimeClass = class
		run, err := dotted.PipelineRun()
		if err != nil {
			t.Fatal("refused", class, err)
		}
		specs := run["spec"].(map[string]any)["taskRunSpecs"].([]any)
		if specs[0].(map[string]any)["podTemplate"].(map[string]any)["runtimeClassName"] != class {
			t.Fatal("runtime class not carried", class)
		}
	}
	for name, change := range map[string]func(*ImageRequest){
		"revision":           func(r *ImageRequest) { r.Revision = "main" },
		"base":               func(r *ImageRequest) { r.BaseImage = "docker.io/base@sha256:" + strings.Repeat("e", 64) },
		"unpinned":           func(r *ImageRequest) { r.BaseImage = testRegistry + "/base:latest" },
		"address":            func(r *ImageRequest) { r.RegistryAddress = "registry:5000" },
		"ipv6":               func(r *ImageRequest) { r.RegistryAddress = "[fd00::1]:5000" },
		"module":             func(r *ImageRequest) { r.Module = "../x" },
		"root module name":   func(r *ImageRequest) { r.Module = "." },
		"path traversal":     func(r *ImageRequest) { r.Path = "../x" },
		"path dot segment":   func(r *ImageRequest) { r.Path = "a/./b" },
		"path absolute":      func(r *ImageRequest) { r.Path = "/x" },
		"repository":         func(r *ImageRequest) { r.Repository = "x" },
		"runtimeClass":       func(r *ImageRequest) { r.RuntimeClass = "" },
		"runtimeClass upper": func(r *ImageRequest) { r.RuntimeClass = "Kata" },
		"runtimeClass dots":  func(r *ImageRequest) { r.RuntimeClass = "kata..local" },
		"runtimeClass long":  func(r *ImageRequest) { r.RuntimeClass = strings.Repeat("a", 254) },
	} {
		bad := good
		change(&bad)
		if _, err := bad.PipelineRun(); err == nil {
			t.Error("accepted", name)
		}
	}
}

// Pods: a ready pod running another digest, or an unknown image ID, fails
// the rollout check; terminating and unready pods are ignored; without a
// known digest nothing is verified.
func TestPodsRun(t *testing.T) {
	pod := func(ready bool, terminating bool, id string) Pod {
		return Pod{Ready: ready, Terminating: terminating, Containers: []PodContainer{{Name: "app", ImageID: id}}}
	}
	a, b := "sha256:"+strings.Repeat("a", 64), "x@sha256:"+strings.Repeat("b", 64)
	if !podsRun([]Pod{pod(true, false, a), pod(false, false, b), pod(true, true, b)}, "app", strings.Repeat("a", 64), 1) {
		t.Fatal("ready pod on the digest")
	}
	for name, pods := range map[string][]Pod{
		"other digest": {pod(true, false, a), pod(true, false, b)},
		"no image id":  {pod(true, false, "")},
		"too few":      {pod(false, false, a)},
	} {
		if podsRun(pods, "app", strings.Repeat("a", 64), 1) {
			t.Error("accepted", name)
		}
	}
	if podsRun([]Pod{pod(true, false, a)}, "app", "", 1) {
		t.Fatal("verified without a digest")
	}
}

// The rollback restores the previous image by its digest, never by a tag
// that may have moved.
func TestRollbackRestoresThePreviousDigestNotItsTag(t *testing.T) {
	h := newHarness(t)
	tag := testRegistry + "/rest-villains:stable"
	h.cluster.deployment.Containers[1].Image = tag
	h.prober.status = func(url, image string) int {
		if image == newDigest {
			return 503
		}
		return 200
	}
	_, run := h.deliverVillains(t)
	pinnedOld := testRegistry + "/rest-villains@sha256:" + digestOf(oldImage)
	if run.Reason != "rolled-back" || h.cluster.deployment.Containers[1].Image != pinnedOld || !strings.Contains(string(h.cluster.patches[1]), pinnedOld) {
		t.Fatal(run, h.cluster.deployment.Containers[1].Image)
	}
	for image, want := range map[string]string{
		tag:      pinnedOld,
		oldImage: oldImage,
		"localhost:5000/a/b@sha256:" + strings.Repeat("2", 64): "localhost:5000/a/b@sha256:" + digestOf(oldImage),
		"docker.io/library/app":                                "docker.io/library/app@sha256:" + digestOf(oldImage),
	} {
		if got := pinned(image, digestOf(oldImage)); got != want {
			t.Error(image, got)
		}
	}
}

// Pods counted for a rollout belong to the observed specification: a writer
// that changes the Deployment while the pods are listed fails the rollout.
func TestRolloutRereadsTheDeploymentAfterListingPods(t *testing.T) {
	h := newHarness(t)
	h.cluster.onList = func() {
		if h.cluster.deployment.Containers[1].Image == newImage && h.cluster.running == newDigest {
			h.cluster.deployment.Containers[1].Image = "someone/else@sha256:" + strings.Repeat("7", 64)
			h.cluster.deployment.Generation++
		}
	}
	if _, run := h.deliverVillains(t); run.State != store.DeliveryQuarantined || run.Cause != "rollout-failed" {
		t.Fatal(run, h.order())
	}
}

// A Deployment that cannot be read is a stop without a verdict: nothing was
// sent, the patch is recorded not-sent.
func TestUnreadableDeploymentStopsWithoutAnEffect(t *testing.T) {
	h := newHarness(t)
	h.cluster.getErr = errors.New("connection refused")
	_, run := h.deliverVillains(t)
	if run.State != store.DeliveryStopped || run.Reason != "deployment-unavailable" || len(h.cluster.patches) != 0 ||
		!strings.HasSuffix(h.order(), "patch,patch=not-sent") {
		t.Fatal(run, h.order())
	}
	// The same with a failing pod list for a tag reference.
	h = newHarness(t)
	h.cluster.deployment.Containers[1].Image = testRegistry + "/rest-villains:stable"
	h.cluster.listErr = errors.New("connection refused")
	if _, run := h.deliverVillains(t); run.Reason != "deployment-unavailable" {
		t.Fatal(run, h.order())
	}
}

// The claimed row is never trusted: its revision, repository, issue, record
// digest and module must match the re-verified merged record and its plan.
func TestClaimedRunIsVerifiedAgainstItsMergedRecord(t *testing.T) {
	for name, forge := range map[string]func(*store.MergedBuildSource, *[]string){
		"revision":   func(s *store.MergedBuildSource, _ *[]string) { s.SourceSHA = strings.Repeat("e", 40) },
		"repository": func(s *store.MergedBuildSource, _ *[]string) { s.Repository = "evil/fork" },
		"issue":      func(s *store.MergedBuildSource, _ *[]string) { s.IssueNumber = 52 },
		"record":     func(s *store.MergedBuildSource, _ *[]string) { s.MergeRecordSHA256 = strings.Repeat("c", 64) },
		"merge time": func(s *store.MergedBuildSource, _ *[]string) { s.MergedAt = s.MergedAt.Add(time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := "merge-" + strings.Repeat("a", 64)
			h.journal.addMerge(id, []string{"rest-villains/x"}, nil)
			if err := h.c.enqueue(context.Background(), h.installed); err != nil {
				t.Fatal(err)
			}
			// The record as read at claim time differs from the queued row.
			source, paths := h.journal.sources[id], h.journal.paths[id]
			forge(&source, &paths)
			h.journal.sources[id], h.journal.paths[id] = source, paths
			if _, err := h.c.PollOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if run := h.journal.run("rest-villains"); run.State != store.DeliveryStopped || run.Reason != "source-unverified" || len(h.pipelines.created) != 0 {
				t.Fatal(run, h.order())
			}
		})
	}
	// A verified record whose changed paths no longer select the module
	// (the manifest changed since it was queued) stops precisely.
	{
		h := newHarness(t)
		id := "merge-" + strings.Repeat("a", 64)
		h.journal.addMerge(id, []string{"rest-villains/x"}, nil)
		if err := h.c.enqueue(context.Background(), h.installed); err != nil {
			t.Fatal(err)
		}
		h.installed.Delivery.Modules[0].Paths = []string{"villains-moved/**"}
		h.journal.paths[id] = []string{"rest-villains/x", "rest-heroes/y"}
		if _, err := h.c.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if run := h.journal.run("rest-villains"); run.Reason != "module-unselected" || len(h.pipelines.created) != 0 {
			t.Fatal("unselected module", run)
		}
	}
	for name, err := range map[string]error{"unverified": store.ErrDeliveryUnverified, "paths": store.ErrDeliveryChangedPaths, "read": store.ErrDelivery} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := "merge-" + strings.Repeat("a", 64)
			h.journal.addMerge(id, []string{"rest-villains/x"}, nil)
			if e := h.c.enqueue(context.Background(), h.installed); e != nil {
				t.Fatal(e)
			}
			h.journal.pathErr[id] = err
			state, _ := h.c.PollOnce(context.Background())
			run := h.journal.run("rest-villains")
			if len(h.pipelines.created) != 0 || (err == store.ErrDelivery) != (state == "delivery-claim-lost" && run.State == store.DeliveryClaimed) ||
				(err != store.ErrDelivery && run.Reason != "source-unverified") {
				t.Fatal(state, run)
			}
		})
	}
}

// Registry reads are retried within a bound; claim renewals survive a short
// failure but not a lost claim.
func TestBoundedRetriesOfRegistryReadsAndRenewals(t *testing.T) {
	h := newHarness(t)
	h.registry.failures = registryAttempts - 1
	if _, run := h.deliverVillains(t); run.State != store.DeliverySucceeded || len(h.registry.calls) != registryAttempts {
		t.Fatal(run, len(h.registry.calls))
	}
	h = newHarness(t)
	h.registry.failures = registryAttempts
	if _, run := h.deliverVillains(t); run.Reason != "registry-unavailable" || len(h.registry.calls) != registryAttempts {
		t.Fatal(run, len(h.registry.calls))
	}
	h = newHarness(t)
	failures := renewAttempts - 1
	h.journal.renewErr = func() error {
		if failures > 0 {
			failures--
			return store.ErrDelivery
		}
		return nil
	}
	if _, run := h.deliverVillains(t); run.State != store.DeliverySucceeded {
		t.Fatal("a short renewal failure", run, h.order())
	}
	h = newHarness(t)
	h.journal.renewErr = func() error { return store.ErrDelivery }
	if state, _ := h.deliverVillains(t); state != "delivery-claim-lost" {
		t.Fatal("persistent renewal failure", state)
	}
}

// Guards whose mutants survived the audit's mutation run.
func TestObservedDigestAndRolloutGuards(t *testing.T) {
	// A tag whose ready pods run two digests has no identifiable previous
	// image: refused before any patch.
	h := newHarness(t)
	h.cluster.deployment.Containers[1].Image = testRegistry + "/rest-villains:stable"
	h.cluster.extraPod = &Pod{Name: "rest-villains-2", Ready: true, Containers: []PodContainer{{Name: "rest-villains", ImageID: "x@sha256:" + strings.Repeat("6", 64)}}}
	if _, run := h.deliverVillains(t); run.Reason != "patch-precondition" || len(h.cluster.patches) != 0 {
		t.Fatal("mixed digests", run, h.order())
	}
	// An answer at the observed generation is not the patch's own object.
	h = newHarness(t)
	h.cluster.answer = func(d Deployment) Deployment { d.Generation--; return d }
	if _, run := h.deliverVillains(t); run.State != store.DeliveryQuarantined || run.Reason != "uncertain" {
		t.Fatal("stale answer", run, h.order())
	}
	// Fewer ready pods on the release than replicas: never rolled out.
	h = newHarness(t)
	h.cluster.deployment.Replicas, h.cluster.deployment.ReadyReplicas, h.cluster.deployment.AvailableReplicas = 2, 2, 2
	h.cluster.rollout = func(image string) (bool, bool) { return true, false }
	if _, run := h.deliverVillains(t); run.Cause != "rollout-timeout" {
		t.Fatal("one pod for two replicas", run, h.order())
	}
	// Another writer's generation (same image) fails the rollout check.
	h = newHarness(t)
	h.cluster.onList = func() {
		if h.cluster.deployment.Containers[1].Image == newImage {
			h.cluster.deployment.Generation++
			h.cluster.deployment.ObservedGeneration = h.cluster.deployment.Generation
		}
	}
	if _, run := h.deliverVillains(t); run.Cause != "rollout-failed" {
		t.Fatal("foreign generation", run, h.order())
	}
}

// A refused JSON Patch test (422 Invalid) or a conflict (409) is a
// precondition failure; any other API error is not.
func TestPatchErrorClassification(t *testing.T) {
	gr := schema.GroupResource{Group: "apps", Resource: "deployments"}
	for err, want := range map[error]bool{
		apierrors.NewInvalid(schema.GroupKind{Group: "apps", Kind: "Deployment"}, "x", nil): true,
		apierrors.NewConflict(gr, "x", errors.New("conflict")):                              true,
		apierrors.NewTimeoutError("x", 1):                                                   false,
		errors.New("reset"):                                                                 false,
	} {
		if got := errors.Is(patchError(err), ErrPrecondition); got != want {
			t.Error(err, got)
		}
	}
	if patchError(nil) != nil {
		t.Fatal("nil")
	}
}

// Review round 3: rollback targets that the admission policy admits, tags
// that look like digests, and refusals that are not confirmed.
func TestRollbackTargetAndReferenceGuards(t *testing.T) {
	// A Deployment that starts on an image outside the pinned registry's
	// module repositories could never be rolled back: refused before any
	// patch.
	h := newHarness(t)
	h.cluster.deployment.Containers[1].Image = "quay.io/other/rest-villains@sha256:" + digestOf(oldImage)
	if _, run := h.deliverVillains(t); run.Reason != "patch-precondition" || len(h.cluster.patches) != 0 {
		t.Fatal("foreign initial image", run, h.order())
	}
	// "repo/sha256:<hex>" is a tag: the running digest comes from the pods,
	// and the rollback pins it.
	if referenceDigest(testRegistry+"/sha256:"+newDigest) != "" || referenceDigest(newImage) != newDigest {
		t.Fatal("reference digest")
	}
	h = newHarness(t)
	h.cluster.deployment.Containers[1].Image = testRegistry + "/rest-villains:" + digestOf(oldImage)
	h.prober.status = func(url, image string) int {
		if image == newDigest {
			return 503
		}
		return 200
	}
	if _, run := h.deliverVillains(t); run.Reason != "rolled-back" || h.cluster.deployment.Containers[1].Image != testRegistry+"/rest-villains@sha256:"+digestOf(oldImage) {
		t.Fatal("tag that looks like a digest", run, h.cluster.deployment.Containers[1].Image)
	}
	// Only refusals before storage are confirmed; a bare 502 is reconciled.
	gr := schema.GroupResource{Group: "tekton.dev", Resource: "pipelineruns"}
	for err, want := range map[error]bool{
		apierrors.NewForbidden(gr, "x", errors.New("denied")):                                      true,
		apierrors.NewBadRequest("bad"):                                                             true,
		apierrors.NewInvalid(schema.GroupKind{Group: "tekton.dev", Kind: "PipelineRun"}, "x", nil): true,
		apierrors.NewAlreadyExists(gr, "x"):                                                        false,
		apierrors.NewGenericServerResponse(502, "POST", gr, "x", "", 0, false):                     false,
		apierrors.NewInternalError(errors.New("x")):                                                false,
		errAmbiguous: false,
	} {
		if confirmedRefusal(err) != want {
			t.Error(err, want)
		}
	}
	// A failed source read at claim time is retried while the claim lives.
	h = newHarness(t)
	id := "merge-" + strings.Repeat("a", 64)
	h.journal.addMerge(id, []string{"rest-villains/x"}, nil)
	if err := h.c.enqueue(context.Background(), h.installed); err != nil {
		t.Fatal(err)
	}
	h.journal.transientReads = sourceAttempts - 1
	if _, err := h.c.PollOnce(context.Background()); err != nil || h.journal.run("rest-villains").State != store.DeliverySucceeded {
		t.Fatal("a transient source read at claim time", err, h.journal.run("rest-villains"))
	}
}
