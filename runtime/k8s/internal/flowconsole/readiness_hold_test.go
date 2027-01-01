package flowconsole

import (
	"fmt"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

// An issue the intake holds because the repository is not ready at its base
// revision (issue #1339) reads as waiting at intake with the reason
// repository-not-ready and its cause as attribute; the funnel counts the
// flow as held (in progress, early class repository-not-ready, cause as
// detail), never as a stop.
func TestReadinessHoldIsWaitingAndHeldInTheFunnel(t *testing.T) {
	f := newJournalFixture(t)
	f.seed(t,
		fmt.Sprintf(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,reason,cause,base_revision,held_since,observed_at,cause_since) VALUES('%s',70,NULL,'repository-not-ready','baseline-red','%040d',%s,%s,%s)`,
			f.repository, 0, f.at(-20), f.at(-1), f.at(-20)),
		fmt.Sprintf(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,reason,cause,base_revision,held_since,observed_at,released_at,checking_since,cause_since) VALUES('%s',71,NULL,'repository-not-ready','checking','%040d',%s,%s,%s,%s,%s)`,
			f.repository, 0, f.at(-30), f.at(-10), f.at(-9), f.at(-30), f.at(-30)))
	events := f.derive(t)["intake"]
	held := must(t, events, flowevent.KindWaiting, "held", "repository-not-ready")
	if held.Issue != 70 || held.Attributes["reason"] != "baseline-red" || held.Attributes["waitedMs"] != "1140000" {
		t.Fatalf("hold %+v", held)
	}
	released := must(t, events, flowevent.KindCompleted, "held", "repository-not-ready")
	if released.Issue != 71 || released.Attributes["reason"] != "checking" {
		t.Fatalf("released %+v", released)
	}
	if cause, ok := readinessHeld([]flowevent.Event{held}); !ok || cause != "baseline-red" {
		t.Fatal("not held", cause, ok)
	}
	if _, ok := readinessHeld([]flowevent.Event{released}); ok {
		t.Fatal("a released hold is still held")
	}
	busy := held
	busy.Diagnostic = "repository-busy"
	if _, ok := readinessHeld([]flowevent.Event{busy}); ok {
		t.Fatal("a lane hold read as a readiness hold")
	}
	doc := Factory(events, Status{Source: "fixture"}, f.now.Add(time.Second))
	total := doc.Funnel.Total
	if total.Held != 1 || total.Stopped != 0 || total.EarlyStops != 0 {
		t.Fatalf("funnel %+v", total)
	}
	class := funnelStop(t, total, StopRepositoryNotReady)
	if class.Held != 1 || class.Count != 0 || class.Early != 0 || class.Phase != PhaseEarly || class.Resolved || len(class.Causes) != 1 || class.Causes[0].Detail != "baseline-red" {
		t.Fatalf("class %+v", class)
	}
}
