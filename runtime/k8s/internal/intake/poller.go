// Package intake converts authoritative GitHub snapshots into signed receipts.
// The poller has no external work-submission endpoint and never runs an engine.
package intake

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type Source interface {
	Issues(context.Context, time.Time, int) ([]forge.Issue, error)
	Issue(context.Context, int) (forge.Issue, error)
	LabelActor(context.Context, int, string) (forge.Actor, int64, error)
	BaseSHA(context.Context, string) (string, error)
}
type Poller struct {
	DB        *store.DB
	Config    Config
	Source    Source
	Authority func() (authority.Policy, authority.Identity, error)
	// ConcurrentLanes turns off one lane per repository: every eligible
	// issue is recorded at once, as before issue #1267. The default (false)
	// holds a second eligible issue of the repository while another issue's
	// lane is not terminal (docs/operations/repository-lanes.md).
	ConcurrentLanes bool
	// Readiness turns on the repository readiness gate (readiness.go,
	// docs/operations/repository-readiness.md): an eligible issue is held
	// while the base revision is not ready.
	Readiness bool
	// Dispositions turns on the dependency disposition gate
	// (disposition.go, issue #1732 stage 3): an authorized dependency
	// advisory issue is held while the reviewed catalog decides it, ends
	// held when it is not affected and is released to generation
	// otherwise. The installation sets it only with generator tools on.
	// Off, open dispositions are released (disabled) and terminal ones stay.
	Dispositions bool
}

// Hold is one issue the scan held: because another issue's lane of the
// repository is not terminal (Reason store.LaneHoldReason, Blocker set), or
// because the repository is not ready at the base revision Base (Reason
// store.LaneHoldNotReady, Cause set, no Blocker). Fresh is true when the
// hold began in this scan.
type Hold struct {
	Issue, Blocker int
	Reason, Cause  string
	Base           string
	Fresh          bool
}

// ScanResult describes one poll. Scanned is false when the cursor was not
// due. Held is the number of issues held after a complete scan (holds the
// scan did not renew are released); Holds lists the holds this scan
// recorded. LaneCheckUnavailable counts eligible revisions recorded without
// a lane check because the check could not run (for example the intake
// role lacks the lane grants before role provisioning ran again).
//
// HoldReleaseFailed is true when the scan could not release the holds it no
// longer renewed (or, with concurrent lanes, every hold): Held is then
// unknown, not 0, and the next complete scan retries the release. Revisions
// the scan recorded stay recorded.
type ScanResult struct {
	Recorded             int
	Scanned              bool
	Held                 int
	Holds                []Hold
	LaneCheckUnavailable int
	HoldReleaseFailed    bool
	// ReadinessWarnings lists the issues recorded with a readiness warning
	// (fail open), and ReadinessUnavailable counts eligible revisions
	// recorded without the readiness gate because it could not run.
	ReadinessWarnings    []ReadinessWarning
	ReadinessUnavailable int
	// ReadinessInherited lists the issues recorded on an earlier base
	// revision's recent ready result while their own is checked.
	ReadinessInherited []ReadinessInherited
	// Queued lists the held issues this scan recorded an admission-only
	// revision of (issue #1355): admission decides them now, while they
	// wait for the lane or readiness. They are not counted in Recorded,
	// which counts the revisions planning may dispatch.
	Queued []int
	// Refused lists the issues whose hold this scan released because
	// admission refused their admission-only revision: a refused issue
	// does not wait for the lane.
	Refused []int
	// Redelivered lists the issues this scan recorded again, unchanged, as
	// a new generation because the release manager superseded their
	// stranded pull request (issue #1508).
	Redelivered []int
	// Dispositions lists the dependency dispositions this scan released to
	// generation (with the reason) or settled as not affected, and
	// DispositionUnavailable counts eligible revisions recorded without the
	// disposition gate because it could not run. DispositionsSuperseded
	// counts open rows a complete scan superseded because it no longer saw
	// their issue eligible; DispositionSweepFailed is true when that sweep
	// could not run (the next complete scan retries it).
	Dispositions           []DispositionRelease
	DispositionUnavailable int
	DispositionsSuperseded int
	DispositionSweepFailed bool
	// AuthorizationUnavailable lists the issues this scan skipped because
	// their authorization could not be read completely (authorization.go):
	// nothing was recorded for them and their hold and disposition row
	// stay as they were. The end-of-scan sweeps leave them out.
	AuthorizationUnavailable []AuthorizationUnavailable
	// AuthorizationDeferred lists the issues this scan deferred: the gate
	// would have decided them, but their authorization was not read (their
	// head changed between the snapshot and the recording). Like skipped
	// issues, nothing was recorded for them and the sweeps leave them out;
	// they are not counted unavailable.
	AuthorizationDeferred []int
}

// AuthorizationUnavailable is one issue a scan skipped, with the reason
// (AuthorizationUnavailableReasons).
type AuthorizationUnavailable struct {
	Issue  int
	Reason string
}
type lease struct {
	token    string
	since    sql.NullTime
	failures int
}

