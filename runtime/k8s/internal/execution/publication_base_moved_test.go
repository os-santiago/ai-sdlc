package execution_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// mainAt is a read-only view of main for the check before the claim.
type mainAt struct {
	head  string
	err   error
	reads int
}

func (m *mainAt) MainHead(context.Context) (string, error) {
	m.reads++
	return m.head, m.err
}

// movedBaseWriter completes tree, commit and branch exactly, then answers
// the pull request as the forge does when main moved after the check: the
// planned pull request, created (both fence calls), on another base.
type movedBaseWriter struct {
	stopAtWriter
	class string
}

func (w *movedBaseWriter) CreatePullRequest(ctx context.Context, f publication.WriteFence, p publication.TreePlan, source, sha, digest string) (publication.PublishedPullRequest, error) {
	w.sent = append(w.sent, "pull-request")
	d := authority.Digest([]byte("pull-request"))
	if e := f(ctx, d); e != nil {
		return publication.PublishedPullRequest{}, e
	}
	if e := f(ctx, d); e != nil {
		return publication.PublishedPullRequest{}, e
	}
	pr := publication.PublishedPullRequest{Number: 67, HeadSHA: sha, Branch: p.Branch, URL: "https://github.com/" + p.Repository + "/pull/67", BaseSHA: strings.Repeat("9", 40)}
	return pr, publication.StopError(w.class)
}

func baseMovedRuntime(f execution.QueuedPublicationTestFixture, writer publicationflow.Transport, base publicationflow.BaseReader, fetches *int) publicationflow.Runtime {
	r := publicationflow.Runtime{DB: f.DB, Writer: writer,
		Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil },
		Review: func() (publicationflow.ReviewPolicy, error) {
			return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
		},
		Fetch: func(_ context.Context, repo, sha string) (workspacebundle.Bundle, error) {
			*fetches++
			if repo != f.Policy.Repository || sha != f.Source.SourceSHA {
				return workspacebundle.Bundle{}, errors.New("unplanned source")
			}
			return f.Source, nil
		},
		Log: func(string, ...any) {}}
	if base != nil {
		r.Base = base
	}
	return r
}

func publicationRequestState(t *testing.T, f execution.QueuedPublicationTestFixture) (string, string, bool) {
	t.Helper()
	var state, reason string
	var claimed bool
	if e := f.Admin.Pool.QueryRow(`SELECT state,reason,claim_token IS NOT NULL FROM publication_requests WHERE id=$1`, f.PublicationID).Scan(&state, &reason, &claimed); e != nil {
		t.Fatal(e)
	}
	return state, reason, claimed
}

