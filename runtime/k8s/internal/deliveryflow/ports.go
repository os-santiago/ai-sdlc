// Package deliveryflow is the delivery controller's deterministic outer loop
// (docs/operations/delivery-controller.md): for each verified merged record
// of the installed repository it selects the modules the change touched,
// builds each into an image with the reviewed Tekton pipeline
// ai-sdlc-maven-image, verifies the pushed image in the pinned delivery
// registry, records an unsigned release, patches the module's production
// Deployment conditionally, verifies the rollout by pod image digest, runs
// HTTP smoke checks (and, with delivery.soakSeconds, keeps them and the
// pods' restart and readiness state for a soak window), and rolls back at
// most once when the rollout, the smoke checks or the soak fail. A module
// with a quarantined run is held (no claim) until an operator clears the
// quarantine. With the installation's optional approval gate, a released run
// waits before its patch, holding no claim, until an operator approves it
// or its deadline passes. An operator's armed failure drill turns the next
// passing smoke check of its module into a recorded drill failure that takes
// the same rollback. No model is involved and no issue content is read.
//
// Every effect is journaled (store, migration 0052) as an intent under the
// run's live claim before it is sent, and completed once with its outcome.
package deliveryflow

import (
	"context"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Journal is the delivery journal (*store.DB implements it).
type Journal interface {
	UndeliveredMerges(ctx context.Context, repository string, since time.Time, limit int, exclude ...string) ([]string, error)
	ReadDeliverySource(ctx context.Context, mergeID string) (store.MergedBuildSource, []string, error)
	EnqueueDelivery(ctx context.Context, source store.MergedBuildSource, plans []store.DeliveryPlan) error
	ClaimDelivery(ctx context.Context, lease time.Duration) (store.DeliveryRun, bool, error)
	RenewDelivery(ctx context.Context, run *store.DeliveryRun, lease time.Duration) error
	AdvanceDelivery(ctx context.Context, run *store.DeliveryRun, stage string) error
	BeginDeliveryEffect(ctx context.Context, run *store.DeliveryRun, kind string, intent store.DeliveryIntent) error
	CompleteDeliveryEffect(ctx context.Context, run *store.DeliveryRun, kind string, outcome store.DeliveryOutcome) error
	FinishDelivery(ctx context.Context, run *store.DeliveryRun, state, reason, cause string) error
	RecoverDeliveries(ctx context.Context) (int, error)
	// DeliveryRefreshPending reports an earlier run of the module that may
	// have left a dependency refresh undone (superseded or failed before its
	// image was built).
	DeliveryRefreshPending(ctx context.Context, run *store.DeliveryRun) (bool, error)
	// DeliveryQuarantines lists the quarantined runs that still block their
	// module (ClaimDelivery claims no run of such a module).
	DeliveryQuarantines(ctx context.Context, repository string) ([]store.DeliveryQuarantine, error)
	// HoldDelivery parks the live run, with its approval effect recorded,
	// as awaiting-approval (no claim).
	HoldDelivery(ctx context.Context, run *store.DeliveryRun) error
	// ResumeDelivery claims a held run that was approved or whose hold is
	// older than timeout (DeliveryRun.Approval says which).
	ResumeDelivery(ctx context.Context, lease, timeout time.Duration) (store.DeliveryRun, bool, error)
	// DeliveryApprovals lists the runs held for approval.
	DeliveryApprovals(ctx context.Context, repository string) ([]store.DeliveryApprovalHold, error)
	// InjectDeliveryDrill consumes an operator's armed failure drill of the
	// live run's module once its real smoke checks passed, recording the
	// drill's use and a failed drill effect (drill-smoke-failed) in one
	// transaction; false with nothing written when no drill is armed.
	InjectDeliveryDrill(ctx context.Context, run *store.DeliveryRun) (string, bool, error)
}

// Pipelines creates and reads PipelineRuns in the CI namespace; the
// controller's identity may do nothing else there (no cancel, no TaskRuns).
// tektontasks.DynamicCluster implements it.
type Pipelines interface {
	Create(ctx context.Context, object map[string]any) (name, uid string, err error)
	Get(ctx context.Context, name string) (map[string]any, error)
}

// ImageFacts is what the registry serves for a released image.
type ImageFacts struct {
	// TagDigest is the manifest digest ("sha256:<hex>") the module's
	// revision tag resolves to.
	TagDigest string
	// Revision is the image's org.opencontainers.image.revision label,
	// read from the configuration of the manifest fetched by digest.
	Revision string
}

// Registry reads image facts from the pinned delivery registry only.
type Registry interface {
	Inspect(ctx context.Context, image, tag string) (ImageFacts, error)
}

// Container is one container of a Deployment's pod template.
type Container struct {
	Name, Image string
}

// Deployment is the observed state of a production Deployment.
type Deployment struct {
	UID                 string
	Generation          int64
	ObservedGeneration  int64
	Replicas            int32
	UpdatedReplicas     int32
	ReadyReplicas       int32
	AvailableReplicas   int32
	UnavailableReplicas int32
	// ProgressDeadlineExceeded is the Progressing=False condition.
	ProgressDeadlineExceeded bool
	Selector                 map[string]string
	Containers               []Container
}

// PodContainer is one container status of a pod.
type PodContainer struct {
	Name, ImageID string
	Ready         bool
	// RestartCount is the container's restart count; the production soak
	// fails when it grows.
	RestartCount int32
}

// Pod is one pod selected by a Deployment.
type Pod struct {
	Name string
	// UID tells a pod from a later one under the same name.
	UID         string
	Ready       bool
	Terminating bool
	Containers  []PodContainer
}

// Cluster reads and conditionally patches Deployments, and lists pods, in
// the production namespace.
type Cluster interface {
	GetDeployment(ctx context.Context, namespace, name string) (Deployment, error)
	// PatchDeployment applies a JSON Patch and returns the patched object
	// from the API server's answer; ErrPrecondition reports a patch the
	// API server refused (a failed test operation or a conflict), so
	// nothing changed.
	PatchDeployment(ctx context.Context, namespace, name string, patch []byte) (Deployment, error)
	ListPods(ctx context.Context, namespace string, selector map[string]string) ([]Pod, error)
}

// Prober performs one bounded HTTP GET and returns the status code.
type Prober interface {
	Get(ctx context.Context, url string) (int, error)
}