func (p Poller) current() (authority.Policy, authority.Identity, error) {
	if p.DB == nil || p.Source == nil || p.Authority == nil {
		return authority.Policy{}, authority.Identity{}, errors.New("intake dependencies required")
	}
	policy, identity, err := p.Authority()
	if err != nil {
		return policy, identity, err
	}
	if p.Config.Validate(policy.Repository) != nil || identity.Role != "intake" || identity.Validate(policy) != nil || policy.Allows("intake", "admission-controller", "admit-issue", p.Config.Repository, policy.Environment) != nil {
		return policy, identity, errors.New("intake authority denied")
	}
	return policy, identity, nil
}

func (p Poller) reserve(ctx context.Context, now time.Time) (*lease, error) {
	var selected *lease
	err := p.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := store.AssertComponent(ctx, tx, "intake"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO intake_cursors(repository,config_digest,next_poll) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, p.Config.Repository, p.Config.Digest(), now); err != nil {
			return err
		}
		var item lease
		err := tx.QueryRowContext(ctx, `SELECT watermark,failures FROM intake_cursors WHERE repository=$1 AND config_digest=$2 AND next_poll <= $3 AND (lease_until IS NULL OR lease_until <= $3) FOR UPDATE SKIP LOCKED`, p.Config.Repository, p.Config.Digest(), now).Scan(&item.since, &item.failures)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		item.token = store.NewID()
		if _, err = tx.ExecContext(ctx, `UPDATE intake_cursors SET lease_token=$1,lease_until=$2,next_poll=$2 WHERE repository=$3 AND config_digest=$4`, item.token, now.Add(120*time.Second), p.Config.Repository, p.Config.Digest()); err != nil {
			return err
		}
		selected = &item
		return nil
	})
	if err != nil {
		return nil, errors.New("intake cursor unavailable")
	}
	return selected, nil
}

// PollOnce bounds a complete scan to 90 seconds and retains its watermark on
// any partial failure. Committed revisions deduplicate a restarted scan. A
// complete reconciliation in immutable creation order avoids permanently
// excluding old issues displaced by concurrent edits or deletions. Watermark
// records successful scan time; it is deliberately not a filter on issue age.
func (p Poller) PollOnce(ctx context.Context, now time.Time) (int, error) {
	count, _, err := p.Poll(ctx, now)
	return count, err
}

// Poll is PollOnce that also reports whether a scan ran: scanned is false
// when the cursor was not due (backing off, or leased by another replica),
// so a caller never reads a skipped poll as a complete scan.
func (p Poller) Poll(ctx context.Context, now time.Time) (count int, scanned bool, err error) {
	result, err := p.PollScan(ctx, now)
	return result.Recorded, result.Scanned, err
}

// PollScan is Poll that also reports the scan's repository lane holds.
func (p Poller) PollScan(ctx context.Context, now time.Time) (ScanResult, error) {
	if _, _, err := p.current(); err != nil {
		return ScanResult{}, scanFailure("authority", err)
	}
	ctx, cancel := context.WithTimeout(ctx, scanBound)
	defer cancel()
	reserved, err := p.reserve(ctx, now)
	if err != nil {
		return ScanResult{}, scanFailure("cursor-reserve", err)
	}
	if reserved == nil {
		return ScanResult{}, nil
	}
	result, err := p.finish(ctx, *reserved, now)
	result.Scanned = true
	return result, err
}

// finish scans under a reserved lease and persists the cursor's outcome.
func (p Poller) finish(ctx context.Context, reserved lease, now time.Time) (ScanResult, error) {
	result, scanErr := p.scan(ctx, reserved)
	// The forge client and the store replace a context error with their own
	// text, so the scan bound is read from the scan's context itself.
	if scanErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		scanErr = scanTimedOut{scanErr}
	}
	// Finish uses its own short timeout so a timed-out scan still persists
	// bounded backoff. The lease predicate prevents a stale replica finishing.
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()
	failures := 0
	if scanErr != nil {
		failures = min(reserved.failures+1, 20)
	}
	delay := ScanDelay(p.Config.PollSeconds, failures, scanErr)
	updated, finishErr := p.DB.Pool.ExecContext(finishCtx, `UPDATE intake_cursors SET watermark=CASE WHEN $1 THEN $2 ELSE watermark END,next_poll=$3,failures=$4,lease_token=NULL,lease_until=NULL WHERE repository=$5 AND config_digest=$6 AND lease_token=$7 AND lease_until>now()`, scanErr == nil, now, time.Now().Add(delay), failures, p.Config.Repository, p.Config.Digest(), reserved.token)
	// A scan failure keeps its own step even when the cursor update fails too.
	if finishErr != nil {
		if scanErr != nil {
			return result, scanErr
		}
		return result, scanFailure("cursor-completion", errors.New("intake cursor completion failed"))
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		if scanErr != nil {
			return result, scanErr
		}
		return result, scanFailure("cursor-lease", errors.New("intake cursor lease lost"))
	}
	if scanErr != nil {
		return result, backedOff{cause: scanErr, failures: failures, delay: delay}
	}
	return result, nil
}

