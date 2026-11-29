-- Adds the 'recipe' state row kind: a repository's inner-loop recipe, the build and test steps a coder runs before it
-- pushes (WI-31, AGT-8). Additive: it only widens the kind CHECK, so every existing row still satisfies it. The
-- constraint keeps the name PostgreSQL gave it in 0001.
ALTER TABLE state_rows DROP CONSTRAINT state_rows_kind_check;
ALTER TABLE state_rows ADD CONSTRAINT state_rows_kind_check
    CHECK (kind IN ('issue', 'change', 'feature', 'train', 'repo', 'switch', 'quota', 'ci-rate', 'cost-notice', 'halt', 'verify', 'acceptance', 'recipe'));
