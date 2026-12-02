-- Persists the suite's issue node ID (WI-21h, NFR-4, AGT-6). Every other package audits an issue by its forge node ID,
-- which is stable across a transfer, and the holdout store used the issue number. The first Propose that stores a
-- revision binds the node (holdout.State.IssueNode), and every other call reads it from here, so a runner or
-- scheduler path never asks the forge and a forge outage cannot keep a fenced failure from landing. The node is
-- outside the suite's key and every revision digest. The bound is holdout.maxFieldBytes; the Go side owns the
-- content checks (holdout.CheckStorable).
-- The node is write-once, which mirrors holdout.CheckAppendOnly for statements that bypass the Go store: a row may go
-- from '' to a value and never changes or clears after that. The trigger is ENABLE ALWAYS as in 0002, and the
-- runtime role keeps UPDATE on holdout_suites (head and last_reject still move). It raises restrict_violation, which
-- the store maps to ErrConflict.
-- There is no backfill. Holdout is not wired into serve until WI-24b, so no suite rows exist. A legacy row loads with
-- an empty node, and an empty node only makes its audit entries fall back to the install subject (with the suite as
-- an attribute); it never refuses a call. A constant default rewrites no rows, and row triggers do not fire on
-- ALTER TABLE.
ALTER TABLE holdout_suites
    ADD COLUMN issue_node text NOT NULL DEFAULT '' CHECK (octet_length(issue_node) <= 256);

CREATE FUNCTION holdout_suite_node_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.issue_node <> '' AND NEW.issue_node IS DISTINCT FROM OLD.issue_node THEN
        RAISE EXCEPTION 'holdout suite: the issue node is write-once' USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END
$$;

-- SECURITY INVOKER and it reads no table, but pin the search_path as 0017 does.
DO $$
BEGIN
    EXECUTE format('ALTER FUNCTION holdout_suite_node_guard() SET search_path = %I, pg_temp', current_schema());
END
$$;

CREATE TRIGGER holdout_suites_node_guard BEFORE UPDATE ON holdout_suites
    FOR EACH ROW EXECUTE FUNCTION holdout_suite_node_guard();
ALTER TABLE holdout_suites ENABLE ALWAYS TRIGGER holdout_suites_node_guard;
