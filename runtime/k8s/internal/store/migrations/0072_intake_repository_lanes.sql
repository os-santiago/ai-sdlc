-- One lane per repository at a time (docs/operations/repository-lanes.md,
-- issue #1267). Publication, merge (the merge commit's first parent) and
-- external review all pin the source commit intake read from main, so two
-- lanes of one repository cannot both merge: the second one's source is no
-- longer main once the first merges. The intake therefore holds a second
-- eligible issue of a repository while another issue's lane is not
-- terminal, without recording it. It records the issue, reading main again,
-- once that lane ends.
--
-- intake_lane_holds is the visible record of a hold: which issue waits, on
-- which issue's lane, since when, and when the hold was released. The issue
-- itself has no intake revision while it is held, so no stage can act on it.
-- The table is created empty and no migration fills it. Role provisioning
-- grants the intake role its read and write columns (store.intakePrivileges)
-- and the read-only flow console observer the columns it shows
-- (store.flowConsoleColumns). No role may delete a hold.
CREATE TABLE intake_lane_holds (
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    issue_number integer NOT NULL CHECK (issue_number BETWEEN 1 AND 2147483647),
    blocking_issue integer NOT NULL CHECK (blocking_issue BETWEEN 1 AND 2147483647),
    reason text NOT NULL DEFAULT 'repository-busy' CHECK (reason IN ('repository-busy')),
    held_since timestamptz NOT NULL DEFAULT clock_timestamp(),
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    released_at timestamptz,
    PRIMARY KEY (repository, issue_number),
    CHECK (blocking_issue <> issue_number),
    CHECK (observed_at >= held_since),
    CHECK (released_at IS NULL OR released_at >= held_since)
);
ALTER TABLE intake_lane_holds ENABLE ROW LEVEL SECURITY;
ALTER TABLE intake_lane_holds FORCE ROW LEVEL SECURITY;
CREATE POLICY intake_lane_hold_reader ON intake_lane_holds FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_hold_writer ON intake_lane_holds FOR INSERT WITH CHECK (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_hold_updater ON intake_lane_holds FOR UPDATE USING (current_user = 'aisdlc_intake') WITH CHECK (current_user = 'aisdlc_intake');
CREATE POLICY flow_console_reader ON intake_lane_holds FOR SELECT USING (current_user = 'aisdlc_flow_console');
REVOKE ALL ON intake_lane_holds FROM PUBLIC;

-- The lane check reads, as the intake role, whether another issue of the
-- repository still has work that may merge or deliver. These tables force
-- row security, so these SELECT-only policies admit the intake role to their
-- rows; they grant nothing by themselves. Role provisioning grants the
-- intake only the state, lineage and time columns the check reads
-- (store.intakeLanePrivileges), plus a generation's authority revision (the
-- public digest of the signed policy): no payload, receipt, proof, content
-- digest or token column of a stage.
CREATE POLICY intake_lane_reader ON execution_requests FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON execution_candidates FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON verification_requests FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON review_runs FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON publication_requests FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON publication_effects FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON published_records FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON merge_requests FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON merge_effects FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON delivery_runs FOR SELECT USING (current_user = 'aisdlc_intake');

CREATE POLICY intake_lane_reader ON external_review_rounds FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON review_repair_handoffs FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON verification_repair_handoffs FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_lane_reader ON execution_repairs FOR SELECT USING (current_user = 'aisdlc_intake');

-- An admission whose signed hand-off to planning is exhausted ends that
-- issue's lane. The relay marks a hand-off exhausted when it reserves the
-- last attempt, before sending it, so a hand-off whose last attempt still
-- holds its lease is not exhausted yet: that attempt may still plan the
-- issue. The intake learns only that one bit for one event: this
-- helper runs as its owner and returns whether the admission controller's
-- plan-admission row for the event is exhausted, so the intake is granted
-- no row, payload, receipt, target, error or lease of another producer's
-- outbox. Role provisioning revokes it from every role and grants EXECUTE to
-- the intake only (store.intakeLanePrivileges). It reads the statement
-- clock, as the intake's own lease check does, so it is VOLATILE.
CREATE FUNCTION public.intake_plan_admission_exhausted(event text) RETURNS boolean
LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT COALESCE((SELECT o.exhausted FROM public.authorized_outbox o
      WHERE o.producer = 'admission-controller' AND o.operation = 'plan-admission' AND o.event_id = event
        AND (o.lease_until IS NULL OR o.lease_until <= clock_timestamp())), false)
$$;
REVOKE ALL ON FUNCTION public.intake_plan_admission_exhausted(text) FROM PUBLIC;
