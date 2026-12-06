package execution_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationrecovery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// lookupWriter is a forge without a network that answers each attempt of an
// effect with the class scripted for it ("" answers exactly, as the forge
// would for the planned object). It passes the writer's pre-send fence with
// the exact request digest the real writer journals, so a lookup can bind
// the journaled request. It counts every attempt.
type lookupWriter struct {
	source string
	script map[string][]string
	mu     sync.Mutex
	sent   map[string]int
}

func (w *lookupWriter) attempt(ctx context.Context, f publication.WriteFence, kind, digest string) error {
	w.mu.Lock()
	n := w.sent[kind]
	w.sent[kind]++
	w.mu.Unlock()
	if e := f(ctx, digest); e != nil {
		return e
	}
	if n < len(w.script[kind]) && w.script[kind][n] != "" {
		return publication.StopError(w.script[kind][n])
	}
	return f(ctx, digest)
}

func (w *lookupWriter) CreateTree(ctx context.Context, f publication.WriteFence, p publication.TreePlan) (string, error) {
	x, e := publication.ExpectTree(p, w.source)
	if e != nil {
		return "", e
	}
	return p.ExpectedTreeSHA, w.attempt(ctx, f, "tree", x.RequestDigest)
}
func (w *lookupWriter) CreateCommit(ctx context.Context, f publication.WriteFence, p publication.TreePlan, parent string, date time.Time) (string, error) {
	x, e := publication.ExpectCommit(p, parent, date)
	if e != nil {
		return "", e
	}
	return x.SHA, w.attempt(ctx, f, "commit", x.RequestDigest)
}
func (w *lookupWriter) CreateBranch(ctx context.Context, f publication.WriteFence, p publication.TreePlan, sha string) error {
	return w.attempt(ctx, f, "branch", authority.Digest([]byte("branch "+sha)))
}
func (w *lookupWriter) CreatePullRequest(ctx context.Context, f publication.WriteFence, p publication.TreePlan, source, sha, digest string) (publication.PublishedPullRequest, error) {
	if e := w.attempt(ctx, f, "pull-request", authority.Digest([]byte("pull-request "+sha))); e != nil {
		return publication.PublishedPullRequest{}, e
	}
	return publication.PublishedPullRequest{Number: 41, HeadSHA: sha, Branch: p.Branch, URL: "https://github.com/" + p.Repository + "/pull/41"}, nil
}

// lookupForge is the read-only forge view: it answers each read of a kind
// with the next scripted observation and records what it was asked for.
type lookupForge struct {
	script map[string][]lookupAnswer
	mu     sync.Mutex
	seen   []publication.Expectation
}
type lookupAnswer struct {
	state string
	err   error
}

func (o *lookupForge) Observe(_ context.Context, x publication.Expectation) (publication.Observation, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, s := range o.seen {
		if s.Kind == x.Kind {
			n++
		}
	}
	o.seen = append(o.seen, x)
	answers := o.script[x.Kind]
	if n >= len(answers) {
		return publication.Observation{}, errors.New("unscripted read")
	}
	return publication.Observation{State: answers[n].state}, answers[n].err
}

type lookupRun struct {
	f      execution.QueuedPublicationTestFixture
	writer *lookupWriter
	forge  *lookupForge
	lines  []string
}

func newLookupRun(t *testing.T, writes map[string][]string, reads map[string][]lookupAnswer) *lookupRun {
	t.Helper()
	f := execution.NewQueuedPublicationTestFixture(t)
	return &lookupRun{f: f, writer: &lookupWriter{source: f.Source.SourceSHA, script: writes, sent: map[string]int{}}, forge: &lookupForge{script: reads}}
}

// runtime is the release manager's publication loop with the read-only
// forge view; observer false is a release without it (before issue #1013).
func (l *lookupRun) runtime(observer bool) publicationflow.Runtime {
	f := l.f
	r := publicationflow.Runtime{DB: f.DB, Writer: l.writer,
		Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil },
		Review: func() (publicationflow.ReviewPolicy, error) {
			return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
		},
		Fetch: func(_ context.Context, repo, sha string) (workspacebundle.Bundle, error) {
			if repo != f.Policy.Repository || sha != f.Source.SourceSHA {
				return workspacebundle.Bundle{}, errors.New("unplanned source")
			}
			return f.Source, nil
		},
		Log: func(format string, args ...any) { l.lines = append(l.lines, fmt.Sprintf(format, args...)) }}
	if observer {
		r.Observer = l.forge
	}
	return r
}

