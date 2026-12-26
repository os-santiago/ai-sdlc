-- The unauthorized release reason of a dependency disposition (issue #1732
-- stage 3 part 2b). The intake now reads an advisory issue's authorization
-- (its author, its last editor and the order of the last edit and the
-- authorizing label); an open row whose issue's authorization is definitely
-- refused is released to generation as 'unauthorized', where 'disabled'
-- stays for the gate switched off or a body without a reported finding.
--
-- It widens two checks of 0102 (the release reason's own and the
-- to-generation reasons') by that one value. It adds no table, column,
-- role, grant, policy or row, and admits every row 0102 admitted, so
-- configuration upgrades may apply it (see
-- store.DispositionUnauthorizedMigrations).
ALTER TABLE dependency_dispositions DROP CONSTRAINT dependency_dispositions_release_reason_check;
ALTER TABLE dependency_dispositions ADD CONSTRAINT dependency_dispositions_release_reason_check
    CHECK (release_reason IN ('', 'affected', 'undetermined', 'disposition-expired', 'disabled', 'policy-changed', 'unauthorized',
        'revision-changed', 'admission-refused', 'not-renewed'));
ALTER TABLE dependency_dispositions DROP CONSTRAINT dependency_dispositions_check10;
ALTER TABLE dependency_dispositions ADD CONSTRAINT dependency_dispositions_to_generation_reason
    CHECK (state <> 'to-generation' OR release_reason IN ('affected', 'undetermined', 'disposition-expired', 'disabled', 'policy-changed', 'unauthorized'));
