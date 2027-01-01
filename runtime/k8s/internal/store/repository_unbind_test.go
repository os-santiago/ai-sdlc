package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// These tests cover UnbindRepository (issue #1757, stage S4) on the real
// schema: the unbind ends the bound repository's work as a disconnect does
// and records one unbound row; it is refused, changing nothing, unless the
// installation is bound to that repository, and while work is in flight;
// and DisconnectRepository reads an unbound installation as serving none.

// newestConnection is the newest connection record: repository, state and
// authority revision.
func newestConnection(t *testing.T, admin *DB) (string, string, string) {
	t.Helper()
	var repository, state, revision string
	if err := admin.Pool.QueryRow(`SELECT repository,state,authority_revision FROM repository_connections ORDER BY at DESC,id DESC LIMIT 1`).
		Scan(&repository, &state, &revision); err != nil {
		t.Fatal(err)
	}
	return repository, state, revision
}

func bound(t *testing.T, admin *DB, repository string) bool {
	t.Helper()
	inspection, err := admin.InspectRepositoryBinding(context.Background(), repository, qhex("intake"))
	if err != nil {
		t.Fatal(err)
	}
	return inspection.Bound
}

// frozenConnection is the binding an unbind records: the repository with
// the frozen policy's revision.
func frozenConnection(repository string) RepositoryConnection {
	c := quiescenceConnection(repository)
	c.AuthorityRevision = qhex("frozen policy")
	c.Reason = "unbound by the operator"
	return c
}

// The happy path: queued work is stopped, the work item failed, the stale
// intent recorded and the stranding dropped, and one unbound row names the
// repository and the frozen policy revision. The inspection reads unbound.
func TestUnbindRepositoryEndsWorkAndRecordsUnbound(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	rebound(t, admin)
	f := newQuiescenceFixture(t, admin)
	other := newQuiescenceFixture(t, admin)
	if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection(f.repository)); err != nil {
		t.Fatal(err)
	}
	if !bound(t, admin, f.repository) {
		t.Fatal("a connected installation reads unbound")
	}
	f.seed(`UPDATE execution_requests SET state='queued',stop_reason='' WHERE id='{gen}'`,
		`INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason) VALUES('{pub}','{repo}',7,1,70,'ai-sdlc/issue-7-`+strings.Repeat("c", 32)+`','authority')`)
	otherBefore := other.snapshot()
	var connections int
	if err := admin.Pool.QueryRow(`SELECT count(*) FROM repository_connections`).Scan(&connections); err != nil {
		t.Fatal(err)
	}
	result, err := admin.UnbindRepository(ctx, frozenConnection(f.repository))
	if err != nil || result != (RepositoryDisconnect{WorkItems: 1, Executions: 1, Strandings: 1}) {
		t.Fatal("the unbind did not end the repository's work", result, err)
	}
	if repository, state, revision := newestConnection(t, admin); repository != f.repository || state != RepositoryUnbound || revision != qhex("frozen policy") {
		t.Fatal("the unbind did not record the repository and the frozen revision", repository, state, revision)
	}
	var after int
	if err := admin.Pool.QueryRow(`SELECT count(*) FROM repository_connections`).Scan(&after); err != nil || after != connections+1 {
		t.Fatal("the unbind did not record exactly one row", after, err)
	}
	var stop string
	if err := admin.Pool.QueryRow(`SELECT stop_reason FROM execution_requests WHERE id=$1`, f.generation).Scan(&stop); err != nil || stop != RepositoryDisconnectedStop {
		t.Fatal("the queued generation was not stopped as disconnected", stop, err)
	}
	if q := f.inspect(); q != (RepositoryQuiescence{}) {
		t.Fatal("the unbound repository is not quiescent", q.Summary())
	}
	// The snapshot ends with the installation-wide connection count.
	if rows := func(s string) string { return s[:strings.LastIndex(s, "|")] }; rows(other.snapshot()) != rows(otherBefore) {
		t.Fatal("the unbind changed another repository")
	}
	if bound(t, admin, f.repository) || bound(t, admin, other.repository) {
		t.Fatal("an unbound installation reads bound")
	}
	// A rotation's record cannot bind it again (issue #1757 S7a); the next
	// connect does.
	if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection(other.repository)); !errors.Is(err, ErrRepositoryUnbound) {
		t.Fatal("a rotation's record bound an unbound installation", err)
	}
	connectAfterUnbind(t, admin, f.repository, other.repository)
	if !bound(t, admin, other.repository) {
		t.Fatal("a connection after an unbind reads unbound")
	}
}

