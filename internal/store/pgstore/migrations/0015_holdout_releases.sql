-- Adds the early release of an acceptance attempt (WI-24ca, PIP-15, P6). One row per attempt that ended without an
-- outcome because a halt, a fence or the runner's own failure cut it short, or because a job whose pins differed was
-- refused. The cause is public data from a closed Go vocabulary (holdout.ReleaseCause), so there is deliberately no
-- CHECK on its values: the vocabulary is Go's, the shape check only keeps free text out of the column. Exclusivity
-- with outcomes and abandonments is not a cross-table trigger: holdout.CheckStorable and holdout.CheckAppendOnly
-- refuse it on every write, whatever code produced the state. There is no backfill: an attempt stored before this
-- migration was never released.
-- Insert-only like holdout_outcomes (0006): the append-only triggers, ENABLE ALWAYS as in 0002, and SELECT and INSERT
-- grants for the runtime role (generated from holdoutInsertOnlyTables).
CREATE TABLE holdout_releases (
    run_id      text        NOT NULL,
    number      integer     NOT NULL,
    cause       text        NOT NULL CHECK (cause ~ '^[a-z][a-z-]{0,39}$'),
    released_at timestamptz NOT NULL,
    PRIMARY KEY (run_id, number),
    FOREIGN KEY (run_id, number) REFERENCES holdout_attempts (run_id, number)
);

CREATE TRIGGER holdout_releases_append_only_row BEFORE UPDATE OR DELETE ON holdout_releases
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_releases_append_only_stmt BEFORE TRUNCATE ON holdout_releases
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
ALTER TABLE holdout_releases ENABLE ALWAYS TRIGGER holdout_releases_append_only_row;
ALTER TABLE holdout_releases ENABLE ALWAYS TRIGGER holdout_releases_append_only_stmt;
