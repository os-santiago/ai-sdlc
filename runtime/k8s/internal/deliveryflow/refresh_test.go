package deliveryflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// refreshHarness enables the dependency refresh with the manifest's
// reviewed tekton.modules entries; rest-heroes runs UI tests in the browser
// variant.
func refreshHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.c.Settings.DependencyRefresh = true
	h.installed.Tekton = map[string]project.TektonModule{
		"rest-villains": {Services: []string{"postgres"}, MavenArgs: []string{"-Dquarkus.http.test-port=0"}},
		"rest-heroes":   {Services: []string{"postgres"}, Browser: true},
	}
	h.installed.DependencyGlobs = project.DefaultDependencyKeyGlobs
	h.installed.ProtectsPOMs = true
	h.c.TaskEgress = func(context.Context) (string, error) { return RepositoryManagerEgress, nil }
	h.c.RefreshSettings = func(context.Context) error { return nil }
	// A fill publishes a commit and a Maven summary, never an image.
	h.pipelines.status = func(name string) map[string]any {
		if strings.HasPrefix(name, "delivery-deps") {
			return finishedRun(name, "True", testSHA, "", 0)
		}
		return finishedRun(name, "True", testSHA, newImage, 0)
	}
	return h
}

func (h *harness) deliverMerge(t *testing.T, module string, paths ...string) (string, *store.DeliveryRun) {
	t.Helper()
	h.journal.addMerge("merge-"+strings.Repeat("a", 64), paths, nil)
	state, err := h.c.PollOnce(context.Background())
	if err != nil && !errors.Is(err, ErrDeliveryFlow) {
		t.Fatal(err)
	}
	return state, h.journal.run(module)
}

func params(t *testing.T, object map[string]any) map[string]any {
	t.Helper()
	out := map[string]any{}
	for _, p := range object["spec"].(map[string]any)["params"].([]any) {
		out[p.(map[string]any)["name"].(string)] = p.(map[string]any)["value"]
	}
	return out
}

func TestDependencyKeyChangeRefreshesTheCacheBeforeTheImage(t *testing.T) {
	h := refreshHarness(t)
	state, run := h.deliverMerge(t, "rest-villains", "rest-villains/pom.xml")
	if state != "delivery-succeeded" || run.State != store.DeliverySucceeded {
		t.Fatal(state, run)
	}
	if got := h.order(); got != "dependency-refresh,dependency-refresh=succeeded,pipeline-run,pipeline-run=succeeded,release,release=succeeded,patch,patch=succeeded,rollout,rollout=succeeded,smoke,smoke=succeeded" {
		t.Fatal("effects", got)
	}
	if len(h.pipelines.created) != 2 {
		t.Fatal("pipeline runs", len(h.pipelines.created))
	}
	fill := h.pipelines.created[0]
	meta := fill["metadata"].(map[string]any)
	spec := fill["spec"].(map[string]any)
	got := params(t, fill)
	if spec["pipelineRef"].(map[string]any)["name"] != DependencyPipeline || meta["name"] != RefreshRunName(run.ID, false) || meta["namespace"] != "ai-sdlc-ci" ||
		got["repository"] != testRepo || got["revision"] != testSHA || got["module"] != "rest-villains" || got["services"] != "postgres" ||
		!slices.Equal(got["maven-args"].([]any), []any{"-Dquarkus.http.test-port=0"}) || got["maven-mirror-url"] != "" || got["resolution"] != "no-tests" || len(got) != 7 {
		t.Fatal("refresh run", fill)
	}
	if h.journal.intents[run.ID][store.EffectDependencyRefresh].ResourceName != RefreshRunName(run.ID, false) {
		t.Fatal("the intent does not name the run before it exists")
	}
	// The fill writes the repository's own cache, runs no candidate code (no
	// sandbox override) and uses the token-free runner account.
	cache := spec["workspaces"].([]any)[1].(map[string]any)["persistentVolumeClaim"].(map[string]any)
	if cache["claimName"] != tektontasks.CacheClaim(testRepo) || cache["readOnly"] != nil || spec["taskRunSpecs"] != nil ||
		spec["taskRunTemplate"].(map[string]any)["serviceAccountName"] != "ai-sdlc-ci-runner" {
		t.Fatal("refresh workspaces or pods", spec)
	}
	if h.pipelines.created[1]["spec"].(map[string]any)["pipelineRef"].(map[string]any)["name"] != ImagePipeline {
		t.Fatal("the image is not built after the refresh")
	}
}

