package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"unicode/utf8"
)

// Failure drills (0066, docs/operations/delivery-controller.md#failure-drill).
// An operator arms a one-shot drill for a module (ArmDeliveryDrill): one
// immutable delivery_drills row. The next run of the module whose real
// production smoke checks pass consumes it (InjectDeliveryDrill): one
// immutable delivery_drill_uses row and a failed drill effect, after which
// the controller takes the real rollback and ends the run with the cause
// DrillSmokeFailed. A real smoke failure ends the run first, so the drill
// never masks it and stays armed.

const (
	// EffectDrill is the injected failure of a failure drill: recorded
	// failed (DrillSmokeFailed) after the run's real smoke checks passed.
	EffectDrill = "drill"
	// DrillSmokeFailed is the drill effect's diagnostic and the cause of the
	// rollback that answers it.
	DrillSmokeFailed = "drill-smoke-failed"
	// DrillKindSmoke is the only drill kind: a production smoke failure.
	DrillKindSmoke = "smoke"
)

// MinDrillExpiry and MaxDrillExpiry bound how long an armed drill waits for
// a run before it expires unused.
const (
	MinDrillExpiry = time.Minute
	MaxDrillExpiry = 7 * 24 * time.Hour
)

// ErrDeliveryDrillRefused refuses a drill whose module, kind, actor, note or
// expiry is invalid.
var ErrDeliveryDrillRefused = errors.New("delivery drill refused")

// Drill states, as list-drills reports them.
const (
	DrillArmed    = "armed"
	DrillConsumed = "consumed"
	DrillExpired  = "expired"
)

// DeliveryDrill is one armed, consumed or expired drill.
type DeliveryDrill struct {
	ID, Repository, Module, Kind, Actor, Note string
	ArmedAt, ExpiresAt                        time.Time
	// State is DrillArmed, DrillConsumed or DrillExpired at the read time
	// (the database clock).
	State string
	// Recorded is false when ArmDeliveryDrill found the module already armed:
	// the existing drill is returned and nothing was written.
	Recorded bool
	// UsedAt and the run fields describe the consuming run, once consumed.
	UsedAt                               *time.Time
	RunID, RunState, RunReason, RunCause string
}

const deliveryDrillColumns = `d.id::text,d.repository,d.module,d.kind,d.actor,d.note,d.armed_at,d.expires_at,
 CASE WHEN u.drill_id IS NOT NULL THEN 'consumed' WHEN d.expires_at>clock_timestamp() THEN 'armed' ELSE 'expired' END,
 u.used_at,COALESCE(r.id,''),COALESCE(r.state,''),COALESCE(r.reason,''),COALESCE(r.cause,'')
 FROM delivery_drills d LEFT JOIN delivery_drill_uses u ON u.drill_id=d.id LEFT JOIN delivery_runs r ON r.id=u.run_id`

func scanDeliveryDrill(row interface{ Scan(...any) error }) (DeliveryDrill, error) {
	var d DeliveryDrill
	var used sql.NullTime
	if err := row.Scan(&d.ID, &d.Repository, &d.Module, &d.Kind, &d.Actor, &d.Note, &d.ArmedAt, &d.ExpiresAt, &d.State, &used,
		&d.RunID, &d.RunState, &d.RunReason, &d.RunCause); err != nil {
		return DeliveryDrill{}, err
	}
	d.ArmedAt, d.ExpiresAt, d.UsedAt = d.ArmedAt.UTC(), d.ExpiresAt.UTC(), timePtr(used)
	return d, nil
}