type lookupEffect struct {
	completed, notSent bool
	receipt            store.PublicationReceipt
}

// effects returns the journal rows of kind, oldest first.
func (l *lookupRun) effects(t *testing.T, kind string) []lookupEffect {
	t.Helper()
	rows, e := l.f.Admin.Pool.Query(`SELECT completed_at IS NOT NULL,not_sent_at IS NOT NULL,receipt FROM publication_effects WHERE request_id=$1 AND kind=$2 ORDER BY created_at`, l.f.PublicationID, kind)
	if e != nil {
		t.Fatal(e)
	}
	defer rows.Close()
	var out []lookupEffect
	for rows.Next() {
		var v lookupEffect
		var raw []byte
		if rows.Scan(&v.completed, &v.notSent, &raw) != nil || (raw != nil && authority.DecodeStrict(raw, &v.receipt) != nil) {
			t.Fatal("effect row")
		}
		out = append(out, v)
	}
	return out
}

func (l *lookupRun) request(t *testing.T) (string, string) {
	t.Helper()
	var state, reason string
	if e := l.f.Admin.Pool.QueryRow(`SELECT state,reason FROM publication_requests WHERE id=$1`, l.f.PublicationID).Scan(&state, &reason); e != nil {
		t.Fatal(e)
	}
	return state, reason
}

// planned is the object SHA the controller's lookup expected for kind,
// derived from the journaled request.
func (l *lookupRun) planned(t *testing.T, kind string) string {
	t.Helper()
	for _, x := range l.forge.seen {
		if x.Kind == kind {
			return x.SHA
		}
	}
	t.Fatal("no lookup of", kind)
	return ""
}

func exact() lookupAnswer   { return lookupAnswer{state: publication.ObservedExact} }
func absent() lookupAnswer  { return lookupAnswer{state: publication.ObservedAbsent} }
func differs() lookupAnswer { return lookupAnswer{state: publication.ObservedDifferent} }

// A 502 on the commit create whose object exists: the effect completes with
// the expected SHA and the publication continues to its pull request, with
// one commit write and one read.
func TestPublicationLookupCompletesAnAmbiguousWriteThatExists(t *testing.T) {
	for _, c := range []struct{ kind, class string }{{"commit", "status-502"}, {"tree", publication.StopTransport}, {"commit", publication.StopResponse}, {"tree", "status-5xx"}} {
		t.Run(c.kind+"-"+c.class, func(t *testing.T) {
			l := newLookupRun(t, map[string][]string{c.kind: {c.class}}, map[string][]lookupAnswer{c.kind: {exact()}})
			state, e := l.runtime(true).PollOnce(context.Background())
			if state != "pull-request-published" || e != nil {
				t.Fatal("publication did not continue", state, e)
			}
			if l.writer.sent[c.kind] != 1 || len(l.forge.seen) != 1 || l.forge.seen[0].Kind != c.kind {
				t.Fatal("writes and reads", l.writer.sent, l.forge.seen)
			}
			rows := l.effects(t, c.kind)
			if len(rows) != 1 || !rows[0].completed || rows[0].notSent || rows[0].receipt.SHA != l.planned(t, c.kind) || rows[0].receipt.Observed {
				t.Fatal("resolved effect", rows)
			}
			if c.kind == "commit" {
				// The branch and pull request point at the resolved commit.
				for _, kind := range []string{"branch", "pull-request"} {
					if r := l.effects(t, kind); len(r) != 1 || r[0].receipt.SHA != rows[0].receipt.SHA {
						t.Fatal("later effect does not use the resolved commit", kind, r)
					}
				}
			}
			if s, _ := l.request(t); s != "published" {
				t.Fatal("request state", s)
			}
			if !slices.Equal(l.lines, []string{"publication lookup: effect=" + c.kind + " outcome=resolved-by-lookup"}) {
				t.Fatal("log lines", l.lines)
			}
			if blocked, e := l.f.DB.PublicationBlocked(context.Background()); e != nil || blocked {
				t.Fatal("quarantined", e)
			}
		})
	}
}

