package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// The installation's home repository (migration 0105, issue #1757 stage
// S8a; design v1 with v1.1-v1.3 on #1757): an append-only hash chain with
// an epoch, and the fencing token of `repository set-home`. The genesis
// (epoch 1) records the home an installation already has; each later epoch
// is one set-home, recorded by SetRepositoryHome in the transaction that
// moves its plan to done. The installer's local home file is a cache of the
// head (design v1 §2.2); this chain decides.

// Home revision kinds and set-home plan states.
const (
	HomeGenesis    = "genesis"
	HomeSetHome    = "set-home"
	HomePlanActive = "active"
	HomePlanAbort  = "aborted"
	HomePlanDone   = "done"
	// HomeChainNone and HomeChainPresent are InspectRepositoryHome's Chain:
	// "none" is an answer only this migration's store gives (design v1.1
	// C3: an older migrator, or any error, is never read as "none").
	HomeChainNone    = "none"
	HomeChainPresent = "present"
)

// homeGenesisDigest is the previous digest of the genesis (64 zeros).
var homeGenesisDigest = strings.Repeat("0", 64)

// Home refusals. Every one changes nothing; none carries a driver error or
// row contents. The migrator maps each to a fixed suffix.
var (
	// ErrHome is any other refusal (invalid input, identity, lock, a broken
	// chain).
	ErrHome = errors.New("repository home refused")
	// ErrHomeChainExists: a genesis was asked for an installation that has
	// a chain (with another genesis than the one asked).
	ErrHomeChainExists = errors.New("repository home refused: chain-exists")
	// ErrHomeUnverified: the genesis evidence does not hold: connection
	// records exist and the genesis does not name the newest one, connected
	// to its repository (G2), or it names one where none exists (G1).
	ErrHomeUnverified = errors.New("repository home refused: home-unverified")
	// ErrHomeNoChain: a set-home needs a chain (run the genesis first).
	ErrHomeNoChain = errors.New("repository home refused: no-chain")
	// ErrHomeAlready: the target is the head's repository.
	ErrHomeAlready = errors.New("repository home refused: already-home")
	// ErrHomeEvaluation: an evaluation repository (OWNER/ai-sdlc-eval-*) is
	// never made home.
	ErrHomeEvaluation = errors.New("repository home refused: evaluation-home")
	// ErrHomeNotServed: the newest connected-or-unbound record is not a
	// connected record of the target (or, for a registered plan, no longer
	// the record it names).
	ErrHomeNotServed = errors.New("repository home refused: not-served")
	// ErrHomeConnectPlanActive: a repository connect plan is active
	// (design v1.1 C6).
	ErrHomeConnectPlanActive = errors.New("repository home refused: connect-plan-active")
	// ErrHomePlanOtherActive: another set-home plan is active.
	ErrHomePlanOtherActive = errors.New("repository home refused: other-active")
	// ErrHomePlanUnknown: no set-home plan with this digest is registered.
	ErrHomePlanUnknown = errors.New("repository home refused: plan-unknown")
	// ErrHomePlanAborted: the plan was aborted; it never records.
	ErrHomePlanAborted = errors.New("repository home refused: plan-aborted")
	// ErrHomePlanDone: the plan recorded its revision (with other options
	// than the ones asked, for SetRepositoryHome).
	ErrHomePlanDone = errors.New("repository home refused: plan-done")
	// ErrHomePlanMismatch: a registration names another target than the
	// plan registered under its digest.
	ErrHomePlanMismatch = errors.New("repository home refused: plan-mismatch")
	// ErrHomeChanged: the chain head is no longer the one the plan started
	// from.
	ErrHomeChanged = errors.New("repository home refused: home-changed")
	// ErrHomeNotAllowed: the target has no allowlist entry pinned to the
	// reviewed manifest presented (or the allowlist chain is broken).
	ErrHomeNotAllowed = errors.New("repository home refused: not-allowed")
	// ErrHomeRevoked: the target's entry was removed from the allowlist.
	ErrHomeRevoked = errors.New("repository home refused: revoked")
	// ErrHomeWork: the departing home still has work in flight.
	ErrHomeWork = errors.New("repository home refused: home-work")
)