func (p Poller) scan(ctx context.Context, reserved lease) (ScanResult, error) {
	var result ScanResult
	// The database clock dates this scan's hold renewals, so holds it does
	// not renew are found without comparing two clocks.
	var started time.Time
	if err := p.DB.Pool.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&started); err != nil {
		return result, scanFailure("lane-clock", errors.New("intake database clock unavailable"))
	}
	// skipped are the issues whose authorization was unavailable: the scan
	// stays complete for the sweeps, which leave exactly these issues out
	// (design v1.2, M1), so an issue unreadable on every scan never stops
	// the sweeps of the rest of the repository.
	var skipped []int
	for page := 1; page <= p.Config.MaxPages; page++ {
		issues, err := p.Source.Issues(ctx, time.Time{}, page)
		if err != nil {
			return result, scanFailure("list", err)
		}
		for _, listed := range issues {
			if listed.IsPR() {
				continue
			}
			var tracked bool
			if err := p.DB.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intake_revisions WHERE repository=$1 AND issue_number=$2)`, p.Config.Repository, listed.Number).Scan(&tracked); err != nil {
				return result, scanFailure("revision-lookup", errors.New("intake revision lookup failed"))
			}
			if !tracked && (!listed.HasLabel(p.Config.TriggerLabel) || listed.State != "open") {
				continue
			}
			if tracked && (!listed.HasLabel(p.Config.TriggerLabel) || listed.State != "open") {
				unchanged, err := p.unchangedIneligible(ctx, listed)
				if err != nil {
					return result, scanFailure("ineligible-check", err)
				}
				if unchanged {
					continue
				}
			}
			// Capture the start of the actual authoritative reads, not a later
			// database commit time that could follow a long row-lock wait.
			observedAt := time.Now().UTC()
			snapshot, auth, err := p.snapshot(ctx, listed.Number)
			if err != nil {
				return result, err
			}
			if !snapshot.Eligible && !tracked {
				continue
			}
			outcome, err := p.record(ctx, snapshot, auth, reserved.token, observedAt)
			if err != nil {
				return result, scanFailure("record", err)
			}
			if outcome.skipped {
				result.AuthorizationUnavailable = append(result.AuthorizationUnavailable, AuthorizationUnavailable{Issue: snapshot.Issue.Number, Reason: auth.reason})
				skipped = append(skipped, snapshot.Issue.Number)
				continue
			}
			if outcome.deferred {
				result.AuthorizationDeferred = append(result.AuthorizationDeferred, snapshot.Issue.Number)
				skipped = append(skipped, snapshot.Issue.Number)
				continue
			}
			if outcome.created {
				result.Recorded++
			}
			if outcome.queued {
				result.Queued = append(result.Queued, snapshot.Issue.Number)
			}
			if outcome.redelivered {
				result.Redelivered = append(result.Redelivered, snapshot.Issue.Number)
			}
			if outcome.refused {
				result.Refused = append(result.Refused, snapshot.Issue.Number)
			}
			if outcome.held != nil {
				result.Holds = append(result.Holds, *outcome.held)
			}
			if outcome.laneUnavailable {
				result.LaneCheckUnavailable++
			}
			if outcome.readiness.warning != "" {
				result.ReadinessWarnings = append(result.ReadinessWarnings, ReadinessWarning{Issue: snapshot.Issue.Number, Base: snapshot.BaseSHA, Warning: outcome.readiness.warning})
			}
			if outcome.readiness.unavailable {
				result.ReadinessUnavailable++
			}
			if outcome.readiness.inherited != "" {
				result.ReadinessInherited = append(result.ReadinessInherited, ReadinessInherited{Issue: snapshot.Issue.Number, Base: snapshot.BaseSHA, Inherited: outcome.readiness.inherited})
			}
			if outcome.disposition.released != "" {
				result.Dispositions = append(result.Dispositions, DispositionRelease{Issue: snapshot.Issue.Number, Reason: outcome.disposition.released})
			}
			if outcome.disposition.unavailable {
				result.DispositionUnavailable++
			}
		}
		if len(issues) < 100 {
			// Only a complete scan proves that an open disposition it did
			// not observe is no longer wanted (its issue was closed or lost
			// its label or authorization): it is superseded, so no open row
			// outlives the scan that stopped seeing its issue. A skipped
			// issue keeps its row: the next scan that reads it releases it
			// once past its bound (disposition-expired).
			if superseded, err := store.SupersedeUnobservedDispositions(ctx, p.DB, p.Config.Repository, started, skipped); err == nil {
				result.DispositionsSuperseded = superseded
			} else {
				result.DispositionSweepFailed = true
			}
			// Only a complete scan proves that a hold it did not renew is
			// no longer wanted (the issue was closed, unlabeled or edited
			// back to its recorded content). A hold record that cannot be
			// written (role provisioning has not granted it yet) fails the
			// scan only when this scan held an issue.
			if !p.ConcurrentLanes {
				if held, err := store.ReleaseStaleHolds(ctx, p.DB, p.Config.Repository, started, skipped); err == nil {
					result.Held = held
				} else if len(result.Holds) > 0 {
					return result, scanFailure("lane-holds", err)
				} else {
					result.HoldReleaseFailed = true
				}
			} else if err := store.ReleaseRepositoryHolds(ctx, p.DB, p.Config.Repository, skipped); err != nil {
				// With concurrent lanes no issue waits for another's lane:
				// lane holds left from before the option was set are
				// released. A release that cannot be written is reported,
				// not counted as 0.
				result.HoldReleaseFailed = true
			} else {
				// Readiness holds still apply with concurrent lanes: those
				// this complete scan did not renew are released (all of
				// them when the readiness gate is off too).
				if held, err := store.ReleaseStaleHolds(ctx, p.DB, p.Config.Repository, started, skipped); err == nil {
					result.Held = held
				} else {
					result.HoldReleaseFailed = true
				}
			}
			return result, nil
		}
	}
	return result, scanFailure("pagination", errors.New("intake pagination bound exceeded; watermark retained"))
}

// unchangedIneligible reports whether a tracked issue that cannot be eligible
// (the listing shows it closed or without the trigger label) is recorded as
// an ineligible head under the current configuration and authority revision,
// with the same request content the listing shows: title, body, state,
// labels and author. Such an issue has no work any stage would accept, so
// re-reading it would only spend API calls and lengthen every scan. Each scan
// re-read every tracked issue, so it grew with the number of issues ever
// delivered until observations of active work aged past the evidence window
// (2 x pollSeconds). An open, labeled issue is never skipped: re-labeling by
// an authorized actor leaves its labels unchanged but can make it eligible.
func (p Poller) unchangedIneligible(ctx context.Context, listed forge.Issue) (bool, error) {
	policy, _, err := p.current()
	if err != nil {
		return false, err
	}
	var raw []byte
	err = p.DB.Pool.QueryRowContext(ctx, `SELECT r.payload FROM intake_heads h JOIN intake_revisions r ON r.repository=h.repository AND r.issue_number=h.issue_number AND r.generation=h.generation WHERE h.repository=$1 AND h.issue_number=$2 AND r.config_digest=$3`, p.Config.Repository, listed.Number, p.Config.Digest()).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errors.New("intake head lookup failed")
	}
	var last Snapshot
	if json.Unmarshal(raw, &last) != nil {
		return false, nil
	}
	return !last.Eligible && last.AuthorityRevision == policy.Revision() && sameRequest(last.Issue, listed), nil
}

// sameRequest compares the request content a listing returns with a recorded
// issue. updated_at is deliberately ignored: comments and cross-references
// advance it without changing the request.
func sameRequest(a, b forge.Issue) bool {
	if a.Number != b.Number || a.Title != b.Title || a.Body != b.Body || a.State != b.State || a.User.ID != b.User.ID || len(a.Labels) != len(b.Labels) {
		return false
	}
	labels := map[string]int{}
	for _, l := range a.Labels {
		labels[l.Name]++
	}
	for _, l := range b.Labels {
		labels[l.Name]--
	}
	for _, n := range labels {
		if n != 0 {
			return false
		}
	}
	return true
}

// snapshot reads an issue twice, its authorizing label event between the
// reads and, when the disposition gate needs it (authorizationRequested),
// its authorship facts between them too, so every fact belongs to the one
// version the two equal reads show. It returns the snapshot and the issue's
// authorization; a rate limit on the authorship reads is a scan failure,
// any other failure of them an unavailable authorization.
func (p Poller) snapshot(ctx context.Context, number int) (Snapshot, authorization, error) {
	none := authorization{}
	first, err := p.Source.Issue(ctx, number)
	if err != nil {
		return Snapshot{}, none, scanFailure("snapshot-issue", err)
	}
	actor, event, err := p.Source.LabelActor(ctx, number, p.Config.TriggerLabel)
	if err != nil {
		return Snapshot{}, none, scanFailure("snapshot-label-actor", err)
	}
	var reads *authorshipReads
	if source, ok := p.Source.(AuthorshipSource); ok && p.authorizationRequested(first, actor, event) {
		// A dispatched issue enters the gate again only when record
		// delivers it again (a stranded pull request the release manager
		// superseded, issue #1508); otherwise record returns at its
		// dispatch key first. Its authorization is read only then: no
		// call is spent on a dispatched issue, and a failing read never
		// counts it unavailable. A head lookup that fails stops the scan.
		// Whatever the head shows by the time record runs, record never
		// lets an unread issue reach the gate (authorizationDue).
		dispatched, err := p.dispatchedHead(ctx, first, actor, event)
		if err != nil {
			return Snapshot{}, none, scanFailure("revision-lookup", err)
		}
		if !dispatched {
			read, err := readAuthorship(ctx, source, number, event, p.Config.TriggerLabel, actor.ID)
			if err != nil {
				return Snapshot{}, none, scanFailure("snapshot-authorship", err)
			}
			reads = &read
		}
	}
	last, err := p.Source.Issue(ctx, number)
	if err != nil {
		return Snapshot{}, none, scanFailure("snapshot-issue", err)
	}
	a, _ := json.Marshal(first)
	b, _ := json.Marshal(last)
	if authority.Digest(a) != authority.Digest(b) {
		return Snapshot{}, none, scanFailure("snapshot-changed", errors.New("issue changed during authorization read"))
	}
	snapshot := Snapshot{Version: 1, Repository: p.Config.Repository, Issue: last, ConfigDigest: p.Config.Digest(), AuthorizedActor: actor, LabelEventID: event}
	snapshot.Eligible = last.State == "open" && last.HasLabel(p.Config.TriggerLabel) && p.Config.AllowsActor(actor) && event > 0
	if snapshot.Eligible {
		snapshot.BaseSHA, err = p.Source.BaseSHA(ctx, p.Config.BaseBranch)
		if err != nil {
			return Snapshot{}, none, scanFailure("snapshot-base", err)
		}
	}
	snapshot.Revision = snapshot.ContentRevision()
	if err := snapshot.validateContent(p.Config); err != nil {
		return Snapshot{}, none, scanFailure("snapshot-content", err)
	}
	// The reads were requested on the first read; the second is equal to
	// it, so the snapshot is eligible and its issue is the one they bind.
	auth := none
	if reads != nil && snapshot.Eligible {
		auth = p.decideAuthorization(*reads, last)
	}
	return snapshot, auth, nil
}

// dispatchedHead reports whether the issue's head is the dispatch key of the
// eligible snapshot the first read shows (contentKey, under the current
// configuration and authority revision) and record would not deliver it
// again: the issue was recorded for dispatch with this content, and no
// stranded pull request of its generation was superseded (the check record
// makes, strandedSuperseded). The second read must equal the first, so the
// snapshot record sees has the same key. When the head record sees is not
// what this check saw (a supersession committed, or the policy revision
// changed, in between), record defers the unread issue to the next scan.
func (p Poller) dispatchedHead(ctx context.Context, first forge.Issue, actor forge.Actor, event int64) (bool, error) {
	policy, _, err := p.current()
	if err != nil {
		return false, err
	}
	s := Snapshot{Version: 1, Repository: p.Config.Repository, Issue: first, ConfigDigest: p.Config.Digest(), AuthorizedActor: actor, LabelEventID: event, Eligible: true, AuthorityRevision: policy.Revision()}
	s.Revision = s.ContentRevision()
	var head string
	err = p.DB.Pool.QueryRowContext(ctx, `SELECT content_key FROM intake_heads WHERE repository=$1 AND issue_number=$2`, p.Config.Repository, first.Number).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errors.New("intake head lookup failed")
	}
	if head != contentKey(s, false) {
		return false, nil
	}
	superseded := false
	if err := p.DB.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		superseded, err = p.strandedSuperseded(ctx, tx, s)
		return err
	}); err != nil {
		return false, errors.New("intake stranding lookup failed")
	}
	return !superseded, nil
}

// recordOutcome is what record did with one snapshot: recorded a new
// revision, held the issue for another issue's lane, or neither (unchanged).
// A held issue whose content admission has not decided yet is recorded as
// an admission-only revision (queued); a held issue whose admission-only
// revision admission refused is released (refused is true when a hold
// ended in this scan).
type recordOutcome struct {
	created         bool
	queued          bool
	refused         bool
	held            *Hold
	laneUnavailable bool
	// redelivered: the issue's content was unchanged, but the release
	// manager superseded its stranded pull request, so it is recorded again
	// as a new generation (issue #1508).
	redelivered bool
	readiness   readinessOutcome
	disposition dispositionOutcome
	// skipped: the issue's authorization was unavailable and the gate
	// would have decided it; nothing was recorded or released.
	skipped bool
	// deferred: the gate would have decided the issue but its
	// authorization was not read this scan; nothing was recorded or
	// released.
	deferred bool
}

// contentKey identifies what the intake recorded for an issue: the content
// revision, eligibility, configuration and authority, and whether the
// revision is admission-only (issue #1355). A dispatchable revision keeps
// the key it had before admission-only revisions existed, so an upgrade
// records nothing again.
func contentKey(snapshot Snapshot, admissionOnly bool) string {
	key := snapshot.Revision + "\x00" + strconv.FormatBool(snapshot.Eligible) + "\x00" + snapshot.ConfigDigest + "\x00" + snapshot.AuthorityRevision
	if admissionOnly {
		key += "\x00admission-only"
	}
	return authority.Digest([]byte(key))
}

func (p Poller) record(ctx context.Context, snapshot Snapshot, auth authorization, leaseToken string, observedAt time.Time) (recordOutcome, error) {
	if observedAt.IsZero() || observedAt.After(time.Now().Add(5*time.Second)) {
		return recordOutcome{}, errors.New("invalid issue observation time")
	}
	policy, identity, err := p.current()
	if err != nil {
		return recordOutcome{}, err
	}
	if err := snapshot.validateContent(p.Config); err != nil {
		return recordOutcome{}, err
	}
	snapshot.AuthorityRevision = policy.Revision()
	var outcome recordOutcome
	err = p.DB.WithTx(ctx, func(tx *sql.Tx) error {
		outcome = recordOutcome{}
		if err := store.AssertComponent(ctx, tx, "intake"); err != nil {
			return err
		}
		var held string
		if err := tx.QueryRowContext(ctx, `SELECT lease_token FROM intake_cursors WHERE repository=$1 AND config_digest=$2 AND lease_token=$3 AND lease_until>now() FOR SHARE`, p.Config.Repository, p.Config.Digest(), leaseToken).Scan(&held); err != nil {
			return errors.New("intake lease lost")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO intake_heads(repository,issue_number) VALUES($1,$2) ON CONFLICT DO NOTHING`, snapshot.Repository, snapshot.Issue.Number); err != nil {
			return err
		}
		var previous string
		var generation int64
		if err := tx.QueryRowContext(ctx, `SELECT content_key,generation FROM intake_heads WHERE repository=$1 AND issue_number=$2 FOR UPDATE`, snapshot.Repository, snapshot.Issue.Number).Scan(&previous, &generation); err != nil {
			return err
		}
		dispatchKey, queuedKey := contentKey(snapshot, false), contentKey(snapshot, true)
		observe := func(generation int64, key string) error {
			result, err := tx.ExecContext(ctx, `INSERT INTO intake_observations(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at)
				SELECT $1,$2,$3,$4,$5,$6,$7 FROM intake_cursors
				WHERE repository=$1 AND config_digest=$4 AND lease_token=$8 AND lease_until>clock_timestamp()
				ON CONFLICT(repository,issue_number) DO UPDATE
				SET (generation,config_digest,authority_revision,content_key,observed_at) =
				(EXCLUDED.generation,EXCLUDED.config_digest,EXCLUDED.authority_revision,EXCLUDED.content_key,EXCLUDED.observed_at)`,
				snapshot.Repository, snapshot.Issue.Number, generation, snapshot.ConfigDigest, snapshot.AuthorityRevision, key, observedAt, leaseToken)
			if err != nil {
				return errors.New("issue observation persistence failed")
			}
			n, err := result.RowsAffected()
			if err != nil || n != 1 {
				return errors.New("issue observation lease expired")
			}
			return nil
		}
		if previous == dispatchKey {
			// An unchanged issue is recorded again only when the release
			// manager superseded the pull request of its current
			// generation, stranded by an upgrade (issue #1508): the new
			// generation runs under the current configuration. It takes the
			// lane and readiness checks below like any eligible revision.
			if !snapshot.Eligible {
				return observe(generation, dispatchKey)
			}
			superseded, err := p.strandedSuperseded(ctx, tx, snapshot)
			if err != nil {
				return err
			}
			if !superseded {
				return observe(generation, dispatchKey)
			}
			outcome.redelivered = true
		}
		// The gate decides every other eligible observation: one whose
		// authorization is unavailable is skipped (design v1.1, M1). Its
		// hold, its row and its observation stay as they are; a dispatched
		// issue was observed above, as before, unless it is delivered
		// again, which the gate decides like any other.
		if snapshot.Eligible && auth.state == authorizationUnavailable {
			outcome.skipped = true
			return nil
		}
		// No eligible observation reaches the gate with unread facts
		// (#1811 audit LOW-5, LOW-6): the reads were skipped because the
		// head was dispatched when the snapshot was taken, and the head
		// record sees differs (a supersession committed, or the policy
		// revision changed, in between). The issue is deferred like a
		// skipped one, without counting it unavailable; the next scan
		// reads it.
		if snapshot.Eligible && auth.state == authorizationNotRequested && p.authorizationDue(snapshot.Issue, snapshot.AuthorizedActor, snapshot.LabelEventID) {
			outcome = recordOutcome{deferred: true}
			return nil
		}
		// The head is this content's admission-only revision (issue #1355):
		// admission decides it independently of the lane. A refused one
		// never waits for the lane and is never recorded again for the same
		// content, so its author gets one decision and one comment, and its
		// refusal never takes the lane.
		queuedHead := snapshot.Eligible && previous == queuedKey
		if queuedHead {
			refused, err := p.admissionRefused(ctx, tx, snapshot, generation)
			if err != nil {
				return err
			}
			if refused {
				released, err := store.ReleaseIssueHoldReport(ctx, tx, snapshot.Repository, snapshot.Issue.Number)
				if err != nil {
					return err
				}
				outcome.refused = released
				if err := supersedeRefused(ctx, tx, snapshot.Repository, snapshot.Issue.Number); err != nil {
					return err
				}
				return observe(generation, queuedKey)
			}
		}
		// write records the snapshot as the issue's next generation: an
		// admission-only revision while a dispatch-time gate holds it, or
		// a revision planning may dispatch.
		write := func(admissionOnly bool) error {
			key := dispatchKey
			if admissionOnly {
				key = queuedKey
			}
			snapshot.AdmissionOnly = admissionOnly
			snapshot.Generation = generation + 1
			if err := snapshot.Validate(p.Config); err != nil {
				return err
			}
			raw, err := json.Marshal(snapshot)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO intake_revisions(repository,issue_number,revision,generation,config_digest,event_id,payload) VALUES($1,$2,$3,$4,$5,$6,$7)`, snapshot.Repository, snapshot.Issue.Number, snapshot.Revision, snapshot.Generation, snapshot.ConfigDigest, snapshot.ID(), raw); err != nil {
				return err
			}
			if err := delivery.Append(ctx, tx, policy, identity, snapshot.ID(), "admit-issue", raw); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE intake_heads SET content_key=$1,generation=$2 WHERE repository=$3 AND issue_number=$4`, key, snapshot.Generation, snapshot.Repository, snapshot.Issue.Number)
			return err
		}
		// hold ends the transaction for a held issue: its content is
		// recorded once, admission-only, so admission decides it now; a
		// later scan only renews the hold (and observes the revision)
		// until the gate opens.
		hold := func(h *Hold) error {
			outcome.held = h
			if queuedHead {
				return observe(generation, queuedKey)
			}
			if err := write(true); err != nil {
				return err
			}
			outcome.queued = true
			return observe(snapshot.Generation, queuedKey)
		}
		if snapshot.Eligible {
			// The disposition gate runs first (disposition.go): a
			// not_affected issue waits for no lane and no readiness.
			gate, err := p.dispositionGate(ctx, tx, snapshot, auth, generation, queuedHead)
			if err != nil {
				return err
			}
			outcome.disposition = gate
			if gate.hold != nil {
				return hold(gate.hold)
			}
		}
		if snapshot.Eligible && !p.ConcurrentLanes {
			blocker, available, err := p.laneBlocker(ctx, tx, snapshot)
			if err != nil {
				return err
			}
			outcome.laneUnavailable = !available
			if blocker > 0 {
				// Held: only an admission-only revision is recorded, so
				// admission decides it now but no stage generates for it.
				// A later scan reads the issue and main again and records
				// the accepted issue once the lane ends.
				fresh, err := store.HoldIssue(ctx, tx, snapshot.Repository, snapshot.Issue.Number, blocker)
				if err != nil {
					return err
				}
				return hold(&Hold{Issue: snapshot.Issue.Number, Blocker: blocker, Reason: store.LaneHoldReason, Fresh: fresh})
			}
		}
		if snapshot.Eligible && p.Readiness {
			// The lane is free: the base revision must be ready too. A held
			// issue is recorded admission-only, exactly as a lane hold.
			gate, err := p.readinessGate(ctx, tx, snapshot, policy)
			if err != nil {
				return err
			}
			outcome.readiness = gate
			if gate.hold != nil {
				return hold(gate.hold)
			}
		}
		if err := write(false); err != nil {
			return err
		}
		// A hold of this issue ends when its eligible revision is recorded.
		// Any other hold that a complete scan did not renew is released at
		// the end of the scan.
		// No hold is released while the lane check could not run (role
		// provisioning older than its columns), as before readiness.
		if snapshot.Eligible && !outcome.laneUnavailable && (!p.ConcurrentLanes || (p.Readiness && !outcome.readiness.unavailable)) {
			if err := store.ReleaseIssueHold(ctx, tx, snapshot.Repository, snapshot.Issue.Number); err != nil {
				return err
			}
		}
		outcome.created = true
		return observe(snapshot.Generation, dispatchKey)
	})
	if err != nil {
		return recordOutcome{}, errors.New("intake atomic persistence failed")
	}
	return outcome, nil
}

