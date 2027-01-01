-- The generation syntax gate (issue #1831,
-- docs/operations/executor-failure-diagnostics.md#syntax-invalid-exit-29).
--
-- 1. The launcher now parses every changed Python, Go, JSON and YAML file
-- after the generator's last edit. A candidate that still holds an
-- unparseable file exits 29 (candidate.SyntaxInvalidExitCode), which is never
-- exported, captured or verified. The worker-exit observation of that exit
-- now keeps where the first unparseable file is: its repository path (the
-- manifest's clean path: its character set, relative, with no empty, "."
-- , ".." or ".git" segment, at most 512 bytes) and its 1-based
-- line (0 when the parser named none). They come from the launcher's
-- untrusted termination record and hold no source text, parser message or
-- model content.
--
-- Both columns are NULL for every existing observation, which is what such an
-- observation is (no earlier release records a location), for every exit
-- other than 29, and for any observation written by a worker of an earlier
-- release or whose role predates its column grant. They are written once,
-- in the worker's existing insert; no role may update execution_failures.
-- They grant and decide nothing: no stop, retry, capture, verification,
-- review, publication or merge reads them. The flow console names the file
-- (its base name) and line on the generation-syntax stop; without them it
-- shows the stage alone.
--
-- 2. A format step whose formatter exits nonzero no longer lets the
-- candidate continue unformatted and silently: the capture is refused, and
-- the execution request stops as 'capture-format-failed'. This widens the
-- stop reason check by that one value; every row the replaced check
-- admitted satisfies it, and only the worker's capture refusal
-- (stopRefusedCapture) writes it, under the claim.
--
-- Role provisioning extends the worker's column insert grant and the flow
-- console observer's column read grant; this adds no table, role or policy.
ALTER TABLE execution_failures
    ADD COLUMN syntax_path text
        CHECK (length(syntax_path) BETWEEN 1 AND 512 AND syntax_path ~ '^[A-Za-z0-9._@+/-]+$'
            AND syntax_path !~ '(^|/)[.]{0,2}(/|$)' AND syntax_path !~* '(^|/)[.]git(/|$)'),
    ADD COLUMN syntax_line integer
        CHECK (syntax_line BETWEEN 0 AND 10000000),
    ADD CONSTRAINT execution_failures_syntax_check
        CHECK ((syntax_path IS NULL) = (syntax_line IS NULL) AND (syntax_path IS NULL OR exit_code = 29));

ALTER TABLE execution_requests DROP CONSTRAINT execution_requests_stop_reason_check;
ALTER TABLE execution_requests ADD CONSTRAINT execution_requests_stop_reason_check
    CHECK (stop_reason IN ('', 'aborted', 'expired', 'authority-revoked', 'uncertain', 'candidate-captured',
        'capture-lifecycle', 'capture-export-size', 'capture-bundle', 'capture-prepared-input', 'capture-claim-lapsed',
        'capture-timeout', 'capture-canceled', 'capture-proof-phase', 'capture-no-change', 'capture-repair-unchanged-tree',
        'capture-external-review-declaration', 'capture-external-review-scope', 'capture-delta-build', 'capture-store',
        'capture-internal', 'repository-disconnected', 'capture-format-failed'));
