-- Adds the 'repo' state row kind: a managed repository's active contract-policy pointer (WI-11, CON-2). Additive: it
-- only widens the kind CHECK, so every existing row still satisfies it. 0001 declared the CHECK inline, so
-- PostgreSQL named it state_rows_kind_check, and that name is kept.
ALTER TABLE state_rows DROP CONSTRAINT state_rows_kind_check;
ALTER TABLE state_rows ADD CONSTRAINT state_rows_kind_check
    CHECK (kind IN ('issue', 'change', 'feature', 'train', 'repo'));