// admissionRefused reports whether admission refused the issue's
// admission-only head revision (generation). The read runs under a
// savepoint: when it cannot run (role provisioning has not granted the
// admission decision column), the revision counts as not refused, so the
// issue waits for the lane and is recorded again once it ends, as before
// issue #1355.
func (p Poller) admissionRefused(ctx context.Context, tx *sql.Tx, snapshot Snapshot, generation int64) (bool, error) {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT intake_admission_check`); err != nil {
		return false, err
	}
	refused, err := store.AdmissionRefused(ctx, tx, snapshot.Repository, snapshot.Issue.Number, snapshot.Revision, generation)
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT intake_admission_check`); rollbackErr != nil {
			return false, rollbackErr
		}
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT intake_admission_check`); err != nil {
		return false, err
	}
	return refused, nil
}

// strandedSuperseded reports whether the issue's current generation has a
// pull request the release manager superseded after it was stranded
// (store.StrandedIssueSuperseded). The read runs under a savepoint: when it
// cannot run (role provisioning has not granted the stranding record yet),
// the issue counts as not superseded and is not recorded again, as before
// issue #1508.
func (p Poller) strandedSuperseded(ctx context.Context, tx *sql.Tx, snapshot Snapshot) (bool, error) {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT intake_stranding_check`); err != nil {
		return false, err
	}
	superseded, err := store.StrandedIssueSuperseded(ctx, tx, snapshot.Repository, snapshot.Issue.Number)
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT intake_stranding_check`); rollbackErr != nil {
			return false, rollbackErr
		}
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT intake_stranding_check`); err != nil {
		return false, err
	}
	return superseded, nil
}

