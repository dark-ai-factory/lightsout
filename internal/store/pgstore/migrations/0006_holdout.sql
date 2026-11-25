-- The holdout store (WI-21a, INT-6, INT-9, NFR-4): suites, revisions, reviews, attestations, disclosures, runs,
-- attempts, redemptions, outcomes and the private file blobs of internal/holdout.
--
-- The tables split three ways:
--   * Mutable (holdout_suites, holdout_revision_status): the only state that changes after it is written. A suite's
--     head and last_reject move with every proposal, review and rejection, and a revision's status moves through
--     proposed, active, stale, frozen-after-failure and superseded. The runtime role may UPDATE exactly these two
--     tables. There is no transition trigger (a residual risk recorded in docs/design/holdouts.md).
--   * Insert-only (revisions, reviews, attestations, disclosures, runs, attempts, redemptions, abandonments,
--     outcomes): each has the append-only triggers of 0001, ENABLE ALWAYS as in 0002, and the runtime role is
--     granted SELECT and INSERT only. A grant redemption, an abandonment, an outcome and a review therefore cannot
--     be rewritten, and the INT-9 history of a frozen revision cannot be undone, by anything the runtime role can
--     do. An attestation is replaced by inserting the next seq; the latest seq wins.
--   * Blobs (holdout_blob_sets, holdout_blob_files): the private bytes. The runtime role may SELECT and INSERT but
--     not UPDATE or DELETE. There are no triggers: the revision is a content address over the bytes, so a changed
--     blob is detected when it is read, and the owner must be able to purge a secret that was spilled into a
--     bundle by mistake.
--
-- run_id is the global primary key of holdout_runs and attempts.assignment is globally unique, which is how a
-- commit that would reuse either is refused (the store maps the unique violation to ErrConflict). The head of a
-- suite carries no foreign key: a suite whose head was rejected walks back to its parent.
CREATE TABLE holdout_suites (
    repo        text    NOT NULL CHECK (length(repo) BETWEEN 1 AND 256),
    issue       integer NOT NULL CHECK (issue > 0),
    head        text    NOT NULL DEFAULT '',
    last_reject text[]  NOT NULL DEFAULT '{}',
    PRIMARY KEY (repo, issue)
);

CREATE TABLE holdout_revisions (
    repo             text        NOT NULL,
    issue            integer     NOT NULL CHECK (issue > 0),
    revision         text        NOT NULL,
    bundle           jsonb       NOT NULL,
    files            jsonb       NOT NULL,
    author_principal text        NOT NULL,
    author_session   text        NOT NULL,
    proposed_at      timestamptz NOT NULL,
    PRIMARY KEY (repo, issue, revision),
    FOREIGN KEY (repo, issue) REFERENCES holdout_suites (repo, issue)
);

CREATE TABLE holdout_revision_status (
    repo     text    NOT NULL,
    issue    integer NOT NULL CHECK (issue > 0),
    revision text    NOT NULL,
    status   text    NOT NULL CHECK (status IN ('proposed', 'active', 'rejected', 'stale', 'frozen-after-failure', 'superseded')),
    PRIMARY KEY (repo, issue, revision),
    FOREIGN KEY (repo, issue, revision) REFERENCES holdout_revisions (repo, issue, revision)
);

CREATE TABLE holdout_reviews (
    repo               text        NOT NULL,
    issue              integer     NOT NULL CHECK (issue > 0),
    revision           text        NOT NULL,
    reviewer_principal text        NOT NULL,
    reviewer_session   text        NOT NULL,
    verdict            text        NOT NULL CHECK (verdict IN ('approve', 'reject')),
    intent_revision    text        NOT NULL,
    mismatched         text[]      NOT NULL DEFAULT '{}',
    reason             text        NOT NULL,
    at                 timestamptz NOT NULL,
    PRIMARY KEY (repo, issue, revision),
    FOREIGN KEY (repo, issue, revision) REFERENCES holdout_revisions (repo, issue, revision)
);

