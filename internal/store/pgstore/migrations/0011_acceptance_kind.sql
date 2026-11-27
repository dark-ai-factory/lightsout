-- Adds the 'acceptance' state row kind: the acceptance scheduler's per-feature state, merge ledger and per-repository
-- open set (WI-24, PIP-3). Additive: it only widens the kind CHECK, so every existing row still satisfies it. The
-- constraint keeps the name PostgreSQL gave it in 0001.
ALTER TABLE state_rows DROP CONSTRAINT state_rows_kind_check;
ALTER TABLE state_rows ADD CONSTRAINT state_rows_kind_check
    CHECK (kind IN ('issue', 'change', 'feature', 'train', 'repo', 'switch', 'quota', 'ci-rate', 'cost-notice', 'halt', 'verify', 'acceptance'));
