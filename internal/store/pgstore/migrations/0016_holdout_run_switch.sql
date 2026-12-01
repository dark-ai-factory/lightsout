-- Persists the feature switch key and the canonical switch configuration with each acceptance run (WI-24cj, PIP-3,
-- NFR-4). The key is what OpenPinned pins (SEC-10, PIP-15); the config is the versioned canonical JSON the run was
-- granted with, so an auditor reads what ran. Both are public data. The bounds equal holdout.maxFieldBytes and
-- holdout.MaxSwitchConfigBytes; the Go side owns the content checks.
-- holdout_runs stays insert-only: the append-only triggers of 0006 and the grants are unchanged. A constant default
-- rewrites no rows, and row triggers do not fire on ALTER TABLE. There is no backfill, because acceptance is not
-- wired into serve yet (WI-24b), so no production runs exist. A legacy row loads with empty values: OpenPinned
-- refuses it as "pins", and a retry IssueGrant on it is a hard error. That is acceptable only because no such rows exist.
ALTER TABLE holdout_runs
    ADD COLUMN switch_key    text NOT NULL DEFAULT '' CHECK (octet_length(switch_key) <= 256),
    ADD COLUMN switch_config text NOT NULL DEFAULT '' CHECK (octet_length(switch_config) <= 16384);
