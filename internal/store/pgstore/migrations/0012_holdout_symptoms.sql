-- Adds the public failure symptoms of an acceptance outcome (WI-24, PIP-15). One row per failed scenario of a
-- recorded outcome, written in the same step as the outcome. The symptom is public data from a closed Go vocabulary
-- (holdout.Symptom), so there is deliberately no CHECK on its values: the vocabulary is Go's, the shape check only keeps
-- free text out of the column. An outcome stored before this migration has no rows here and loads with an empty map.
-- Insert-only like holdout_outcomes (0006): the append-only triggers, ENABLE ALWAYS as in 0002, and SELECT and INSERT
-- grants for the runtime role (generated from holdoutInsertOnlyTables).
CREATE TABLE holdout_outcome_symptoms (
    run_id      text    NOT NULL,
    number      integer NOT NULL,
    scenario_id text    NOT NULL,
    symptom     text    NOT NULL CHECK (symptom ~ '^[a-z][a-z-]{0,39}$'),
    PRIMARY KEY (run_id, number, scenario_id),
    FOREIGN KEY (run_id, number) REFERENCES holdout_outcomes (run_id, number)
);

CREATE TRIGGER holdout_outcome_symptoms_append_only_row BEFORE UPDATE OR DELETE ON holdout_outcome_symptoms
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER holdout_outcome_symptoms_append_only_stmt BEFORE TRUNCATE ON holdout_outcome_symptoms
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
ALTER TABLE holdout_outcome_symptoms ENABLE ALWAYS TRIGGER holdout_outcome_symptoms_append_only_row;
ALTER TABLE holdout_outcome_symptoms ENABLE ALWAYS TRIGGER holdout_outcome_symptoms_append_only_stmt;
