package deliveryflow

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const deliveredUntilSmoke = "pipeline-run,pipeline-run=succeeded,release,release=succeeded,patch,patch=succeeded,rollout,rollout=succeeded,smoke,smoke=succeeded"

// soakHarness is a harness with a soak window and a scripted pod list: one
// ready pod running the current image (and a terminating pod of the old
// replica set), whose restart count and readiness the test changes once
// the soak has run for after.
type soakHarness struct {
	*harness
	soakStart time.Time
	lists     int // pod lists since the soak started
	restarts  int32
	ready     bool
	gone      bool
}

func newSoakHarness(t *testing.T, seconds int) *soakHarness {
	t.Helper()
	h := &soakHarness{harness: newHarness(t), ready: true}
	h.installed.Delivery.SoakSeconds = seconds
	h.cluster.pods = func() []Pod {
		if h.soaking() {
			h.lists++
		}
		pods := []Pod{{Name: "rest-villains-0", UID: "pod-old", Terminating: true,
			Containers: []PodContainer{{Name: "rest-villains", ImageID: "sha256:" + strings.Repeat("9", 64), RestartCount: 7}}}}
		if !h.gone {
			pods = append(pods, Pod{Name: "rest-villains-1", UID: "pod-new", Ready: h.ready,
				Containers: []PodContainer{{Name: "rest-villains", ImageID: "docker.io/x@sha256:" + h.cluster.running, Ready: h.ready, RestartCount: h.restarts},
					{Name: "sidecar", ImageID: "docker.io/busybox@sha256:" + strings.Repeat("8", 64), Ready: true, RestartCount: 2}}})
		}
		return pods
	}
	return h
}

// soaking reports that the soak effect is open and records its start.
func (h *soakHarness) soaking() bool {
	if !slices.Contains(h.journal.order, store.EffectSoak) || slices.ContainsFunc(h.journal.order, func(s string) bool { return strings.HasPrefix(s, "soak=") }) {
		return false
	}
	if h.soakStart.IsZero() {
		h.soakStart = h.clock
	}
	return true
}

// (a) A release whose smoke checks keep passing and whose pods neither
// restart nor leave readiness for the whole window is production verified,
// after the window and not before.
func TestSoakPassesAndCertifiesAfterTheWindow(t *testing.T) {
	h := newSoakHarness(t, 60)
	state, run := h.deliverVillains(t)
	if state != "delivery-succeeded" || run.State != store.DeliverySucceeded || run.Stage != store.StageProductionVerify {
		t.Fatal(state, run, h.order())
	}
	if got := h.order(); got != deliveredUntilSmoke+",soak,soak=succeeded" {
		t.Fatal("effects", got)
	}
	if h.clock.Sub(h.soakStart) < 60*time.Second || h.lists < 13 {
		t.Fatal("certified before the soak window ended", h.clock.Sub(h.soakStart), h.lists)
	}
	// Every round requested every smoke path: the first round, then one
	// per soak observation.
	if len(h.prober.urls) != 2*(1+h.lists) {
		t.Fatal("smoke rounds", len(h.prober.urls), h.lists)
	}
	if len(h.cluster.patches) != 1 {
		t.Fatal("a soaked release was patched again")
	}
}

// (b) A smoke failure inside the soak window rolls back once, with
// soak-smoke-failed, and the recovery is verified.
func TestSoakSmokeFailureRollsBack(t *testing.T) {
	h := newSoakHarness(t, 120)
	h.prober.status = func(url, image string) int {
		if image == newDigest && !h.soakStart.IsZero() && h.clock.Sub(h.soakStart) >= 30*time.Second {
			return 502
		}
		return 200
	}
	_, run := h.deliverVillains(t)
	if run.State != store.DeliveryFailed || run.Reason != "rolled-back" || run.Cause != SoakSmokeFailed || run.Stage != store.StageProductionVerify {
		t.Fatal(run, h.order())
	}
	if got := h.order(); got != deliveredUntilSmoke+",soak,soak=failed:soak-smoke-failed,rollback,rollback=succeeded,recovery,recovery=succeeded" {
		t.Fatal(got)
	}
	if len(h.cluster.patches) != 2 || h.cluster.running != digestOf(oldImage) {
		t.Fatal("not rolled back to the previous image")
	}
	if elapsed := h.clock.Sub(h.soakStart); elapsed < 30*time.Second {
		t.Fatal("failed before the injected failure", elapsed)
	}
}

