package deployment

import (
	"encoding/json"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/building"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/releasing"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var resourceVersion = regexp.MustCompile(`^[1-9][0-9]{0,30}$`)
var digest = regexp.MustCompile(`^[a-f0-9]{64}$`)

func candidateImage(s string) bool {
	return strings.HasPrefix(s, building.Registry+"@sha256:") && len(s) == len(building.Registry+"@sha256:")+64 && digest.MatchString(strings.TrimPrefix(s, building.Registry+"@sha256:"))
}

// ConsolePatch compiles only tests and a single image replacement. All objects,
// paths and operation choices are compiled, never copied from issue contents.
func CompilePatch(t releasing.Target, before releasing.Snapshot, image string, now time.Time) ([]byte, error) {
	if t.Validate(now) != nil || before.DeploymentUID != t.DeploymentUID || before.TargetSHA256 != t.Digest() || !resourceVersion.MatchString(before.ResourceVersion) || before.Generation < 1 || before.Image == image || (!candidateImage(image) && image != t.BaselineImage) {
		return nil, ErrDeployment
	}
	return CompileImagePatch(ImagePatch{UID: before.DeploymentUID, ResourceVersion: before.ResourceVersion, Generation: before.Generation,
		Index: 0, Container: "console", Current: before.Image, Image: image})
}

// ImagePatch is one conditional image replacement on a Deployment: the
// patch tests that the object is the observed one and that the container at
// Index has the expected name and current image, then replaces only that
// image. ResourceVersion and Generation are tested only when set.
type ImagePatch struct {
	UID             string
	ResourceVersion string
	Generation      int64
	Index           int
	Container       string
	Current         string
	Image           string
}

var containerPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// CompileImagePatch compiles an ImagePatch into a JSON Patch: tests, then a
// single replace. Every path and operation is compiled here, never copied
// from the observed object; a test that fails makes the API server refuse
// the whole patch, so a Deployment changed since it was observed is never
// overwritten.
func CompileImagePatch(p ImagePatch) ([]byte, error) {
	if !uid.MatchString(p.UID) || p.Index < 0 || p.Index > 63 || !containerPattern.MatchString(p.Container) ||
		p.Current == "" || p.Image == "" || p.Current == p.Image || len(p.Current) > 512 || len(p.Image) > 512 ||
		(p.ResourceVersion != "" && !resourceVersion.MatchString(p.ResourceVersion)) || p.Generation < 0 {
		return nil, ErrDeployment
	}
	container := "/spec/template/spec/containers/" + strconv.Itoa(p.Index)
	patch := []map[string]any{{"op": "test", "path": "/metadata/uid", "value": p.UID}}
	if p.ResourceVersion != "" {
		patch = append(patch, map[string]any{"op": "test", "path": "/metadata/resourceVersion", "value": p.ResourceVersion})
	}
	if p.Generation > 0 {
		patch = append(patch, map[string]any{"op": "test", "path": "/metadata/generation", "value": p.Generation})
	}
	patch = append(patch,
		map[string]any{"op": "test", "path": container + "/name", "value": p.Container},
		map[string]any{"op": "test", "path": container + "/image", "value": p.Current},
		map[string]any{"op": "replace", "path": container + "/image", "value": p.Image})
	raw, e := json.Marshal(patch)
	if e != nil {
		return nil, ErrDeployment
	}
	return raw, nil
}
