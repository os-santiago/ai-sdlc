package execution

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/deliveryflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The delivery controller against the real journal, with fake CI, registry,
// cluster and HTTP: every guard ends in the recorded state the plan names.

const flowRegistry = "registry.ai-sdlc-delivery.svc.cluster.local:5000"

type flowCI struct{ image string }

func (p *flowCI) Create(_ context.Context, object map[string]any) (string, string, error) {
	return object["metadata"].(map[string]any)["name"].(string), store.NewID(), nil
}

func (p *flowCI) Get(_ context.Context, name string) (map[string]any, error) {
	summary := `{"module":"m","mavenExitCode":0,"reports":0,"tests":0,"failures":0,"errors":0,"skipped":0,"failingTests":[],"compilerErrors":[],"missingDependencies":false,"truncated":false}`
	return map[string]any{"metadata": map[string]any{"name": name},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Succeeded", "status": "True"}},
			"results": []any{map[string]any{"name": "commit", "value": strings.Repeat("d", 40)}, map[string]any{"name": "summary", "value": summary},
				map[string]any{"name": "image", "value": p.image}}}}, nil
}

type flowRegistryFake struct{ facts deliveryflow.ImageFacts }

func (r flowRegistryFake) Inspect(context.Context, string, string) (deliveryflow.ImageFacts, error) {
	return r.facts, nil
}

type flowCluster struct {
	image, running string
	generation     int64
	patches        int
	refuse         func(n int) bool
	ready          func(image string) bool
}

func (c *flowCluster) GetDeployment(context.Context, string, string) (deliveryflow.Deployment, error) {
	ready := c.ready == nil || c.ready(c.image)
	d := deliveryflow.Deployment{UID: "7a2b3c4d-5e6f-4a1b-9c2d-3e4f5a6b7c8d", Generation: c.generation, ObservedGeneration: c.generation, Replicas: 1,
		ReadyReplicas: 1, AvailableReplicas: 1, Selector: map[string]string{"app": "rest-villains"}, Containers: []deliveryflow.Container{{Name: "rest-villains", Image: c.image}}}
	if ready {
		d.UpdatedReplicas = 1
		c.running = c.image[strings.LastIndex(c.image, "sha256:")+len("sha256:"):]
	}
	return d, nil
}

func (c *flowCluster) PatchDeployment(ctx context.Context, ns, name string, patch []byte) (deliveryflow.Deployment, error) {
	n := c.patches
	c.patches++
	if c.refuse != nil && c.refuse(n) {
		return deliveryflow.Deployment{}, deliveryflow.ErrPrecondition
	}
	var ops []map[string]any
	_ = json.Unmarshal(patch, &ops)
	if ops[len(ops)-2]["value"] != c.image || ops[1]["value"] != float64(c.generation) {
		return deliveryflow.Deployment{}, deliveryflow.ErrPrecondition
	}
	c.image, c.generation = ops[len(ops)-1]["value"].(string), c.generation+1
	return c.GetDeployment(ctx, ns, name)
}

func (c *flowCluster) ListPods(context.Context, string, map[string]string) ([]deliveryflow.Pod, error) {
	return []deliveryflow.Pod{{Ready: true, Containers: []deliveryflow.PodContainer{{Name: "rest-villains", ImageID: "x@sha256:" + c.running}}}}, nil
}

type flowProber struct {
	cluster *flowCluster
	healthy func(running string) bool
}

func (p flowProber) Get(context.Context, string) (int, error) {
	if p.healthy == nil || p.healthy(p.cluster.running) {
		return 200, nil
	}
	return 503, nil
}