// (c) A container restart during the soak rolls back with soak-restart,
// even while the smoke checks still pass; restarts before the soak (the
// baseline) and in the old replica set's terminating pod do not count.
func TestSoakRestartRollsBack(t *testing.T) {
	h := newSoakHarness(t, 120)
	h.restarts = 1 // restarted once before the soak started: the baseline
	base := h.cluster.pods
	h.cluster.pods = func() []Pod {
		if h.soaking() && h.clock.Sub(h.soakStart) >= 20*time.Second && h.cluster.running == newDigest {
			h.restarts = 2
		}
		return base()
	}
	_, run := h.deliverVillains(t)
	if run.State != store.DeliveryFailed || run.Reason != "rolled-back" || run.Cause != SoakRestart {
		t.Fatal(run, h.order())
	}
	if got := h.order(); got != deliveredUntilSmoke+",soak,soak=failed:soak-restart,rollback,rollback=succeeded,recovery,recovery=succeeded" {
		t.Fatal(got)
	}
}

// (d) A pod that leaves readiness during the soak, or disappears, rolls
// back with soak-unready.
func TestSoakUnreadyRollsBack(t *testing.T) {
	for name, fault := range map[string]func(*soakHarness){
		"not ready": func(h *soakHarness) { h.ready = false },
		"gone":      func(h *soakHarness) { h.gone = true },
	} {
		t.Run(name, func(t *testing.T) {
			h := newSoakHarness(t, 120)
			base := h.cluster.pods
			h.cluster.pods = func() []Pod {
				if h.soaking() && h.clock.Sub(h.soakStart) >= 15*time.Second {
					fault(h)
				}
				if h.cluster.running != newDigest {
					h.ready, h.gone = true, false
				}
				return base()
			}
			_, run := h.deliverVillains(t)
			if run.State != store.DeliveryFailed || run.Reason != "rolled-back" || run.Cause != SoakUnready {
				t.Fatal(run, h.order())
			}
			if got := h.order(); got != deliveredUntilSmoke+",soak,soak=failed:soak-unready,rollback,rollback=succeeded,recovery,recovery=succeeded" {
				t.Fatal(got)
			}
		})
	}
}

// (e) soakSeconds 0 (the default) certifies on the first passing smoke
// round, exactly as before the soak existed: no soak effect, no pod read
// after the smoke checks, one smoke round.
func TestZeroSoakKeepsTheFirstPassingRound(t *testing.T) {
	h := newSoakHarness(t, 0)
	lists := 0
	smoked := false
	base := h.cluster.pods
	h.cluster.pods = func() []Pod {
		if slices.Contains(h.journal.order, "smoke=succeeded") {
			smoked = true
			lists++
		}
		return base()
	}
	state, run := h.deliverVillains(t)
	if state != "delivery-succeeded" || run.State != store.DeliverySucceeded || h.order() != deliveredUntilSmoke || lists != 0 || smoked {
		t.Fatal(state, run, h.order(), lists)
	}
	if len(h.prober.urls) != 2 {
		t.Fatal("smoke rounds", h.prober.urls)
	}
	// The same as a harness without the soak harness's pod script.
	plain := newHarness(t)
	if state, run := plain.deliverVillains(t); state != "delivery-succeeded" || run.State != store.DeliverySucceeded || plain.order() != h.order() ||
		!plain.clock.Equal(h.clock) || !slices.Equal(plain.prober.urls, h.prober.urls) {
		t.Fatal("soakSeconds 0 changed the delivery", plain.order(), plain.clock, h.clock)
	}
}