// A 502 whose object is proven absent: the attempt is recorded not sent and
// the identical request is sent exactly once more as a fresh effect.
func TestPublicationLookupRetriesOnceAfterAbsent(t *testing.T) {
	for _, kind := range []string{"commit", "tree"} {
		t.Run(kind, func(t *testing.T) {
			l := newLookupRun(t, map[string][]string{kind: {"status-502", ""}}, map[string][]lookupAnswer{kind: {absent()}})
			state, e := l.runtime(true).PollOnce(context.Background())
			if state != "pull-request-published" || e != nil {
				t.Fatal("retry did not publish", state, e)
			}
			if l.writer.sent[kind] != 2 || len(l.forge.seen) != 1 {
				t.Fatal("writes and reads", l.writer.sent, len(l.forge.seen))
			}
			rows := l.effects(t, kind)
			if len(rows) != 2 || rows[0].completed || !rows[0].notSent || !rows[1].completed || rows[1].notSent || rows[1].receipt.SHA != l.planned(t, kind) {
				t.Fatal("journal of the retry", rows)
			}
			if !slices.Equal(l.lines, []string{"publication lookup: effect=" + kind + " outcome=retried-after-absent"}) {
				t.Fatal("log lines", l.lines)
			}
			if s, _ := l.request(t); s != "published" {
				t.Fatal("request state", s)
			}
		})
	}
	// The retry's own ambiguous outcome is still resolved by lookup when the
	// object then exists, but never retried again.
	t.Run("retry-ambiguous-then-exists", func(t *testing.T) {
		l := newLookupRun(t, map[string][]string{"commit": {"status-502", "status-504"}}, map[string][]lookupAnswer{"commit": {absent(), exact()}})
		if state, e := l.runtime(true).PollOnce(context.Background()); state != "pull-request-published" || e != nil {
			t.Fatal("publication did not continue", state, e)
		}
		rows := l.effects(t, "commit")
		if l.writer.sent["commit"] != 2 || len(rows) != 2 || !rows[0].notSent || !rows[1].completed {
			t.Fatal("journal", l.writer.sent, rows)
		}
		if !slices.Equal(l.lines, []string{"publication lookup: effect=commit outcome=retried-after-absent", "publication lookup: effect=commit outcome=resolved-by-lookup"}) {
			t.Fatal("log lines", l.lines)
		}
	})
	t.Run("retry-ambiguous-then-absent", func(t *testing.T) {
		l := newLookupRun(t, map[string][]string{"commit": {"status-502", "status-502", ""}}, map[string][]lookupAnswer{"commit": {absent(), absent()}})
		state, e := l.runtime(true).PollOnce(context.Background())
		if state != "publication-stopped" || publicationflow.DiagnosticStage(e) != "commit-status-502" {
			t.Fatal("second absence did not stop", state, e)
		}
		rows := l.effects(t, "commit")
		if l.writer.sent["commit"] != 2 || len(rows) != 2 || !rows[0].notSent || rows[1].completed || rows[1].notSent {
			t.Fatal("a retry was retried", l.writer.sent, rows)
		}
		if !slices.Equal(l.lines, []string{"publication lookup: effect=commit outcome=retried-after-absent", "publication lookup: effect=commit outcome=absent-after-retry"}) {
			t.Fatal("log lines", l.lines)
		}
		if blocked, e := l.f.DB.PublicationBlocked(context.Background()); e != nil || !blocked {
			t.Fatal("uncertain retry did not quarantine", e)
		}
	})
}

