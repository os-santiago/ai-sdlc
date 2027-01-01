package deliveryflow

import (
	"context"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// Dependency refresh (epic #1035 step 4, docs/operations/delivery-controller.md
// #dependency-refresh). A merge whose verified changed paths touch dependency
// key files (the manifest's verification.dependencies.keyGlobs, or the Maven
// defaults) may need releases the repository's shared Tekton Maven cache does
// not hold yet; maven-image and later build_test runs are offline against
// that cache. With delivery.dependencyRefresh (set only with a repository
// manager, so the dependency Task resolves through it alone), the controller
// runs the reviewed fill pipelines on the merged revision before packaging:
// ai-sdlc-maven-dependencies, then ai-sdlc-maven-dependencies-browser for a
// browser module, mirroring tools/tekton_ci_run.py render_runs. Each is one
// journaled effect, created under a name derived from the run and reconciled
// by name after a lost response, bounded by Settings.RefreshTimeout. The
// merged revision is trusted the way the base head is: the run's merged
// record was verified again (signed authority, digests) at claim time, so it
// is reviewed code that entered the base branch, and the fill only adds
// artifacts to the cache.
const (
	DependencyPipeline        = "ai-sdlc-maven-dependencies"
	DependencyBrowserPipeline = "ai-sdlc-maven-dependencies-browser"
	paramServices             = "services"
	paramMavenArgs            = "maven-args"
	paramMirror               = "maven-mirror-url"
	paramResolution           = "resolution"
	// resolutionNoTests skips the test phase by default and resolves the
	// test-time artifacts explicitly (task-maven-dependencies.yaml).
	resolutionNoTests = "no-tests"
	// RepositoryManagerEgress is the egress label of the installed
	// maven-dependencies Task in repository-manager mode.
	RepositoryManagerEgress = "repository-manager"
)

// RefreshRequest is one cache fill of one delivery module at one merged
// revision, with the module's reviewed tekton.modules entry.
type RefreshRequest struct {
	Name       string
	RunID      string
	Repository string
	Revision   string
	// Module names the delivery module (the run's target label).
	Module string
	// Path is the module directory the fill resolves: a tekton.modules key,
	// "." for a root module. Empty: Module.
	Path      string
	Services  []string
	MavenArgs []string
	// Browser runs the -browser variant (the Playwright image's Maven).
	Browser bool
}

// RefreshRunName derives the PipelineRun name of a delivery run's refresh.
func RefreshRunName(runID string, browser bool) string {
	prefix := "delivery-deps-"
	if browser {
		prefix = "delivery-depsb-"
	}
	return prefix + strings.TrimPrefix(runID, "delivery-")[:24]
}

func (r RefreshRequest) pipeline() string {
	if r.Browser {
		return DependencyBrowserPipeline
	}
	return DependencyPipeline
}

// directory is the module directory the fill resolves.
func (r RefreshRequest) directory() string {
	if r.Path != "" {
		return r.Path
	}
	return r.Module
}

func (r RefreshRequest) validate() error {
	if !dnsLabel.MatchString(r.Name) || len(r.Name) > 40 || !strings.HasPrefix(r.RunID, "delivery-") || len(r.RunID) < len("delivery-")+40 ||
		!repoPattern.MatchString(r.Repository) || !sha40.MatchString(r.Revision) || !dnsLabel.MatchString(r.Module) ||
		!project.TektonTargetPath(r.directory(), true) || !project.TektonServiceList(r.Services) || !project.TektonMavenArgs(r.MavenArgs) {
		return ErrPipeline
	}
	return nil
}

// PipelineRun renders the refresh: the reviewed fill pipeline by reference,
// the token-free runner account, restricted pods, a fresh source claim, the
// repository's own Maven cache writable, no mirror URL (the installed Task
// resolves through the repository manager's settings), and the no-tests
// resolution: Maven compiles and packages the merged revision with the test
// phase skipped by default and resolves the test-time artifacts explicitly.
// Whatever the merged build binds to compile and package still runs, which
// can include repository code (build plugins and extensions, Quarkus
// augmentation, reactor-built annotation processors), with egress to the
// manager only, outside the sandbox (whose runtime class has no network);
// the boundary is that POMs are key files a candidate can change only by
// release version bumps of declared dependencies. Admission
// in ai-sdlc-ci (the catalog policy and the chart's delivery controller
// policy) refuses any other shape.
func (r RefreshRequest) PipelineRun() (map[string]any, error) {
	if r.validate() != nil {
		return nil, ErrPipeline
	}
	pod := map[string]any{"automountServiceAccountToken": false, "securityContext": tektontasks.PodSecurityContext()}
	param := func(name string, value any) map[string]any { return map[string]any{"name": name, "value": value} }
	args := make([]any, len(r.MavenArgs))
	for i, arg := range r.MavenArgs {
		args[i] = arg
	}
	label := strings.Trim(strings.ReplaceAll(strings.ToLower(r.Repository), "/", "."), "._-")
	if len(label) > 63 {
		label = strings.Trim(label[:63], "._-")
	}
	return map[string]any{
		"apiVersion": "tekton.dev/v1", "kind": "PipelineRun",
		"metadata": map[string]any{
			"name": r.Name, "namespace": tektontasks.Namespace,
			"labels": map[string]any{"app.kubernetes.io/part-of": "ai-sdlc", "ai-sdlc.io/pipeline": r.pipeline(),
				"ai-sdlc.io/repository": label, "ai-sdlc.io/revision": r.Revision, "ai-sdlc.io/target": r.Module,
				"ai-sdlc.io/delivery-run": strings.TrimPrefix(r.RunID, "delivery-")[:40]},
			"annotations": map[string]any{"ai-sdlc.io/repository": r.Repository, "ai-sdlc.io/target": r.Module},
		},
		"spec": map[string]any{
			"pipelineRef": map[string]any{"name": r.pipeline()},
			"params": []any{param(paramRepository, r.Repository), param(paramRevision, r.Revision), param(paramModule, r.directory()),
				param(paramServices, strings.Join(r.Services, ",")), param(paramMavenArgs, args), param(paramMirror, ""),
				param(paramResolution, resolutionNoTests)},
			"timeouts":        map[string]any{"pipeline": pipelineTimeout},
			"taskRunTemplate": map[string]any{"serviceAccountName": tektontasks.ServiceAccount, "podTemplate": pod},
			"workspaces": []any{
				map[string]any{"name": "source", "volumeClaimTemplate": tektontasks.WorkspaceClaimTemplate(sourceClaimSize)},
				map[string]any{"name": "maven-cache", "persistentVolumeClaim": map[string]any{
					"claimName": tektontasks.CacheClaim(strings.ToLower(r.Repository))}},
			},
		},
	}, nil
}

// ownedRefresh reports that a PipelineRun is the one this refresh creates.
func ownedRefresh(object map[string]any, r RefreshRequest) bool {
	metadata, _ := object["metadata"].(map[string]any)
	labels, _ := metadata["labels"].(map[string]any)
	spec, _ := object["spec"].(map[string]any)
	ref, _ := spec["pipelineRef"].(map[string]any)
	return metadata["name"] == r.Name && labels["ai-sdlc.io/delivery-run"] == strings.TrimPrefix(r.RunID, "delivery-")[:40] &&
		labels["ai-sdlc.io/revision"] == r.Revision && ref["name"] == r.pipeline()
}

// NeedsRefresh reports whether a merge's verified changed paths call for a
// dependency refresh: the setting is on and a path matches a key glob.
func NeedsRefresh(enabled bool, globs, changed []string) bool {
	return enabled && project.MatchesAnyGlob(globs, changed)
}

// refresh fills the shared Maven cache for the module at the merged
// revision, the plain pipeline then, for a browser module, the -browser
// variant, each waited for. It returns "" when the run continues, or the
// terminal state.
func (c *Controller) refresh(ctx context.Context, inst Installed, module project.DeliveryModule, run *store.DeliveryRun) (string, error) {
	// The fill targets the module directory (a root module's "."), the
	// tekton.modules key its entry is declared under.
	entry, ok := inst.Tekton[module.Source()]
	if !ok {
		// Manifest validation requires a tekton.modules entry for every
		// delivery module; without one nothing was sent.
		return c.finish(ctx, run, store.DeliveryFailed, "dependency-refresh-failed", "")
	}
	// Fail closed unless the installed fill Task resolves through the
	// repository manager and its settings are published (read-only gets): a
	// Task left in the public-HTTPS mode, or an unreadable one, never runs.
	// PollOnce checked the same before the claim; this re-check covers a
	// change since.
	// A failed read is tried again within a bound while the claim is live,
	// so one API blip does not end the merge's only run; a Task really out
	// of repository-manager mode still fails after the attempts.
	ready := false
	for attempt := 0; attempt < readinessAttempts && !ready; attempt++ {
		if attempt > 0 && (c.sleep(ctx, c.settings().Poll) != nil || c.renew(ctx, run) != nil) {
			return "claim-lost", ErrDeliveryFlow
		}
		ready = c.refreshReady(ctx)
	}
	if !ready {
		c.log("delivery-dependency-refresh-refused not-ready")
		return c.finish(ctx, run, store.DeliveryFailed, "dependency-refresh-failed", "")
	}
	variants := []bool{false}
	if entry.Browser {
		variants = append(variants, true)
	}
	for _, browser := range variants {
		kind := store.EffectDependencyRefresh
		if browser {
			kind = store.EffectDependencyRefreshBrowser
		}
		request := RefreshRequest{Name: RefreshRunName(run.ID, browser), RunID: run.ID, Repository: run.Repository, Revision: run.SourceSHA,
			Module: module.Name, Path: module.Source(), Services: entry.Services, MavenArgs: entry.MavenArgs, Browser: browser}
		if state, err := c.refreshOnce(ctx, run, kind, request); state != "" {
			return state, err
		}
	}
	c.log("delivery-dependency-refreshed module=" + module.Name + " revision=" + run.SourceSHA[:12])
	return "", nil
}

// refreshOnce runs one fill pipeline to its outcome.
func (c *Controller) refreshOnce(ctx context.Context, run *store.DeliveryRun, kind string, request RefreshRequest) (string, error) {
	s := c.settings()
	object, err := request.PipelineRun()
	if err != nil {
		return c.finish(ctx, run, store.DeliveryFailed, "dependency-refresh-failed", "")
	}
	if err := c.Journal.BeginDeliveryEffect(ctx, run, kind, store.DeliveryIntent{ResourceName: request.Name}); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	fail := func(diagnostic, uid string) (string, error) {
		if c.complete(ctx, run, kind, store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: diagnostic, ResourceUID: validUID(uid)}) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.finish(ctx, run, store.DeliveryFailed, diagnostic, "")
	}
	call, cancel := bounded(ctx)
	name, uid, err := c.Pipelines.Create(call, object)
	cancel()
	if err != nil && !confirmedRefusal(err) {
		// The response was lost: reconcile the deterministic name.
		call, cancel := bounded(ctx)
		existing, getErr := c.Pipelines.Get(call, request.Name)
		cancel()
		switch {
		case getErr == nil && ownedRefresh(existing, request):
			name, uid, err = request.Name, runUIDOf(existing), nil
		case apierrors.IsNotFound(getErr):
			// Confirmed absent: the create did not happen.
		default:
			// Unknown: a fill may be running. It only adds artifacts to
			// the cache and changes no production state, but the outcome is
			// unknown, so the intent stays open for a person.
			return c.finish(ctx, run, store.DeliveryQuarantined, "uncertain", "")
		}
	}
	if err != nil || name != request.Name {
		return fail("dependency-refresh-failed", "")
	}
	deadline := c.now().Add(s.RefreshTimeout)
	for {
		call, cancel := bounded(ctx)
		current, err := c.Pipelines.Get(call, name)
		cancel()
		if err == nil {
			outcome, done, err := ObserveImageRun(current)
			if done {
				// The fill passed: the pipeline succeeded at the requested
				// commit and Maven exited 0 (test failures are ignored by
				// the task; a resolution failure is not).
				if err != nil || !outcome.Succeeded || !outcome.Passed || outcome.Commit != run.SourceSHA || outcome.Name != name || outcome.Image != "" {
					return fail("dependency-refresh-failed", uid)
				}
				if c.complete(ctx, run, kind, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, ResourceUID: validUID(uid)}) != nil {
					return "claim-lost", ErrDeliveryFlow
				}
				return "", nil
			}
		}
		if !c.now().Before(deadline) {
			// The pipeline keeps its own 1h timeout; the controller cannot
			// cancel it (no patch), so the run ends here.
			return fail("dependency-refresh-timeout", uid)
		}
		if c.sleep(ctx, s.Poll) != nil || c.renew(ctx, run) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
	}
}

