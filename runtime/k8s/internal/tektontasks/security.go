package tektontasks

import "os"

// PlatformOpenShift selects the OpenShift pod security for the catalog runs
// the controller renders. The runtime sets it with AI_SDLC_PLATFORM=openshift
// (the chart's openshift.enabled); on any other value the runs keep the fixed
// catalog identity, as before.
var PlatformOpenShift = os.Getenv("AI_SDLC_PLATFORM") == "openshift"

// catalogUID is the non-root identity of every catalog run off OpenShift.
const catalogUID = int64(65532)

// PodSecurityContext is the pod securityContext of every catalog PipelineRun
// the controller creates (tool, refresh, image, dependency cache and overlay
// runs). It returns a fresh map on every call.
func PodSecurityContext() map[string]any {
	return PodSecurityContextFor(PlatformOpenShift)
}

// PodSecurityContextFor returns the pod securityContext for the platform. Off
// OpenShift: the fixed catalog UID, GID and fsGroup. On OpenShift the
// restricted-v2 SCC assigns the UID and the fsGroup from the namespace range
// (and rejects any other fixed value), so the template keeps only the fields
// that SCC requires and leaves volume ownership to the assigned fsGroup.
func PodSecurityContextFor(openShift bool) map[string]any {
	security := map[string]any{"runAsNonRoot": true, "seccompProfile": map[string]any{"type": "RuntimeDefault"}}
	if !openShift {
		security["runAsUser"], security["runAsGroup"], security["fsGroup"] = catalogUID, catalogUID, catalogUID
	}
	return security
}

// WorkspaceStorageClass is the StorageClass of the per-run source workspace
// claims the controllers create (the chart's storage.storageClass, set as
// AI_SDLC_WORKSPACE_STORAGE_CLASS). Empty, as by default, leaves the class to
// the cluster's default, and the claim keeps its previous form.
var WorkspaceStorageClass = os.Getenv("AI_SDLC_WORKSPACE_STORAGE_CLASS")

// WorkspaceClaimTemplate is the volumeClaimTemplate of a run's source
// workspace with the given size: one ReadWriteOnce claim per run, which only
// that run's pods mount (Tekton's affinity assistant places them on the
// claim's node). It returns a fresh map on every call.
func WorkspaceClaimTemplate(size string) map[string]any {
	return WorkspaceClaimTemplateFor(size, WorkspaceStorageClass)
}

// WorkspaceClaimTemplateFor returns the source workspace claim template for
// a StorageClass; an empty class omits storageClassName. The CI admission
// policy admits only accessModes, resources and storageClassName there.
func WorkspaceClaimTemplateFor(size, storageClass string) map[string]any {
	spec := map[string]any{"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": size}}}
	if storageClass != "" {
		spec["storageClassName"] = storageClass
	}
	return map[string]any{"spec": spec}
}