var homeErrors = []error{ErrHomeChainExists, ErrHomeUnverified, ErrHomeNoChain, ErrHomeAlready, ErrHomeEvaluation, ErrHomeNotServed,
	ErrHomeConnectPlanActive, ErrHomePlanOtherActive, ErrHomePlanUnknown, ErrHomePlanAborted, ErrHomePlanDone, ErrHomePlanMismatch,
	ErrHomeChanged, ErrHomeNotAllowed, ErrHomeRevoked, ErrHomeWork, ErrRepositoryMaintenanceIdentity}

// homeError keeps a named refusal and folds every other error into ErrHome.
func homeError(err error) error {
	if err == nil {
		return nil
	}
	for _, named := range homeErrors {
		if errors.Is(err, named) {
			return named
		}
	}
	return ErrHome
}

// HomeRevision is one revision of the home chain.
type HomeRevision struct {
	Epoch          int64     `json:"epoch"`
	Repository     string    `json:"repository"`
	Kind           string    `json:"kind"`
	PlanDigest     string    `json:"planDigest,omitempty"`
	OptionsDigest  string    `json:"optionsDigest"`
	ConnectionID   string    `json:"connectionID,omitempty"`
	PreviousDigest string    `json:"previousDigest"`
	Digest         string    `json:"digest"`
	Actor          string    `json:"actor"`
	Reason         string    `json:"reason"`
	At             time.Time `json:"at"`
}

// homeRevisionDigest is the revision digest the table's CHECK computes: the
// format name and every column but at, one per line.
func homeRevisionDigest(r HomeRevision) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"ai-sdlc.repository-home/v1", strconv.FormatInt(r.Epoch, 10), r.Repository, r.Kind,
		r.PlanDigest, r.OptionsDigest, r.ConnectionID, r.PreviousDigest, r.Actor, r.Reason}, "\n")))
	return hex.EncodeToString(sum[:])
}

// HomeReason is the reason of a set-home plan and its revision.
func HomeReason(target, planDigest string) string {
	return "repository set-home " + target + " plan " + planDigest[:16]
}

// HomeGenesisRequest is the genesis the installer asks for (design v1 §2.2,
// v1.1 C7): the repository, the digest of the configuration's home-only
// options (audit only), and, when the installation has connection records
// (G2), the newest one, connected to the repository. Before any connection
// record (G1) ConnectionID is empty.
type HomeGenesisRequest struct {
	Repository, OptionsDigest, ConnectionID, Actor, Reason string
}

func (g HomeGenesisRequest) valid() bool {
	return laneRepository.MatchString(g.Repository) && modelDigest.MatchString(g.OptionsDigest) &&
		(g.ConnectionID == "" || allowlistClusterUID.MatchString(g.ConnectionID)) && allowlistActor.MatchString(g.Actor) &&
		deliveryNote.MatchString(g.Reason) && len(g.Reason) <= 500
}

// HomePlan is a set-home plan to register: its digest, the target (the
// repository the installation serves) and who asks.
type HomePlan struct {
	PlanDigest, Target, Actor string
}

func (p HomePlan) valid() bool {
	return modelDigest.MatchString(p.PlanDigest) && laneRepository.MatchString(p.Target) && allowlistActor.MatchString(p.Actor)
}