// A pod list that cannot be read at the end of the window is retried for a
// few polls; readiness that is never confirmed fails the soak. A read that
// fails only once in the window, and a new pod that is still starting, do
// not.
func TestSoakObservationGaps(t *testing.T) {
	h := newSoakHarness(t, 30)
	base := h.cluster.pods
	failed := false
	h.cluster.pods = func() []Pod {
		pods := base()
		if h.soaking() {
			pods = append(pods, Pod{Name: "rest-villains-2", UID: "pod-starting",
				Containers: []PodContainer{{Name: "rest-villains", ImageID: "docker.io/x@sha256:" + h.cluster.running}}})
		}
		return pods
	}
	h.cluster.onList = func() {
		h.cluster.listErr = nil
		if h.soaking() && !failed && h.clock.Sub(h.soakStart) >= 10*time.Second {
			failed = true
			h.cluster.listErr = errAmbiguous
		}
	}
	if state, run := h.deliverVillains(t); state != "delivery-succeeded" || run.State != store.DeliverySucceeded || !failed {
		t.Fatal(state, run, h.order())
	}

	h = newSoakHarness(t, 30)
	h.cluster.onList = func() {
		h.cluster.listErr = nil
		if h.soaking() && h.clock.Sub(h.soakStart) >= 25*time.Second {
			h.cluster.listErr = errAmbiguous
		}
	}
	_, run := h.deliverVillains(t)
	if run.Reason != "rolled-back" || run.Cause != SoakUnready || !strings.Contains(h.order(), "soak=failed:soak-unready") {
		t.Fatal(run, h.order())
	}
	if elapsed := h.clock.Sub(h.soakStart); elapsed < 30*time.Second+soakObservationGrace*5*time.Second {
		t.Fatal("gave up before the grace", elapsed)
	}
}

// A claim lost during the soak sends nothing more and leaves the soak
// intent open (recovery quarantines a run that patched production).
func TestSoakClaimLost(t *testing.T) {
	h := newSoakHarness(t, 60)
	h.journal.renewErr = func() error {
		if h.soaking() && h.clock.Sub(h.soakStart) >= 20*time.Second {
			return store.ErrDeliveryClaimLost
		}
		return nil
	}
	state, run := h.deliverVillains(t)
	if state != "delivery-claim-lost" || run.State != store.DeliveryClaimed || h.order() != deliveredUntilSmoke+",soak" || len(h.cluster.patches) != 1 {
		t.Fatal(state, run, h.order())
	}
}

func TestSoakWatch(t *testing.T) {
	pod := func(uid string, ready, terminating bool, restarts int32) Pod {
		return Pod{Name: "p-" + uid, UID: uid, Ready: ready, Terminating: terminating, Containers: []PodContainer{{Name: "app", RestartCount: restarts}}}
	}
	for name, c := range map[string]struct {
		rounds [][]Pod
		want   string
	}{
		"steady":                 {[][]Pod{{pod("a", true, false, 3)}, {pod("a", true, false, 3)}}, ""},
		"restart":                {[][]Pod{{pod("a", true, false, 3)}, {pod("a", true, false, 4)}}, SoakRestart},
		"restart of new pod":     {[][]Pod{{pod("a", true, false, 0)}, {pod("a", true, false, 0), pod("b", false, false, 0)}, {pod("a", true, false, 0), pod("b", false, false, 1)}}, SoakRestart},
		"not ready":              {[][]Pod{{pod("a", true, false, 0)}, {pod("a", false, false, 0)}}, SoakUnready},
		"terminating":            {[][]Pod{{pod("a", true, false, 0)}, {pod("a", true, true, 0)}}, SoakUnready},
		"replaced":               {[][]Pod{{pod("a", true, false, 0)}, {pod("b", true, false, 0)}}, SoakUnready},
		"starting pod":           {[][]Pod{{pod("a", true, false, 0), pod("b", false, false, 0)}, {pod("a", true, false, 0)}}, ""},
		"new pod becomes ready":  {[][]Pod{{pod("a", true, false, 0)}, {pod("a", true, false, 0), pod("b", false, false, 0)}, {pod("a", true, false, 0), pod("b", true, false, 0)}}, ""},
		"old terminating pod":    {[][]Pod{{pod("a", true, false, 0), pod("old", false, true, 5)}, {pod("a", true, false, 0)}}, ""},
		"restart before unready": {[][]Pod{{pod("a", true, false, 0), pod("b", true, false, 0)}, {pod("a", false, false, 0), pod("b", true, false, 1)}}, SoakRestart},
		"nameless uid":           {[][]Pod{{{Name: "a", Ready: true}}, {{Name: "a", Ready: false}}}, SoakUnready},
	} {
		w := soakWatch{}
		got := ""
		for _, pods := range c.rounds {
			if got = w.observe(pods); got != "" {
				break
			}
		}
		if got != c.want {
			t.Error(name, got)
		}
	}
}