CREATE TABLE holdout_attestations (
    repo               text        NOT NULL,
    issue              integer     NOT NULL CHECK (issue > 0),
    revision           text        NOT NULL,
    seq                integer     NOT NULL CHECK (seq > 0),
    reviewer_principal text        NOT NULL,
    reviewer_session   text        NOT NULL,
    disclosed          text[]      NOT NULL DEFAULT '{}',
    at                 timestamptz NOT NULL,
    PRIMARY KEY (repo, issue, revision, seq),
    FOREIGN KEY (repo, issue, revision) REFERENCES holdout_revisions (repo, issue, revision)
);

CREATE TABLE holdout_disclosures (
    repo    text    NOT NULL,
    issue   integer NOT NULL CHECK (issue > 0),
    case_id text    NOT NULL,
    PRIMARY KEY (repo, issue, case_id),
    FOREIGN KEY (repo, issue) REFERENCES holdout_suites (repo, issue)
);

-- rec_run_id, rec_repo and rec_issue hold the RunRecord's own fields exactly as the caller gave them; run_id, repo
-- and issue are the map key and the owning suite, which the conformance suite lets differ from the record.
CREATE TABLE holdout_runs (
    run_id               text    PRIMARY KEY,
    repo                 text    NOT NULL,
    issue                integer NOT NULL CHECK (issue > 0),
    rec_run_id           text    NOT NULL,
    rec_repo             text    NOT NULL,
    rec_issue            integer NOT NULL,
    suite_revision       text    NOT NULL,
    intent_revision      text    NOT NULL,
    candidate_sha        text    NOT NULL,
    artifact_digest      text    NOT NULL,
    switch_config_digest text    NOT NULL,
    assignment           text    NOT NULL,
    FOREIGN KEY (repo, issue) REFERENCES holdout_suites (repo, issue)
);
CREATE INDEX holdout_runs_suite ON holdout_runs (repo, issue);

CREATE TABLE holdout_attempts (
    run_id     text        NOT NULL REFERENCES holdout_runs (run_id),
    number     integer     NOT NULL CHECK (number > 0),
    assignment text        NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (run_id, number)
);

-- A row exists once the attempt was opened. report_by is NULL when the domain value is the zero time.
CREATE TABLE holdout_redemptions (
    run_id    text        NOT NULL,
    number    integer     NOT NULL,
    session   text        NOT NULL,
    report_by timestamptz,
    PRIMARY KEY (run_id, number),
    FOREIGN KEY (run_id, number) REFERENCES holdout_attempts (run_id, number)
);

CREATE TABLE holdout_abandonments (
    run_id text    NOT NULL,
    number integer NOT NULL,
    PRIMARY KEY (run_id, number),
    FOREIGN KEY (run_id, number) REFERENCES holdout_redemptions (run_id, number)
);

CREATE TABLE holdout_outcomes (
    run_id           text    NOT NULL,
    number           integer NOT NULL,
    passed           boolean NOT NULL,
    failed_scenarios text[]  NOT NULL DEFAULT '{}',
    PRIMARY KEY (run_id, number),
    FOREIGN KEY (run_id, number) REFERENCES holdout_redemptions (run_id, number)
);

CREATE TABLE holdout_blob_sets (
    repo       text    NOT NULL,
    issue      integer NOT NULL CHECK (issue > 0),
    revision   text    NOT NULL,
    file_count integer NOT NULL CHECK (file_count >= 0),
    PRIMARY KEY (repo, issue, revision),
    FOREIGN KEY (repo, issue) REFERENCES holdout_suites (repo, issue)
);

CREATE TABLE holdout_blob_files (
    repo     text    NOT NULL,
    issue    integer NOT NULL CHECK (issue > 0),
    revision text    NOT NULL,
    ord      integer NOT NULL CHECK (ord >= 0),
    path     text    NOT NULL,
    mode     bigint  NOT NULL,
    kind     text    NOT NULL,
    bytes    bytea   NOT NULL,
    PRIMARY KEY (repo, issue, revision, ord),
    FOREIGN KEY (repo, issue, revision) REFERENCES holdout_blob_sets (repo, issue, revision)
);

