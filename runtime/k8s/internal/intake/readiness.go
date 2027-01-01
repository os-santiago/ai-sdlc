package intake

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/readiness"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The repository readiness gate (docs/operations/repository-readiness.md,
// issue #1339): before an eligible revision is recorded, the repository's
// base revision (the snapshot's BaseSHA) must be ready. The intake requests
// the base revision's readiness record when it has none, and holds the issue
// with the reason repository-not-ready while the record is checking or names
// a definitive cause; it records the issue once the record is ready, or with
// a warning (fail open) when the readiness attempts ended in an
// infrastructure error or were never claimed or finished in time. A
// repository whose manifest has no repository-tests verification and no
// maven-build-test tool is never held (readiness.Applies).

// ReadinessWarning is an issue recorded with a readiness warning
// (readiness.WarnError, WarnUnclaimed or WarnOverdue).
type ReadinessWarning struct {
	Issue   int
	Base    string
	Warning string
}

// readinessOutcome is what the gate did for one snapshot.
type readinessOutcome struct {
	hold        *Hold
	warning     string
	unavailable bool
	// inherited is the earlier base revision whose recent ready result the
	// issue was recorded on while its own base revision is checked.
	inherited string
}

// ReadinessInherited is an issue recorded on an earlier base revision's
// recent ready result (readiness.NoteInherited) while its own base
// revision Base is still checked.
type ReadinessInherited struct {
	Issue     int
	Base      string
	Inherited string
}

// readinessGate runs the gate for an eligible snapshot in the recording
// transaction, under a savepoint: when the readiness record or the hold
// cannot be written (a schema or role provisioning older than migration
// 0078), the issue is recorded as before rather than stopping intake, and
// the caller counts it.
func (p Poller) readinessGate(ctx context.Context, tx *sql.Tx, snapshot Snapshot, policy authority.Policy) (readinessOutcome, error) {
	m, ok := project.Bound(snapshot.Repository, policy.ProjectSHA256)
	if !ok || !readiness.Applies(m) {
		return readinessOutcome{}, nil
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT intake_readiness_gate`); err != nil {
		return readinessOutcome{}, err
	}
	unavailable := func() (readinessOutcome, error) {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT intake_readiness_gate`); err != nil {
			return readinessOutcome{}, err
		}
		return readinessOutcome{unavailable: true}, nil
	}
	record, err := store.RequestReadiness(ctx, tx, snapshot.Repository, snapshot.BaseSHA)
	if err != nil {
		return unavailable()
	}
	checkingSince, err := store.ReadinessCheckingSince(ctx, tx, snapshot.Repository, snapshot.Issue.Number)
	if err != nil {
		return unavailable()
	}
	decision := readiness.Gate(record, time.Now(), readiness.BoundsFor(m), checkingSince)
	var out readinessOutcome
	switch decision.Action {
	case readiness.Hold:
		fresh, err := store.HoldIssueNotReady(ctx, tx, snapshot.Repository, snapshot.Issue.Number, decision.Cause, snapshot.BaseSHA)
		if err != nil {
			return unavailable()
		}
		out.hold = &Hold{Issue: snapshot.Issue.Number, Reason: store.LaneHoldNotReady, Cause: decision.Cause, Base: snapshot.BaseSHA, Fresh: fresh}
	case readiness.Warn:
		out.warning = decision.Warning
	case readiness.Dispatch:
		if decision.Note == readiness.NoteInherited {
			out.inherited = decision.Inherited
		}
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT intake_readiness_gate`); err != nil {
		return readinessOutcome{}, err
	}
	return out, nil
}

// ReadinessRefresh is how often the intake requests the readiness of the
// base-branch head (RequestHeadReadiness) while issues are eligible or held.
// The intake also requests it once at start, so a fresh installation or a
// restore has a readiness result for the doctor before the first issue
// arrives; a quiet repository spends no CI on a base branch that moves. It
// costs one forge call per refresh.
const ReadinessRefresh = 30 * time.Minute

// HeadReadinessDue reports whether the intake requests the base-branch
// head's readiness now: at start (last is zero), then every ReadinessRefresh
// only while the previous scan recorded or held an issue (active).
func HeadReadinessDue(last, now time.Time, active bool) bool {
	if last.IsZero() {
		return true
	}
	return active && now.Sub(last) >= ReadinessRefresh
}

// ErrReadinessNotApplicable reports a repository the gate never holds.
var ErrReadinessNotApplicable = errors.New("repository readiness does not apply to this manifest")

// RequestHeadReadiness requests the readiness record of the base-branch
// head (one forge call) and returns it.
func (p Poller) RequestHeadReadiness(ctx context.Context) (store.Readiness, error) {
	policy, _, err := p.current()
	if err != nil {
		return store.Readiness{}, err
	}
	m, ok := project.Bound(p.Config.Repository, policy.ProjectSHA256)
	if !ok || !readiness.Applies(m) {
		return store.Readiness{}, ErrReadinessNotApplicable
	}
	base, err := p.Source.BaseSHA(ctx, p.Config.BaseBranch)
	if err != nil {
		return store.Readiness{}, scanFailure("readiness-base", err)
	}
	return store.RequestBaseReadiness(ctx, p.DB, p.Config.Repository, base)
}

// ReadinessRecheck is an operator's re-check of a base revision's readiness.
type ReadinessRecheck struct {
	Repository   string
	BaseRevision string
	// Before is the record's state before the re-check; a running attempt
	// is left to finish (nothing was changed).
	Before string
}

// ErrNoReadiness reports a re-check of a base revision without a readiness
// record (or, without a base revision, a repository without any): only a
// revision the intake requested can be re-checked.
var ErrNoReadiness = errors.New("the repository has no readiness record yet")

// RecheckReadiness returns a base revision's readiness record to pending
// (the newest record's base revision when base is empty) and records who
// asked and why. It never calls the forge.
func (p Poller) RecheckReadiness(ctx context.Context, base, actor, note string) (ReadinessRecheck, error) {
	if p.DB == nil {
		return ReadinessRecheck{}, errors.New("intake dependencies required")
	}
	if base == "" {
		latest, found, err := store.LatestReadiness(ctx, p.DB, p.Config.Repository)
		if err != nil {
			return ReadinessRecheck{}, err
		}
		if !found {
			return ReadinessRecheck{}, ErrNoReadiness
		}
		base = latest.BaseRevision
	}
	before, err := store.RecheckReadiness(ctx, p.DB, p.Config.Repository, base, actor, note)
	if errors.Is(err, store.ErrNoReadinessRecord) {
		return ReadinessRecheck{}, ErrNoReadiness
	}
	if err != nil {
		return ReadinessRecheck{}, err
	}
	return ReadinessRecheck{Repository: p.Config.Repository, BaseRevision: base, Before: before}, nil
}
