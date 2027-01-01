-- Delivery production soak (docs/operations/delivery-controller.md, issue
-- #1049, epic #1048 B2 and B3). With delivery.soakSeconds above 0, the
-- delivery controller does not certify a release on its first passing smoke
-- round: for the soak window every smoke round must keep passing and the
-- module's pods must neither restart a container nor leave readiness. The
-- window is one journaled effect of production-verify, 'soak' (the intent
-- is the soak start, the outcome its end). A failure rolls the release back
-- through the existing bounded rollback, with the effect diagnostic and run
-- cause 'soak-smoke-failed', 'soak-restart' or 'soak-unready'.
--
-- This only relaxes constraints: each check admits one or three more values,
-- so no existing row can violate it. It adds no table, column, role, grant
-- or row (the controller already inserts effects of any admitted kind under
-- the 0052 policies), so configuration upgrades may apply it (see
-- store.RelaxationMigrations).
ALTER TABLE delivery_effects DROP CONSTRAINT delivery_effects_kind_check;
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_kind_check
    CHECK (kind IN ('pipeline-run', 'release', 'patch', 'rollout', 'smoke', 'rollback', 'recovery',
        'dependency-refresh', 'dependency-refresh-browser', 'soak'));
ALTER TABLE delivery_effects DROP CONSTRAINT delivery_effects_diagnostic_check;
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_diagnostic_check
    CHECK (diagnostic IN ('', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
        'revision-mismatch', 'patch-precondition', 'patch-failed', 'rollout-timeout', 'rollout-failed', 'smoke-failed',
        'dependency-refresh-failed', 'dependency-refresh-timeout', 'soak-smoke-failed', 'soak-restart', 'soak-unready'));
ALTER TABLE delivery_runs DROP CONSTRAINT delivery_runs_cause_check;
ALTER TABLE delivery_runs ADD CONSTRAINT delivery_runs_cause_check
    CHECK (cause IN ('', 'rollout-timeout', 'rollout-failed', 'smoke-failed', 'soak-smoke-failed', 'soak-restart', 'soak-unready'));
