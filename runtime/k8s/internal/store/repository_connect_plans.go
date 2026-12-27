package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Repository connect plans (migration 0101, issue #1757 stage S7a; design
// v4 §2.7 and v5): the database fencing token of `repository connect`. A
// connect registers its plan active before its first effect, every
// effectful phase re-reads it, and ConnectRepository records the connection
// only for an active plan, moving it to connected in the same transaction.
// A recovery (rollback, abandon, clear-marker) aborts it instead. The
// cluster marker the connect also writes is advisory; this table decides.

// Connect plan states.
const (
	ConnectPlanActive    = "active"
	ConnectPlanAborted   = "aborted"
	ConnectPlanConnected = "connected"
)

// ConnectActor is the actor of every connect plan and connected row a
// repository connect writes: recovery recognises its own row by it and by
// ConnectReason.
const ConnectActor = "repository-connect"

// Connect plan refusals. Every one changes nothing; none carries a driver
// error or row contents. The migrator maps each to a fixed suffix.
var (
	// ErrConnectPlan is any other refusal (invalid input, identity, lock).
	ErrConnectPlan = errors.New("repository connect plan refused")
	// ErrConnectPlanNotUnbound: the newest connected-or-unbound record is
	// not an unbound record naming the plan's source repository.
	ErrConnectPlanNotUnbound = errors.New("repository connect plan refused: not-unbound")
	// ErrConnectPlanOtherActive: another plan is active.
	ErrConnectPlanOtherActive = errors.New("repository connect plan refused: other-active")
	// ErrConnectPlanUnknown: no plan with this digest is registered.
	ErrConnectPlanUnknown = errors.New("repository connect plan refused: plan-unknown")
	// ErrConnectPlanAborted: the plan was aborted; it never records.
	ErrConnectPlanAborted = errors.New("repository connect plan refused: plan-aborted")
	// ErrConnectPlanConnected: the plan already recorded its connection
	// (with another binding than the one asked, for ConnectRepository).
	ErrConnectPlanConnected = errors.New("repository connect plan refused: plan-connected")
	// ErrConnectPlanMismatch: a registration names other repositories than
	// the plan registered under its digest.
	ErrConnectPlanMismatch = errors.New("repository connect plan refused: plan-mismatch")
	// ErrConnectPlanUnboundChanged: the newest connected-or-unbound record
	// is no longer the unbound record the plan started from.
	ErrConnectPlanUnboundChanged = errors.New("repository connect plan refused: unbound-changed")
	// ErrConnectPlanHomeActive: a repository set-home plan is active
	// (#1757 S8a, design v1.1 C6): no connect plan is registered meanwhile.
	ErrConnectPlanHomeActive = errors.New("repository connect plan refused: home-plan-active")
	// ErrConnectBinding: the binding does not match the plan (another
	// target, or for a restore not the parked binding).
	ErrConnectBinding = errors.New("repository connect plan refused: binding")
	// ErrConnectNotAllowed: the target is neither in the allowlist head
	// with this project manifest nor a repository the installation served
	// before.
	ErrConnectNotAllowed = errors.New("repository connect plan refused: not-allowed")
	// ErrConnectRevoked: the target has no entry in the allowlist head, but
	// a revision of the validated chain had one: its removal is sticky, so
	// it is never admitted again as served before.
	ErrConnectRevoked = errors.New("repository connect plan refused: revoked")
)

// evaluationRepository is the built-in evaluation class's name
// (OWNER/ai-sdlc-eval-*, install_repository_rotate.EVAL_PREFIX): the only
// non-restore target ConnectRepository admits without an allowlist entry,
// and only once the installation served it. Its owner must be the home
// chain head's owner once a chain exists (migration 0105, #1757 S8a);
// before the genesis the owner is not checked here. A home target needs an
// allowlist entry unless it is the parked repository being restored.
var evaluationRepository = regexp.MustCompile(`(?i)^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/ai-sdlc-eval-[A-Za-z0-9._-]{0,86}$`)

var connectPlanErrors = []error{ErrConnectPlanNotUnbound, ErrConnectPlanOtherActive, ErrConnectPlanUnknown, ErrConnectPlanAborted,
	ErrConnectPlanConnected, ErrConnectPlanMismatch, ErrConnectPlanUnboundChanged, ErrConnectBinding, ErrConnectNotAllowed,
	ErrConnectRevoked, ErrConnectPlanHomeActive, ErrRepositoryMaintenanceIdentity}

// connectPlanError keeps a named refusal and folds every other error into
// ErrConnectPlan.
func connectPlanError(err error) error {
	if err == nil {
		return nil
	}
	for _, named := range connectPlanErrors {
		if errors.Is(err, named) {
			return named
		}
	}
	return ErrConnectPlan
}

// ConnectReason is the reason of a connect plan and of the connected row
// it records: the target and the plan digest's prefix. It is derived here,
// never supplied, so a row names the plan that wrote it.
func ConnectReason(target, planDigest string) string {
	return "repository connect " + target + " plan " + planDigest[:16]
}

// ConnectPlan is one plan to register: its digest, the parked repository it
// starts from, the repository it binds (the same one for a restore), and
// the actor.
type ConnectPlan struct {
	PlanDigest, Source, Target string
}

// Restore reports whether the plan binds the parked repository again.
func (p ConnectPlan) Restore() bool { return strings.EqualFold(p.Source, p.Target) }

func (p ConnectPlan) valid() bool {
	return modelDigest.MatchString(p.PlanDigest) && laneRepository.MatchString(p.Source) && laneRepository.MatchString(p.Target)
}

// ConnectPlanRecord is one registered plan.
type ConnectPlanRecord struct {
	PlanDigest          string    `json:"planDigest"`
	Source              string    `json:"source"`
	Target              string    `json:"target"`
	Restore             bool      `json:"restore"`
	UnboundConnectionID string    `json:"unboundConnectionID"`
	State               string    `json:"state"`
	ConnectionID        string    `json:"connectionID"`
	Actor               string    `json:"actor"`
	Reason              string    `json:"reason"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

// ServedConnection is the newest connected-or-unbound connection record.
type ServedConnection struct {
	ID                string `json:"id"`
	Repository        string `json:"repository"`
	State             string `json:"state"`
	AuthorityRevision string `json:"authorityRevision"`
	ProjectSHA256     string `json:"projectSHA256"`
	IntakeDigest      string `json:"intakeDigest"`
}

// ConnectPlanInspection is what InspectConnectPlan reads in one snapshot:
// the plan (nil when not registered), the active plan (nil when none), the
// newest connected-or-unbound record (nil when none), and whether that
// record is still the unbound record the plan started from.
type ConnectPlanInspection struct {
	Plan           *ConnectPlanRecord `json:"plan"`
	Active         *ConnectPlanRecord `json:"active"`
	Served         *ServedConnection  `json:"served"`
	UnboundCurrent bool               `json:"unboundCurrent"`
}

const connectPlanColumns = `plan_digest,source,target,restore,unbound_connection_id::text,state,COALESCE(connection_id::text,''),actor,reason,created_at,updated_at`

func scanConnectPlan(row interface{ Scan(...any) error }) (ConnectPlanRecord, error) {
	var out ConnectPlanRecord
	err := row.Scan(&out.PlanDigest, &out.Source, &out.Target, &out.Restore, &out.UnboundConnectionID, &out.State, &out.ConnectionID,
		&out.Actor, &out.Reason, &out.CreatedAt, &out.UpdatedAt)
	out.CreatedAt, out.UpdatedAt = out.CreatedAt.UTC(), out.UpdatedAt.UTC()
	return out, err
}

// readConnectPlan reads the plan under digest (lock: FOR UPDATE in a
// writing transaction). found is false when none is registered.
func readConnectPlan(ctx context.Context, tx *sql.Tx, digest string, lock bool) (ConnectPlanRecord, bool, error) {
	statement := `SELECT ` + connectPlanColumns + ` FROM public.repository_connect_plans WHERE plan_digest=$1`
	if lock {
		statement += ` FOR UPDATE`
	}
	record, err := scanConnectPlan(tx.QueryRowContext(ctx, statement, digest))
	switch {
	case err == sql.ErrNoRows:
		return ConnectPlanRecord{}, false, nil
	case err != nil:
		return ConnectPlanRecord{}, false, ErrConnectPlan
	}
	return record, true, nil
}

// RegisterConnectPlan registers p active in one maintenance transaction
// (the connect's mark phase, before the cluster marker). It is idempotent
// for a resume: a plan already active under the digest, naming the same
// repositories, whose unbound record is still the newest
// connected-or-unbound record, is returned as it is. It refuses, writing
// nothing:
//   - ErrConnectPlanAborted / ErrConnectPlanConnected for a plan that left
//     active, and ErrConnectPlanMismatch for another plan's repositories;
//   - ErrConnectPlanUnboundChanged for an active plan whose unbound record
//     is no longer the newest;
//   - ErrConnectPlanNotUnbound unless the newest connected-or-unbound
//     record is unbound and names p.Source (case-insensitively);
//   - ErrConnectPlanOtherActive while another plan is active.
func (db *DB) RegisterConnectPlan(ctx context.Context, p ConnectPlan) (ConnectPlanRecord, error) {
	if !p.valid() {
		return ConnectPlanRecord{}, ErrConnectPlan
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out ConnectPlanRecord
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		newest, err := newestServedRecord(ctx, tx)
		if err != nil {
			return err
		}
		existing, found, err := readConnectPlan(ctx, tx, p.PlanDigest, true)
		if err != nil {
			return err
		}
		if found {
			switch {
			case existing.Source != p.Source || existing.Target != p.Target:
				return ErrConnectPlanMismatch
			case existing.State == ConnectPlanAborted:
				return ErrConnectPlanAborted
			case existing.State == ConnectPlanConnected:
				return ErrConnectPlanConnected
			case !newest.found || newest.id != existing.UnboundConnectionID:
				return ErrConnectPlanUnboundChanged
			}
			out = existing
			return nil
		}
		if !newest.found || newest.state != RepositoryUnbound || !strings.EqualFold(newest.repository, p.Source) {
			return ErrConnectPlanNotUnbound
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.repository_connect_plans WHERE state='active')`).Scan(&active); err != nil {
			return ErrConnectPlan
		}
		if active {
			return ErrConnectPlanOtherActive
		}
		if home, err := activeHomePlan(ctx, tx); err != nil || home {
			if err != nil {
				return ErrConnectPlan
			}
			return ErrConnectPlanHomeActive
		}
		out, err = scanConnectPlan(tx.QueryRowContext(ctx, `INSERT INTO public.repository_connect_plans(plan_digest,source,target,restore,unbound_connection_id,state,actor,reason)
 VALUES ($1,$2,$3,$4,$5::uuid,'active',$6,$7) RETURNING `+connectPlanColumns,
			p.PlanDigest, p.Source, p.Target, p.Restore(), newest.id, ConnectActor, ConnectReason(p.Target, p.PlanDigest)))
		if err != nil {
			return ErrConnectPlan
		}
		return nil
	})
	if err != nil {
		return ConnectPlanRecord{}, connectPlanError(err)
	}
	return out, nil
}

