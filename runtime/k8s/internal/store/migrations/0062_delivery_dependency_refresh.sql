-- Delivery dependency refresh (docs/operations/delivery-controller.md,
-- issue #1041, epic #1035 step 4). With a repository manager installed, the
-- delivery controller refreshes the repository's shared Tekton Maven cache
-- before it packages a merge whose verified changed paths touch dependency
-- key files: it runs the reviewed maven-dependencies pipeline on the merged
-- revision (and, for a browser module, its -browser variant) and waits for
-- it. Each run is one journaled effect, at most once per delivery run:
-- 'dependency-refresh' and 'dependency-refresh-browser'. A refresh that
-- fails or does not finish in time fails the delivery run, with the effect
-- diagnostic and run reason 'dependency-refresh-failed' or
-- 'dependency-refresh-timeout', before any image is built.
--
-- This only relaxes constraints: each check admits one or two more values,
-- so no existing row can violate it. It adds no table, column, role, grant
-- or row (the controller already inserts effects of any admitted kind under
-- the 0052 policies), so configuration upgrades may apply it (see
-- store.RelaxationMigrations).
ALTER TABLE delivery_effects DROP CONSTRAINT delivery_effects_kind_check;
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_kind_check
    CHECK (kind IN ('pipeline-run', 'release', 'patch', 'rollout', 'smoke', 'rollback', 'recovery',
        'dependency-refresh', 'dependency-refresh-browser'));
ALTER TABLE delivery_effects DROP CONSTRAINT delivery_effects_diagnostic_check;
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_diagnostic_check
    CHECK (diagnostic IN ('', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
        'revision-mismatch', 'patch-precondition', 'patch-failed', 'rollout-timeout', 'rollout-failed', 'smoke-failed',
        'dependency-refresh-failed', 'dependency-refresh-timeout'));
ALTER TABLE delivery_runs DROP CONSTRAINT delivery_runs_reason_check;
ALTER TABLE delivery_runs ADD CONSTRAINT delivery_runs_reason_check
    CHECK (reason IN ('', 'superseded', 'environment-mismatch', 'registry-mismatch', 'no-changed-paths',
        'module-plan-too-long', 'module-unknown', 'module-unselected', 'source-unverified', 'deployment-unavailable', 'expired', 'uncertain', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
        'revision-mismatch', 'patch-precondition', 'patch-failed', 'rolled-back', 'rollback-uncertain', 'recovery-failed',
        'dependency-refresh-failed', 'dependency-refresh-timeout'));
