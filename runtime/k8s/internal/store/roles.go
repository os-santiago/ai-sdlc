package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
)

var componentTables = map[string][]string{
	"intake": {"intake_cursors", "intake_revisions", "intake_heads", "intake_observations"}, "admission-controller": {"admissions", "admission_heads"},
	"orchestrator": {"plans", "work_items", "planning_heads"}, "worker": {"attempts"},
	"verifier": {}, "release-manager": {"release_gates"},
	"relay": {}, "deployer": {}, "build-controller": {},
}
var rolePasswordPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)

func ComponentRole(component string) (string, error) {
	if _, ok := componentTables[component]; !ok {
		return "", errors.New("unknown database component")
	}
	return "aisdlc_" + strings.ReplaceAll(component, "-", "_"), nil
}

// AssertComponent prevents a broad bootstrap/migration credential from being
// accidentally used for an operational transaction, even in local mode.
func AssertComponent(ctx context.Context, q Querier, component string) error {
	want, err := ComponentRole(component)
	if err != nil {
		return err
	}
	return assertRole(ctx, q, want)
}

func assertRole(ctx context.Context, q Querier, want string) error {
	var actual, session string
	var elevated bool
	if err := q.QueryRowContext(ctx, `SELECT current_user, session_user,
 EXISTS(SELECT 1 FROM pg_roles WHERE rolname=current_user AND (rolsuper OR rolcreatedb OR rolcreaterole OR rolbypassrls OR rolreplication))
 OR EXISTS(SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.member WHERE r.rolname=current_user)`).Scan(&actual, &session, &elevated); err != nil {
		return ErrObservationUnavailable
	}
	if actual != want || session != want || elevated {
		return errors.New("database component identity mismatch")
	}
	return nil
}

// ProvisionRoles is a dedicated migrator operation for an installation-owned
// database, never a service startup operation. Passwords come from external
// Secrets and are deliberately excluded from returned errors. It is additive
// for schema ownership but reconciles each managed role's table privileges.
// The caller must not use a shared application database.
func (db *DB) ProvisionRoles(ctx context.Context, passwords map[string]string) error {
	return db.ProvisionRolesForMode(ctx, passwords, "maintenance")
}

// ProvisionRolesForMode atomically reconciles optional execution privileges.
// Returning to maintenance/shadow revokes the entire optional surface.
func (db *DB) ProvisionRolesForMode(ctx context.Context, passwords map[string]string, mode string) error {
	return db.ProvisionRolesForOptions(ctx, passwords, mode, false)
}

// Review privileges require an explicit installation option and verification mode.
func (db *DB) ProvisionRolesForOptions(ctx context.Context, passwords map[string]string, mode string, review bool) error {
	return db.ProvisionRolesForCapabilities(ctx, passwords, mode, review, false)
}

func (db *DB) ProvisionRolesForCapabilities(ctx context.Context, passwords map[string]string, mode string, review, publication bool) error {
	return db.ProvisionRolesForMerge(ctx, passwords, mode, review, publication, false)
}
func (db *DB) ProvisionRolesForMerge(ctx context.Context, passwords map[string]string, mode string, review, publication, merge bool) error {
	return db.ProvisionRolesForBuild(ctx, passwords, mode, review, publication, merge, false)
}

// Build grants remain absent unless the reviewed installation explicitly opts in.
func (db *DB) ProvisionRolesForBuild(ctx context.Context, passwords map[string]string, mode string, review, publication, merge, build bool) error {
	return db.ProvisionRolesForProvenance(ctx, passwords, mode, review, publication, merge, build, false)
}

// Provenance privileges require their own reviewed installation opt-in.
func (db *DB) ProvisionRolesForProvenance(ctx context.Context, passwords map[string]string, mode string, review, publication, merge, build, provenance bool) error {
	return db.ProvisionRolesForPromotion(ctx, passwords, mode, review, publication, merge, build, provenance, false)
}