// HomePlanRecord is one registered set-home plan.
type HomePlanRecord struct {
	PlanDigest   string    `json:"planDigest"`
	SourceHome   string    `json:"sourceHome"`
	Target       string    `json:"target"`
	HeadDigest   string    `json:"headDigest"`
	ConnectionID string    `json:"connectionID"`
	State        string    `json:"state"`
	HomeEpoch    int64     `json:"homeEpoch,omitempty"`
	Actor        string    `json:"actor"`
	Reason       string    `json:"reason"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

const homePlanColumns = `plan_digest,source_home,target,head_digest,connection_id::text,state,COALESCE(home_epoch,0),actor,reason,created_at,updated_at`

func scanHomePlan(row *sql.Row) (HomePlanRecord, error) {
	var out HomePlanRecord
	err := row.Scan(&out.PlanDigest, &out.SourceHome, &out.Target, &out.HeadDigest, &out.ConnectionID, &out.State, &out.HomeEpoch,
		&out.Actor, &out.Reason, &out.CreatedAt, &out.UpdatedAt)
	return out, err
}

func readHomePlan(ctx context.Context, tx *sql.Tx, digest string, lock bool) (HomePlanRecord, bool, error) {
	statement := `SELECT ` + homePlanColumns + ` FROM public.repository_home_plans WHERE plan_digest=$1`
	if lock {
		statement += ` FOR UPDATE`
	}
	record, err := scanHomePlan(tx.QueryRowContext(ctx, statement, digest))
	switch {
	case err == sql.ErrNoRows:
		return HomePlanRecord{}, false, nil
	case err != nil:
		return HomePlanRecord{}, false, ErrHome
	}
	return record, true, nil
}

// readHomeChain reads and verifies the whole chain, oldest first: every
// digest recomputed and every link checked. A broken chain refuses (it is
// never read as empty: an empty chain would re-admit a genesis).
func readHomeChain(ctx context.Context, tx *sql.Tx) ([]HomeRevision, error) {
	rows, err := tx.QueryContext(ctx, `SELECT epoch,repository,kind,COALESCE(plan_digest,''),options_digest,COALESCE(connection_id::text,''),
 previous_digest,digest,actor,reason,at FROM public.repository_home_revisions ORDER BY epoch`)
	if err != nil {
		return nil, ErrHome
	}
	defer rows.Close()
	var chain []HomeRevision
	previous := homeGenesisDigest
	for rows.Next() {
		var r HomeRevision
		if err := rows.Scan(&r.Epoch, &r.Repository, &r.Kind, &r.PlanDigest, &r.OptionsDigest, &r.ConnectionID, &r.PreviousDigest, &r.Digest,
			&r.Actor, &r.Reason, &r.At); err != nil {
			return nil, ErrHome
		}
		if r.Epoch != int64(len(chain))+1 || r.PreviousDigest != previous || homeRevisionDigest(r) != r.Digest {
			return nil, ErrHome
		}
		previous = r.Digest
		chain = append(chain, r)
	}
	if rows.Err() != nil {
		return nil, ErrHome
	}
	return chain, nil
}

func activeConnectPlan(ctx context.Context, tx *sql.Tx) (bool, error) {
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.repository_connect_plans WHERE state='active')`).Scan(&active); err != nil {
		return false, ErrHome
	}
	return active, nil
}

func activeHomePlan(ctx context.Context, tx *sql.Tx) (bool, error) {
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.repository_home_plans WHERE state='active')`).Scan(&active); err != nil {
		return false, ErrHome
	}
	return active, nil
}

func insertHomeRevision(ctx context.Context, tx *sql.Tx, r HomeRevision) (HomeRevision, error) {
	r.Digest = homeRevisionDigest(r)
	var planDigest, connectionID any
	if r.PlanDigest != "" {
		planDigest = r.PlanDigest
	}
	if r.ConnectionID != "" {
		connectionID = r.ConnectionID
	}
	if err := tx.QueryRowContext(ctx, `INSERT INTO public.repository_home_revisions(epoch,repository,kind,plan_digest,options_digest,connection_id,previous_digest,digest,actor,reason)
 VALUES ($1,$2,$3,$4,$5,$6::uuid,$7,$8,$9,$10) RETURNING at`, r.Epoch, r.Repository, r.Kind, planDigest, r.OptionsDigest, connectionID,
		r.PreviousDigest, r.Digest, r.Actor, r.Reason).Scan(&r.At); err != nil {
		return HomeRevision{}, ErrHome
	}
	return r, nil
}

// RecordHomeGenesis records the genesis in one maintenance transaction. It
// is idempotent: a chain whose only revision is this genesis (same
// repository, options and connection) is returned as it is. It refuses,
// writing nothing, with ErrHomeChainExists for any other existing chain,
// ErrHomeConnectPlanActive while a connect plan is active, and
// ErrHomeUnverified unless the evidence holds: no connection record and no
// ConnectionID (G1), or ConnectionID naming the newest connected-or-unbound
// record, connected to the repository (G2).
func (db *DB) RecordHomeGenesis(ctx context.Context, g HomeGenesisRequest) (HomeRevision, error) {
	if !g.valid() {
		return HomeRevision{}, ErrHome
	}
	// A built-in evaluation repository is never the home, at the genesis
	// as at a set-home: the genesis is permanent (no second genesis), so a
	// mistaken one would bind the evaluation class to that owner for good.
	if evaluationRepository.MatchString(g.Repository) {
		return HomeRevision{}, ErrHomeEvaluation
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out HomeRevision
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		chain, err := readHomeChain(ctx, tx)
		if err != nil {
			return err
		}
		if len(chain) > 0 {
			first := chain[0]
			if len(chain) == 1 && strings.EqualFold(first.Repository, g.Repository) && first.OptionsDigest == g.OptionsDigest &&
				first.ConnectionID == g.ConnectionID {
				out = first
				return nil
			}
			return ErrHomeChainExists
		}
		if active, err := activeConnectPlan(ctx, tx); err != nil || active {
			if err != nil {
				return err
			}
			return ErrHomeConnectPlanActive
		}
		var recorded bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.repository_connections)`).Scan(&recorded); err != nil {
			return ErrHome
		}
		if !recorded {
			if g.ConnectionID != "" {
				return ErrHomeUnverified
			}
		} else {
			newest, err := newestServedRecord(ctx, tx)
			if err != nil {
				return ErrHome
			}
			if !newest.found || newest.id != g.ConnectionID || newest.state != RepositoryConnected || !strings.EqualFold(newest.repository, g.Repository) {
				return ErrHomeUnverified
			}
		}
		out, err = insertHomeRevision(ctx, tx, HomeRevision{Epoch: 1, Repository: g.Repository, Kind: HomeGenesis, OptionsDigest: g.OptionsDigest,
			ConnectionID: g.ConnectionID, PreviousDigest: homeGenesisDigest, Actor: g.Actor, Reason: g.Reason})
		return err
	})
	if err != nil {
		return HomeRevision{}, homeError(err)
	}
	return out, nil
}