// Issue #1265, before any effect: when main no longer equals the candidate's
// source, the release manager refuses the queued request with the known
// reason base-moved before the claim, so no forge write is planned or sent
// and publication is never quarantined. Main unchanged, or unreadable,
// publishes as before.
func TestPublicationStopsBeforeAnyEffectWhenMainMoved(t *testing.T) {
	t.Run("moved", func(t *testing.T) {
		f := execution.NewQueuedPublicationTestFixture(t)
		ctx := context.Background()
		writer := &stopAtWriter{}
		base := &mainAt{head: strings.Repeat("9", 40)}
		fetches := 0
		state, e := baseMovedRuntime(f, writer, base, &fetches).PollOnce(ctx)
		var stopped publicationflow.ControllerError
		if state != "publication-stopped" || !errors.As(e, &stopped) || stopped.Stage != "base" || publicationflow.DiagnosticStage(e) != "base-moved" {
			t.Fatal("stop", state, e)
		}
		if base.reads != 1 || len(writer.sent) != 0 {
			t.Fatal("a forge write was sent on a moved base", base.reads, writer.sent)
		}
		if s, reason, claimed := publicationRequestState(t, f); s != "failed" || reason != store.PublicationBaseMoved || claimed {
			t.Fatal("request", s, reason, claimed)
		}
		var effects int
		if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM publication_effects WHERE request_id=$1`, f.PublicationID).Scan(&effects); e != nil || effects != 0 {
			t.Fatal("effects journaled", effects, e)
		}
		if blocked, e := f.DB.PublicationBlocked(ctx); e != nil || blocked {
			t.Fatal("a moved base quarantined publication", e)
		}
		// The refusal is terminal: the next poll finds nothing to do.
		if state, e := baseMovedRuntime(f, writer, base, &fetches).PollOnce(ctx); state != "publication-idle" || e != nil {
			t.Fatal("refused request selected again", state, e)
		}
	})
	for name, base := range map[string]*mainAt{
		"unchanged":  {},
		"unreadable": {err: errors.New("status 503")},
	} {
		t.Run(name, func(t *testing.T) {
			f := execution.NewQueuedPublicationTestFixture(t)
			if name == "unchanged" {
				base.head = f.Source.SourceSHA
			}
			writer := &lookupWriter{source: f.Source.SourceSHA, sent: map[string]int{}}
			fetches := 0
			state, e := baseMovedRuntime(f, writer, base, &fetches).PollOnce(context.Background())
			if state != "pull-request-published" || e != nil || base.reads != 1 {
				t.Fatal("publication", state, e, base.reads)
			}
			if s, reason, _ := publicationRequestState(t, f); s != "published" || reason != "" {
				t.Fatal("request", s, reason)
			}
		})
	}
}

// Issue #1265, the race after the check: main moves between the check and
// the pull request's creation, so the forge creates the planned pull
// request on the new tip of main. That effect is known, not uncertain: it is
// acknowledged with the pull request's number, the request stops with
// base-moved (never published, so never merged) and publication is not
// quarantined. A pull request mismatch stays uncertain and quarantines, as
// before.
func TestPublicationRecordsAPullRequestOnAMovedBaseAsKnown(t *testing.T) {
	f := execution.NewQueuedPublicationTestFixture(t)
	ctx := context.Background()
	writer := &movedBaseWriter{class: publication.StopBaseMoved}
	base := &mainAt{head: f.Source.SourceSHA}
	fetches := 0
	state, e := baseMovedRuntime(f, writer, base, &fetches).PollOnce(ctx)
	var stopped publicationflow.ControllerError
	if state != "publication-stopped" || !errors.As(e, &stopped) || stopped.Stage != "pull-request" || publicationflow.DiagnosticStage(e) != "pull-request-base-moved" {
		t.Fatal("stop", state, e)
	}
	if strings.Join(writer.sent, ",") != "tree,commit,branch,pull-request" {
		t.Fatal("writes", writer.sent)
	}
	if s, reason, _ := publicationRequestState(t, f); s != "failed" || reason != store.PublicationBaseMoved {
		t.Fatal("request", s, reason)
	}
	var completed bool
	var raw []byte
	if e := f.Admin.Pool.QueryRow(`SELECT completed_at IS NOT NULL,receipt FROM publication_effects WHERE request_id=$1 AND kind='pull-request'`, f.PublicationID).Scan(&completed, &raw); e != nil || !completed {
		t.Fatal("pull request effect not acknowledged", e)
	}
	var receipt store.PublicationReceipt
	if authority.DecodeStrict(raw, &receipt) != nil || receipt.PullRequest != 67 || receipt.Observed {
		t.Fatal("receipt", string(raw))
	}
	if blocked, e := f.DB.PublicationBlocked(ctx); e != nil || blocked {
		t.Fatal("a known pull request quarantined publication", e)
	}
	var published int
	if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM published_records WHERE publication_id=$1`, f.PublicationID).Scan(&published); e != nil || published != 0 {
		t.Fatal("a pull request on a moved base was published", published, e)
	}

	// Strictness of every other field is unchanged: a mismatch with the
	// pull request returned is still uncertain and quarantines.
	g := execution.NewQueuedPublicationTestFixture(t)
	mismatch := &movedBaseWriter{class: publication.StopMismatch}
	fetches = 0
	state, e = baseMovedRuntime(g, mismatch, &mainAt{head: g.Source.SourceSHA}, &fetches).PollOnce(ctx)
	if state != "publication-stopped" || publicationflow.DiagnosticStage(e) != "pull-request-mismatch" {
		t.Fatal("mismatch stop", state, e)
	}
	if s, reason, _ := publicationRequestState(t, g); s != "failed" || reason != "uncertain" {
		t.Fatal("mismatch request", s, reason)
	}
	if blocked, e := g.DB.PublicationBlocked(ctx); e != nil || !blocked {
		t.Fatal("a pull request mismatch did not quarantine", e)
	}
}
