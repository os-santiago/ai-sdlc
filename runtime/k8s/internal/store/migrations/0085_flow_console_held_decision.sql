-- The admission decision of an intake hold's held revision (issue #1384,
-- docs/operations/flow-console.md). A held issue is recorded admission-only
-- (issue #1355), so admission decides it while it waits, and the console
-- shows an accepted lane hold as admitted and waiting for the lane. An issue
-- edited while still held is recorded again as a newer admission-only
-- revision; admission may still decide the earlier revision after that (its
-- head advances independently of the intake's), so neither the newest
-- admission nor its timing says which revision it decided. Only the exact
-- revision does: an admission row's issue_revision is the decided intake
-- revision's revision and generation ("revision:generation").
--
-- The flow console holds no grant on either column, which are content
-- digests. It learns only the decision of one issue's held revision: this
-- helper runs as its owner and returns the decision of the admission whose
-- issue_revision names the issue's newest admission-only intake revision
-- (the payload the intake signed carries "admissionOnly":true, and nothing
-- else in it can: every string in it is JSON-escaped), or NULL while that
-- revision is undecided. No revision, payload, digest or reason is returned.
-- Role provisioning revokes it from every role and grants EXECUTE to the
-- observer only (store.FlowConsoleGrants). It adds no table, column, role,
-- grant or row.
CREATE FUNCTION public.flow_console_held_decision(repo text, issue integer) RETURNS text
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT a.decision FROM public.admissions a
      JOIN (SELECT r.revision, r.generation FROM public.intake_revisions r
             WHERE r.repository = repo AND r.issue_number = issue
               AND position(convert_to('"admissionOnly":true', 'UTF8') IN r.payload) > 0
             ORDER BY r.generation DESC LIMIT 1) h
        ON a.issue_revision = h.revision || ':' || h.generation::text
     WHERE a.repository = repo AND a.issue_number = issue
$$;
REVOKE ALL ON FUNCTION public.flow_console_held_decision(text, integer) FROM PUBLIC;
