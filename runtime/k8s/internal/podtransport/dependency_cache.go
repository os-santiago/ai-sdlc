package podtransport

import (
	"context"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	core "k8s.io/api/core/v1"
)

// Metadata of a sealed dependency cache claim. A trusted dependency task
// fills the cache in the CI namespace; tools/dependency_cache_install.py seal
// then hands the volume over to the verifier namespace as a claim that is
// labelled sealed from creation, so nothing there can write to it.
const (
	DependencyKeyAnnotation = "ai-sdlc.io/dependency-key"
	DependencyStateLabel    = "ai-sdlc.io/dependency-state"
	DependencySealed        = "sealed"
)

// CheckDependencyCache reports whether the verifier namespace holds the
// sealed, bound cache claim for key. It is read-only: the controller never
// creates, changes or deletes a cache, and a missing or unsealed cache stops
// the verification before any pod exists instead of leaving pods pending.
func (client *Client) CheckDependencyCache(ctx context.Context, key string) error {
	return client.checkSealedClaim(ctx, project.DependencyClaimName(key), key)
}

// CheckDependencyOverlay reports whether the verifier namespace holds the
// sealed, bound overlay claim for an overlay key
// (project.DependencyOverlayKey), with the same checks as a cache: the
// trusted resolution stage that fills an overlay hands it over the same way.
func (client *Client) CheckDependencyOverlay(ctx context.Context, key string) error {
	return client.checkSealedClaim(ctx, project.DependencyOverlayClaimName(key), key)
}

func (client *Client) checkSealedClaim(ctx context.Context, claim, key string) error {
	if client == nil || client.http == nil || client.config == nil || claim == "" {
		return ErrTransport
	}
	r := &Resources{client: client, binding: Binding{Namespace: VerifierNamespace}}
	raw, err := r.fetch(ctx, r.url("persistentvolumeclaims", claim), "application/json", 65536)
	if err != nil {
		return err
	}
	var pvc core.PersistentVolumeClaim
	if authority.DecodeStrict(raw, &pvc) != nil || pvc.Name != claim || pvc.Namespace != VerifierNamespace ||
		pvc.DeletionTimestamp != nil || pvc.Status.Phase != core.ClaimBound || pvc.Spec.VolumeName == "" ||
		pvc.Annotations[DependencyKeyAnnotation] != key || pvc.Labels[DependencyStateLabel] != DependencySealed ||
		len(pvc.Spec.AccessModes) == 0 {
		return ErrTransport
	}
	// Pods attach the claim read-only. A volume binds to this one claim
	// only, so no pod outside the verifier namespace can mount it. The three
	// runs of a verification share it concurrently: ReadWriteOncePod (or an
	// unknown mode) would leave runs pending, so only ReadOnlyMany,
	// ReadWriteMany and ReadWriteOnce (node-local storage) are accepted.
	for _, mode := range pvc.Spec.AccessModes {
		if mode != core.ReadOnlyMany && mode != core.ReadWriteMany && mode != core.ReadWriteOnce {
			return ErrTransport
		}
	}
	return nil
}
