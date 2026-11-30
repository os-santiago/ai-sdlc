package flowconsole

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

// splitEvent builds a valid lane event at base+seconds.
func splitEvent(base time.Time, issue int, attempt int, stage, step, kind string, seconds float64, duration, latency time.Duration) flowevent.Event {
	e := flowevent.Event{Version: flowevent.Version, ID: flowevent.NewID(stage, step, kind, time.Duration(seconds*float64(time.Second)).String(), string(rune('0'+attempt))),
		Time: base.Add(time.Duration(seconds * float64(time.Second))), Component: flowevent.ComponentOf(stage), Repository: "example/app", Issue: issue,
		WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: attempt, Stage: stage, Step: step, Kind: kind, Work: flowevent.Classify(stage, step),
		DurationMs: duration.Milliseconds(), LatencyMs: latency.Milliseconds()}
	if err := e.Validate(); err != nil {
		panic(err)
	}
	return e
}

// Blocked, quarantined and waiting time never counts as automated work:
// a stage works from its first to its last working event, so a lane whose
// generation spent 60 s in a model call and 60 s in automated steps is 50%
// generative however long it then stays blocked or queued.
func TestWorkSplitExcludesWaitingBlockedAndQuarantinedTime(t *testing.T) {
	base := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	ev := func(stage, step, kind string, s float64, d, l time.Duration) flowevent.Event {
		return splitEvent(base, 7, 1, stage, step, kind, s, d, l)
	}
	events := []flowevent.Event{
		ev("execution", "queued", flowevent.KindWaiting, -1800, 0, 0),
		ev("execution", "claim", flowevent.KindStarted, 0, 0, 0),
		ev("execution", "model-call", flowevent.KindProgressed, 60, 0, 60*time.Second),
		ev("execution", "pod", flowevent.KindProgressed, 120, 60*time.Second, 0),
		// Candidate: its duration (claim to capture) bounds the stage only.
		ev("execution", "candidate", flowevent.KindCompleted, 120, 0, 0),
		ev("verification", "queued", flowevent.KindWaiting, 130, 0, 0),
		ev("verification", "queued", flowevent.KindWaiting, 730, 0, 0), // stale marker
		ev("verification", "lease", flowevent.KindBlocked, 4000, 0, 0),
		ev("publication", "queued", flowevent.KindWaiting, 5000, 0, 0),
		ev("publication", "pull-request", flowevent.KindQuarantined, 9000, 0, 0),
		ev("execution", "model-call", flowevent.KindDegraded, 7000, 0, 0),
	}
	events[4].DurationMs = 120000
	// An admission decision whose row is hours old adds a step, not time.
	admission := ev("admission", "decision", flowevent.KindCompleted, -60, 5*time.Hour, 0)
	admission.Attributes = map[string]string{"decision": "accepted"}
	events = append(events, admission)
	w := LaneWork(events)
	if w.GenerativeMs != 60000 || w.ActiveMs != 120000 || w.AutomatedMs != 60000 || w.ModelCalls != 1 || w.AutomatedSteps != 2 {
		t.Fatalf("split %+v", w)
	}
	// A lease that lapsed after a claim and one effect ends at that effect.
	lapsed := LaneWork([]flowevent.Event{
		ev("review", "claim", flowevent.KindStarted, 0, 0, 0),
		ev("review", "pod", flowevent.KindProgressed, 10, 10*time.Second, 0),
		ev("review", "lease", flowevent.KindBlocked, 3600, 0, 0),
	})
	if lapsed.ActiveMs != 10000 || lapsed.AutomatedMs != 10000 || lapsed.GenerativeMs != 0 {
		t.Fatalf("lapsed lease %+v", lapsed)
	}
}

