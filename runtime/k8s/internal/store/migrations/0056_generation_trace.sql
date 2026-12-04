-- Generation step trace (issue #974, docs/operations/generation-step-trace.md).
-- A captured candidate may keep the bounded, content-free trace of its
-- generation's tool steps: "<steps>:<testFiles>:<per-step>", each step four
-- characters (its tool class, its outcome and its input and output size
-- buckets), at most 48 steps, with "-" when the candidate's test files could
-- not be counted. It holds no path, argument, result or model text, and it is
-- evaluation data only: verification, review, publication and merge never
-- read it. The column is NULL for every existing candidate, which is what such
-- a candidate is (no earlier release records a trace), and for any candidate
-- whose trace could not be read. It is written once, in the capture insert;
-- no role may update execution_candidates. It adds no table, role or grant:
-- the worker's existing insert covers it, and role provisioning grants the
-- flow console observer the column (store.flowConsoleColumns).
ALTER TABLE execution_candidates
    ADD COLUMN generation_trace text
        CHECK (generation_trace ~ '^(0|[1-9][0-9]{0,3}):(-|0|[1-9][0-9]?):([rlsqebho][kf][0-4][0-4]){0,48}$');