// Promotion remains inactive unless separately selected by reviewed installation.
func (db *DB) ProvisionRolesForPromotion(ctx context.Context, passwords map[string]string, mode string, review, publication, merge, build, provenance, promotion bool) error {
	return db.ProvisionRolesForDeployment(ctx, passwords, mode, review, publication, merge, build, provenance, promotion, false)
}

// Deployment grants require their own explicit reviewed installation option.
func (db *DB) ProvisionRolesForDeployment(ctx context.Context, passwords map[string]string, mode string, review, publication, merge, build, provenance, promotion, deployment bool) error {
	return db.ProvisionRolesForExternalReview(ctx, passwords, mode, review, publication, merge, build, provenance, promotion, deployment, false)
}

// ProvisionRolesForExternalReview also grants the external review repair
// privileges (round hand-off and push, child derivation, the child's round
// read and allowance) only when the installation enables the feature, which
// requires verification, independent review, publication and merge.
func (db *DB) ProvisionRolesForExternalReview(ctx context.Context, passwords map[string]string, mode string, review, publication, merge, build, provenance, promotion, deployment, externalReview bool) error {
	return db.ProvisionRolesForAdmissionFeedback(ctx, passwords, mode, review, publication, merge, build, provenance, promotion, deployment, externalReview, false)
}

// ProvisionRolesForAdmissionFeedback also grants the admission feedback
// journal (docs/operations/admission-feedback.md) only when the installation
// enables the feature, which requires publication: the admission controller
// may then record a pending comment and the release manager may send it.
func (db *DB) ProvisionRolesForAdmissionFeedback(ctx context.Context, passwords map[string]string, mode string, review, publication, merge, build, provenance, promotion, deployment, externalReview, admissionFeedback bool) error {
	return db.ProvisionRolesForVerificationRepair(ctx, passwords, mode, review, publication, merge, build, provenance, promotion, deployment, externalReview, admissionFeedback, false)
}