// Only the overlap of a tool run with a generator call is removed from the
// call: a run after the last call (or one the executor ran when the agent
// exited) does not reduce generative time. Reviewer calls are not reduced.
func TestWorkSplitSubtractsOnlyToolOverlapFromGeneratorCalls(t *testing.T) {
	base := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	ev := func(attempt int, stage, step, kind string, s float64, d, l time.Duration) flowevent.Event {
		return splitEvent(base, 8, attempt, stage, step, kind, s, d, l)
	}
	w := LaneWork([]flowevent.Event{
		ev(1, "execution", "claim", flowevent.KindStarted, 0, 0, 0),
		ev(1, "execution", "model-call", flowevent.KindProgressed, 100, 0, 100*time.Second), // [0,100]
		ev(1, "execution", "tool-call", flowevent.KindProgressed, 70, 30*time.Second, 0),    // [40,70] inside the call
		ev(1, "execution", "tool-call", flowevent.KindProgressed, 200, 50*time.Second, 0),   // [150,200] after the last call
		// Another attempt's tool run overlapping in time does not count.
		ev(2, "execution", "tool-call", flowevent.KindProgressed, 90, 80*time.Second, 0),
		ev(1, "review", "model-call", flowevent.KindProgressed, 300, 0, 40*time.Second), // [260,300]
	})
	// Generator 100 - 30 = 70, reviewer 40.
	if w.GenerativeMs != 110000 || w.ToolRuns != 3 || w.ModelCalls != 2 {
		t.Fatalf("split %+v", w)
	}
	// Working: [0,200] execution attempt 1, [10,90] attempt 2, [260,300] review.
	if w.ActiveMs != 240000 || w.AutomatedMs != 130000 {
		t.Fatalf("split %+v", w)
	}
}

// The derived journal fixture: the split is computed on the server from the
// lane's events and the overall sums the lanes; /api/work serves it.
func TestWorkDocumentIsServed(t *testing.T) {
	events := Derive(workJournal(time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)), DeriveOptions{})
	doc := Work(events)
	lane, ok := doc.Lanes["example/app#41"]
	if !ok || len(doc.Lanes) != 1 || doc.Overall != lane {
		t.Fatalf("lanes %+v", doc)
	}
	// Generator calls: [5,60] and [60,500] minus tool runs [70,250], [300,480],
	// [510,520] -> 55 + 440 - 180 - 180 = 135 s; child call [4005,4200] minus
	// the abandoned run [4100,4150] -> 145 s; reviewer [710,760] -> 50 s.
	if lane.GenerativeMs != 330000 || lane.ModelCalls != 4 || lane.ToolRuns != 4 {
		t.Fatalf("lane %+v", lane)
	}
	if lane.AutomatedMs != lane.ActiveMs-lane.GenerativeMs || lane.AutomatedMs <= 0 {
		t.Fatalf("lane %+v", lane)
	}
	hub := NewHub(1000, "fixture")
	hub.Publish(events)
	server := httptest.NewServer((&Server{Hub: hub}).Handler())
	defer server.Close()
	resp, err := http.Get(server.URL + "/api/work")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var served WorkDocument
	if err := json.NewDecoder(resp.Body).Decode(&served); err != nil || served.Version != WorkVersion || served.Overall != lane {
		t.Fatalf("served %+v %v", served, err)
	}
}

// An external review round that waited until it expired counts only its own
// steps; its child attempt's stages count as themselves.
func TestWorkSplitCountsOnlyAnExternalReviewRoundsOwnSteps(t *testing.T) {
	base := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	round := func(step, kind string, s float64, d time.Duration) flowevent.Event {
		e := splitEvent(base, 9, 1, "external-review", step, kind, s, d, 0)
		e.Attributes = map[string]string{"round": "1"}
		return e
	}
	w := LaneWork([]flowevent.Event{
		round("round", flowevent.KindStarted, 0, 0),
		round("child", flowevent.KindProgressed, 5, 0),
		splitEvent(base, 9, 2, "execution", "claim", flowevent.KindStarted, 10, 0, 0),
		splitEvent(base, 9, 2, "execution", "model-call", flowevent.KindProgressed, 70, 0, 60*time.Second),
		splitEvent(base, 9, 2, "execution", "candidate", flowevent.KindCompleted, 130, 120*time.Second, 0),
		round("reply", flowevent.KindProgressed, 200, 2*time.Second),
		round("round", flowevent.KindStoppedSafely, 2700, 2700*time.Second),
	})
	if w.ActiveMs != 122000 || w.GenerativeMs != 60000 || w.AutomatedMs != 62000 {
		t.Fatalf("split %+v", w)
	}
}