// RegisterHomePlan registers p active in one maintenance transaction (the
// set-home's mark phase, before its cluster marker), from the chain head and
// the newest connected record of the target. It is idempotent for a resume:
// a plan already active under the digest, naming the same target, whose head
// and connection record are still current, is returned as it is. It
// refuses, writing nothing: ErrHomePlanMismatch, ErrHomePlanAborted,
// ErrHomePlanDone for a registered plan; ErrHomeChanged / ErrHomeNotServed
// for an active one whose head or record moved; ErrHomeNoChain;
// ErrHomeAlready; ErrHomeEvaluation; ErrHomeConnectPlanActive;
// ErrHomePlanOtherActive; ErrHomeNotServed.
func (db *DB) RegisterHomePlan(ctx context.Context, p HomePlan) (HomePlanRecord, error) {
	if !p.valid() {
		return HomePlanRecord{}, ErrHome
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out HomePlanRecord
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		chain, err := readHomeChain(ctx, tx)
		if err != nil {
			return err
		}
		newest, err := newestServedRecord(ctx, tx)
		if err != nil {
			return ErrHome
		}
		existing, found, err := readHomePlan(ctx, tx, p.PlanDigest, true)
		if err != nil {
			return err
		}
		if found {
			switch {
			case existing.Target != p.Target:
				return ErrHomePlanMismatch
			case existing.State == HomePlanAbort:
				return ErrHomePlanAborted
			case existing.State == HomePlanDone:
				return ErrHomePlanDone
			case len(chain) == 0 || chain[len(chain)-1].Digest != existing.HeadDigest:
				return ErrHomeChanged
			case !newest.found || newest.id != existing.ConnectionID:
				return ErrHomeNotServed
			}
			out = existing
			return nil
		}
		if len(chain) == 0 {
			return ErrHomeNoChain
		}
		head := chain[len(chain)-1]
		switch {
		case strings.EqualFold(head.Repository, p.Target):
			return ErrHomeAlready
		case evaluationRepository.MatchString(p.Target):
			return ErrHomeEvaluation
		}
		if active, err := activeConnectPlan(ctx, tx); err != nil || active {
			if err != nil {
				return err
			}
			return ErrHomeConnectPlanActive
		}
		if active, err := activeHomePlan(ctx, tx); err != nil || active {
			if err != nil {
				return err
			}
			return ErrHomePlanOtherActive
		}
		if !newest.found || newest.state != RepositoryConnected || !strings.EqualFold(newest.repository, p.Target) {
			return ErrHomeNotServed
		}
		out, err = scanHomePlan(tx.QueryRowContext(ctx, `INSERT INTO public.repository_home_plans(plan_digest,source_home,target,head_digest,connection_id,state,actor,reason)
 VALUES ($1,$2,$3,$4,$5::uuid,'active',$6,$7) RETURNING `+homePlanColumns,
			p.PlanDigest, head.Repository, p.Target, head.Digest, newest.id, p.Actor, HomeReason(p.Target, p.PlanDigest)))
		if err != nil {
			return ErrHome
		}
		return nil
	})
	if err != nil {
		return HomePlanRecord{}, homeError(err)
	}
	return out, nil
}