func TestBrowserModuleRefreshesWithBothMavens(t *testing.T) {
	h := refreshHarness(t)
	// The fake registry serves rest-villains images only, so the image step
	// of rest-heroes stops; the refreshes before it are what is checked.
	_, run := h.deliverMerge(t, "rest-heroes", "rest-heroes/pom.xml")
	if got := strings.Join(h.journal.order[:5], ","); got != "dependency-refresh,dependency-refresh=succeeded,dependency-refresh-browser,dependency-refresh-browser=succeeded,pipeline-run" {
		t.Fatal("effects", h.order())
	}
	if len(h.pipelines.created) != 3 || h.pipelines.created[0]["spec"].(map[string]any)["pipelineRef"].(map[string]any)["name"] != DependencyPipeline ||
		h.pipelines.created[1]["spec"].(map[string]any)["pipelineRef"].(map[string]any)["name"] != DependencyBrowserPipeline ||
		h.pipelines.created[1]["metadata"].(map[string]any)["name"] != RefreshRunName(run.ID, true) {
		t.Fatal("refresh runs", h.pipelines.created)
	}
}

func TestNoRefreshWithoutAKeyFileChangeOrTheSetting(t *testing.T) {
	h := refreshHarness(t)
	if state, _ := h.deliverMerge(t, "rest-villains", "rest-villains/src/main/java/Villain.java"); state != "delivery-succeeded" ||
		strings.Contains(h.order(), "dependency-refresh") {
		t.Fatal("a code-only merge refreshed", state, h.order())
	}
	off := refreshHarness(t)
	off.c.Settings.DependencyRefresh = false
	if state, _ := off.deliverMerge(t, "rest-villains", "rest-villains/pom.xml"); state != "delivery-succeeded" || strings.Contains(off.order(), "dependency-refresh") {
		t.Fatal("refresh without the setting", state, off.order())
	}
	// The manifest's own keyGlobs decide.
	narrow := refreshHarness(t)
	narrow.installed.DependencyGlobs = []string{"rest-heroes/pom.xml"}
	if state, _ := narrow.deliverMerge(t, "rest-villains", "rest-villains/pom.xml"); state != "delivery-succeeded" || strings.Contains(narrow.order(), "dependency-refresh") {
		t.Fatal("a path outside the manifest keyGlobs refreshed", state, narrow.order())
	}
	if NeedsRefresh(true, project.DefaultDependencyKeyGlobs, nil) || !NeedsRefresh(true, project.DefaultDependencyKeyGlobs, []string{".mvn/maven.config"}) ||
		NeedsRefresh(false, project.DefaultDependencyKeyGlobs, []string{"pom.xml"}) {
		t.Fatal("NeedsRefresh")
	}
}

func TestFailedOrSlowRefreshStopsBeforeTheImage(t *testing.T) {
	for name, c := range map[string]struct {
		status func(string) map[string]any
		reason string
	}{
		"maven failed":    {func(n string) map[string]any { return finishedRun(n, "True", testSHA, "", 1) }, "dependency-refresh-failed"},
		"pipeline failed": {func(n string) map[string]any { return finishedRun(n, "False", testSHA, "", 0) }, "dependency-refresh-failed"},
		"other commit":    {func(n string) map[string]any { return finishedRun(n, "True", strings.Repeat("9", 40), "", 0) }, "dependency-refresh-failed"},
		"image result":    {func(n string) map[string]any { return finishedRun(n, "True", testSHA, newImage, 0) }, "dependency-refresh-failed"},
		"never finishes": {func(n string) map[string]any {
			return map[string]any{"metadata": map[string]any{"name": n, "uid": runUID}}
		}, "dependency-refresh-timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			h := refreshHarness(t)
			h.pipelines.status = func(n string) map[string]any {
				if strings.HasPrefix(n, "delivery-deps") {
					return c.status(n)
				}
				return finishedRun(n, "True", testSHA, newImage, 0)
			}
			state, run := h.deliverMerge(t, "rest-villains", "rest-villains/pom.xml")
			if state != "delivery-failed-"+c.reason || run.State != store.DeliveryFailed || run.Reason != c.reason {
				t.Fatal(state, run)
			}
			if got := h.order(); got != "dependency-refresh,dependency-refresh=failed:"+c.reason {
				t.Fatal("effects", got)
			}
			if len(h.pipelines.created) != 1 {
				t.Fatal("an image was built after a failed refresh")
			}
			if c.reason == "dependency-refresh-timeout" && h.clock.Sub(newHarness(t).clock) < defaultRefreshTimeout {
				t.Fatal("the refresh stopped before its bound")
			}
		})
	}
}