// An unbind is refused with ErrRepositoryNotBound, changing nothing, unless
// the newest connected-or-unbound record is a connected record naming the
// repository: with no record, while another repository is bound, after the
// repository was unbound (twice is refused) and after another one was. A
// disconnected record does not bind: it is not read.
func TestUnbindRepositoryRefusesARepositoryNotBound(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	rebound(t, admin)
	f := newQuiescenceFixture(t, admin)
	refused := func(why string) {
		t.Helper()
		before := f.snapshot()
		if _, err := admin.UnbindRepository(ctx, frozenConnection(f.repository)); !errors.Is(err, ErrRepositoryNotBound) || f.snapshot() != before {
			t.Fatal("an unbind was not refused unchanged:", why, err)
		}
	}
	// Another repository is bound (rebound recorded a home).
	refused("another repository is bound")
	if _, err := admin.Pool.Exec(emptyRepositoryConnections); err != nil {
		t.Fatal(err)
	}
	refused("no connection record")
	if !bound(t, admin, f.repository) {
		t.Fatal("an installation with no connection record reads unbound")
	}
	if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection(f.repository)); err != nil {
		t.Fatal(err)
	}
	// The repository disconnected after it was connected is still the newest
	// connected record, but a disconnect is refused for it (served), so that
	// order only arises for another repository: a disconnected row of
	// another repository is not read.
	g := newQuiescenceFixture(t, admin)
	if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection(g.repository)); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository)); err != nil {
		t.Fatal(err)
	}
	refused("the repository was disconnected after another was bound")
	if _, err := admin.UnbindRepository(ctx, frozenConnection(g.repository)); err != nil {
		t.Fatal("the bound repository did not unbind", err)
	}
	refused("another repository was unbound")
	before := g.snapshot()
	if _, err := admin.UnbindRepository(ctx, frozenConnection(g.repository)); !errors.Is(err, ErrRepositoryNotBound) || g.snapshot() != before {
		t.Fatal("an unbound repository was unbound twice", err)
	}
	// An invalid binding is refused before anything is read.
	invalid := frozenConnection(g.repository)
	invalid.AuthorityRevision = "short"
	if _, err := admin.UnbindRepository(ctx, invalid); !errors.Is(err, ErrRepositoryConnection) {
		t.Fatal("an invalid binding was admitted", err)
	}
	var nilDB *DB
	if _, err := nilDB.UnbindRepository(ctx, frozenConnection(g.repository)); !errors.Is(err, ErrRepositoryConnection) {
		t.Fatal("a nil database unbound", err)
	}
}

// Work in flight refuses an unbind with its counts, changing nothing: the
// installation stays bound.
func TestUnbindRepositoryRefusesBusy(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	rebound(t, admin)
	f := newQuiescenceFixture(t, admin)
	if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection(f.repository)); err != nil {
		t.Fatal(err)
	}
	f.seed(`INSERT INTO verification_handoffs(candidate_id,command_id,payload_digest,state) VALUES('{gen}','verification-{hex:vh}','{hex:vh}','sent')`)
	before := f.snapshot()
	_, err := admin.UnbindRepository(ctx, frozenConnection(f.repository))
	var busy RepositoryBusyError
	if !errors.Is(err, ErrRepositoryBusy) || !errors.As(err, &busy) || busy.Counts != (RepositoryQuiescence{VerificationHandoffs: 1}) {
		t.Fatal("an unbind with work in flight was not refused with its counts", err)
	}
	if strings.Contains(err.Error(), quiescenceSentinel) || strings.Contains(err.Error(), f.repository) {
		t.Fatal("the refusal does not name only the counts", err)
	}
	if f.snapshot() != before || !bound(t, admin, f.repository) {
		t.Fatal("a refused unbind changed the repository or the binding")
	}
	if repository, state, _ := newestConnection(t, admin); repository != f.repository || state != RepositoryConnected {
		t.Fatal("a refused unbind recorded a row", repository, state)
	}
}

