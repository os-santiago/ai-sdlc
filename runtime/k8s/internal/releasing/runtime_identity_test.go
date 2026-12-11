package releasing

import (
	"strings"
	"testing"
)

func TestObservedRuntimeDigestIsExactOffOpenShiftAndCRIOFormOnlyUnderTheProfile(t *testing.T) {
	pin := "sha256:" + strings.Repeat("a", 64)
	crio := "sha256:" + strings.Repeat("c", 64)
	for _, c := range []struct {
		name      string
		openShift bool
		imageID   string
		want      string
	}{
		{"containerd pin", false, "registry.example/console@" + pin, pin},
		{"containerd pin under profile", true, "registry.example/console@" + pin, pin},
		{"CRI-O digest off profile", false, "registry.example/console@" + crio, ""},
		{"CRI-O digest under profile", true, "registry.example/console@" + crio, crio},
		{"no reference", true, crio, ""},
		{"not a digest", true, "registry.example/console@sha256:xyz", ""},
		{"bad reference", true, " bad@" + crio, ""},
		{"empty", true, "", ""},
	} {
		if got := ObservedRuntimeDigestFor(c.openShift, c.imageID, pin); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if ObservedRuntimeDigestFor(true, "r@"+crio, "not-a-digest") != "" || ObservedRuntimeDigestFor(true, "r@"+crio, "") != "" {
		t.Error("an invalid expected digest admits a CRI-O identity")
	}
}

func TestRuntimeDigestNamedFollowsTheRollout(t *testing.T) {
	saved := PlatformOpenShift
	defer func() { PlatformOpenShift = saved }()
	pin := "sha256:" + strings.Repeat("a", 64)
	crio := "sha256:" + strings.Repeat("c", 64)
	other := "sha256:" + strings.Repeat("e", 64)
	imageID := "registry.example/console@" + crio
	for _, openShift := range []bool{false, true} {
		PlatformOpenShift = openShift
		if !RuntimeDigestNamed(pin, "registry.example/console@"+pin, pin) {
			t.Error("the pin reported by the runtime is not accepted", openShift)
		}
		if RuntimeDigestNamed(pin, imageID, pin) {
			t.Error("the pin is accepted while the runtime reports another digest", openShift)
		}
		if RuntimeDigestNamed(crio, imageID, pin) != openShift {
			t.Error("CRI-O digest named", openShift)
		}
		if RuntimeDigestNamed(other, imageID, pin) || RuntimeDigestNamed("", imageID, pin) {
			t.Error("a digest the rollout does not report is accepted", openShift)
		}
	}
}
