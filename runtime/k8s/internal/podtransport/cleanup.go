package podtransport

import (
	"context"
	"regexp"
	"time"
)

var cleanupPodName = regexp.MustCompile(`^executor-[a-f0-9-]{36}-[0-9]{1,2}$`)
var cleanupConfigName = regexp.MustCompile(`^assignment-[a-f0-9]{32}$`)

// CleanupAcknowledged has no execution capability. Inputs are immutable names
// and acknowledged UIDs from the controller ledger, never an issue or model.
// Namespace is fixed to the installation's isolated executor namespace.
func (c *Client) CleanupAcknowledged(ctx context.Context, namespace, podName, configName, podUID, configUID string) error {
	if namespace != "ai-sdlc-executors" || !cleanupPodName.MatchString(podName) || !cleanupConfigName.MatchString(configName) {
		return ErrTransport
	}
	return c.cleanupAcknowledged(ctx, namespace, podName, configName, podUID, configUID)
}

// CleanupReviewAcknowledged is exclusively the review ledger's recovery path.
// It cannot choose another namespace or delete an unacknowledged/replaced UID.
func (c *Client) CleanupReviewAcknowledged(ctx context.Context, podName, configName, podUID, configUID string) error {
	return c.cleanupAcknowledged(ctx, "ai-sdlc-reviewers", podName, configName, podUID, configUID)
}

func (c *Client) cleanupAcknowledged(ctx context.Context, namespace, podName, configName, podUID, configUID string) error {
	if c == nil || c.http == nil ||
		(podUID != "" && (!cleanupPodName.MatchString(podName) || !resourceUID.MatchString(podUID))) ||
		(configUID != "" && (!cleanupConfigName.MatchString(configName) || !resourceUID.MatchString(configUID))) {
		return ErrTransport
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	r := &Resources{client: c, binding: Binding{Namespace: namespace}}
	if podUID != "" {
		if err := r.remove(ctx, "pods", podName, podUID); err != nil {
			return err
		}
	}
	if configUID != "" {
		if err := r.remove(ctx, "configmaps", configName, configUID); err != nil {
			return err
		}
	}
	return nil
}

var reviewAssignment = regexp.MustCompile(`^[a-f0-9]{64}$`)
var reviewWorkItem = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

// ObserveReview reads the deterministic resource of an unresolved review
// create effect (begun, neither acknowledged nor known unsent) for its
// settled reconciliation (store.ReviewReconciliations): the config
// assignment-<digest prefix> or the pod executor-<work item>-1 in the fixed
// reviewer namespace. A 404 proves that nothing exists under the name
// (present false); a 200 names the object's UID, which cleanup then deletes
// exactly, but only an object that carries the run's identity: annotation
// ai-sdlc.io/assignment-sha256 equal to the run's assignment digest and
// label ai-sdlc.io/work-item equal to its work item (every reviewer workload
// carries both, executor.Compile). Any other answer is an error and leaves
// the effect unresolved. It never writes.
func (c *Client) ObserveReview(ctx context.Context, kind, name, workItem, assignment string) (uid string, present bool, err error) {
	if c == nil || c.http == nil || c.config == nil || !reviewAssignment.MatchString(assignment) || !reviewWorkItem.MatchString(workItem) {
		return "", false, ErrTransport
	}
	resource := ""
	switch kind {
	case "config":
		if name != "assignment-"+assignment[:32] {
			return "", false, ErrTransport
		}
		resource = "configmaps"
	case "pod":
		if name != "executor-"+workItem+"-1" {
			return "", false, ErrTransport
		}
		resource = "pods"
	default:
		return "", false, ErrTransport
	}
	r := &Resources{client: c, binding: Binding{Namespace: "ai-sdlc-reviewers"}}
	return r.observe(ctx, resource, name, func(labels, annotations map[string]string) bool {
		return annotations["ai-sdlc.io/assignment-sha256"] == assignment && labels["ai-sdlc.io/work-item"] == workItem
	})
}
