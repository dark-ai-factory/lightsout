-- Adds the 'switch' state row kind: a reservation of a feature switch key in a repository (WI-20, FLG-1). Additive: it
-- only widens the kind CHECK, so every existing row still satisfies it. The constraint keeps the name PostgreSQL gave it
-- in 0001 and 0004.
ALTER TABLE state_rows DROP CONSTRAINT state_rows_kind_check;
ALTER TABLE state_rows ADD CONSTRAINT state_rows_kind_check
    CHECK (kind IN ('issue', 'change', 'feature', 'train', 'repo', 'switch'));