// ProvisionRolesForVerificationRepair also grants the verification repair
// ledger (docs/operations/verification-repair.md) only when the installation
// enables the feature, which requires verification and independent review
// (and review repair's profile, checked by the installer and the chart).
func (db *DB) ProvisionRolesForVerificationRepair(ctx context.Context, passwords map[string]string, mode string, review, publication, merge, build, provenance, promotion, deployment, externalReview, admissionFeedback, verificationRepair bool) error {
	// The delivery controller's credential is optional, like the console's:
	// present, its role is provisioned with the delivery journal grants. It
	// acts on merged records only, so it requires the merge capability.
	if _, delivery := passwords[DeliveryControllerComponent]; delivery && !merge {
		return errors.New("delivery requires verified merge capability")
	}
	if verificationRepair && (mode != "verification" || !review) {
		return errors.New("verification repair requires verification and independent review")
	}
	if admissionFeedback && !publication {
		return errors.New("admission feedback requires verified publication")
	}
	if externalReview && (mode != "verification" || !review || !publication || !merge) {
		return errors.New("external review repair requires verification, independent review, publication and merge")
	}
	if deployment && !promotion {
		return errors.New("deployment requires verified promotion capability")
	}
	if promotion && !provenance {
		return errors.New("promotion requires verified provenance capability")
	}
	if provenance && !build {
		return errors.New("provenance requires verified build capability")
	}
	if build && !merge {
		return errors.New("build requires verified merge capability")
	}
	if merge && !publication {
		return errors.New("merge requires verified publication")
	}
	if publication && (mode != "verification" || !review) {
		return errors.New("publication requires verification and independent review")
	}
	if review && mode != "verification" {
		return errors.New("independent review requires verification mode")
	}
	if mode != "" && mode != "maintenance" && mode != "shadow" && mode != "candidate" && mode != "verification" {
		return errors.New("unknown role provisioning mode")
	}

	if err := ValidateRoleCredentials(passwords); err != nil {
		return err
	}
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(73421020)`); err != nil {
			return errors.New("role provisioning lock failed")
		}
		var schema string
		if err := tx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
			return errors.New("database schema unavailable")
		}
		// Quote identifiers; credentials use a restricted alphabet above.
		quotedSchema := `"` + strings.ReplaceAll(schema, `"`, `""`) + `"`
		rows, err := tx.QueryContext(ctx, `SELECT table_name,string_agg(quote_ident(column_name),',' ORDER BY ordinal_position) FROM information_schema.columns WHERE table_schema=$1 GROUP BY table_name`, schema)
		if err != nil {
			return errors.New("column privilege inventory failed")
		}
		columnRevocations := []string{}
		for rows.Next() {
			var table, columns string
			if err := rows.Scan(&table, &columns); err != nil {
				rows.Close()
				return errors.New("column privilege inventory failed")
			}
			quotedTable := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
			columnRevocations = append(columnRevocations, `REVOKE ALL (`+columns+`) ON `+quotedSchema+`.`+quotedTable+` FROM `)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return errors.New("column privilege inventory failed")
		}
		rows.Close()
		for _, revoke := range columnRevocations {
			if _, err := tx.ExecContext(ctx, revoke+"PUBLIC"); err != nil {
				return errors.New("public column privilege reconciliation failed")
			}
		}
		for component, tables := range componentTables {
			role, _ := ComponentRole(component)
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)`, role).Scan(&exists); err != nil {
				return errors.New("role lookup failed")
			}
			var managed bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_component_roles WHERE component=$1 AND role_name=$2)`, component, role).Scan(&managed); err != nil {
				return errors.New("role ownership lookup failed")
			}
			if exists && !managed {
				return errors.New("refusing to adopt an unmanaged database role")
			}
			if !exists {
				if _, err := tx.ExecContext(ctx, `CREATE ROLE `+role); err != nil {
					return errors.New("role creation failed")
				}
			}
			var member bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.member WHERE r.rolname=$1)`, role).Scan(&member); err != nil {
				return errors.New("role membership lookup failed")
			}
			if member {
				return errors.New("component role has unexpected inherited or settable roles")
			}
			if _, err := tx.ExecContext(ctx, `ALTER ROLE `+role+` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS NOREPLICATION PASSWORD '`+passwords[component]+`'`); err != nil {
				return errors.New("role credential reconciliation failed")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO managed_component_roles(component,role_name) VALUES($1,$2) ON CONFLICT DO NOTHING`, component, role); err != nil {
				return errors.New("role ownership registration failed")
			}
			statements := []string{
				`REVOKE ALL ON SCHEMA ` + quotedSchema + ` FROM ` + role,
				`GRANT USAGE ON SCHEMA ` + quotedSchema + ` TO ` + role,
				`REVOKE ALL ON ALL TABLES IN SCHEMA ` + quotedSchema + ` FROM ` + role,
				`REVOKE ALL ON FUNCTION public.lock_repair_parent_budget(uuid) FROM ` + role,
				`REVOKE ALL ON FUNCTION public.intake_plan_admission_exhausted(text) FROM ` + role,
				`REVOKE ALL ON FUNCTION public.flow_console_held_decision(text,integer) FROM ` + role,
				`GRANT SELECT ON schema_migrations TO ` + role,
			}
			if component == "relay" {
				statements = append(statements, `GRANT SELECT ON authorized_outbox TO `+role,
					`GRANT UPDATE (published_at, attempts, next_attempt_at, exhausted, last_error, lease_token, lease_until) ON authorized_outbox TO `+role)
			} else {
				statements = append(statements, `GRANT SELECT ON authorized_outbox TO `+role,
					`GRANT INSERT (producer,event_id,target,operation,receipt,payload) ON authorized_outbox TO `+role,
					`GRANT SELECT, INSERT, UPDATE ON authorized_inbox TO `+role,
					`GRANT SELECT, INSERT, DELETE ON authorized_nonces TO `+role)
			}
			for _, table := range tables {
				statements = append(statements, `GRANT SELECT, INSERT, UPDATE ON `+table+` TO `+role)
			}
			if component == "intake" {
				statements = append(statements, intakePrivileges...)
			}
			if component == "worker" && (mode == "candidate" || mode == "verification") {
				statements = append(statements, executionPrivileges...)
				statements = append(statements, readinessWorkerPrivileges...)
				statements = append(statements, dispositionWorkerPrivileges...)
			}
			if mode == "verification" {
				if component == "orchestrator" && review {
					statements = append(statements, repairOrchestratorPrivileges...)
				}
				if component == "orchestrator" && externalReview {
					statements = append(statements, externalRepairOrchestratorPrivileges...)
				}
				if component == "worker" && externalReview {
					statements = append(statements, externalRepairWorkerPrivileges...)
				}
				if component == "worker" {
					statements = append(statements, `GRANT SELECT,INSERT ON verification_handoffs TO `+role)
				}
				if verificationRepair {
					switch component {
					case "orchestrator":
						statements = append(statements, verificationRepairOrchestratorPrivileges...)
					case "verifier":
						statements = append(statements, verificationRepairVerifierPrivileges...)
					case "worker":
						statements = append(statements, verificationRepairWorkerPrivileges...)
					}
				}
				if component == "verifier" {
					statements = append(statements, verificationPrivileges...)
					if review {
						statements = append(statements, reviewPrivileges...)
						statements = append(statements, repairVerifierPrivileges...)
					}
				}
			}
			if publication {
				if component == "verifier" {
					statements = append(statements, `GRANT SELECT ON publication_handoffs TO aisdlc_verifier`, `GRANT INSERT(review_id,command_id,payload_digest) ON publication_handoffs TO aisdlc_verifier`)
				}
				if component == "release-manager" {
					statements = append(statements, publicationPrivileges...)
				}
			}
			if merge && component == "release-manager" {
				statements = append(statements, mergePrivileges...)
			}
			if externalReview && component == "release-manager" {
				statements = append(statements, externalRepairReleaseManagerPrivileges...)
			}
			if admissionFeedback && component == "admission-controller" {
				statements = append(statements, admissionFeedbackRecorderPrivileges...)
			}
			if admissionFeedback && component == "release-manager" {
				statements = append(statements, admissionFeedbackSenderPrivileges...)
				statements = append(statements, stopFeedbackSenderPrivileges...)
				statements = append(statements, readinessFeedbackSenderPrivileges...)
			}
			if build && component == "release-manager" {
				statements = append(statements, `GRANT SELECT ON build_handoffs TO aisdlc_release_manager`, `GRANT INSERT(merge_id,command_id,payload_digest) ON build_handoffs TO aisdlc_release_manager`)
			}
			if build && component == "verifier" {
				statements = append(statements, buildVerifierPrivileges...)
			}
			if build && component == "build-controller" {
				statements = append(statements, buildPrivileges...)
			}
			if provenance && component == "build-controller" {
				statements = append(statements, `GRANT SELECT ON provenance_handoffs TO aisdlc_build_controller`, `GRANT INSERT(build_id,command_id,payload_digest) ON provenance_handoffs TO aisdlc_build_controller`)
			}
			if provenance && component == "verifier" {
				statements = append(statements, provenancePrivileges...)
			}
			if promotion && component == "verifier" {
				statements = append(statements, `GRANT SELECT ON promotion_handoffs TO aisdlc_verifier`, `GRANT INSERT(provenance_id,command_id,payload_digest) ON promotion_handoffs TO aisdlc_verifier`)
			}
			if promotion && component == "release-manager" {
				statements = append(statements, promotionPrivileges...)
			}
			if deployment && component == "orchestrator" {
				statements = append(statements, productionPrivileges...)
			}
			if deployment && component == "release-manager" {
				statements = append(statements, `GRANT SELECT ON deployment_browser_intents,deployment_browser_sends,deployment_browser_pods,deployment_browser_evidence,deployment_browser_cleanups TO aisdlc_release_manager`)
				statements = append(statements, `GRANT SELECT ON production_handoffs TO aisdlc_release_manager`, `GRANT INSERT(terminal_id,command_id,payload_digest) ON production_handoffs TO aisdlc_release_manager`)
				statements = append(statements, terminalPrivileges...)
				statements = append(statements, `GRANT SELECT ON deployment_requests,deployment_intents,deployment_sends,deployment_receipts,deployment_health TO aisdlc_release_manager`)
				statements = append(statements, `GRANT SELECT ON deployment_handoffs TO aisdlc_release_manager`, `GRANT INSERT(promotion_id,command_id,payload_digest) ON deployment_handoffs TO aisdlc_release_manager`)
			}
			if deployment && component == "deployer" {
				statements = append(statements, deploymentPrivileges...)
				statements = append(statements, `GRANT SELECT ON completion_handoffs TO aisdlc_deployer`, `GRANT INSERT(deployment_id,command_id,payload_digest) ON completion_handoffs TO aisdlc_deployer`)
			}
			// REVOKE table privileges alone does not remove column grants.
			for _, revoke := range columnRevocations {
				if _, err := tx.ExecContext(ctx, revoke+role); err != nil {
					return errors.New("component column privilege reconciliation failed")
				}
			}
			for _, statement := range statements {
				if _, err := tx.ExecContext(ctx, statement); err != nil {
					return errors.New("component privilege reconciliation failed")
				}
			}
		}
		// The optional read-only flow console observer (never a component).
		consolePassword, console := passwords[FlowConsoleComponent]
		if err := reconcileFlowConsoleRole(ctx, tx, quotedSchema, columnRevocations, consolePassword, console); err != nil {
			return err
		}
		// The optional delivery controller (docs/operations/delivery-controller.md).
		deliveryPassword, delivery := passwords[DeliveryControllerComponent]
		if err := reconcileDeliveryControllerRole(ctx, tx, quotedSchema, columnRevocations, deliveryPassword, delivery); err != nil {
			return err
		}
		// PostgreSQL installations may grant PUBLIC schema creation by default.
		if _, err := tx.ExecContext(ctx, `REVOKE CREATE ON SCHEMA `+quotedSchema+` FROM PUBLIC`); err != nil {
			return errors.New("public schema privilege reconciliation failed")
		}
		if _, err := tx.ExecContext(ctx, `REVOKE ALL ON ALL TABLES IN SCHEMA `+quotedSchema+` FROM PUBLIC`); err != nil {
			return errors.New("public table privilege reconciliation failed")
		}
		return nil
	})
}

// ValidateRoleCredentials must run before privileged installation effects.
// The flow console and delivery controller credentials are optional: present,
// the role is provisioned; absent, a previously provisioned one is disabled.
func ValidateRoleCredentials(passwords map[string]string) error {
	required := len(componentTables)
	if _, console := passwords[FlowConsoleComponent]; console {
		required++
	}
	if _, delivery := passwords[DeliveryControllerComponent]; delivery {
		required++
	}
	if len(passwords) != required {
		return errors.New("all component database credentials required")
	}
	seenPasswords := map[string]bool{}
	for component, password := range passwords {
		if _, err := ComponentRole(component); err != nil && component != FlowConsoleComponent && component != DeliveryControllerComponent {
			return err
		}
		if !rolePasswordPattern.MatchString(password) {
			return errors.New("component password must be a 32-128 character URL-safe value")
		}
		if seenPasswords[password] {
			return errors.New("component database credentials must be distinct")
		}
		seenPasswords[password] = true
	}
	return nil
}
