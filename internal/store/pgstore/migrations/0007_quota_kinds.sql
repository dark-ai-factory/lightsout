-- Adds the 'quota' and 'ci-rate' state row kinds: a team's quota ledger (COST-2) and one factory change's CI trigger
-- window (COST-3) (WI-33). Additive: it only widens the kind CHECK, so every existing row still satisfies it. The
-- constraint keeps the name PostgreSQL gave it in 0001, 0004 and 0005.
ALTER TABLE state_rows DROP CONSTRAINT state_rows_kind_check;
ALTER TABLE state_rows ADD CONSTRAINT state_rows_kind_check
    CHECK (kind IN ('issue', 'change', 'feature', 'train', 'repo', 'switch', 'quota', 'ci-rate'));