func TestRefreshCreateIsReconciledByName(t *testing.T) {
	lost := apierrors.NewServiceUnavailable("lost")
	// A lost response whose run exists continues with it.
	h := refreshHarness(t)
	var existing map[string]any
	h.c.Pipelines = &scriptedPipelines{fakePipelines: h.pipelines, createErr: func(object map[string]any) error {
		if strings.HasPrefix(object["metadata"].(map[string]any)["name"].(string), "delivery-deps") && existing == nil {
			existing = object
			return lost
		}
		return nil
	}, existing: func(name string) (map[string]any, error) {
		if existing != nil && name == existing["metadata"].(map[string]any)["name"] {
			found := finishedRun(name, "True", testSHA, "", 0)
			found["metadata"].(map[string]any)["labels"] = existing["metadata"].(map[string]any)["labels"]
			found["spec"] = existing["spec"]
			return found, nil
		}
		return finishedRun(name, "True", testSHA, newImage, 0), nil
	}}
	if state, _ := h.deliverMerge(t, "rest-villains", "rest-villains/pom.xml"); state != "delivery-succeeded" {
		t.Fatal("a lost create response of an existing refresh failed the run", state, h.order())
	}
	// Confirmed absent: the refresh fails without an image.
	absent := refreshHarness(t)
	absent.c.Pipelines = &scriptedPipelines{fakePipelines: absent.pipelines, createErr: func(map[string]any) error { return lost },
		existing: func(name string) (map[string]any, error) {
			return nil, apierrors.NewNotFound(schema.GroupResource{Group: "tekton.dev", Resource: "pipelineruns"}, name)
		}}
	if state, run := absent.deliverMerge(t, "rest-villains", "rest-villains/pom.xml"); state != "delivery-failed-dependency-refresh-failed" || run.Reason != "dependency-refresh-failed" {
		t.Fatal(state, absent.order())
	}
	// Unknown: quarantined, the intent stays open.
	unknown := refreshHarness(t)
	unknown.c.Pipelines = &scriptedPipelines{fakePipelines: unknown.pipelines, createErr: func(map[string]any) error { return lost },
		existing: func(string) (map[string]any, error) { return nil, lost }}
	state, run := unknown.deliverMerge(t, "rest-villains", "rest-villains/pom.xml")
	if state != "delivery-quarantined-uncertain" || run.State != store.DeliveryQuarantined || unknown.order() != "dependency-refresh" {
		t.Fatal(state, unknown.order())
	}
	// A refusal (admission) fails at once without a lookup.
	refused := refreshHarness(t)
	refused.pipelines.createErr = apierrors.NewForbidden(schema.GroupResource{Group: "tekton.dev", Resource: "pipelineruns"}, "x", errors.New("denied"))
	if state, _ := refused.deliverMerge(t, "rest-villains", "rest-villains/pom.xml"); state != "delivery-failed-dependency-refresh-failed" {
		t.Fatal(state, refused.order())
	}
}

func TestRefreshWithoutATektonEntryFailsWithoutEffects(t *testing.T) {
	h := refreshHarness(t)
	delete(h.installed.Tekton, "rest-villains")
	state, run := h.deliverMerge(t, "rest-villains", "rest-villains/pom.xml")
	if state != "delivery-failed-dependency-refresh-failed" || run.Reason != "dependency-refresh-failed" || h.order() != "" || len(h.pipelines.created) != 0 {
		t.Fatal(state, h.order())
	}
}

func TestRefreshRequestRefusesShapesOutsideTheReview(t *testing.T) {
	runID := "delivery-" + strings.Repeat("c", 64)
	good := RefreshRequest{Name: RefreshRunName(runID, false), RunID: runID, Repository: testRepo, Revision: testSHA, Module: "rest-villains",
		Services: []string{"postgres"}, MavenArgs: []string{"-DskipITs"}}
	if _, err := good.PipelineRun(); err != nil {
		t.Fatal(err)
	}
	// A root module fills ".", labeled with its name.
	root := good
	root.Module, root.Path = "otel-example-quarkus", "."
	if run, err := root.PipelineRun(); err != nil || fmt.Sprint(run["spec"].(map[string]any)["params"].([]any)[2]) != "map[name:module value:.]" ||
		run["metadata"].(map[string]any)["labels"].(map[string]any)["ai-sdlc.io/target"] != "otel-example-quarkus" {
		t.Fatal("root module refresh", err, run)
	}
	if run, _ := good.PipelineRun(); fmt.Sprint(run["spec"].(map[string]any)["params"].([]any)[2]) != "map[name:module value:rest-villains]" {
		t.Fatal("a module without a path fills another directory", run)
	}
	if RefreshRunName(runID, false) != "delivery-deps-"+strings.Repeat("c", 24) || RefreshRunName(runID, true) != "delivery-depsb-"+strings.Repeat("c", 24) {
		t.Fatal("run names")
	}
	for name, change := range map[string]func(*RefreshRequest){
		"name":      func(r *RefreshRequest) { r.Name = "Delivery" },
		"long":      func(r *RefreshRequest) { r.Name = strings.Repeat("a", 41) },
		"run":       func(r *RefreshRequest) { r.RunID = "x" },
		"repo":      func(r *RefreshRequest) { r.Repository = "x" },
		"revision":  func(r *RefreshRequest) { r.Revision = "main" },
		"module":    func(r *RefreshRequest) { r.Module = "../x" },
		"root name": func(r *RefreshRequest) { r.Module = "." },
		"path":      func(r *RefreshRequest) { r.Path = "../x" },
		"path dot":  func(r *RefreshRequest) { r.Path = "./src" },
		"services":  func(r *RefreshRequest) { r.Services = []string{"redis"} },
		"args":      func(r *RefreshRequest) { r.MavenArgs = []string{"verify"} },
	} {
		bad := good
		change(&bad)
		if _, err := bad.PipelineRun(); !errors.Is(err, ErrPipeline) {
			t.Fatal("accepted", name)
		}
	}
}

