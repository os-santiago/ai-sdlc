package tektontasks

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// FillRunning finds pending CI cache writers rendered by the warm installer.
// Repository labels can collide and verifier fills use a different claim.
func (d DynamicCluster) FillRunning(ctx context.Context, repo, base string) (bool, error) {
	if !repository.MatchString(repo) || !revision.MatchString(base) {
		return false, ErrOutcome
	}
	const pipeline = "ai-sdlc-maven-dependencies"
	options := metav1.ListOptions{Limit: 50, LabelSelector: "ai-sdlc.io/pipeline in (" + pipeline + "," + pipeline + "-browser),ai-sdlc.io/repository=" + labelValue(repo) + ",ai-sdlc.io/revision=" + base}
	claim := CacheClaim(repo)
	for {
		list, err := d.Client.Resource(pipelineRuns).Namespace(Namespace).List(ctx, options)
		if err != nil {
			return false, err
		}
		for _, item := range list.Items {
			name, _, _ := unstructured.NestedString(item.Object, "spec", "pipelineRef", "name")
			if (name != pipeline && name != pipeline+"-browser") || item.GetAnnotations()["ai-sdlc.io/repository"] != repo {
				continue
			}
			if _, done, _ := observe(item.Object); done {
				continue
			}
			spaces, _, _ := unstructured.NestedSlice(item.Object, "spec", "workspaces")
			for _, space := range spaces {
				ws, _ := space.(map[string]any)
				pvc, _, _ := unstructured.NestedString(ws, "persistentVolumeClaim", "claimName")
				if ws["name"] == "maven-cache" && pvc == claim {
					return true, nil
				}
			}
		}
		options.Continue = list.GetContinue()
		if options.Continue == "" {
			return false, nil
		}
	}
}