// AbortHomePlan moves the active plan under digest to aborted in one
// maintenance transaction. An already aborted plan is returned as it is. An
// active plan whose head or connection record is stale is aborted too (it
// can never record, so aborting only narrows; the S7a L1 rule). It refuses,
// writing nothing, with ErrHomePlanUnknown, and with ErrHomePlanDone for a
// plan that recorded its revision (forward only).
func (db *DB) AbortHomePlan(ctx context.Context, digest string) (HomePlanRecord, error) {
	if !modelDigest.MatchString(digest) {
		return HomePlanRecord{}, ErrHome
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out HomePlanRecord
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		plan, found, err := readHomePlan(ctx, tx, digest, true)
		switch {
		case err != nil:
			return err
		case !found:
			return ErrHomePlanUnknown
		case plan.State == HomePlanDone:
			return ErrHomePlanDone
		case plan.State == HomePlanAbort:
			out = plan
			return nil
		}
		out, err = scanHomePlan(tx.QueryRowContext(ctx, `UPDATE public.repository_home_plans SET state='aborted',updated_at=clock_timestamp()
 WHERE plan_digest=$1 AND state='active' RETURNING `+homePlanColumns, digest))
		if err != nil {
			return ErrHome
		}
		return nil
	})
	if err != nil {
		return HomePlanRecord{}, homeError(err)
	}
	return out, nil
}

// SetHomeRequest is what a set-home records: its plan, the reviewed manifest
// digest of the target the allowlist entry must pin (as a connect presents
// it, S7c), and the digest of the configuration's home-only options (audit
// only, design v1.1).
type SetHomeRequest struct {
	PlanDigest, ManifestSHA256, OptionsDigest string
}

func (r SetHomeRequest) valid() bool {
	return modelDigest.MatchString(r.PlanDigest) && modelDigest.MatchString(r.ManifestSHA256) && modelDigest.MatchString(r.OptionsDigest)
}