// scriptedPipelines wraps fakePipelines with a per-object create error and
// a scripted lookup.
type scriptedPipelines struct {
	*fakePipelines
	createErr func(object map[string]any) error
	existing  func(name string) (map[string]any, error)
}

func (s *scriptedPipelines) Create(ctx context.Context, object map[string]any) (string, string, error) {
	if err := s.createErr(object); err != nil {
		return "", "", err
	}
	return s.fakePipelines.Create(ctx, object)
}

func (s *scriptedPipelines) Get(ctx context.Context, name string) (map[string]any, error) {
	return s.existing(name)
}

func TestNothingIsClaimedUntilTheRefreshCanRun(t *testing.T) {
	for name, change := range map[string]func(*harness){
		"fetch task": func(h *harness) { h.c.TaskEgress = func(context.Context) (string, error) { return "fetch", nil } },
		"unreadable task": func(h *harness) {
			h.c.TaskEgress = func(context.Context) (string, error) { return "", errors.New("forbidden") }
		},
		"no task reader":     func(h *harness) { h.c.TaskEgress = nil },
		"no settings":        func(h *harness) { h.c.RefreshSettings = func(context.Context) error { return errors.New("not found") } },
		"no settings reader": func(h *harness) { h.c.RefreshSettings = nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := refreshHarness(t)
			change(h)
			state, run := h.deliverMerge(t, "rest-villains", "rest-villains/pom.xml")
			// The merge is recorded and its run stays queued: an install that
			// publishes the settings after the chart loses no merge.
			if state != "delivery-refresh-not-ready" || run == nil || run.State != store.DeliveryQueued || h.order() != "" || len(h.pipelines.created) != 0 {
				t.Fatal(state, run, h.order())
			}
			fixed := refreshHarness(t)
			h.c.TaskEgress, h.c.RefreshSettings = fixed.c.TaskEgress, fixed.c.RefreshSettings
			if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-succeeded" {
				t.Fatal("the queued run is not delivered once ready", state, err)
			}
		})
	}
	// Without the refresh setting nothing is checked.
	off := refreshHarness(t)
	off.c.Settings.DependencyRefresh = false
	off.c.TaskEgress = nil
	if state, _ := off.deliverMerge(t, "rest-villains", "rest-villains/pom.xml"); state != "delivery-succeeded" {
		t.Fatal(state)
	}
}

// The fill compiles and packages the merged POMs outside the sandbox, so
// the installer enables the refresh only for a manifest whose verification
// protects them (project.Manifest.ProtectsPOMs). If the setting still
// reaches the controller, nothing is claimed — as for the readiness — and
// nothing is read from the cluster; a merge's run stays queued until the
// manifest or the setting is fixed, then it delivers.
func TestTheRefreshIsRefusedForAManifestThatProtectsNoPOM(t *testing.T) {
	h := refreshHarness(t)
	h.installed.ProtectsPOMs = false
	reads := 0
	h.c.TaskEgress = func(context.Context) (string, error) { reads++; return RepositoryManagerEgress, nil }
	state, run := h.deliverMerge(t, "rest-villains", "rest-villains/pom.xml")
	if state != "delivery-refresh-unprotected" || run == nil || run.State != store.DeliveryQueued || reads != 0 ||
		h.order() != "" || len(h.pipelines.created) != 0 {
		t.Fatal(state, run, reads, h.order())
	}
	h.installed.ProtectsPOMs = true
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-succeeded" {
		t.Fatal("the queued run is not delivered once the manifest protects its POMs", state, err)
	}
}

