package publicationflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type fakeFastForward struct {
	before, after error // returned before or after the pre-send fence
	calls         int
}

func (f *fakeFastForward) FastForward(ctx context.Context, fence externalreview.WriteFence, branch, parent, commit string) error {
	f.calls++
	if f.before != nil {
		return f.before
	}
	if fence(ctx) != nil {
		return externalreview.ErrForge
	}
	return f.after
}

// The republisher follows the journal's two-call fence with one request
// digest, and reports "not sent" only when the write never reached its
// pre-send fence.
func TestForgeRepublisherFenceProtocol(t *testing.T) {
	branch, parent, commit := "ai-sdlc/issue-3-"+strings.Repeat("b", 32), strings.Repeat("d", 40), strings.Repeat("1", 40)
	digest := publication.RepublishDigest(branch, parent, commit)
	for name, c := range map[string]struct {
		writer          *fakeFastForward
		enabled         bool
		wantErr, unsent bool
		wantFences      int
	}{
		"sent":            {&fakeFastForward{}, true, false, false, 2},
		"moved":           {&fakeFastForward{before: externalreview.ErrMoved}, true, true, true, 1},
		"lost-response":   {&fakeFastForward{after: externalreview.ErrForge}, true, true, false, 2},
		"policy-disabled": {&fakeFastForward{}, false, true, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var digests []string
			fence := func(_ context.Context, d string) error { digests = append(digests, d); return nil }
			r := ForgeRepublisher{Writer: c.writer, Enabled: func() bool { return c.enabled }}
			e := r.FastForward(context.Background(), fence, branch, parent, commit)
			if (e != nil) != c.wantErr || errors.Is(e, ErrRepublishNotSent) != c.unsent || len(digests) != c.wantFences {
				t.Fatal(e, digests)
			}
			for _, d := range digests {
				if d != digest {
					t.Fatal("fence digest", d)
				}
			}
		})
	}
	// The fence passes call 1 (the journal records the intent) and refuses
	// call 2: the write is never sent, so it must be reported not sent.
	t.Run("second-fence-refused", func(t *testing.T) {
		w := &fakeFastForward{}
		calls := 0
		fence := func(_ context.Context, d string) error {
			calls++
			if d != digest {
				t.Fatal("fence digest", d)
			}
			if calls == 2 {
				return errors.New("round no longer live")
			}
			return nil
		}
		e := (ForgeRepublisher{Writer: w, Enabled: func() bool { return true }}).FastForward(context.Background(), fence, branch, parent, commit)
		if e == nil || !errors.Is(e, ErrRepublishNotSent) || calls != 2 || w.calls != 1 {
			t.Fatal("a refused second fence was not reported not sent", e, calls)
		}
		if !republishNotSent(e, calls, true) {
			t.Fatal("the controller would not seal a refused second fence")
		}
	})
	// A refused intent stops before the writer; invalid requests never reach it.
	w := &fakeFastForward{}
	if (ForgeRepublisher{Writer: w, Enabled: func() bool { return true }}).FastForward(context.Background(), func(context.Context, string) error { return errors.New("refused") }, branch, parent, commit) == nil || w.calls != 0 {
		t.Fatal("refused intent reached the writer")
	}
	for _, r := range []ForgeRepublisher{{Writer: w}, {Enabled: func() bool { return true }}} {
		if r.FastForward(context.Background(), func(context.Context, string) error { return nil }, branch, parent, commit) == nil {
			t.Fatal("incomplete republisher wrote")
		}
	}
	if (ForgeRepublisher{Writer: w, Enabled: func() bool { return true }}).FastForward(context.Background(), func(context.Context, string) error { return nil }, branch, parent, parent) == nil || w.calls != 0 {
		t.Fatal("a non-forward republish reached the writer")
	}
}

// The publication command copies the external review reference of the
// candidate's signed generation, and only a well-formed one bound to the
// candidate's identity.
func TestGeneratedReferenceComesFromTheBoundGeneration(t *testing.T) {
	ref := &externalreview.Reference{RoundID: "external-repair-" + strings.Repeat("a", 64), PublicationID: "publication-" + strings.Repeat("b", 64), Round: 1,
		StartCandidateID: "execution-" + strings.Repeat("c", 64), ParentHeadSHA: strings.Repeat("d", 40), BaseSHA: strings.Repeat("e", 40),
		FeedbackSHA256: strings.Repeat("f", 64), StartTreeSHA256: strings.Repeat("1", 64), OriginalTreeSHA256: strings.Repeat("2", 64), DeadlineAt: 1}
	candidateOf := func(c execution.Command) store.VerificationCandidate {
		raw, _ := json.Marshal(c)
		return store.VerificationCandidate{Record: store.CandidateRecord{RequestID: c.ID()}, Payload: raw}
	}
	plain := execution.Command{Version: execution.Version, WorkItemID: "w", Attempt: 1}
	if got, e := generatedReference(candidateOf(plain)); e != nil || got != nil {
		t.Fatal("an ordinary candidate has a reference", got, e)
	}
	external := plain
	external.Attempt, external.ExternalReview = 2, ref
	if got, e := generatedReference(candidateOf(external)); e != nil || got == nil || *got != *ref {
		t.Fatal("reference not copied", got, e)
	}
	bad := external
	invalid := *ref
	invalid.Round = 9
	bad.ExternalReview = &invalid
	if _, e := generatedReference(candidateOf(bad)); e == nil {
		t.Fatal("a malformed reference was copied")
	}
	other := candidateOf(external)
	other.Record.RequestID = plain.ID()
	if _, e := generatedReference(other); e == nil {
		t.Fatal("a payload of another candidate was read")
	}
}

// The controller seals an intent not sent only when the republisher says so
// after the intent was journaled, at call 1 or 2; every other failure stays
// uncertain for reconciliation.
func TestRepublishNotSentSealsOnlyKnownNoSends(t *testing.T) {
	notSent := errors.Join(ErrRepublishNotSent, externalreview.ErrForge)
	for name, c := range map[string]struct {
		e      error
		calls  int
		intent bool
		want   bool
	}{
		"moved before the fence": {notSent, 1, true, true},
		"second fence refused":   {notSent, 2, true, true},
		"sent and lost":          {externalreview.ErrForge, 2, true, false},
		"moved after the send":   {externalreview.ErrMoved, 2, true, false},
		"no intent recorded":     {notSent, 1, false, false},
		"no fence call":          {notSent, 0, true, false},
		"third call":             {notSent, 3, true, false},
		"success":                {nil, 2, true, false},
	} {
		if got := republishNotSent(c.e, c.calls, c.intent); got != c.want {
			t.Error(name, got)
		}
	}
}