// DisconnectRepository's served check reads the newest connected-or-unbound
// record: the bound repository is refused (served) until it is unbound;
// once unbound the installation serves none, so the unbound repository and
// any other disconnect; a later connection serves its repository again.
func TestDisconnectAfterUnbind(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	rebound(t, admin)
	f := newQuiescenceFixture(t, admin)
	g := newQuiescenceFixture(t, admin)
	h := newQuiescenceFixture(t, admin)
	if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection(f.repository)); err != nil {
		t.Fatal(err)
	}
	before := f.snapshot()
	if _, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository)); !errors.Is(err, ErrRepositoryServed) || f.snapshot() != before {
		t.Fatal("the bound repository was disconnected", err)
	}
	if _, err := admin.UnbindRepository(ctx, frozenConnection(f.repository)); err != nil {
		t.Fatal(err)
	}
	// Unbound: no repository is served. The unbound repository's work already
	// ended, so its disconnect ends nothing more and records the disconnect.
	if result, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository)); err != nil || result != (RepositoryDisconnect{}) {
		t.Fatal("the unbound repository did not disconnect", result, err)
	}
	if repository, state, _ := newestConnection(t, admin); repository != f.repository || state != RepositoryDisconnected {
		t.Fatal("the disconnect was not recorded", repository, state)
	}
	// A disconnected record does not bind again: still unbound.
	if bound(t, admin, f.repository) {
		t.Fatal("a disconnect after an unbind reads bound")
	}
	if result, err := admin.DisconnectRepository(ctx, quiescenceConnection(g.repository)); err != nil || result.WorkItems != 1 {
		t.Fatal("another repository did not disconnect while unbound", result, err)
	}
	// A later connect serves its repository again.
	connectAfterUnbind(t, admin, f.repository, h.repository)
	before = h.snapshot()
	if _, err := admin.DisconnectRepository(ctx, quiescenceConnection(h.repository)); !errors.Is(err, ErrRepositoryServed) || h.snapshot() != before {
		t.Fatal("the repository connected after an unbind was disconnected", err)
	}
	if _, err := admin.UnbindRepository(ctx, frozenConnection(f.repository)); !errors.Is(err, ErrRepositoryNotBound) {
		t.Fatal("the formerly unbound repository unbound again after another connection", err)
	}
	if _, err := admin.UnbindRepository(ctx, frozenConnection(h.repository)); err != nil {
		t.Fatal("the newly connected repository did not unbind", err)
	}
}

// The order of the connection records is the order they were written in,
// not the clock's (a step back, or two records in one clock tick): a
// connected record dated in the future stands for a clock that has since
// stepped back. The unbind still records the newest row, the inspection
// reads unbound, a second unbind is refused, and every later record (a
// connection, a disconnect) is newer than the one before it.
func TestConnectionRecordsKeepTheirWriteOrderWhenTheClockStepsBack(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	rebound(t, admin)
	f := newQuiescenceFixture(t, admin)
	other := newQuiescenceFixture(t, admin)
	c := quiescenceConnection(f.repository)
	if _, err := admin.Pool.Exec(`INSERT INTO repository_connections(id,repository,state,authority_revision,project_sha256,intake_digest,actor,reason,at)
 VALUES($1,$2,'connected',$3,$4,$5,$6,$7,clock_timestamp()+interval '1 hour')`, NewID(), c.Repository, c.AuthorityRevision, c.ProjectSHA256,
		c.IntakeDigest, c.Actor, c.Reason); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.UnbindRepository(ctx, frozenConnection(f.repository)); err != nil {
		t.Fatal("the unbind was refused", err)
	}
	if repository, state, _ := newestConnection(t, admin); repository != f.repository || state != RepositoryUnbound {
		t.Fatal("the unbound record is hidden behind an older one", repository, state)
	}
	if bound(t, admin, f.repository) {
		t.Fatal("an unbound installation reads bound after the clock stepped back")
	}
	if _, err := admin.UnbindRepository(ctx, frozenConnection(f.repository)); !errors.Is(err, ErrRepositoryNotBound) {
		t.Fatal("a second unbind was admitted", err)
	}
	// Two records in quick succession, both behind the future-dated one: a
	// connect (the one way out of unbound), then a rotation's record.
	for i, repository := range []string{other.repository, f.repository} {
		if i == 0 {
			connectAfterUnbind(t, admin, f.repository, repository)
		} else if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection(repository)); err != nil {
			t.Fatal(err)
		}
		if newest, state, _ := newestConnection(t, admin); newest != repository || state != RepositoryConnected {
			t.Fatal("a connection is hidden behind an older record", newest, state)
		}
	}
	if !bound(t, admin, f.repository) {
		t.Fatal("a connection after an unbind reads unbound")
	}
	var ordered bool
	if err := admin.Pool.QueryRow(`SELECT bool_and(at > previous) FROM (SELECT at,lag(at) OVER (ORDER BY at,id) AS previous FROM repository_connections) r WHERE previous IS NOT NULL`).
		Scan(&ordered); err != nil || !ordered {
		t.Fatal("two connection records share a timestamp", ordered, err)
	}
}
