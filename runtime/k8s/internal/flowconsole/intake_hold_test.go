package flowconsole

import (
	"fmt"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

// An issue the intake holds because another issue's lane of the repository
// is not terminal (issue #1267) reads as waiting at intake with the bounded
// reason; a released hold no longer shows.
func TestJournalDerivesActiveIntakeHoldAsWaiting(t *testing.T) {
	f := newJournalFixture(t)
	f.seed(t,
		fmt.Sprintf(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,held_since,observed_at) VALUES('%s',65,64,%s,%s)`, f.repository, f.at(-20), f.at(-1)),
		fmt.Sprintf(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,held_since,observed_at,released_at) VALUES('%s',66,64,%s,%s,%s)`, f.repository, f.at(-30), f.at(-10), f.at(-9)))
	events := f.derive(t)["intake"]
	if len(events) != 1 {
		t.Fatalf("intake events %+v", events)
	}
	held := must(t, events, flowevent.KindWaiting, "held", "repository-busy")
	if held.Issue != 65 || held.Component != "intake" || !held.Time.Equal(f.now.Add(-20*time.Minute)) || held.Attributes["waitedMs"] != "1140000" || held.WorkItem != "" {
		t.Fatalf("hold %+v", held)
	}
}
