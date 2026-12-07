package verificationflow

import (
	"context"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// dependencyStop names why a manifest with verification.dependencies could
// not use a cache. Both stop the verification before any effect.
type dependencyStop string

const (
	// The base tree's dependency key could not be computed.
	stopDependencyKey dependencyStop = "dependencies-key"
	// No sealed, bound cache claim exists for the key: fill and seal the
	// cache for the base revision (docs/operations/dependency-cache.md).
	stopDependencyUnavailable dependencyStop = "dependencies-unavailable"
)

func (s dependencyStop) Error() string { return string(s) }

// dependencyCache returns the sealed cache claim the runs mount, or "" for a
// manifest without dependencies. The key covers only the base tree: the
// cross tree adds test files, and the only key-file change a candidate can
// make without being refused as a harness change is a dependency version
// update of a pom.xml (repositorytests.Change.VersionOnly), whose new
// releases come from its overlay (dependencyOverlay) or not at all.
func dependencyCache(ctx context.Context, client *podtransport.Client, v project.Verification, base workspacebundle.Bundle) (string, error) {
	if v.Dependencies == nil {
		return "", nil
	}
	key, ok := treeDependencyKey(v, base)
	if !ok {
		return "", stopDependencyKey
	}
	if client.CheckDependencyCache(ctx, key) != nil {
		return "", stopDependencyUnavailable
	}
	return project.DependencyClaimName(key), nil
}

func treeDependencyKey(v project.Verification, tree workspacebundle.Bundle) (string, bool) {
	files := make([]project.DependencyFile, 0, len(tree.Files))
	for _, f := range tree.Files {
		files = append(files, project.DependencyFile{Path: f.Path, Data: f.Data})
	}
	return v.DependencyKey(files)
}

// dependencyOverlay returns the sealed overlay claim the candidate run mounts
// at dependencies.overlayPath, or "". It is the interface to the trusted
// resolution stage (epic #1035 step 2), which resolves a candidate's
// dependency version update through the repository manager without running
// candidate code and seals the releases it fetched as the claim
// project.DependencyOverlayClaimName(project.DependencyOverlayKey(base key,
// candidate key)) in the verifier namespace, labelled and annotated like a
// cache.
//
// An overlay is optional: without overlayPath, without a key-file change,
// or without a sealed, bound claim (also when the claim cannot be read), the
// candidate runs with the base cache only, so a release missing from it
// fails offline and the candidate is refused (candidate-failed). That is the
// safe side, so a missing overlay never stops the verification.
func dependencyOverlay(ctx context.Context, client *podtransport.Client, v project.Verification, base, candidate workspacebundle.Bundle) string {
	if v.Dependencies == nil || v.Dependencies.OverlayPath == "" {
		return ""
	}
	baseKey, ok := treeDependencyKey(v, base)
	if !ok {
		return ""
	}
	candidateKey, ok := treeDependencyKey(v, candidate)
	if !ok {
		return ""
	}
	key, ok := project.DependencyOverlayKey(baseKey, candidateKey)
	if !ok || client.CheckDependencyOverlay(ctx, key) != nil {
		return ""
	}
	return project.DependencyOverlayClaimName(key)
}
