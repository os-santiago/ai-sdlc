-- Delivery freeze re-check at the production patch boundary
-- (docs/operations/delivery-controller.md, issue #1055, follow-up of the
-- freeze audit of #1051, epic #1048 B1). The authority policy freeze is read
-- once per poll before a run is claimed, so a run claimed before a freeze
-- would otherwise complete its build, production patch, rollout and smoke
-- checks. The controller reloads the policy right before the deploy patch
-- (the repository rule checks the freeze at every effect boundary) and stops
-- the run with reason 'policy-frozen' when it is frozen: the patch intent is
-- completed 'not-sent' and nothing is patched, rolled out or probed. A held
-- run resumed under an approval takes the same boundary, and a frozen poll
-- still resumes nothing.
--
-- This only relaxes a constraint: the check admits one more reason, so no
-- existing row can violate it. It adds no table, column, role, grant or row
-- (the controller finishes runs under the existing policies), so
-- configuration upgrades may apply it (see store.RelaxationMigrations).
ALTER TABLE delivery_runs DROP CONSTRAINT delivery_runs_reason_check;
ALTER TABLE delivery_runs ADD CONSTRAINT delivery_runs_reason_check
    CHECK (reason IN ('', 'superseded', 'environment-mismatch', 'registry-mismatch', 'no-changed-paths',
        'module-plan-too-long', 'module-unknown', 'module-unselected', 'source-unverified', 'deployment-unavailable', 'expired',
        'uncertain', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch', 'revision-mismatch',
        'patch-precondition', 'patch-failed', 'rolled-back', 'rollback-uncertain', 'recovery-failed', 'dependency-refresh-failed',
        'dependency-refresh-timeout', 'approval-expired', 'policy-frozen'));
