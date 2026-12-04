-- Candidate capture refusals are named (issue #984). The worker used to stop
-- every refused capture as 'uncertain'; it now stops the execution request
-- with 'capture-' and the enumerated reason (candidate.CaptureRefusals), so
-- the worker log, the metric and the flow console name why a generation's
-- export was not kept. A repair whose net tree equals the tree it was asked
-- to change stops as 'capture-repair-unchanged-tree', which the flow console
-- shows as repair-no-change. Like 'uncertain' every reason is terminal for
-- the attempt: it grants no candidate, retry, claim renewal or release, and
-- only the claim holder can write it (StopExecutionClaim). This only relaxes
-- a constraint: the stop reason check admits more values. It adds no table,
-- column, role, grant or row, so configuration upgrades may apply it (see
-- store.RelaxationMigrations). A worker running against a schema without it
-- has the reason refused and stops the request as 'uncertain', as before.
ALTER TABLE execution_requests DROP CONSTRAINT execution_requests_stop_reason_check;
ALTER TABLE execution_requests ADD CONSTRAINT execution_requests_stop_reason_check
    CHECK (stop_reason IN ('', 'aborted', 'expired', 'authority-revoked', 'uncertain', 'candidate-captured',
        'capture-lifecycle', 'capture-export-size', 'capture-bundle', 'capture-prepared-input', 'capture-claim-lapsed',
        'capture-timeout', 'capture-canceled', 'capture-proof-phase', 'capture-no-change', 'capture-repair-unchanged-tree',
        'capture-external-review-declaration', 'capture-external-review-scope', 'capture-delta-build', 'capture-store',
        'capture-internal'));
