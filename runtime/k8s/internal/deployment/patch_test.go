package deployment

import (
	"strings"
	"testing"
)

const testUID = "7a2b3c4d-5e6f-4a1b-9c2d-3e4f5a6b7c8d"

// The generic image patch tests the object, the container's name and its
// current image before the single replace; the observed version is tested
// only when given.
func TestCompileImagePatchTestsBeforeItReplaces(t *testing.T) {
	raw, err := CompileImagePatch(ImagePatch{UID: testUID, Index: 2, Container: "rest-villains", Current: "r/a@sha256:" + strings.Repeat("1", 64), Image: "r/a@sha256:" + strings.Repeat("2", 64)})
	want := `[{"op":"test","path":"/metadata/uid","value":"` + testUID + `"},{"op":"test","path":"/spec/template/spec/containers/2/name","value":"rest-villains"},` +
		`{"op":"test","path":"/spec/template/spec/containers/2/image","value":"r/a@sha256:` + strings.Repeat("1", 64) + `"},` +
		`{"op":"replace","path":"/spec/template/spec/containers/2/image","value":"r/a@sha256:` + strings.Repeat("2", 64) + `"}]`
	if err != nil || string(raw) != want {
		t.Fatal(string(raw), err)
	}
	raw, err = CompileImagePatch(ImagePatch{UID: testUID, ResourceVersion: "100", Generation: 3, Container: "console", Current: "a", Image: "b"})
	if err != nil || !strings.Contains(string(raw), `{"op":"test","path":"/metadata/resourceVersion","value":"100"},{"op":"test","path":"/metadata/generation","value":3}`) {
		t.Fatal(string(raw), err)
	}
	for name, p := range map[string]ImagePatch{
		"testUID":   {UID: "x", Container: "c", Current: "a", Image: "b"},
		"container": {UID: testUID, Container: "C/../x", Current: "a", Image: "b"},
		"same":      {UID: testUID, Container: "c", Current: "a", Image: "a"},
		"current":   {UID: testUID, Container: "c", Image: "b"},
		"image":     {UID: testUID, Container: "c", Current: "a"},
		"index":     {UID: testUID, Index: -1, Container: "c", Current: "a", Image: "b"},
		"far index": {UID: testUID, Index: 64, Container: "c", Current: "a", Image: "b"},
		"version":   {UID: testUID, ResourceVersion: "01", Container: "c", Current: "a", Image: "b"},
		"long":      {UID: testUID, Container: "c", Current: "a", Image: strings.Repeat("b", 513)},
	} {
		if _, err := CompileImagePatch(p); err == nil {
			t.Error("accepted", name)
		}
	}
}