// laneBlocker takes the repository's lane lock and returns another issue
// whose lane is not terminal, or 0. The check runs under a savepoint: when it
// cannot run (available false), for example because role provisioning has
// not granted the lane columns yet, the issue is recorded as before rather
// than stopping intake, and the caller logs it.
func (p Poller) laneBlocker(ctx context.Context, tx *sql.Tx, snapshot Snapshot) (int, bool, error) {
	if err := store.LockRepositoryLane(ctx, tx, snapshot.Repository); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT intake_lane_check`); err != nil {
		return 0, false, err
	}
	blocker, err := store.RepositoryLaneBlocker(ctx, tx, store.LaneQuery{Repository: snapshot.Repository, Issue: snapshot.Issue.Number, AuthorityRevision: snapshot.AuthorityRevision})
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT intake_lane_check`); rollbackErr != nil {
			return 0, false, rollbackErr
		}
		return 0, false, nil
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT intake_lane_check`); err != nil {
		return 0, false, err
	}
	return blocker, true, nil
}

// scanBound bounds one scan (PollScan), so a retried scan completes or fails
// within it.
const scanBound = 90 * time.Second

// ScanDelay is the wait before the next scan: the poll interval after a
// complete scan, and after the n-th consecutive incomplete one 30 s x
// 2^min(n,6), at most an hour, or a longer GitHub Retry-After or rate-limit
// reset.
//
// A transient failure (transientScanFailure: a GitHub 5xx or a request that
// did not complete) is retried after at most one poll interval instead, so a
// GitHub blip does not age the issue evidence for minutes after it ended and
// stop in-flight work (EvidenceRefreshWait sizes the stages' wait on this).
// Retrying it at the poll interval asks GitHub no more often than a healthy
// installation does. An explicit Retry-After or rate-limit reset longer than
// the forge's default one-minute floor is still honoured; that floor itself
// is not applied to a transient failure. Rate limits (403, 429) and every
// other failure keep the exponential backoff.
func ScanDelay(pollSeconds, failures int, scanErr error) time.Duration {
	poll := time.Duration(pollSeconds) * time.Second
	if scanErr == nil {
		return poll
	}
	delay := time.Duration(1<<min(failures, 6)) * 30 * time.Second
	if delay > time.Hour {
		delay = time.Hour
	}
	transient := transientScanFailure(scanErr)
	if transient && delay > poll {
		delay = poll
	}
	var api *forge.APIError
	if errors.As(scanErr, &api) && api.RetryAfter > delay && (!transient || api.RetryAfter > time.Minute) {
		delay = api.RetryAfter
	}
	return delay
}

// transientScanFailure reports a scan failure that usually clears within
// seconds: GitHub answered 5xx, or the request did not complete (connection
// refused or reset, TLS or client timeout, which includes a scan that reached
// its own bound). DNS failures (a node without egress), refusals, rate
// limits, oversized or invalid responses and database failures are not.
func transientScanFailure(err error) bool {
	var api *forge.APIError
	if errors.As(err, &api) {
		return api.Status >= 500 && api.Status <= 599
	}
	return errors.Is(err, forge.ErrTransport)
}

// MaxEvidenceRefreshWait caps EvidenceRefreshWait for every poll interval.
const MaxEvidenceRefreshWait = 5 * time.Minute

// EvidenceRefreshWait is how long an in-flight stage whose issue evidence is
// refused only as stale (unchanged, but older than its window) may wait for a
// complete scan to refresh it: two poll intervals plus one scan bound, at
// most MaxEvidenceRefreshWait. Because a transient failure is retried after
// at most one poll interval (ScanDelay), it usually covers the next scan
// failing as well and the one after it completing. That is not guaranteed:
// the bound counts one scan duration, so failed scans that themselves run
// long (up to their 90-second bound) can outlast it. A longer
// outage, a DNS failure, a rate limit or a longer Retry-After still ends the
// wait first, and the stage then stops as before. Waiting never refreshes or
// authorizes anything itself: only a complete scan refreshes the evidence.
func EvidenceRefreshWait(pollSeconds int) time.Duration {
	return min(2*time.Duration(pollSeconds)*time.Second+scanBound, MaxEvidenceRefreshWait)
}

// scanError names the bounded scan step that failed, so an incomplete scan's
// log line says where it stopped (evaluation battery 29: two incomplete scans
// in two hours each aged the intake evidence past its window, and the log
// named neither cause). It unwraps to the original error, so callers and the
// Retry-After backoff see the same error as before.
type scanError struct {
	step  string
	cause error
}

func (e scanError) Error() string { return "intake scan stopped at " + e.step }
func (e scanError) Unwrap() error { return e.cause }

func scanFailure(step string, err error) error { return scanError{step: step, cause: err} }

// scanTimedOut marks a scan failure that happened once the scan's 90-second
// bound had ended.
type scanTimedOut struct{ cause error }

func (e scanTimedOut) Error() string { return e.cause.Error() }
func (e scanTimedOut) Unwrap() error { return e.cause }

// backedOff marks a scan failure whose backoff the cursor persisted: the
// consecutive failure count and the delay before the next scan. It unwraps to
// the scan failure, so ScanStep and the Retry-After floor see it unchanged.
type backedOff struct {
	cause    error
	failures int
	delay    time.Duration
}

func (e backedOff) Error() string { return e.cause.Error() }
func (e backedOff) Unwrap() error { return e.cause }

// ScanBackoff returns the persisted backoff of an incomplete scan, so the
// operator log names how long intake waits before it scans again (#1108: a
// restored egress still waited out up to an hour of backoff). ok is false
// when the cursor did not record one (for example, its lease was lost).
func ScanBackoff(err error) (failures int, delay time.Duration, ok bool) {
	var b backedOff
	if errors.As(err, &b) {
		return b.failures, b.delay, true
	}
	return 0, 0, false
}

// ScanStep returns a bounded description of why a scan was incomplete: its
// step, a GitHub status class when the forge refused, the forge's typed
// failure class (dns, transport, bound, invalid-response) when the request
// did not yield a usable response (#1108: a node without egress logged only
// "list"), and "timeout" when the scan's 90-second bound ended. It never includes a response body, a URL or
// an issue's content.
func ScanStep(err error) string {
	if err == nil {
		return ""
	}
	step := "other"
	var failed scanError
	if errors.As(err, &failed) {
		step = failed.step
	}
	var api *forge.APIError
	switch {
	case errors.As(err, &api):
		class := "other"
		switch {
		case api.Status == 403 || api.Status == 429:
			class = strconv.Itoa(api.Status)
		case api.Status >= 500 && api.Status <= 599:
			class = "5xx"
		case api.Status >= 400 && api.Status <= 499:
			class = "4xx"
		}
		step += "-status-" + class
	case errors.Is(err, forge.ErrDNS):
		step += "-dns"
	case errors.Is(err, forge.ErrTransport):
		step += "-transport"
	case errors.Is(err, forge.ErrBound):
		step += "-bound"
	case errors.Is(err, forge.ErrInvalidResponse):
		step += "-invalid-response"
	}
	var timedOut scanTimedOut
	if errors.As(err, &timedOut) || errors.Is(err, context.DeadlineExceeded) {
		step += "-timeout"
	}
	return step
}
