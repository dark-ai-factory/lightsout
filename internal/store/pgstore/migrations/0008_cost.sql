-- The cost store (WI-35, COST-1, COST-5): run records, and the 'cost-notice' state row kind.
--
-- cost_records holds one row per run record: a launched agent session, or one CI job execution (attempts and
-- merge-group runs included). Each row attributes tokens, GPU seconds and CI seconds to a feature, a team and,
-- optionally, a train, failed attempts included, so team and train totals are sums over these rows and reconcile
-- by construction (COST-5).
--
-- The table is insert-only. It carries the append-only triggers of 0001 (row and statement, ENABLE ALWAYS as in
-- 0002) and the runtime role is granted SELECT and INSERT only, so a record cannot be rewritten or removed by
-- anything the runtime role can do. A replayed report is the same record_id: the store inserts it once
-- (ON CONFLICT DO NOTHING) and compares the stored source fields, never updating the attribution. The CHECK
-- constraints mirror runrecord.Record.Validate, so a row that breaks an invariant is refused by the database even
-- if the application is wrong: ranges, the source and outcome sets, the per-source zero invariants (a session
-- has no CI seconds, a CI job has no tokens or GPU seconds), a record names a feature or a train, and a change
-- needs a feature.
--
-- Additive otherwise: only the kind CHECK of state_rows is widened, so every existing row still satisfies it.
ALTER TABLE state_rows DROP CONSTRAINT state_rows_kind_check;
ALTER TABLE state_rows ADD CONSTRAINT state_rows_kind_check
    CHECK (kind IN ('issue', 'change', 'feature', 'train', 'repo', 'switch', 'quota', 'ci-rate', 'cost-notice'));

CREATE TABLE cost_records (
    record_id     text        PRIMARY KEY CHECK (record_id ~ '^[0-9a-f]{64}$'),
    source        text        NOT NULL CHECK (source IN ('session', 'ci-job')),
    source_ref    text        NOT NULL CHECK (length(source_ref) BETWEEN 1 AND 256 AND source_ref ~ '^[!-~]+$'),
    repo          text        NOT NULL CHECK (length(repo) BETWEEN 1 AND 256 AND repo ~ '^[!-~]+$'),
    feature       text        NOT NULL DEFAULT '' CHECK (length(feature) <= 256 AND feature ~ '^[!-~]*$'),
    change        text        NOT NULL DEFAULT '' CHECK (length(change) <= 256 AND change ~ '^[!-~]*$'),
    plan_revision text        NOT NULL DEFAULT '' CHECK (length(plan_revision) <= 128 AND plan_revision ~ '^[!-~]*$'),
    train         text        NOT NULL DEFAULT '' CHECK (train ~ '^([A-Za-z0-9._:-]{1,128})?$'),
    team          text        NOT NULL CHECK (length(team) BETWEEN 1 AND 193 AND team ~ '^[!-~]+$'),
    role          text        NOT NULL DEFAULT '' CHECK (role ~ '^([a-z][a-z0-9-]{0,63})?$'),
    outcome       text        NOT NULL CHECK (outcome IN ('succeeded', 'failed')),
    recorded_at   timestamptz NOT NULL,
    tokens        bigint      NOT NULL CHECK (tokens BETWEEN 0 AND 1000000000000),
    gpu_seconds   bigint      NOT NULL CHECK (gpu_seconds BETWEEN 0 AND 1000000000),
    ci_seconds    bigint      NOT NULL CHECK (ci_seconds BETWEEN 0 AND 3024000),
    CHECK (source <> 'session' OR ci_seconds = 0),
    CHECK (source <> 'ci-job' OR (tokens = 0 AND gpu_seconds = 0)),
    CHECK (feature <> '' OR train <> ''),
    CHECK (change = '' OR feature <> '')
);
CREATE INDEX cost_records_feature ON cost_records (feature, change);
CREATE INDEX cost_records_team ON cost_records (team, recorded_at);
CREATE INDEX cost_records_train ON cost_records (train) WHERE train <> '';

CREATE TRIGGER cost_records_append_only_row BEFORE UPDATE OR DELETE ON cost_records
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER cost_records_append_only_stmt BEFORE TRUNCATE ON cost_records
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();

-- As in 0002: the triggers fire in every session_replication_role.
ALTER TABLE cost_records ENABLE ALWAYS TRIGGER cost_records_append_only_row;
ALTER TABLE cost_records ENABLE ALWAYS TRIGGER cost_records_append_only_stmt;
