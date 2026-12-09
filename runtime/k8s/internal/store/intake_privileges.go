package store

// intakePrivileges are the intake role's privileges beyond its own cursor and
// revision tables (componentTables): the operator's backoff reset record
// (migration 0068, docs/operations/intake-backoff.md). The intake's
// reset-backoff subcommand reads it and inserts exactly the operator's
// columns; the database chooses the time, and no role may update or delete a
// reset.
var intakePrivileges = []string{
	`GRANT SELECT ON intake_backoff_resets TO aisdlc_intake`,
	`GRANT INSERT(id,repository,config_digest,actor,note,failures_before,next_poll_before) ON intake_backoff_resets TO aisdlc_intake`,
}