// SetRepositoryHome appends the plan's revision and moves the plan to done
// in one maintenance transaction (design v1 §2.3), deciding from what that
// transaction reads. A done plan whose revision carries the same options is
// returned as it is (a resumed record). It refuses, writing nothing:
//   - ErrHomePlanUnknown, ErrHomePlanAborted, ErrHomePlanDone;
//   - ErrHomeChanged when the head is not the one the plan started from;
//   - ErrHomeNotServed unless the newest connected-or-unbound record is the
//     plan's, connected to the target;
//   - ErrHomeNotAllowed unless the allowlist head has an entry for the target
//     pinned to r.ManifestSHA256 (a broken allowlist chain refuses too), and
//     ErrHomeRevoked for a target an earlier revision listed;
//   - ErrHomeWork while the departing home still has work in flight.
func (db *DB) SetRepositoryHome(ctx context.Context, r SetHomeRequest) (HomeRevision, error) {
	if !r.valid() {
		return HomeRevision{}, ErrHome
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out HomeRevision
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		plan, found, err := readHomePlan(ctx, tx, r.PlanDigest, true)
		switch {
		case err != nil:
			return err
		case !found:
			return ErrHomePlanUnknown
		case plan.State == HomePlanAbort:
			return ErrHomePlanAborted
		}
		chain, err := readHomeChain(ctx, tx)
		if err != nil {
			return err
		}
		if plan.State == HomePlanDone {
			if plan.HomeEpoch >= 1 && int(plan.HomeEpoch) <= len(chain) && chain[plan.HomeEpoch-1].PlanDigest == plan.PlanDigest &&
				chain[plan.HomeEpoch-1].OptionsDigest == r.OptionsDigest {
				out = chain[plan.HomeEpoch-1]
				return nil
			}
			return ErrHomePlanDone
		}
		if len(chain) == 0 || chain[len(chain)-1].Digest != plan.HeadDigest {
			return ErrHomeChanged
		}
		newest, err := newestServedRecord(ctx, tx)
		if err != nil {
			return ErrHome
		}
		if !newest.found || newest.id != plan.ConnectionID || newest.state != RepositoryConnected || !strings.EqualFold(newest.repository, plan.Target) {
			return ErrHomeNotServed
		}
		allowlist, err := readRepositoryAllowlist(ctx, tx)
		if err != nil {
			return ErrHomeNotAllowed
		}
		entry := false
		if allowlist.Document != nil {
			for _, candidate := range allowlist.Document.Entries {
				if strings.EqualFold(candidate.Repository, plan.Target) {
					if candidate.ManifestSHA256 != r.ManifestSHA256 {
						return ErrHomeNotAllowed
					}
					entry = true
				}
			}
		}
		if !entry {
			if allowlist.everListed(plan.Target) {
				return ErrHomeRevoked
			}
			return ErrHomeNotAllowed
		}
		counts, err := repositoryQuiescence(ctx, tx, plan.SourceHome)
		if err != nil {
			return ErrHome
		}
		if counts.Busy() {
			return ErrHomeWork
		}
		head := chain[len(chain)-1]
		out, err = insertHomeRevision(ctx, tx, HomeRevision{Epoch: head.Epoch + 1, Repository: plan.Target, Kind: HomeSetHome, PlanDigest: plan.PlanDigest,
			OptionsDigest: r.OptionsDigest, ConnectionID: plan.ConnectionID, PreviousDigest: head.Digest, Actor: plan.Actor, Reason: plan.Reason})
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE public.repository_home_plans SET state='done',home_epoch=$2,updated_at=clock_timestamp()
 WHERE plan_digest=$1 AND state='active'`, plan.PlanDigest, out.Epoch)
		if err != nil {
			return ErrHome
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrHome
		}
		return nil
	})
	if err != nil {
		return HomeRevision{}, homeError(err)
	}
	return out, nil
}

// RepositoryHomeInspection is one snapshot of the home chain: whether it
// exists (Chain), its head, the plan under the digest asked (if any), the
// active set-home plan, whether a connect plan is active, and the newest
// connected-or-unbound record.
type RepositoryHomeInspection struct {
	Chain             string            `json:"chain"`
	Head              *HomeRevision     `json:"head"`
	Plan              *HomePlanRecord   `json:"plan"`
	Active            *HomePlanRecord   `json:"active"`
	ConnectPlanActive bool              `json:"connectPlanActive"`
	Served            *ServedConnection `json:"served"`
}

// InspectRepositoryHome reads the chain (verified whole), the plan under
// digest (when not empty), the active set-home plan, the connect plans and
// the newest connected-or-unbound record in one read-only maintenance
// transaction (the maintenance lock shared): the installer's home read and
// the set-home barrier.
func (db *DB) InspectRepositoryHome(ctx context.Context, digest string) (RepositoryHomeInspection, error) {
	if db == nil || db.Pool == nil || (digest != "" && !modelDigest.MatchString(digest)) {
		return RepositoryHomeInspection{}, ErrHome
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out RepositoryHomeInspection
	err := db.withReadOnlyMaintenanceTx(ctx, func(tx *sql.Tx) error {
		out = RepositoryHomeInspection{Chain: HomeChainNone}
		chain, err := readHomeChain(ctx, tx)
		if err != nil {
			return err
		}
		if len(chain) > 0 {
			head := chain[len(chain)-1]
			out.Chain, out.Head = HomeChainPresent, &head
		}
		if digest != "" {
			plan, found, err := readHomePlan(ctx, tx, digest, false)
			if err != nil {
				return err
			}
			if found {
				out.Plan = &plan
			}
		}
		active, err := scanHomePlan(tx.QueryRowContext(ctx, `SELECT `+homePlanColumns+` FROM public.repository_home_plans WHERE state='active'`))
		switch {
		case err == nil:
			out.Active = &active
		case err != sql.ErrNoRows:
			return ErrHome
		}
		if out.ConnectPlanActive, err = activeConnectPlan(ctx, tx); err != nil {
			return err
		}
		newest, err := newestServedRecord(ctx, tx)
		if err != nil {
			return ErrHome
		}
		if newest.found {
			out.Served = &ServedConnection{ID: newest.id, Repository: newest.repository, State: newest.state,
				AuthorityRevision: newest.authorityRevision, ProjectSHA256: newest.projectSHA256, IntakeDigest: newest.intakeDigest}
		}
		return nil
	})
	if err != nil {
		return RepositoryHomeInspection{}, homeError(err)
	}
	return out, nil
}

// homeOwner is the owner of the chain head's repository, or "" without a
// chain: ConnectRepository admits a built-in evaluation repository only of
// that owner once a chain exists (design v1 §2.3).
func homeOwner(ctx context.Context, tx *sql.Tx) (string, error) {
	chain, err := readHomeChain(ctx, tx)
	if err != nil {
		return "", err
	}
	if len(chain) == 0 {
		return "", nil
	}
	return strings.SplitN(chain[len(chain)-1].Repository, "/", 2)[0], nil
}
