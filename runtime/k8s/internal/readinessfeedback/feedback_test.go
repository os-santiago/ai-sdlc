package readinessfeedback

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Every definitive cause renders a fixed comment naming the reason; the
// checking cause and unknown causes render nothing.
func TestBodyRendersOnlyFixedTemplates(t *testing.T) {
	for _, cause := range store.ReadinessCauses {
		body, err := Body(cause)
		if err != nil || !strings.HasPrefix(body, Marker+"\n") || !strings.Contains(body, "`repository-not-ready: "+cause+"`") ||
			!strings.Contains(body, DocsURL) || len(body) > admissionfeedback.MaxBody || !strings.Contains(body, "starts by itself") {
			t.Fatal(cause, body, err)
		}
		again, _ := Body(cause)
		if again != body {
			t.Fatal("not deterministic", cause)
		}
	}
	for _, cause := range []string{store.HoldCauseChecking, store.CauseInfrastructure, "", "baseline-red\n@everyone"} {
		if body, err := Body(cause); err == nil || body != "" {
			t.Fatal("rendered", cause)
		}
	}
}

type fakeJournal struct {
	holds    []store.ReadinessHold
	recorded []store.ReadinessHold
	pending  []store.ReadinessHold
	live     bool
	liveErr  error
	finished map[int]string
	released int
}

func (j *fakeJournal) ReadinessFeedbackCandidates(context.Context, string) ([]store.ReadinessHold, error) {
	return j.holds, nil
}
func (j *fakeJournal) RecordReadinessFeedback(_ context.Context, h store.ReadinessHold) (bool, error) {
	j.recorded = append(j.recorded, h)
	j.pending = append(j.pending, h)
	return true, nil
}
func (j *fakeJournal) SweepReadinessFeedback(context.Context, string) (int64, error) { return 0, nil }
func (j *fakeJournal) BeginReadinessFeedback(context.Context, string) (store.ReadinessHold, bool, error) {
	if len(j.pending) == 0 {
		return store.ReadinessHold{}, false, nil
	}
	h := j.pending[0]
	j.pending = j.pending[1:]
	return h, true, nil
}
func (j *fakeJournal) ReadinessFeedbackLive(context.Context, store.ReadinessHold) (bool, error) {
	return j.live, j.liveErr
}
func (j *fakeJournal) ReleaseReadinessFeedback(context.Context, store.ReadinessHold) error {
	j.released++
	return nil
}
func (j *fakeJournal) FinishReadinessFeedback(_ context.Context, h store.ReadinessHold, state string, _ int64) error {
	if j.finished == nil {
		j.finished = map[int]string{}
	}
	j.finished[h.IssueNumber] = state
	return nil
}

type fakeCommenter struct {
	calls  int
	id     int64
	err    error
	number int
	body   string
}

func (c *fakeCommenter) Comment(ctx context.Context, fence admissionfeedback.Fence, number int, body string) (int64, error) {
	if fence(ctx) != nil {
		return 0, admissionfeedback.ErrNotSent
	}
	c.calls++
	c.number, c.body = number, body
	return c.id, c.err
}

func hold(issue int, cause string) store.ReadinessHold {
	return store.ReadinessHold{Repository: "o/r", IssueNumber: issue, HeldSince: time.Unix(1_800_000_000, 0), Cause: cause}
}

// A definitive hold is journaled, then posted once under the write fence.
func TestSenderRecordsTheHoldThenPostsOnce(t *testing.T) {
	on := func() bool { return true }
	j := &fakeJournal{holds: []store.ReadinessHold{hold(5, store.CauseCacheIncomplete)}, live: true}
	c := &fakeCommenter{id: 99}
	s := Sender{Journal: j, Writer: c, Repository: "o/r", Enabled: on}
	if got, err := s.Step(context.Background()); err != nil || got != "sent" || c.calls != 1 || c.number != 5 || j.finished[5] != "sent" {
		t.Fatal(got, err, c.calls, j.finished)
	}
	want, _ := Body(store.CauseCacheIncomplete)
	if c.body != want {
		t.Fatal("body", c.body)
	}
	j.holds = nil
	if got, err := s.Step(context.Background()); err != nil || got != "idle" || c.calls != 1 {
		t.Fatal("posted twice", got, err)
	}
	// A hold that ended before the send is superseded, never posted.
	j.holds, j.live = []store.ReadinessHold{hold(6, store.CauseBaselineRed)}, false
	if got, err := s.Step(context.Background()); err != nil || got != "superseded" || c.calls != 1 || j.finished[6] != "superseded" {
		t.Fatal(got, err)
	}
	// A failed forge call is uncertain (final), never retried.
	j.holds, j.live, c.err = []store.ReadinessHold{hold(7, store.CauseVerificationUnrunnable)}, true, errors.New("forge")
	if got, _ := s.Step(context.Background()); got != "uncertain" || j.finished[7] != "uncertain" {
		t.Fatal(got)
	}
	// A fence that cannot be read returns the row to pending.
	j.holds, c.err, j.liveErr = []store.ReadinessHold{hold(8, store.CauseVerificationUnrunnable)}, nil, errors.New("db")
	if _, err := s.Step(context.Background()); err == nil || j.released != 1 || j.finished[8] != "" {
		t.Fatal("fence read failure", err, j.released)
	}
}

// Off: nothing is read or posted.
func TestSenderDisabled(t *testing.T) {
	j := &fakeJournal{holds: []store.ReadinessHold{hold(5, store.CauseCacheIncomplete)}, live: true}
	c := &fakeCommenter{id: 1}
	got, err := Sender{Journal: j, Writer: c, Repository: "o/r", Enabled: func() bool { return false }}.Step(context.Background())
	if err != nil || got != "disabled" || len(j.recorded) != 0 || c.calls != 0 {
		t.Fatal(got, err)
	}
	if _, err := (Sender{}).Step(context.Background()); !errors.Is(err, ErrFeedback) {
		t.Fatal("misconfigured sender ran")
	}
}
