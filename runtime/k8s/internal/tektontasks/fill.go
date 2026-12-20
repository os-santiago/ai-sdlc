package tektontasks

import (
	"context"
	"regexp"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The CI dependency cache fill of a base revision (issues #1487 and #1511,
// docs/operations/repository-readiness.md) is a chain: the install-time warm
// fill first requests the verifier's deps-cache run of the revision (the
// chain's head, pipeline ai-sdlc-maven-dependency-cache), then one
// maven-dependencies run per tekton.modules entry (and its -browser variant)
// into the repository's shared CI cache claim at the same revision. The
// delivery controller's refresh runs the same maven-dependencies runs.
const (
	fillPipeline     = "ai-sdlc-maven-dependencies"
	fillHeadPipeline = "ai-sdlc-maven-dependency-cache"
	// maxFillListPages bounds each list of FillRuns (50 runs a page).
	maxFillListPages = 40
	// FillChainAnnotation carries the fill chain identity the warm
	// installer stamps on every maven-dependencies run of one fill
	// (tools/dependency_cache_warm_install.py CHAIN_ANNOTATION).
	FillChainAnnotation = "ai-sdlc.io/fill-chain"
)

var fillChain = regexp.MustCompile(`^[0-9a-f]{16}$`)

// Fill run states.
const (
	FillPending   = "pending"
	FillSucceeded = "succeeded"
	FillFailed    = "failed"
)

// FillRun is one observed run of a base revision's CI cache fill chain.
// PipelineRuns stay listed after they finish, so the finished runs are the
// fill's durable record for the revision: what was filled, what failed and
// when the last run completed.
type FillRun struct {
	Name string
	// Head marks the chain's deps-cache run; it fills the verifier's cache,
	// not the CI cache, and only announces the module runs that follow.
	Head bool
	// Pipeline and Target identify a module run: ai-sdlc-maven-dependencies
	// or its -browser variant, and the tekton.modules entry it filled.
	Pipeline string
	Target   string
	// Chain is the fill chain identity of a module run, "" when the run
	// carries none (an older installer, an operator fill, a delivery
	// refresh) or an invalid one.
	Chain     string
	State     string
	Created   time.Time
	Completed time.Time
}

// FillRuns lists the CI cache fill chain of base for repo in the CI
// namespace: the maven-dependencies runs (also the browser variant) of the
// revision that write the repository's shared CI cache claim, and the
// deps-cache runs of the revision. Verifier fills of a deps-<key> claim and
// runs of a repository whose label collides are not part of it. Runs being
// deleted are skipped. A list failure is returned: callers treat the
// observation as best effort.
func (d DynamicCluster) FillRuns(ctx context.Context, repo, base string) ([]FillRun, error) {
	if !repository.MatchString(repo) || !revision.MatchString(base) {
		return nil, ErrOutcome
	}
	claim := CacheClaim(repo)
	var runs []FillRun
	modules := "ai-sdlc.io/pipeline in (" + fillPipeline + "," + fillPipeline + "-browser),ai-sdlc.io/repository=" + labelValue(repo) + ",ai-sdlc.io/revision=" + base
	err := d.listPipelineRuns(ctx, modules, func(item unstructured.Unstructured) {
		name, _, _ := unstructured.NestedString(item.Object, "spec", "pipelineRef", "name")
		annotations := item.GetAnnotations()
		if (name != fillPipeline && name != fillPipeline+"-browser") || annotations["ai-sdlc.io/repository"] != repo ||
			item.GetLabels()["ai-sdlc.io/revision"] != base || workspaceClaim(item.Object, "maven-cache") != claim {
			return
		}
		run := fillRun(item)
		run.Pipeline, run.Target = name, annotations["ai-sdlc.io/target"]
		if chain := annotations[FillChainAnnotation]; fillChain.MatchString(chain) {
			run.Chain = chain
		}
		runs = append(runs, run)
	})
	if err != nil {
		return nil, err
	}
	// Tekton labels every PipelineRun with its pipeline; the deps-cache run
	// names its repository and revision only in its parameters.
	err = d.listPipelineRuns(ctx, "tekton.dev/pipeline="+fillHeadPipeline, func(item unstructured.Unstructured) {
		name, _, _ := unstructured.NestedString(item.Object, "spec", "pipelineRef", "name")
		if name != fillHeadPipeline || runParam(item.Object, "repository") != repo || runParam(item.Object, "revision") != base {
			return
		}
		run := fillRun(item)
		run.Head = true
		runs = append(runs, run)
	})
	if err != nil {
		return nil, err
	}
	return runs, nil
}

func (d DynamicCluster) listPipelineRuns(ctx context.Context, selector string, each func(unstructured.Unstructured)) error {
	options := metav1.ListOptions{Limit: 50, LabelSelector: selector}
	for page := 0; ; page++ {
		if page == maxFillListPages {
			return ErrOutcome
		}
		list, err := d.Client.Resource(pipelineRuns).Namespace(Namespace).List(ctx, options)
		if err != nil {
			return err
		}
		for _, item := range list.Items {
			if item.GetDeletionTimestamp() == nil {
				each(item)
			}
		}
		options.Continue = list.GetContinue()
		if options.Continue == "" {
			return nil
		}
	}
}

func fillRun(item unstructured.Unstructured) FillRun {
	run := FillRun{Name: item.GetName(), State: FillPending, Created: item.GetCreationTimestamp().Time}
	conditions, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
	for _, entry := range conditions {
		condition, _ := entry.(map[string]any)
		if condition["type"] != "Succeeded" {
			continue
		}
		switch condition["status"] {
		case "True":
			run.State = FillSucceeded
		case "False":
			run.State = FillFailed
		}
	}
	if run.State != FillPending {
		completed, _, _ := unstructured.NestedString(item.Object, "status", "completionTime")
		if t, err := time.Parse(time.RFC3339, completed); err == nil {
			run.Completed = t
		}
	}
	return run
}

func workspaceClaim(object map[string]any, workspace string) string {
	spaces, _, _ := unstructured.NestedSlice(object, "spec", "workspaces")
	for _, space := range spaces {
		ws, _ := space.(map[string]any)
		if ws["name"] == workspace {
			pvc, _, _ := unstructured.NestedString(ws, "persistentVolumeClaim", "claimName")
			return pvc
		}
	}
	return ""
}

func runParam(object map[string]any, name string) string {
	params, _, _ := unstructured.NestedSlice(object, "spec", "params")
	for _, entry := range params {
		p, _ := entry.(map[string]any)
		if p["name"] == name {
			value, _ := p["value"].(string)
			return value
		}
	}
	return ""
}