// readinessAttempts bounds the readiness reads after the claim.
const readinessAttempts = 3

// defaultRefreshTimeout bounds one fill (its pipeline has a 1h timeout).
const defaultRefreshTimeout = 70 * time.Minute

// refreshReady reports that a refresh can run: the installed fill Task in
// repository-manager mode and the manager's consumer settings published.
func (c *Controller) refreshReady(ctx context.Context) bool {
	if c.TaskEgress == nil || c.RefreshSettings == nil {
		return false
	}
	call, cancel := bounded(ctx)
	egress, err := c.TaskEgress(call)
	cancel()
	if err != nil || egress != RepositoryManagerEgress {
		return false
	}
	call, cancel = bounded(ctx)
	err = c.RefreshSettings(call)
	cancel()
	return err == nil
}

// plan is Plan, widened for the dependency refresh: a merge that changes a
// dependency key file outside every module's paths (the root pom.xml next
// to one module's code, for example) can change every module's dependency
// set, so it selects every module, and each module's run refreshes its
// cache before its image. Without the refresh, Plan alone decides.
func (c *Controller) plan(inst Installed, changed []string, guard string, noPaths bool) []store.DeliveryPlan {
	if c.Settings.DependencyRefresh && guard == "" && !noPaths && sharedKeyChange(inst, changed) {
		return Plan(inst.Delivery, []string{sharedKeyPlaceholder}, guard, noPaths)
	}
	return Plan(inst.Delivery, changed, guard, noPaths)
}

// sharedKeyPlaceholder stands for a shared change: a clean path that no
// module glob matches, so Plan's "a change no module path matches selects
// every module" rule selects them all (module plan length checks included).
const sharedKeyPlaceholder = ".ai-sdlc-shared-dependency-change"

// sharedKeyChange reports a changed dependency key file that no delivery
// module's paths match.
func sharedKeyChange(inst Installed, changed []string) bool {
	for _, file := range changed {
		if !project.MatchesAnyGlob(inst.DependencyGlobs, []string{file}) {
			continue
		}
		owned := false
		for _, module := range inst.Delivery.Modules {
			owned = owned || project.MatchesAnyGlob(module.Paths, []string{file})
		}
		if !owned {
			return true
		}
	}
	return false
}
