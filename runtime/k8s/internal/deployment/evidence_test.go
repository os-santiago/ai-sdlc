package deployment

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/browsercheck"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/releasing"
)

const (
	candidateDigest = "sha256:" + "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	baselineRuntime = "sha256:" + "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	crioDigest      = "sha256:" + "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"
)

func withOpenShift(t *testing.T, on bool) {
	t.Helper()
	saved := releasing.PlatformOpenShift
	releasing.PlatformOpenShift = on
	t.Cleanup(func() { releasing.PlatformOpenShift = saved })
}

func uidN(n int) string { return fmt.Sprintf("%08x-5e6f-4a1b-9c2d-3e4f5a6b7c8d", n+1) }

// healthFixture is a structurally valid health observation for a candidate
// (or, with rollback, the baseline) whose container reports imageID.
func healthFixture(rollback bool, imageID string, now time.Time) (releasing.Target, releasing.Receipt, releasing.Health) {
	target := releasing.Target{DeploymentUID: uidN(0), ServiceUID: uidN(1), BaselineImage: "localhost/saferus-console@sha256:" + strings.Repeat("9", 64),
		BaselineRuntimeDigest: baselineRuntime}
	image := "registry.example/saferus-console@" + candidateDigest
	if rollback {
		image = target.BaselineImage
	}
	at := now.Add(-2 * time.Second).UnixMilli()
	after := releasing.Snapshot{DeploymentUID: target.DeploymentUID, ResourceVersion: "12", Generation: 2, Image: image, TargetSHA256: target.Digest(), ObservedAt: at}
	receipt := releasing.Receipt{After: after, Rollback: rollback}
	rollout := releasing.Rollout{DeploymentUID: target.DeploymentUID, Generation: 2, ReplicaSetUID: uidN(2), PodUID: uidN(3), PodIP: "10.0.0.5",
		ImageID: imageID, Node: "worker-1", ServiceUID: target.ServiceUID, ServiceIP: "10.96.0.10", EndpointSliceUID: uidN(4),
		TargetSHA256: target.Digest(), Image: image, ObservedAt: at}
	health := releasing.Health{Version: "ai-sdlc.saferus-health/v1", Rollout: rollout,
		ResponseSHA256: []string{strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)}, ObservedAt: now.UnixMilli()}
	return target, receipt, health
}

func checkHealth(rollback bool, imageID string, now time.Time) error {
	target, receipt, health := healthFixture(rollback, imageID, now)
	return ValidateHealth(target, receipt, health, now)
}

func TestValidateHealthAcceptsTheCRIOIdentityOnlyUnderTheProfile(t *testing.T) {
	now := time.Now()
	for _, rollback := range []bool{false, true} {
		expected := candidateDigest
		if rollback {
			expected = baselineRuntime
		}
		for _, openShift := range []bool{false, true} {
			withOpenShift(t, openShift)
			if e := checkHealth(rollback, "registry.example/saferus-console@"+expected, now); e != nil {
				t.Fatal("containerd identity refused", rollback, openShift)
			}
			if got := checkHealth(rollback, "registry.example/saferus-console@"+crioDigest, now) == nil; got != openShift {
				t.Fatal("CRI-O identity", rollback, openShift, got)
			}
			for _, bad := range []string{crioDigest, "registry.example/saferus-console@sha256:bad", ""} {
				if checkHealth(rollback, bad, now) == nil {
					t.Fatal("malformed imageID accepted", rollback, openShift, bad)
				}
			}
			// The rollout must still carry the receipt's exact image.
			target, receipt, health := healthFixture(rollback, "registry.example/saferus-console@"+crioDigest, now)
			health.Rollout.Image = "registry.example/saferus-console:latest"
			if ValidateHealth(target, receipt, health, now) == nil {
				t.Fatal("unpinned rollout image accepted", rollback, openShift)
			}
		}
	}
}

func browserFixture(rollback bool, imageID, named string, now time.Time) (browsercheck.Profile, releasing.Target, releasing.Receipt, releasing.Health) {
	target, receipt, health := healthFixture(rollback, imageID, now)
	profile := browsercheck.Profile{NodeName: "worker-1", NodeUID: uidN(5), Version: browsercheck.ProfileVersion, ClusterUID: uidN(6), NamespaceUID: uidN(7),
		RuntimeClassUID: uidN(8), CAConfigMapUID: uidN(9), DenyPolicyUID: uidN(10), EgressPolicyUID: uidN(11), ConsoleIngressPolicyUID: uidN(12),
		Image: "quay.io/os-santiago/ai-sdlc@sha256:" + strings.Repeat("4", 64), RuntimeDigest: "sha256:" + strings.Repeat("5", 64),
		CASHA256: strings.Repeat("6", 64), RuntimeConfigurationSHA256: strings.Repeat("7", 64),
		BaselineExpectation: "baseline-seconds", CandidateExpectation: "readable-duration"}
	expectation := profile.CandidateExpectation
	if rollback {
		expectation = profile.BaselineExpectation
	}
	raw := mustJSON(receipt.After)
	issued := now.Add(-10 * time.Second).UnixMilli()
	request := browsercheck.Request{Version: browsercheck.RequestVersion, RequestID: "browser-" + strings.Repeat("8", 64), TargetSHA256: target.Digest(),
		SnapshotSHA256: authority.Digest(raw), ImageDigest: named, IssuedAt: issued, ExpiresAt: issued + 25000, Expectation: expectation}
	result := browsercheck.Result{Version: browsercheck.ResultVersion, Status: "passed", RequestID: request.RequestID, RequestSHA256: request.Digest(),
		TargetSHA256: request.TargetSHA256, SnapshotSHA256: request.SnapshotSHA256, ImageDigest: named, Expectation: expectation,
		StartedAt: issued + 1000, FinishedAt: issued + 2000,
		Observations: []browsercheck.Observation{{Viewport: "desktop", ResponseSHA256: strings.Repeat("b", 64)}, {Viewport: "mobile", ResponseSHA256: strings.Repeat("c", 64)}},
		NormalTLS:    true, NetworkScopePreserved: true}
	health.Browser = browsercheck.Evidence{ProfileSHA256: profile.Digest(), Request: request, Result: result, PodUID: uidN(13),
		ContainerID: "containerd://" + strings.Repeat("d", 64), RuntimeDigest: profile.RuntimeDigest, DeletedAt: issued + 3000}
	health.StartedAt = issued - 1000
	health.ObservedAt = issued + 4000
	return profile, target, receipt, health
}

func TestValidateBrowserHealthNamesTheCRIODigestOnlyUnderTheProfile(t *testing.T) {
	now := time.Now()
	for _, rollback := range []bool{false, true} {
		expected := candidateDigest
		if rollback {
			expected = baselineRuntime
		}
		for _, openShift := range []bool{false, true} {
			withOpenShift(t, openShift)
			if e := ValidateBrowserHealth(browserFixture(rollback, "registry.example/saferus-console@"+expected, expected, now)); e != nil {
				t.Fatal("containerd identity refused", rollback, openShift, e)
			}
			if got := ValidateBrowserHealth(browserFixture(rollback, "registry.example/saferus-console@"+crioDigest, crioDigest, now)) == nil; got != openShift {
				t.Fatal("CRI-O digest named", rollback, openShift, got)
			}
			// A digest the rollout does not report is never accepted.
			other := "sha256:" + strings.Repeat("e", 64)
			if ValidateBrowserHealth(browserFixture(rollback, "registry.example/saferus-console@"+crioDigest, other, now)) == nil {
				t.Fatal("unreported digest accepted", rollback, openShift)
			}
		}
	}
}

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}