// Anything else keeps today's quarantine: a different or unreadable object,
// a status that is not ambiguous, a branch or pull request effect, and a
// release without the read-only forge view.
func TestPublicationLookupKeepsTheQuarantineOtherwise(t *testing.T) {
	for _, c := range []struct {
		name, kind, class string
		reads             []lookupAnswer
		observer          bool
		outcome           string
	}{
		{"commit-mismatch", "commit", "status-502", []lookupAnswer{differs()}, true, "mismatch"},
		{"commit-unreadable", "commit", "status-502", []lookupAnswer{{err: errors.New("forge 503")}}, true, "unavailable"},
		{"tree-unreadable", "tree", publication.StopTransport, []lookupAnswer{{state: "unknown"}}, true, "unavailable"},
		{"commit-422", "commit", "status-422", nil, true, ""},
		{"commit-mismatched-201", "commit", publication.StopMismatch, nil, true, ""},
		{"commit-fence", "commit", publication.StopFence, nil, true, ""},
		{"branch-502", "branch", "status-502", nil, true, ""},
		{"pull-request-502", "pull-request", "status-502", nil, true, ""},
		{"commit-without-observer", "commit", "status-502", nil, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newLookupRun(t, map[string][]string{c.kind: {c.class, ""}}, map[string][]lookupAnswer{c.kind: c.reads})
			state, e := l.runtime(c.observer).PollOnce(context.Background())
			if state != "publication-stopped" || publicationflow.DiagnosticStage(e) != c.kind+"-"+c.class {
				t.Fatal("stop", state, e)
			}
			if l.writer.sent[c.kind] != 1 || len(l.forge.seen) != len(c.reads) {
				t.Fatal("writes and reads", l.writer.sent, len(l.forge.seen))
			}
			if rows := l.effects(t, c.kind); len(rows) != 1 || rows[0].completed || rows[0].notSent {
				t.Fatal("effect changed", rows)
			}
			if s, reason := l.request(t); s != "failed" || reason != "uncertain" {
				t.Fatal("request", s, reason)
			}
			if blocked, e := l.f.DB.PublicationBlocked(context.Background()); e != nil || !blocked {
				t.Fatal("not quarantined", e)
			}
			var want []string
			if c.outcome != "" {
				want = []string{"publication lookup: effect=" + c.kind + " outcome=" + c.outcome}
			}
			if !slices.Equal(l.lines, want) {
				t.Fatal("log lines", l.lines)
			}
		})
	}
}

// An installation quarantined by a release without the lookup (one failed
// request with an uncertain commit effect after a 502) recovers in place
// after the upgrade: the poll reads the expected commit after the settle
// window, closes the effect and lifts the quarantine.
func TestPublicationLookupReconcilesAnExistingQuarantinedCommit(t *testing.T) {
	for _, c := range []struct {
		name    string
		answer  lookupAnswer
		outcome string
	}{
		{"exists", exact(), publicationrecovery.Completed},
		{"absent", absent(), publicationrecovery.NotSent},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newLookupRun(t, map[string][]string{"commit": {"status-502"}}, map[string][]lookupAnswer{"commit": {c.answer}})
			ctx := context.Background()
			if state, e := l.runtime(false).PollOnce(ctx); state != "publication-stopped" || publicationflow.DiagnosticStage(e) != "commit-status-502" {
				t.Fatal("old release stop", state, e)
			}
			// The upgraded release: the same journal, now with the read-only
			// view and the reconciler. Inside the settle window it waits.
			var reconciled []string
			r := l.runtime(true)
			r.Reconciler = &publicationrecovery.Reconciler{DB: l.f.DB, Log: func(format string, args ...any) { reconciled = append(reconciled, fmt.Sprintf(format, args...)) },
				Policy: func() (authority.Policy, error) { return l.f.Policy, nil },
				Fetch:  func(context.Context, string, string) (workspacebundle.Bundle, error) { return l.f.Source, nil }}
			if state, e := r.PollOnce(ctx); state != "publication-quarantined" || e != nil || len(l.forge.seen) != 0 {
				t.Fatal("unsettled effect observed", state, e)
			}
			if _, e := l.f.Admin.Pool.Exec(`UPDATE publication_requests SET claim_until=clock_timestamp()-interval '3 minutes' WHERE id=$1`, l.f.PublicationID); e != nil {
				t.Fatal(e)
			}
			if state, e := r.PollOnce(ctx); state != "publication-reconciled" || e != nil {
				t.Fatal("quarantine not lifted", state, e)
			}
			if len(l.forge.seen) != 1 || l.forge.seen[0].Kind != "commit" || l.writer.sent["commit"] != 1 {
				t.Fatal("reconciliation wrote or read unexpectedly", l.writer.sent, l.forge.seen)
			}
			if !slices.Equal(reconciled, []string{"publication reconciliation: effect=commit outcome=" + c.outcome}) {
				t.Fatal("log lines", reconciled)
			}
			rows := l.effects(t, "commit")
			if len(rows) != 1 || rows[0].completed != (c.outcome == publicationrecovery.Completed) || rows[0].notSent != (c.outcome == publicationrecovery.NotSent) {
				t.Fatal("reconciled effect", rows)
			}
			if c.outcome == publicationrecovery.Completed && (!rows[0].receipt.Observed || rows[0].receipt.SHA != l.forge.seen[0].SHA) {
				t.Fatal("observed receipt", rows[0].receipt)
			}
			if blocked, e := l.f.DB.PublicationBlocked(ctx); e != nil || blocked {
				t.Fatal("still quarantined", e)
			}
			// The next poll selects queued work as usual (none is left).
			if state, e := r.PollOnce(ctx); state != "publication-idle" || e != nil {
				t.Fatal("poll after reconciliation", state, e)
			}
		})
	}
}

