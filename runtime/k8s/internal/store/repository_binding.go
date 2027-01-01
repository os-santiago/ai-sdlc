package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Repository binding inspection (issue #1644, epic #1639): what a restore
// verifies once an installation serves its home repository again, and what
// `repository status` reports. It reads only, as the maintenance identity
// (repository_connections admits no component role).

// ErrRepositoryBinding never carries driver errors or row contents.
var ErrRepositoryBinding = errors.New("repository binding inspection refused")

// MaxRepositoryConnectionHistory bounds the connection records one
// inspection returns, newest first.
const MaxRepositoryConnectionHistory = 20

// RepositoryConnectionRecord is one recorded connection change.
type RepositoryConnectionRecord struct {
	Repository        string    `json:"repository"`
	State             string    `json:"state"`
	AuthorityRevision string    `json:"authorityRevision"`
	ProjectSHA256     string    `json:"projectSHA256"`
	IntakeDigest      string    `json:"intakeDigest"`
	Actor             string    `json:"actor"`
	Reason            string    `json:"reason"`
	At                time.Time `json:"at"`
}

// RepositoryIntakeCursor is the repository's intake cursor for one intake
// configuration digest: the intake resumes from it when the same
// configuration is installed again (the cursor is keyed by both).
type RepositoryIntakeCursor struct {
	Present bool `json:"present"`
	// HasWatermark: the cursor holds the time of its last completed scan.
	HasWatermark bool `json:"hasWatermark"`
}

// RepositoryBindingInspection is one repository's stranded publications by
// reason (rows still stranded, not superseded or finished), its intake
// cursor for one configuration digest, and the installation's newest
// connection records (every repository, newest first).
//
// Bound is installation-wide (issue #1757): false only when the newest
// connection record in state connected or unbound is an unbound record
// (UnbindRepository), so the installation serves no repository until the
// next connection. An installation with no such record serves the
// repository its policy names, as before connection records existed, and
// reads bound.
type RepositoryBindingInspection struct {
	Repository  string                       `json:"repository"`
	Bound       bool                         `json:"bound"`
	Stranded    map[string]int               `json:"stranded"`
	Cursor      RepositoryIntakeCursor       `json:"cursor"`
	Connections []RepositoryConnectionRecord `json:"connections"`
}

// InspectRepositoryBinding reads one repository's binding observations in a
// read-only maintenance transaction (withReadOnlyMaintenanceTx). It takes the maintenance lock
// shared, as the quiescence inspection does, so it never reads mid-disconnect.
func (db *DB) InspectRepositoryBinding(ctx context.Context, repository, intakeDigest string) (RepositoryBindingInspection, error) {
	if db == nil || db.Pool == nil || !laneRepository.MatchString(repository) || !modelDigest.MatchString(intakeDigest) {
		return RepositoryBindingInspection{}, ErrRepositoryBinding
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out := RepositoryBindingInspection{Repository: repository, Stranded: map[string]int{}, Connections: []RepositoryConnectionRecord{}}
	err := db.withReadOnlyMaintenanceTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT reason,count(*) FROM public.merge_strandings WHERE repository=$1 AND state='stranded' GROUP BY reason`, repository)
		if err != nil {
			return ErrRepositoryBinding
		}
		for rows.Next() {
			var reason string
			var n int
			if err := rows.Scan(&reason, &n); err != nil {
				rows.Close()
				return ErrRepositoryBinding
			}
			out.Stranded[reason] = n
		}
		if rows.Close() != nil || rows.Err() != nil {
			return ErrRepositoryBinding
		}
		var watermark sql.NullTime
		switch err := tx.QueryRowContext(ctx, `SELECT watermark FROM public.intake_cursors WHERE repository=$1 AND config_digest=$2`, repository, intakeDigest).Scan(&watermark); {
		case err == sql.ErrNoRows:
		case err != nil:
			return ErrRepositoryBinding
		default:
			out.Cursor = RepositoryIntakeCursor{Present: true, HasWatermark: watermark.Valid}
		}
		newest, err := newestServedRecord(ctx, tx)
		if err != nil {
			return ErrRepositoryBinding
		}
		out.Bound = !newest.found || newest.state != RepositoryUnbound
		history, err := tx.QueryContext(ctx, `SELECT repository,state,authority_revision,project_sha256,intake_digest,actor,reason,at
 FROM public.repository_connections ORDER BY at DESC,id DESC LIMIT $1`, MaxRepositoryConnectionHistory)
		if err != nil {
			return ErrRepositoryBinding
		}
		defer history.Close()
		for history.Next() {
			var record RepositoryConnectionRecord
			if err := history.Scan(&record.Repository, &record.State, &record.AuthorityRevision, &record.ProjectSHA256, &record.IntakeDigest,
				&record.Actor, &record.Reason, &record.At); err != nil {
				return ErrRepositoryBinding
			}
			record.At = record.At.UTC()
			out.Connections = append(out.Connections, record)
		}
		if history.Err() != nil {
			return ErrRepositoryBinding
		}
		return nil
	})
	if errors.Is(err, ErrRepositoryMaintenanceIdentity) {
		return RepositoryBindingInspection{}, ErrRepositoryMaintenanceIdentity
	}
	if err != nil {
		return RepositoryBindingInspection{}, ErrRepositoryBinding
	}
	return out, nil
}

// withReadOnlyMaintenanceTx runs fn in a read-only transaction with row
// security off (belt and braces: a role row security would filter is
// already refused by the identity check), as the maintenance identity on a
// primary
// (ErrRepositoryMaintenanceIdentity otherwise), holding the maintenance
// advisory lock shared (refused, never blocking, while a migration, fence
// or disconnect holds it exclusively).
func (db *DB) withReadOnlyMaintenanceTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, statement := range []string{`SET TRANSACTION READ ONLY`, `SET LOCAL statement_timeout='5000ms'`, `SET LOCAL lock_timeout='2000ms'`, `SET LOCAL row_security=off`} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return ErrRepositoryBinding
			}
		}
		var identity bool
		if err := tx.QueryRowContext(ctx, `SELECT NOT pg_is_in_recovery()
 AND EXISTS(SELECT 1 FROM pg_roles WHERE rolname=current_user AND (rolsuper OR rolbypassrls))`).Scan(&identity); err != nil {
			return ErrRepositoryBinding
		}
		if !identity {
			return ErrRepositoryMaintenanceIdentity
		}
		var locked bool
		if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock_shared(73421019)`).Scan(&locked); err != nil || !locked {
			return ErrRepositoryBinding
		}
		return fn(tx)
	})
}