func TestRefreshReadinessIsCheckedAgainAfterTheClaim(t *testing.T) {
	h := refreshHarness(t)
	calls := 0
	h.c.TaskEgress = func(context.Context) (string, error) {
		calls++
		if calls > 1 {
			return "fetch", nil
		}
		return RepositoryManagerEgress, nil
	}
	state, run := h.deliverMerge(t, "rest-villains", "rest-villains/pom.xml")
	if state != "delivery-failed-dependency-refresh-failed" || run.Reason != "dependency-refresh-failed" || h.order() != "" {
		t.Fatal(state, h.order())
	}
}

func TestASharedKeyChangeNextToModuleCodeRefreshesEveryModule(t *testing.T) {
	h := refreshHarness(t)
	h.journal.addMerge("merge-"+strings.Repeat("a", 64), []string{"pom.xml", "rest-villains/src/main/java/Villain.java"}, nil)
	if _, err := h.c.PollOnce(context.Background()); err != nil && !errors.Is(err, ErrDeliveryFlow) {
		t.Fatal(err)
	}
	if h.journal.run("rest-villains") == nil || h.journal.run("rest-heroes") == nil {
		t.Fatal("the root pom change did not select every module")
	}
	// Without the refresh, or when the key change is inside a module path,
	// the selection is Plan's.
	inst := h.installed
	if got := h.c.plan(inst, []string{"rest-villains/pom.xml", "rest-villains/src/A.java"}, "", false); len(got) != 1 {
		t.Fatal("a module's own pom selected other modules", got)
	}
	h.c.Settings.DependencyRefresh = false
	if got := h.c.plan(inst, []string{"pom.xml", "rest-villains/src/A.java"}, "", false); len(got) != 1 {
		t.Fatal("the widening applied without the refresh", got)
	}
	h.c.Settings.DependencyRefresh = true
	if got := h.c.plan(inst, []string{"pom.xml", "rest-villains/src/A.java"}, "environment-mismatch", false); got[0].Reason != "environment-mismatch" {
		t.Fatal("a guard stop was lost", got)
	}
}

func TestATransientReadinessFailureAfterTheClaimIsRetried(t *testing.T) {
	h := refreshHarness(t)
	calls := 0
	h.c.TaskEgress = func(context.Context) (string, error) {
		calls++
		if calls == 2 {
			// The first read after the claim fails once.
			return "", errors.New("timeout")
		}
		return RepositoryManagerEgress, nil
	}
	if state, _ := h.deliverMerge(t, "rest-villains", "rest-villains/pom.xml"); state != "delivery-succeeded" || !strings.HasPrefix(h.order(), "dependency-refresh,") {
		t.Fatal("a transient readiness failure ended the run", state, h.order())
	}
}

func TestAnUnbuiltOlderKeyChangeIsRefreshedByTheRunThatCarriesIt(t *testing.T) {
	// A changed rest-villains/pom.xml, its run superseded by B, which only
	// changed code: B's tree carries A's dependencies.
	h := refreshHarness(t)
	h.journal.pending = true
	if state, _ := h.deliverMerge(t, "rest-villains", "rest-villains/src/main/java/Villain.java"); state != "delivery-succeeded" ||
		!strings.HasPrefix(h.order(), "dependency-refresh,dependency-refresh=succeeded,pipeline-run") {
		t.Fatal("the pending refresh was skipped", state, h.order())
	}
	// No obligation: the code-only merge builds at once.
	none := refreshHarness(t)
	if state, _ := none.deliverMerge(t, "rest-villains", "rest-villains/src/main/java/Villain.java"); state != "delivery-succeeded" || strings.Contains(none.order(), "dependency-refresh") {
		t.Fatal(state, none.order())
	}
	// A failed read sends nothing; the claim lapses.
	broken := refreshHarness(t)
	broken.journal.pendingErr = errors.New("db")
	if state, _ := broken.deliverMerge(t, "rest-villains", "rest-villains/src/main/java/Villain.java"); state != "delivery-claim-lost" || broken.order() != "" {
		t.Fatal(state, broken.order())
	}
	// Without the refresh setting the journal is not asked.
	off := refreshHarness(t)
	off.c.Settings.DependencyRefresh = false
	off.journal.pendingErr = errors.New("must not be read")
	if state, _ := off.deliverMerge(t, "rest-villains", "rest-villains/src/main/java/Villain.java"); state != "delivery-succeeded" {
		t.Fatal(state)
	}
}