// AbortConnectPlan moves the active plan under digest to aborted in one
// maintenance transaction, deciding from what that transaction reads: a
// connect that stalled before its record can then never record it. An
// already aborted plan is returned as it is (a resumed rollback). An active
// plan whose unbound record is no longer the newest (a database restored
// from a backup, E14) is aborted too: it can never record, so aborting it
// only narrows, and it would otherwise hold the one active slot forever. It
// refuses, writing nothing, with ErrConnectPlanUnknown and with
// ErrConnectPlanConnected for a plan that recorded its connection (forward
// only).
func (db *DB) AbortConnectPlan(ctx context.Context, digest string) (ConnectPlanRecord, error) {
	if !modelDigest.MatchString(digest) {
		return ConnectPlanRecord{}, ErrConnectPlan
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out ConnectPlanRecord
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		plan, found, err := readConnectPlan(ctx, tx, digest, true)
		switch {
		case err != nil:
			return err
		case !found:
			return ErrConnectPlanUnknown
		case plan.State == ConnectPlanConnected:
			return ErrConnectPlanConnected
		case plan.State == ConnectPlanAborted:
			out = plan
			return nil
		}
		out, err = scanConnectPlan(tx.QueryRowContext(ctx, `UPDATE public.repository_connect_plans SET state='aborted',updated_at=clock_timestamp()
 WHERE plan_digest=$1 AND state='active' RETURNING `+connectPlanColumns, digest))
		if err != nil {
			return ErrConnectPlan
		}
		return nil
	})
	if err != nil {
		return ConnectPlanRecord{}, connectPlanError(err)
	}
	return out, nil
}

