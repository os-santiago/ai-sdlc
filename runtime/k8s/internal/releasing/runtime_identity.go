package releasing

import (
	"os"
	"regexp"
	"strings"
)

// PlatformOpenShift selects the OpenShift admission profile for the console
// rollout evidence (AI_SDLC_PLATFORM=openshift, the chart's
// openshift.enabled). On any other value the runtime identity is compared
// exactly, as before.
var PlatformOpenShift = os.Getenv("AI_SDLC_PLATFORM") == "openshift"

// runtimeImageID is a container status imageID naming a manifest digest.
var runtimeImageID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9./:_-]*@sha256:[a-f0-9]{64}$`)

// ObservedRuntimeDigest is the runtime digest a rollout's container imageID
// establishes for the expected runtimeDigest, or "" when it establishes none.
//
// containerd reports the pinned digest itself (or, for the installed
// baseline, the recorded BaselineRuntimeDigest): the imageID's digest must
// equal runtimeDigest exactly. CRI-O reports the platform manifest it
// resolved from a pinned image index, which differs from the pin. Under the
// OpenShift profile only, that well-formed digest is accepted instead, for a
// candidate and for the baseline alike: the console rollout observer admits
// it only when the container status image equals the pinned reference
// exactly, and every later check binds the journaled rollout's Image to the
// same pin. Checks that name the runtime (the browser request) must then
// name this digest.
func ObservedRuntimeDigest(imageID, runtimeDigest string) string {
	return ObservedRuntimeDigestFor(PlatformOpenShift, imageID, runtimeDigest)
}

// ObservedRuntimeDigestFor is ObservedRuntimeDigest for an explicit profile.
func ObservedRuntimeDigestFor(openShift bool, imageID, runtimeDigest string) string {
	at := strings.LastIndex(imageID, "@")
	if at < 0 || runtimeDigest == "" {
		return ""
	}
	observed := imageID[at+1:]
	if observed == runtimeDigest {
		return observed
	}
	if openShift && imageDigest.MatchString(runtimeDigest) && runtimeImageID.MatchString(imageID) {
		return observed
	}
	return ""
}

// RuntimeDigestNamed reports whether a check's digest names the runtime the
// rollout's container imageID actually reports, as ObservedRuntimeDigest
// accepts it: the pin when the runtime reports the pin, or, under the
// OpenShift profile, the CRI-O digest. A name that differs from the observed
// digest is refused even when it equals the pin.
func RuntimeDigestNamed(named, imageID, runtimeDigest string) bool {
	observed := ObservedRuntimeDigest(imageID, runtimeDigest)
	return observed != "" && named == observed
}