func TestDeliveryControllerGuardsAgainstTheRealJournal(t *testing.T) {
	newDigest := strings.Repeat("c", 64)
	newImage := flowRegistry + "/rest-villains@sha256:" + newDigest
	oldImage := flowRegistry + "/rest-villains@sha256:" + strings.Repeat("1", 64)
	for _, c := range []struct {
		name        string
		environment string
		facts       deliveryflow.ImageFacts
		refuse      func(int) bool
		ready       func(string) bool
		healthy     func(string) bool
		state       string
		reason      string
		cause       string
		patches     int
	}{
		{name: "delivered", state: store.DeliverySucceeded, patches: 1},
		{name: "environment mismatch", environment: "ai-sdlc-staging", state: store.DeliveryStopped, reason: "environment-mismatch"},
		{name: "digest mismatch", facts: deliveryflow.ImageFacts{TagDigest: "sha256:" + strings.Repeat("0", 64), Revision: strings.Repeat("d", 40)},
			state: store.DeliveryFailed, reason: "digest-mismatch"},
		{name: "patch precondition", refuse: func(int) bool { return true }, state: store.DeliveryFailed, reason: "patch-precondition", patches: 1},
		{name: "rollout timeout", ready: func(image string) bool { return image != newImage }, state: store.DeliveryFailed, reason: "rolled-back",
			cause: "rollout-timeout", patches: 2},
		{name: "smoke failure", healthy: func(running string) bool { return running != newDigest }, state: store.DeliveryFailed, reason: "rolled-back",
			cause: "smoke-failed", patches: 2},
		{name: "rollback failure", healthy: func(running string) bool { return running != newDigest }, refuse: func(n int) bool { return n == 1 },
			state: store.DeliveryQuarantined, reason: "rollback-uncertain", cause: "smoke-failed", patches: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newDeliveryFixture(t)
			ctx := context.Background()
			facts := c.facts
			if facts == (deliveryflow.ImageFacts{}) {
				facts = deliveryflow.ImageFacts{TagDigest: "sha256:" + newDigest, Revision: d.source.SourceSHA}
			}
			environment := c.environment
			if environment == "" {
				environment = "ai-sdlc-production"
			}
			cluster := &flowCluster{image: oldImage, generation: 2, refuse: c.refuse, ready: c.ready}
			_, paths, err := d.delivery.ReadDeliverySource(ctx, d.mergeID)
			if err != nil || len(paths) == 0 {
				t.Fatal(paths, err)
			}
			installed := deliveryflow.Installed{Repository: d.source.Repository, Environment: environment, Delivery: project.Delivery{
				Namespace: "ai-sdlc-production", Registry: flowRegistry, BaseImage: flowRegistry + "/base@sha256:" + strings.Repeat("e", 64),
				RolloutSeconds: 30, SmokeSeconds: 10, Modules: []project.DeliveryModule{{Name: "rest-villains", Paths: []string{"**"},
					Deployment: "rest-villains", Container: "rest-villains", Port: 8084, Smoke: []string{"/q/health/ready"}}}}}
			clock := time.Now()
			controller := &deliveryflow.Controller{Journal: d.delivery, Load: func() (deliveryflow.Installed, error) { return installed, nil },
				Pipelines: &flowCI{image: newImage}, Registry: flowRegistryFake{facts}, Cluster: cluster, Prober: flowProber{cluster: cluster, healthy: c.healthy},
				Settings: deliveryflow.Settings{Registry: flowRegistry, RegistryAddress: "10.96.200.50:5000", RuntimeClass: "ai-sdlc-offline", Poll: 5 * time.Second},
				Now:      func() time.Time { return clock },
				Sleep:    func(_ context.Context, step time.Duration) error { clock = clock.Add(step); return nil }}
			if _, err := controller.PollOnce(ctx); err != nil {
				t.Fatal(err)
			}
			state, err := d.delivery.ReadDeliveryRun(ctx, store.DeliveryRunID(d.mergeID, "rest-villains"))
			if err != nil || state.State != c.state || state.Reason != c.reason || state.Cause != c.cause || cluster.patches != c.patches {
				t.Fatal(state, cluster.patches, err)
			}
			effects, err := d.delivery.ReadDeliveryEffects(ctx, store.DeliveryRunID(d.mergeID, "rest-villains"))
			if err != nil {
				t.Fatal(err)
			}
			rollbacks := 0
			for _, e := range effects {
				if e.Kind == store.EffectRollback {
					rollbacks++
				}
				if e.Kind == store.EffectRelease && e.Outcome == store.OutcomeSucceeded {
					var release deliveryflow.Release
					if json.Unmarshal(e.Record, &release) != nil || release.Signed || release.Image != newImage || release.SourceSHA != d.source.SourceSHA {
						t.Fatal("release record", string(e.Record))
					}
				}
			}
			if rollbacks > 1 || (c.cause != "") != (rollbacks == 1) {
				t.Fatal("rollbacks", rollbacks, effects)
			}
			if again, err := controller.PollOnce(ctx); err != nil || again != "delivery-idle" {
				t.Fatal("the merge was delivered twice", again, err)
			}
		})
	}
}
