package intake

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// BackoffReset is the answer of an operator's backoff reset (issue #1108):
// the installed repository's cursor, whether this call reset it, and the
// backoff it replaced. A cursor that was already due with no failure is not
// reset again, so the reset is idempotent.
type BackoffReset struct {
	Repository     string
	ConfigDigest   string
	Recorded       bool
	FailuresBefore int
	NextPollBefore time.Time
	ResetAt        time.Time
}

var (
	// ErrNoCursor: the intake has not reserved a cursor for the installed
	// configuration yet, so there is no backoff to reset.
	ErrNoCursor = errors.New("intake cursor not found")
	// ErrScanInProgress: a scan holds the cursor's lease; its own completion
	// writes the next poll, so a reset now would be overwritten.
	ErrScanInProgress = errors.New("intake scan in progress")
	// ErrResetRefused: actor or note invalid, or the journal is unavailable.
	ErrResetRefused = errors.New("intake backoff reset refused")
)

// The same bounds as migration 0068 checks, so a refused value never reaches
// the database.
var (
	resetActor = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$`)
	resetNote  = regexp.MustCompile(`^[^\x00-\x1f\x7f-\x{9f}]{1,500}$`)
)

// ResetBackoff makes the installed repository's cursor due now and clears its
// failure count, and records who reset it, why, and the backoff it replaced,
// in one transaction under the intake's own database identity. It touches no
// watermark, revision or forge state: the next scan is an ordinary scan.
func (p Poller) ResetBackoff(ctx context.Context, actor, note string) (BackoffReset, error) {
	if !resetActor.MatchString(actor) || len(note) > 500 || !utf8.ValidString(note) || !resetNote.MatchString(note) {
		return BackoffReset{}, ErrResetRefused
	}
	if p.DB == nil || p.Authority == nil {
		return BackoffReset{}, ErrResetRefused
	}
	policy, identity, err := p.Authority()
	if err != nil || identity.Role != "intake" || p.Config.Validate(policy.Repository) != nil {
		return BackoffReset{}, ErrResetRefused
	}
	out := BackoffReset{Repository: p.Config.Repository, ConfigDigest: p.Config.Digest()}
	err = p.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := store.AssertComponent(ctx, tx, "intake"); err != nil {
			return err
		}
		var leased, due bool
		err := tx.QueryRowContext(ctx, `SELECT failures,next_poll,COALESCE(lease_until>now(),false),next_poll<=now() FROM intake_cursors WHERE repository=$1 AND config_digest=$2 FOR UPDATE`,
			out.Repository, out.ConfigDigest).Scan(&out.FailuresBefore, &out.NextPollBefore, &leased, &due)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoCursor
		}
		if err != nil {
			return err
		}
		if leased {
			return ErrScanInProgress
		}
		if out.FailuresBefore == 0 && due {
			// Nothing to reset: the next scan is already due.
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE intake_cursors SET failures=0,next_poll=now() WHERE repository=$1 AND config_digest=$2`, out.Repository, out.ConfigDigest); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `INSERT INTO intake_backoff_resets(id,repository,config_digest,actor,note,failures_before,next_poll_before) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING reset_at`,
			store.NewID(), out.Repository, out.ConfigDigest, actor, note, out.FailuresBefore, out.NextPollBefore).Scan(&out.ResetAt); err != nil {
			return err
		}
		out.Recorded = true
		return nil
	})
	if errors.Is(err, ErrNoCursor) || errors.Is(err, ErrScanInProgress) {
		return BackoffReset{}, err
	}
	if err != nil {
		return BackoffReset{}, ErrResetRefused
	}
	out.NextPollBefore = out.NextPollBefore.UTC()
	out.ResetAt = out.ResetAt.UTC()
	return out, nil
}
