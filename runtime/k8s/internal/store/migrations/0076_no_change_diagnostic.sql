-- No-change diagnostic (docs/operations/executor-failure-diagnostics.md#no-change-diagnostic,
-- issue #1331). An initial generation that ended without proposing a change
-- (SCC exit 10, the generation-no-change stop) keeps, with its worker-exit
-- observation, an operator-only cause from a fixed set and its bounded
-- counts (internal/nochange): the model turns the controller handed off, the
-- generator tool runs that passed on the unchanged baseline and those that did
-- not pass, the tool steps by enumerated tool class, and the write attempts,
-- failed writes and refused writes, as
-- "t<turns>.p<baseline passes>.f<tool failures>.n<steps>.r.l.s.q.e.b.h.o.x<failed>.d<refused>"
-- or "t<turns>.p<n>.f<n>.n-" when the step trace could not be read. Neither column holds
-- a path, an argument, a result, an error text or model text.
--
-- Both columns are NULL for every existing observation, which is what such an
-- observation is (no earlier release records a diagnostic), for every exit
-- other than 10, and for any observation written by a worker of an earlier
-- release. They are written once, in the worker's existing insert; no role
-- may update execution_failures. The diagnostic is evaluation data only: no
-- stop, retry, candidate, verification, review, publication, merge or issue
-- comment reads it, and the release manager's column grant on this table
-- (request_id, exit_code) does not include it. Role provisioning grants the
-- worker the insert and the flow console observer the read; this adds no
-- table, role or policy.
--
-- The tool call journal also records each run's catalog pipeline
-- (tool_calls.pipeline, for example maven-build-test or npm-lock-update), so
-- the baseline-tests-pass cause counts only passed runs of the test pipeline
-- and never infers it. The worker writes it with the run's outcome; a run
-- journaled by an earlier release, or by a worker role provisioned before
-- its column grant, keeps the empty default, which never counts.
ALTER TABLE execution_failures
    ADD COLUMN no_change_cause text
        CHECK (no_change_cause IN ('step-or-call-budget-exhausted', 'baseline-tests-pass', 'writes-refused-by-policy-or-scope', 'no-repository-reads', 'model-gave-up', 'other')),
    ADD COLUMN no_change_counts text
        CHECK (length(no_change_counts) <= 57 AND no_change_counts ~ '^t(-|(0|[1-9][0-9]?))\.p(-|(0|[1-9][0-9]?))\.f(-|(0|[1-9][0-9]?))\.n(-|(0|[1-9][0-9]{0,3})\.r(0|[1-9][0-9]?)\.l(0|[1-9][0-9]?)\.s(0|[1-9][0-9]?)\.q(0|[1-9][0-9]?)\.e(0|[1-9][0-9]?)\.b(0|[1-9][0-9]?)\.h(0|[1-9][0-9]?)\.o(0|[1-9][0-9]?)\.x(0|[1-9][0-9]?)\.d(0|[1-9][0-9]?))$'),
    ADD CONSTRAINT execution_failures_no_change_check
        CHECK ((no_change_cause IS NULL) = (no_change_counts IS NULL) AND (no_change_cause IS NULL OR exit_code = 10));

ALTER TABLE tool_calls
    ADD COLUMN pipeline text NOT NULL DEFAULT ''
        CHECK (pipeline = '' OR pipeline ~ '^[a-z][a-z0-9-]{0,62}$');