// ArmDeliveryDrill arms a one-shot drill of kind (DrillKindSmoke) for module
// of repository (the installed scope): who armed it and why, at the database
// time, expiring after expiry. A module has at most one armed drill: while
// one is armed (unused and unexpired), arming again records nothing and
// returns it (Recorded false).
func (db *DB) ArmDeliveryDrill(ctx context.Context, repository, module, kind, actor, note string, expiry time.Duration) (DeliveryDrill, error) {
	if !deliveryRepo.MatchString(repository) || !deliveryModule.MatchString(module) || kind != DrillKindSmoke || !deliveryActor.MatchString(actor) ||
		len(note) > 500 || !utf8.ValidString(note) || !deliveryNote.MatchString(note) || expiry < MinDrillExpiry || expiry > MaxDrillExpiry {
		return DeliveryDrill{}, ErrDeliveryDrillRefused
	}
	var out DeliveryDrill
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Serialize arming per module, so two operators never arm two drills.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ai-sdlc.delivery-drill/'||$1||'/'||$2,0))`, repository, module); err != nil {
			return err
		}
		existing, err := scanDeliveryDrill(tx.QueryRowContext(ctx, `SELECT `+deliveryDrillColumns+`
 WHERE d.repository=$1 AND d.module=$2 AND u.drill_id IS NULL AND d.expires_at>clock_timestamp() ORDER BY d.armed_at,d.id LIMIT 1`, repository, module))
		if err == nil {
			out = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		id := NewID()
		// armed_at defaults to statement_timestamp(): the expiry is computed
		// from the same instant, so the maximum is admitted exactly.
		if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_drills(id,repository,module,kind,actor,note,expires_at) VALUES($1::uuid,$2,$3,$4,$5,$6,statement_timestamp()+make_interval(secs=>$7))`,
			id, repository, module, kind, actor, note, expiry.Seconds()); err != nil {
			return err
		}
		out, err = scanDeliveryDrill(tx.QueryRowContext(ctx, `SELECT `+deliveryDrillColumns+` WHERE d.id=$1::uuid`, id))
		out.Recorded = true
		return err
	})
	if err != nil {
		return DeliveryDrill{}, ErrDelivery
	}
	return out, nil
}

// maxDeliveryDrills bounds one read of drills.
const maxDeliveryDrills = 100

// DeliveryDrills lists the drills of repository, newest first, at most
// maxDeliveryDrills, with the consuming run of each consumed one. Read-only.
func (db *DB) DeliveryDrills(ctx context.Context, repository string) ([]DeliveryDrill, error) {
	if !deliveryRepo.MatchString(repository) {
		return nil, ErrDelivery
	}
	var out []DeliveryDrill
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+deliveryDrillColumns+` WHERE d.repository=$1 ORDER BY d.armed_at DESC,d.id LIMIT $2`, repository, maxDeliveryDrills)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			d, err := scanDeliveryDrill(rows)
			if err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, ErrDelivery
	}
	return out, nil
}

// InjectDeliveryDrill consumes the oldest armed drill of the live run's
// module, if any, once its real smoke checks passed: in one transaction under
// the live claim it records the drill's use by the run and the run's drill
// effect, failed with DrillSmokeFailed. It returns the drill id and true, or
// false with nothing written when no drill is armed. The run must be at
// production-verify with a succeeded smoke effect and no soak, rollback or
// drill effect (the journal refuses anything else).
func (db *DB) InjectDeliveryDrill(ctx context.Context, run *DeliveryRun) (string, bool, error) {
	if run == nil || run.Stage != StageProductionVerify {
		return "", false, ErrDelivery
	}
	drill := ""
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := live(ctx, tx, run); err != nil {
			return err
		}
		var ready bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_effects WHERE run_id=$1 AND kind='smoke' AND outcome='succeeded')
 AND NOT EXISTS(SELECT 1 FROM delivery_effects WHERE run_id=$1 AND kind IN ('soak','rollback','drill'))`, run.ID).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			return ErrDelivery
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO delivery_drill_uses(drill_id,run_id)
 SELECT d.id,r.id FROM delivery_drills d JOIN delivery_runs r ON r.repository=d.repository AND r.module=d.module
 WHERE r.id=$1 AND d.expires_at>clock_timestamp() AND NOT EXISTS(SELECT 1 FROM delivery_drill_uses u WHERE u.drill_id=d.id)
 ORDER BY d.armed_at,d.id LIMIT 1 ON CONFLICT DO NOTHING RETURNING drill_id::text`, run.ID).Scan(&drill)
		if errors.Is(err, sql.ErrNoRows) {
			drill = ""
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_effects(run_id,kind,token) VALUES($1,'drill',$2)`, run.ID, NewID()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE delivery_effects SET outcome='failed',diagnostic=$2,completed_at=clock_timestamp() WHERE run_id=$1 AND kind='drill' AND completed_at IS NULL`,
			run.ID, DrillSmokeFailed)
		return err
	})
	if errors.Is(err, ErrDeliveryClaimLost) {
		return "", false, err
	}
	if err != nil {
		return "", false, ErrDelivery
	}
	return drill, drill != "", nil
}
