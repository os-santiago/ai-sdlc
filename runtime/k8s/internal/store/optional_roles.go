package store

import (
	"context"
	"database/sql"
	"errors"
)

// optionalRole is a managed login role that exists only while the
// installation's credential document names it: the read-only flow console
// observer and the delivery controller. Neither is a workflow component: it
// holds no outbox, inbox or nonce privilege, only its own grants.
type optionalRole struct {
	component, role string
	// failure is the error returned when a privilege statement fails.
	failure string
}

// reconcileOptionalRole runs inside role provisioning. With a credential it
// creates or adopts only the managed role and grants exactly grants (after
// USAGE on the schema). Without one it leaves an absent role absent and
// disables a managed one (NOLOGIN, every privilege revoked), so removing the
// entry from the credential document withdraws its database access.
func reconcileOptionalRole(ctx context.Context, tx *sql.Tx, r optionalRole, quotedSchema string, columnRevocations []string, password string, enabled bool, grants []string) error {
	var exists, managed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)`, r.role).Scan(&exists); err != nil {
		return errors.New("role lookup failed")
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_component_roles WHERE component=$1 AND role_name=$2)`, r.component, r.role).Scan(&managed); err != nil {
		return errors.New("role ownership lookup failed")
	}
	if exists && !managed {
		return errors.New("refusing to adopt an unmanaged database role")
	}
	if !exists && !enabled {
		return nil
	}
	if !exists {
		if _, err := tx.ExecContext(ctx, `CREATE ROLE `+r.role); err != nil {
			return errors.New("role creation failed")
		}
	}
	var member bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.member WHERE r.rolname=$1)`, r.role).Scan(&member); err != nil {
		return errors.New("role membership lookup failed")
	}
	if member {
		return errors.New("component role has unexpected inherited or settable roles")
	}
	login := `NOLOGIN`
	if enabled {
		login = `LOGIN PASSWORD '` + password + `'`
	}
	if _, err := tx.ExecContext(ctx, `ALTER ROLE `+r.role+` `+login+` NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS NOREPLICATION`); err != nil {
		return errors.New("role credential reconciliation failed")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO managed_component_roles(component,role_name) VALUES($1,$2) ON CONFLICT DO NOTHING`, r.component, r.role); err != nil {
		return errors.New("role ownership registration failed")
	}
	var database string
	if err := tx.QueryRowContext(ctx, `SELECT quote_ident(current_database())`).Scan(&database); err != nil {
		return errors.New("database name unavailable")
	}
	statements := []string{
		`REVOKE TEMPORARY ON DATABASE ` + database + ` FROM ` + r.role,
		`REVOKE ALL ON SCHEMA ` + quotedSchema + ` FROM ` + r.role,
		`REVOKE ALL ON ALL TABLES IN SCHEMA ` + quotedSchema + ` FROM ` + r.role,
		`REVOKE ALL ON FUNCTION public.lock_repair_parent_budget(uuid) FROM ` + r.role,
		`REVOKE ALL ON FUNCTION public.intake_plan_admission_exhausted(text) FROM ` + r.role,
		`REVOKE ALL ON FUNCTION public.flow_console_held_decision(text,integer) FROM ` + r.role,
	}
	for _, revoke := range columnRevocations {
		statements = append(statements, revoke+r.role)
	}
	if enabled {
		statements = append(statements, `GRANT USAGE ON SCHEMA `+quotedSchema+` TO `+r.role)
		statements = append(statements, grants...)
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return errors.New(r.failure)
		}
	}
	return nil
}