// InspectConnectPlan reads the plan under digest, the active plan and the
// newest connected-or-unbound record in one read-only maintenance
// transaction (holding the maintenance lock shared, so never while a plan
// or connection is written): the connect's barrier before every effectful
// phase, and its resume check that the plan's unbound record is still the
// newest.
func (db *DB) InspectConnectPlan(ctx context.Context, digest string) (ConnectPlanInspection, error) {
	if db == nil || db.Pool == nil || !modelDigest.MatchString(digest) {
		return ConnectPlanInspection{}, ErrConnectPlan
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out ConnectPlanInspection
	err := db.withReadOnlyMaintenanceTx(ctx, func(tx *sql.Tx) error {
		out = ConnectPlanInspection{}
		plan, found, err := readConnectPlan(ctx, tx, digest, false)
		if err != nil {
			return err
		}
		if found {
			out.Plan = &plan
		}
		active, err := scanConnectPlan(tx.QueryRowContext(ctx, `SELECT `+connectPlanColumns+` FROM public.repository_connect_plans WHERE state='active'`))
		switch {
		case err == nil:
			out.Active = &active
		case err != sql.ErrNoRows:
			return ErrConnectPlan
		}
		newest, err := newestServedRecord(ctx, tx)
		if err != nil {
			return err
		}
		if newest.found {
			out.Served = &ServedConnection{ID: newest.id, Repository: newest.repository, State: newest.state,
				AuthorityRevision: newest.authorityRevision, ProjectSHA256: newest.projectSHA256, IntakeDigest: newest.intakeDigest}
		}
		out.UnboundCurrent = found && newest.found && newest.state == RepositoryUnbound && newest.id == plan.UnboundConnectionID
		return nil
	})
	if err != nil {
		return ConnectPlanInspection{}, connectPlanError(err)
	}
	return out, nil
}

// ConnectRequest is the binding a plan records: the target's policy
// revision (unfrozen, as verify installs it), the revision of the frozen
// policy installed until then, and the project and intake digests.
type ConnectRequest struct {
	PlanDigest                        string
	Repository                        string
	AuthorityRevision, FrozenRevision string
	ProjectSHA256, IntakeDigest       string
	// ManifestSHA256 is the digest of the reviewed project manifest the
	// plan was confirmed with (the installer's manifest_digest, before the
	// merge rule is filled and the migrator compiles it): what an allowlist
	// entry pins (#1757 S7c). ProjectSHA256 is the compiled manifest's,
	// which differs from it, so an entry is never compared with it.
	ManifestSHA256 string
}

func (r ConnectRequest) valid() bool {
	return modelDigest.MatchString(r.PlanDigest) && laneRepository.MatchString(r.Repository) && modelDigest.MatchString(r.AuthorityRevision) &&
		modelDigest.MatchString(r.FrozenRevision) && r.AuthorityRevision != r.FrozenRevision && modelDigest.MatchString(r.ProjectSHA256) &&
		modelDigest.MatchString(r.IntakeDigest) && modelDigest.MatchString(r.ManifestSHA256)
}

// ConnectResult is what ConnectRepository recorded: the connected row's id
// and binding, and whether an earlier attempt had already recorded it.
type ConnectResult struct {
	ConnectionID string
	Connection   RepositoryConnection
	Recovered    bool
}

// ConnectRepository records that the installation connected to
// r.Repository under plan r.PlanDigest, in one maintenance transaction, and
// moves the plan from active to connected naming the row. It is the only
// writer of a connected record while the installation is unbound
// (RecordRepositoryConnection refuses then).
//
// A plan that already connected with exactly this binding returns its row
// with Recovered set (an attempt that committed before its caller saw the
// result). Otherwise it refuses, writing nothing:
//   - ErrConnectPlanUnknown, ErrConnectPlanAborted, and
//     ErrConnectPlanConnected (connected with another binding);
//   - ErrConnectPlanUnboundChanged unless the newest connected-or-unbound
//     record is still the plan's unbound record;
//   - ErrConnectBinding when r.Repository is not the plan's target, or, for
//     a restore, when the frozen revision, project or intake digest differs
//     from the parked (unbound) record's;
//   - ErrConnectNotAllowed unless the target is admitted in the same
//     transaction: an entry of the allowlist head (the validated chain) for
//     it must pin r.ManifestSHA256 (the reviewed manifest) as its manifest; with no entry,
//     admitWithoutEntry decides (ErrConnectRevoked for a repository an
//     entry of any revision once named; the parked repository restored; a
//     built-in evaluation repository served before).
func (db *DB) ConnectRepository(ctx context.Context, r ConnectRequest) (ConnectResult, error) {
	if !r.valid() {
		return ConnectResult{}, ErrConnectPlan
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out ConnectResult
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		out = ConnectResult{}
		plan, found, err := readConnectPlan(ctx, tx, r.PlanDigest, true)
		switch {
		case err != nil:
			return err
		case !found:
			return ErrConnectPlanUnknown
		case plan.State == ConnectPlanAborted:
			return ErrConnectPlanAborted
		case plan.State == ConnectPlanConnected:
			var recorded RepositoryConnection
			if err := tx.QueryRowContext(ctx, `SELECT repository,authority_revision,project_sha256,intake_digest,actor,reason FROM public.repository_connections WHERE id=$1::uuid`,
				plan.ConnectionID).Scan(&recorded.Repository, &recorded.AuthorityRevision, &recorded.ProjectSHA256, &recorded.IntakeDigest, &recorded.Actor, &recorded.Reason); err != nil {
				return ErrConnectPlan
			}
			if recorded.Repository != r.Repository || recorded.AuthorityRevision != r.AuthorityRevision || recorded.ProjectSHA256 != r.ProjectSHA256 ||
				recorded.IntakeDigest != r.IntakeDigest {
				return ErrConnectPlanConnected
			}
			out = ConnectResult{ConnectionID: plan.ConnectionID, Connection: recorded, Recovered: true}
			return nil
		}
		var parked RepositoryConnection
		var newestID string
		switch err := tx.QueryRowContext(ctx, `SELECT id::text,repository,authority_revision,project_sha256,intake_digest FROM public.repository_connections
 WHERE state IN ('connected','unbound') ORDER BY at DESC,id DESC LIMIT 1`).Scan(&newestID, &parked.Repository, &parked.AuthorityRevision, &parked.ProjectSHA256, &parked.IntakeDigest); {
		case err == sql.ErrNoRows:
			return ErrConnectPlanUnboundChanged
		case err != nil:
			return ErrConnectPlan
		}
		if newestID != plan.UnboundConnectionID {
			return ErrConnectPlanUnboundChanged
		}
		if !strings.EqualFold(r.Repository, plan.Target) {
			return ErrConnectBinding
		}
		if plan.Restore && (r.FrozenRevision != parked.AuthorityRevision || r.ProjectSHA256 != parked.ProjectSHA256 || r.IntakeDigest != parked.IntakeDigest) {
			return ErrConnectBinding
		}
		allowlist, err := readRepositoryAllowlist(ctx, tx)
		if err != nil {
			return ErrConnectNotAllowed
		}
		entry := false
		if allowlist.Document != nil {
			for _, candidate := range allowlist.Document.Entries {
				if strings.EqualFold(candidate.Repository, r.Repository) {
					if candidate.ManifestSHA256 != r.ManifestSHA256 {
						return ErrConnectNotAllowed
					}
					entry = true
				}
			}
		}
		if !entry {
			if err := admitWithoutEntry(ctx, tx, allowlist, plan, r.Repository); err != nil {
				return err
			}
		}
		connection := RepositoryConnection{Repository: r.Repository, AuthorityRevision: r.AuthorityRevision, ProjectSHA256: r.ProjectSHA256,
			IntakeDigest: r.IntakeDigest, Actor: ConnectActor, Reason: ConnectReason(plan.Target, plan.PlanDigest)}
		id, err := insertRepositoryConnectionID(ctx, tx, connection, RepositoryConnected)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE public.repository_connect_plans SET state='connected',connection_id=$2::uuid,updated_at=clock_timestamp()
 WHERE plan_digest=$1 AND state='active'`, r.PlanDigest, id)
		if err != nil {
			return ErrConnectPlan
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrConnectPlan
		}
		out = ConnectResult{ConnectionID: id, Connection: connection}
		return nil
	})
	if err != nil {
		return ConnectResult{}, connectPlanError(err)
	}
	return out, nil
}

// admitWithoutEntry is ConnectRepository's admission of a target the
// allowlist head has no entry for (design decision 3, as narrowed by the
// S7a audit): never a repository an entry of any revision once named (its
// removal is sticky: ErrConnectRevoked); then the parked repository
// restored (its binding was checked against the unbound record), or a
// built-in evaluation repository the installation served before (a
// connected record naming it, case-insensitively), of the home chain head's
// owner once a chain exists (#1757 S8a). Anything else is
// ErrConnectNotAllowed.
func admitWithoutEntry(ctx context.Context, tx *sql.Tx, allowlist RepositoryAllowlistInspection, plan ConnectPlanRecord, repository string) error {
	if allowlist.everListed(repository) {
		return ErrConnectRevoked
	}
	if plan.Restore {
		return nil
	}
	if !evaluationRepository.MatchString(repository) {
		return ErrConnectNotAllowed
	}
	// Once a home chain exists (#1757 S8a), the built-in evaluation class is
	// the head's owner's only: a re-home revokes the old owner's at once.
	// A broken home chain refuses.
	owner, err := homeOwner(ctx, tx)
	if err != nil {
		return ErrConnectNotAllowed
	}
	if owner != "" && !strings.EqualFold(strings.SplitN(repository, "/", 2)[0], owner) {
		return ErrConnectNotAllowed
	}
	var served bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.repository_connections WHERE state='connected' AND lower(repository)=lower($1))`,
		repository).Scan(&served); err != nil {
		return ErrConnectPlan
	}
	if !served {
		return ErrConnectNotAllowed
	}
	return nil
}
