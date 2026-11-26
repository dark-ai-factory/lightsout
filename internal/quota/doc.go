// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package quota enforces the team quotas on concurrent agent sessions and gate-of-record CI runs (COST-2) and the
// per-change CI trigger rate limit (COST-3).
//
// State lives in two kinds of store rows, both changed only by compare-and-swap, so any number of factory
// instances share one ledger: a team's quota row (holders with fenced leases, and a FIFO queue of waiters) and one
// ci-rate row per (repo ID, factory change). See docs/design/quota.md.
package quota