CREATE TRIGGER holdout_revisions_append_only_row BEFORE UPDATE OR DELETE ON holdout_revisions
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_revisions_append_only_stmt BEFORE TRUNCATE ON holdout_revisions
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_reviews_append_only_row BEFORE UPDATE OR DELETE ON holdout_reviews
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_reviews_append_only_stmt BEFORE TRUNCATE ON holdout_reviews
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_attestations_append_only_row BEFORE UPDATE OR DELETE ON holdout_attestations
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_attestations_append_only_stmt BEFORE TRUNCATE ON holdout_attestations
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_disclosures_append_only_row BEFORE UPDATE OR DELETE ON holdout_disclosures
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_disclosures_append_only_stmt BEFORE TRUNCATE ON holdout_disclosures
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_runs_append_only_row BEFORE UPDATE OR DELETE ON holdout_runs
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_runs_append_only_stmt BEFORE TRUNCATE ON holdout_runs
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_attempts_append_only_row BEFORE UPDATE OR DELETE ON holdout_attempts
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_attempts_append_only_stmt BEFORE TRUNCATE ON holdout_attempts
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_redemptions_append_only_row BEFORE UPDATE OR DELETE ON holdout_redemptions
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_redemptions_append_only_stmt BEFORE TRUNCATE ON holdout_redemptions
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_abandonments_append_only_row BEFORE UPDATE OR DELETE ON holdout_abandonments
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_abandonments_append_only_stmt BEFORE TRUNCATE ON holdout_abandonments
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_outcomes_append_only_row BEFORE UPDATE OR DELETE ON holdout_outcomes
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_outcomes_append_only_stmt BEFORE TRUNCATE ON holdout_outcomes
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();

-- As in 0002: the triggers fire in every session_replication_role.
ALTER TABLE holdout_revisions ENABLE ALWAYS TRIGGER holdout_revisions_append_only_row;
ALTER TABLE holdout_revisions ENABLE ALWAYS TRIGGER holdout_revisions_append_only_stmt;
ALTER TABLE holdout_reviews ENABLE ALWAYS TRIGGER holdout_reviews_append_only_row;
ALTER TABLE holdout_reviews ENABLE ALWAYS TRIGGER holdout_reviews_append_only_stmt;
ALTER TABLE holdout_attestations ENABLE ALWAYS TRIGGER holdout_attestations_append_only_row;
ALTER TABLE holdout_attestations ENABLE ALWAYS TRIGGER holdout_attestations_append_only_stmt;
ALTER TABLE holdout_disclosures ENABLE ALWAYS TRIGGER holdout_disclosures_append_only_row;
ALTER TABLE holdout_disclosures ENABLE ALWAYS TRIGGER holdout_disclosures_append_only_stmt;
ALTER TABLE holdout_runs ENABLE ALWAYS TRIGGER holdout_runs_append_only_row;
ALTER TABLE holdout_runs ENABLE ALWAYS TRIGGER holdout_runs_append_only_stmt;
ALTER TABLE holdout_attempts ENABLE ALWAYS TRIGGER holdout_attempts_append_only_row;
ALTER TABLE holdout_attempts ENABLE ALWAYS TRIGGER holdout_attempts_append_only_stmt;
ALTER TABLE holdout_redemptions ENABLE ALWAYS TRIGGER holdout_redemptions_append_only_row;
ALTER TABLE holdout_redemptions ENABLE ALWAYS TRIGGER holdout_redemptions_append_only_stmt;
ALTER TABLE holdout_abandonments ENABLE ALWAYS TRIGGER holdout_abandonments_append_only_row;
ALTER TABLE holdout_abandonments ENABLE ALWAYS TRIGGER holdout_abandonments_append_only_stmt;
ALTER TABLE holdout_outcomes ENABLE ALWAYS TRIGGER holdout_outcomes_append_only_row;
ALTER TABLE holdout_outcomes ENABLE ALWAYS TRIGGER holdout_outcomes_append_only_stmt;
