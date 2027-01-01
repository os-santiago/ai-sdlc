package deliveryflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// quarantine records an earlier run of module that ended quarantined (a
// lapsed claim after its patch intent), as recovery leaves it.
func (h *harness) quarantine(module string) *store.DeliveryRun {
	old := "merge-" + strings.Repeat("9", 64)
	run := &store.DeliveryRun{ID: store.DeliveryRunID(old, module), MergeID: old, Module: module, Repository: testRepo, IssueNumber: 50,
		SourceSHA: strings.Repeat("1", 40), MergeRecordSHA256: strings.Repeat("b", 64), State: store.DeliveryQuarantined, Stage: store.StageDeploy, Reason: "uncertain"}
	h.journal.runs = append(h.journal.runs, run)
	return run
}

func (h *harness) runOf(merge, module string) *store.DeliveryRun {
	for _, r := range h.journal.runs {
		if r.ID == store.DeliveryRunID(merge, module) {
			return r
		}
	}
	return nil
}

func (h *harness) logged() *[]string {
	var lines []string
	h.c.Log = func(line string) { lines = append(lines, line) }
	return &lines
}

// A quarantined module claims nothing: its new runs stay queued, nothing is
// built or patched, every poll reports delivery-module-quarantined and the
// held module is logged once (not every poll). The operator's clear lets
// the next poll deliver the held run.
func TestQuarantinedModuleClaimsNothingUntilCleared(t *testing.T) {
	h := newHarness(t)
	quarantined := h.quarantine("rest-villains")
	lines := h.logged()
	merge := "merge-" + strings.Repeat("a", 64)
	h.journal.addMerge(merge, []string{"rest-villains/src/main/java/Villain.java"}, nil)
	for poll := 0; poll < 3; poll++ {
		state, err := h.c.PollOnce(context.Background())
		held := h.runOf(merge, "rest-villains")
		if err != nil || state != "delivery-module-quarantined" || held == nil || held.State != store.DeliveryQueued || held.Token != "" {
			t.Fatal(poll, state, err, held)
		}
	}
	if h.order() != "" || len(h.pipelines.created) != 0 || len(h.registry.calls) != 0 || len(h.cluster.patches) != 0 {
		t.Fatal("a quarantined module sent an effect", h.order(), h.pipelines.created, h.cluster.patches)
	}
	want := "delivery-module-quarantined module=rest-villains run=" + quarantined.ID + " reason=uncertain held=1"
	if len(*lines) != 1 || (*lines)[0] != want {
		t.Fatalf("held module log %q", *lines)
	}
	h.journal.clear(quarantined.ID)
	state, err := h.c.PollOnce(context.Background())
	if run := h.runOf(merge, "rest-villains"); err != nil || state != "delivery-succeeded" || run.State != store.DeliverySucceeded {
		t.Fatal("the held run is not delivered once cleared", state, err, run)
	}
	if quarantined.State != store.DeliveryQuarantined || quarantined.Reason != "uncertain" {
		t.Fatal("a clear rewrote the quarantined run", quarantined)
	}
}

// Other modules keep delivering while one module is held.
func TestQuarantineHoldsOnlyItsModule(t *testing.T) {
	h := newHarness(t)
	h.quarantine("rest-heroes")
	merge := "merge-" + strings.Repeat("a", 64)
	// A shared file selects every module.
	h.journal.addMerge(merge, []string{"pom.xml"}, nil)
	state, err := h.c.PollOnce(context.Background())
	if villains := h.runOf(merge, "rest-villains"); err != nil || state != "delivery-succeeded" || villains.State != store.DeliverySucceeded {
		t.Fatal("the other module was not delivered", state, err, villains)
	}
	if heroes := h.runOf(merge, "rest-heroes"); heroes.State != store.DeliveryQueued || heroes.Token != "" {
		t.Fatal("the quarantined module was claimed", heroes)
	}
	// One build and one patch: the other module's.
	if len(h.pipelines.created) != 1 || len(h.cluster.patches) != 1 ||
		h.pipelines.created[0]["metadata"].(map[string]any)["name"] != PipelineRunName(store.DeliveryRunID(merge, "rest-villains")) {
		t.Fatal("the quarantined module was built or patched", len(h.pipelines.created), len(h.cluster.patches))
	}
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-module-quarantined" {
		t.Fatal(state, err)
	}
}

// The hold is journal state, not process state: a restarted controller
// holds the module the same way, a clear recorded twice is one clear, and
// a restarted controller after the clear delivers.
func TestQuarantineHoldSurvivesRestartAndClearIsIdempotent(t *testing.T) {
	h := newHarness(t)
	quarantined := h.quarantine("rest-villains")
	merge := "merge-" + strings.Repeat("a", 64)
	h.journal.addMerge(merge, []string{"rest-villains/src/main/java/Villain.java"}, nil)
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-module-quarantined" {
		t.Fatal(state, err)
	}
	restart := func() {
		c := *h.c
		c.heldDetail, c.unverified = "", nil
		h.c = &c
	}
	restart()
	lines := h.logged()
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-module-quarantined" || len(*lines) != 1 {
		t.Fatal("a restarted controller claimed a held module", state, err, *lines)
	}
	h.journal.clear(quarantined.ID)
	h.journal.clear(quarantined.ID)
	if len(h.journal.cleared) != 1 {
		t.Fatal("a repeated clear recorded twice")
	}
	restart()
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-succeeded" {
		t.Fatal("a restarted controller kept the cleared hold", state, err)
	}
	// Nothing left to hold: the next poll is idle, not quarantined.
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-idle" {
		t.Fatal(state, err)
	}
}

// A quarantine with no queued run of its module holds nothing: the poll is
// idle. A later succeeded run of the module ends an older quarantine (one
// recorded before quarantines held anything). A failed quarantine read stops
// the poll safely.
func TestQuarantineReportingAndReadFailures(t *testing.T) {
	h := newHarness(t)
	h.quarantine("rest-villains")
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-idle" {
		t.Fatal("a quarantine holding nothing", state, err)
	}
	h.journal.runs = append(h.journal.runs, &store.DeliveryRun{ID: store.DeliveryRunID("merge-"+strings.Repeat("8", 64), "rest-villains"),
		MergeID: "merge-" + strings.Repeat("8", 64), Module: "rest-villains", Repository: testRepo, State: store.DeliverySucceeded, Stage: store.StageProductionVerify})
	if q, err := h.journal.DeliveryQuarantines(context.Background(), testRepo); err != nil || len(q) != 0 {
		t.Fatal("a quarantine before a later success still blocks", q, err)
	}
	h = newHarness(t)
	h.quarantine("rest-villains")
	h.journal.quarantineErr = store.ErrDelivery
	h.journal.addMerge("merge-"+strings.Repeat("a", 64), []string{"rest-villains/src/main/java/Villain.java"}, nil)
	if state, err := h.c.PollOnce(context.Background()); !errors.Is(err, ErrDeliveryFlow) || state != "" {
		t.Fatal("a failed quarantine read", state, err)
	}
	if h.order() != "" {
		t.Fatal("a failed quarantine read sent an effect", h.order())
	}
}
