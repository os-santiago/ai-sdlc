-- External review repair journal (docs/operations/external-review-repair.md).
-- Only the release manager reads or writes it, and only while the installation
-- enables external review repair; both tables are created empty and no
-- migration fills them. No review text is stored raw: a round keeps its
-- sanitized, size-bounded items (externalreview.Item JSON) and a reply keeps
-- only the digest of its fixed-template body. A row grants no candidate,
-- verification, publication or merge authority.

-- One repair round of one published pull request. Rounds form a chain per
-- publication (round 1, 2, 3); at most one is open (planned) at a time.
CREATE TABLE external_review_rounds (
    id text PRIMARY KEY CHECK (id ~ '^external-repair-[a-f0-9]{64}$'),
    publication_id text NOT NULL REFERENCES published_records(publication_id),
    round integer NOT NULL CHECK (round BETWEEN 1 AND 3),
    lineage bytea NOT NULL CHECK (octet_length(lineage) BETWEEN 2 AND 4096),
    lineage_sha256 text NOT NULL CHECK (lineage_sha256 ~ '^[a-f0-9]{64}$'),
    items bytea NOT NULL CHECK (octet_length(items) BETWEEN 2 AND 16384),
    feedback_sha256 text NOT NULL CHECK (feedback_sha256 ~ '^[a-f0-9]{64}$'),
    state text NOT NULL DEFAULT 'planned' CHECK (state IN ('planned','expired','stopped','pushed')),
    result_head text NOT NULL DEFAULT '' CHECK (result_head = '' OR result_head ~ '^[a-f0-9]{40}$'),
    deadline_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    finished_at timestamptz,
    UNIQUE (publication_id, round),
    CHECK (deadline_at > created_at),
    -- Only a planned round is unfinished; only a pushed round has a result.
    CHECK ((state = 'planned') = (finished_at IS NULL)),
    CHECK ((state = 'pushed') = (result_head <> ''))
);
CREATE UNIQUE INDEX external_review_rounds_one_open ON external_review_rounds(publication_id) WHERE state = 'planned';
ALTER TABLE external_review_rounds ENABLE ROW LEVEL SECURITY;
ALTER TABLE external_review_rounds FORCE ROW LEVEL SECURITY;
CREATE POLICY external_review_round_release_manager ON external_review_rounds
    USING (current_user='aisdlc_release_manager') WITH CHECK (current_user='aisdlc_release_manager');
REVOKE ALL ON external_review_rounds FROM PUBLIC;

-- At most one reply per thread of a published pull request, written before
-- the forge call (intent) and finished after it (sent, or uncertain when the
-- outcome is unknown, including an intent the release manager swept after a
-- crash). A thread with any row is never replied to again, so a lost
-- response cannot become a duplicate reply. Resolution follows the same
-- intent-first rule. A thread by a reviewer the policy does not list, and an
-- over-limit thread, are never answered, so they never have a row; only an
-- addressed thread or an outdated one may be resolved.
CREATE TABLE external_review_replies (
    publication_id text NOT NULL REFERENCES published_records(publication_id),
    thread_id text NOT NULL CHECK (thread_id ~ '^PRRT_[A-Za-z0-9_-]{1,96}$'),
    kind text NOT NULL CHECK (kind IN ('addressed','not-applicable')),
    code text NOT NULL DEFAULT '' CHECK (code = '' OR code ~ '^[a-z][a-z-]{0,39}$'),
    round_id text REFERENCES external_review_rounds(id),
    body_sha256 text NOT NULL CHECK (body_sha256 ~ '^[a-f0-9]{64}$'),
    state text NOT NULL DEFAULT 'intent' CHECK (state IN ('intent','sent','uncertain')),
    resolve boolean NOT NULL,
    resolve_state text NOT NULL DEFAULT 'none' CHECK (resolve_state IN ('none','intent','resolved','uncertain')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    finished_at timestamptz,
    resolve_started_at timestamptz,
    PRIMARY KEY (publication_id, thread_id),
    CHECK ((state = 'intent') = (finished_at IS NULL)),
    -- An addressed reply names its round and no code; a not-applicable one
    -- names its code.
    CHECK ((kind = 'addressed') = (round_id IS NOT NULL AND code = '')),
    CHECK (kind = 'addressed' OR code <> ''),
    CHECK (code NOT IN ('author-not-allowed','over-thread-limit')),
    -- Resolution is allowed only for an addressed or an outdated thread
    -- (externalreview.Resolvable), and happens only after a sent reply.
    CHECK (NOT resolve OR kind = 'addressed' OR code = 'outdated'),
    CHECK (resolve_state = 'none' OR (resolve AND state = 'sent')),
    CHECK ((resolve_state = 'none') = (resolve_started_at IS NULL))
);
ALTER TABLE external_review_replies ENABLE ROW LEVEL SECURITY;
ALTER TABLE external_review_replies FORCE ROW LEVEL SECURITY;
CREATE POLICY external_review_reply_release_manager ON external_review_replies
    USING (current_user='aisdlc_release_manager') WITH CHECK (current_user='aisdlc_release_manager');
REVOKE ALL ON external_review_replies FROM PUBLIC;