// The journal admits the retry only as the release manager plans it: one
// retry of a tree or commit, after its first attempt is known unsent, under
// the live claim. A refused begin stops the claim (BeginPublicationEffect),
// so each refusal of a begin ends its own fixture.
func TestPublicationRetryJournalRules(t *testing.T) {
	ctx := context.Background()
	digest := func(s string) string { return authority.Digest([]byte(s)) }
	absentSHA := strings.Repeat("e", 40)
	receipt := func(kind, sha string) store.PublicationReceipt {
		return store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: kind, SHA: strings.Repeat(sha, 40)}
	}
	claimed := func(t *testing.T) (execution.QueuedPublicationTestFixture, store.PublicationClaim) {
		t.Helper()
		f := execution.NewQueuedPublicationTestFixture(t)
		claim, e := f.DB.ClaimPublication(ctx, f.PublicationID, strings.Repeat("d", 64))
		if e != nil {
			t.Fatal(e)
		}
		return f, claim
	}
	failed := func(t *testing.T, f execution.QueuedPublicationTestFixture) {
		t.Helper()
		var state string
		if e := f.Admin.Pool.QueryRow(`SELECT state FROM publication_requests WHERE id=$1`, f.PublicationID).Scan(&state); e != nil || state != "failed" {
			t.Fatal("refused begin did not stop the claim", state, e)
		}
	}
	t.Run("one-retry-then-the-next-effect", func(t *testing.T) {
		f, claim := claimed(t)
		db := f.DB
		tree, e := db.BeginPublicationEffect(ctx, claim, "tree", digest("tree"))
		if e != nil {
			t.Fatal(e)
		}
		forged := tree
		forged.Token = "00000000-0000-4000-8000-000000000000"
		if db.RecordPublicationEffectAbsent(ctx, forged, absentSHA) == nil {
			t.Fatal("absence recorded for another intent")
		}
		if db.RecordPublicationEffectAbsent(ctx, tree, absentSHA) != nil {
			t.Fatal("first attempt absence refused")
		}
		if db.RecordPublicationEffectAbsent(ctx, tree, absentSHA) == nil {
			t.Fatal("absence recorded twice")
		}
		retry, e := db.BeginPublicationEffect(ctx, claim, "tree", digest("tree"))
		if e != nil {
			t.Fatal("retry refused", e)
		}
		// The retry itself can never be marked unsent by lookup: no third attempt.
		if db.RecordPublicationEffectAbsent(ctx, retry, absentSHA) == nil {
			t.Fatal("retry recorded absent")
		}
		if db.AcknowledgePublicationEffect(ctx, retry, receipt("tree", "b")) != nil {
			t.Fatal("retry acknowledgement")
		}
		commit, e := db.BeginPublicationEffect(ctx, claim, "commit", digest("commit"))
		if e != nil {
			t.Fatal("commit after a retried tree", e)
		}
		if db.RecordPublicationEffectAbsent(ctx, commit, absentSHA) != nil {
			t.Fatal("commit absence refused")
		}
		commit, e = db.BeginPublicationEffect(ctx, claim, "commit", digest("commit"))
		if e != nil || db.AcknowledgePublicationEffect(ctx, commit, receipt("commit", "c")) != nil {
			t.Fatal("commit retry", e)
		}
		evidence, e := db.ReadPublicationEffects(ctx, claim)
		if e != nil || len(evidence) != 2 || evidence[0].Kind != "tree" || evidence[1].Kind != "commit" {
			t.Fatal("evidence must exclude the unsent attempts", evidence, e)
		}
		branch, e := db.BeginPublicationEffect(ctx, claim, "branch", digest("branch"))
		if e != nil {
			t.Fatal(e)
		}
		if db.RecordPublicationEffectAbsent(ctx, branch, absentSHA) == nil {
			t.Fatal("branch absence recorded")
		}
		// A branch sealed before its send is never retried.
		if db.SealPublicationNotSent(ctx, branch) != nil {
			t.Fatal("seal")
		}
		if _, e = db.BeginPublicationEffect(ctx, claim, "branch", digest("branch")); e == nil {
			t.Fatal("branch retried")
		}
		failed(t, f)
	})
	t.Run("no-second-live-attempt", func(t *testing.T) {
		f, claim := claimed(t)
		tree, e := f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree"))
		if e != nil || f.DB.RecordPublicationEffectAbsent(ctx, tree, absentSHA) != nil {
			t.Fatal(e)
		}
		if _, e = f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree")); e != nil {
			t.Fatal("retry refused", e)
		}
		if _, e = f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree")); e == nil {
			t.Fatal("a third tree attempt was admitted")
		}
		failed(t, f)
		if blocked, e := f.DB.PublicationBlocked(ctx); e != nil || !blocked {
			t.Fatal("the uncertain retry must quarantine", e)
		}
	})
	t.Run("no-retry-without-absence", func(t *testing.T) {
		f, claim := claimed(t)
		if _, e := f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree")); e != nil {
			t.Fatal(e)
		}
		if _, e := f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree")); e == nil {
			t.Fatal("an uncertain tree was retried")
		}
		failed(t, f)
	})
	t.Run("retry-needs-the-identical-request", func(t *testing.T) {
		f, claim := claimed(t)
		commitTree, e := f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree"))
		if e != nil || f.DB.RecordPublicationEffectAbsent(ctx, commitTree, absentSHA) != nil {
			t.Fatal(e)
		}
		// The absence record names the kind and the expected object.
		var raw []byte
		if e := f.Admin.Pool.QueryRow(`SELECT receipt FROM publication_effects WHERE request_id=$1 AND kind='tree' AND not_sent_at IS NOT NULL AND completed_at IS NULL`, f.PublicationID).Scan(&raw); e != nil {
			t.Fatal(e)
		}
		var absence store.PublicationAbsence
		if authority.DecodeStrict(raw, &absence) != nil || absence != (store.PublicationAbsence{Version: "ai-sdlc.publication-absence/v1", Kind: "tree", SHA: absentSHA}) {
			t.Fatal("absence record", string(raw))
		}
		if _, e = f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("another tree")); e == nil {
			t.Fatal("a retry with another request digest was admitted")
		}
		failed(t, f)
	})
	t.Run("pre-send-seal-never-unlocks-a-retry", func(t *testing.T) {
		f, claim := claimed(t)
		tree, e := f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree"))
		if e != nil || f.DB.SealPublicationNotSent(ctx, tree) != nil {
			t.Fatal("seal", e)
		}
		// A sealed row is known unsent but carries no lookup-proven absence.
		if f.DB.RecordPublicationEffectAbsent(ctx, tree, absentSHA) == nil {
			t.Fatal("absence recorded on a sealed row")
		}
		if _, e = f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree")); e == nil {
			t.Fatal("a pre-send seal unlocked a retry")
		}
		failed(t, f)
	})
	t.Run("malformed-absence-never-unlocks-a-retry", func(t *testing.T) {
		f, claim := claimed(t)
		tree, e := f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree"))
		if e != nil {
			t.Fatal(e)
		}
		if f.DB.RecordPublicationEffectAbsent(ctx, tree, "not-a-sha") == nil {
			t.Fatal("absence without an object SHA")
		}
		// A known-unsent row whose record is not an absence of this kind.
		forged := []byte(`{"version":"ai-sdlc.publication-absence/v1","kind":"commit","sha":"` + absentSHA + `"}`)
		if _, e := f.Admin.Pool.Exec(`UPDATE publication_effects SET not_sent_at=clock_timestamp(),receipt=$2,receipt_digest=$3 WHERE request_id=$1 AND kind='tree'`, f.PublicationID, forged, authority.Digest(forged)); e != nil {
			t.Fatal(e)
		}
		if _, e = f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree")); e == nil {
			t.Fatal("an absence record of another kind unlocked a retry")
		}
		failed(t, f)
	})
	t.Run("absence-needs-the-live-claim", func(t *testing.T) {
		f, claim := claimed(t)
		tree, e := f.DB.BeginPublicationEffect(ctx, claim, "tree", digest("tree"))
		if e != nil {
			t.Fatal(e)
		}
		if f.DB.StopPublication(ctx, claim, "uncertain") != nil {
			t.Fatal("stop")
		}
		if f.DB.RecordPublicationEffectAbsent(ctx, tree, absentSHA) == nil {
			t.Fatal("absence recorded after the claim ended")
		}
		if blocked, e := f.DB.PublicationBlocked(ctx); e != nil || !blocked {
			t.Fatal("uncertain effect lost", e)
		}
	})
}
