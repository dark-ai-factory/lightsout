// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package dogfood is the WI-40 testbed: it runs a local `factory serve` against dark-ai-factory/lightsout itself,
// forwards the factory App's webhook deliveries to it, turns on a merge queue for main with lightsout/verify
// advisory, and probes what GitHub answers for a queued pull request.
//
// It is development tooling. It acts as the repository owner through the gh CLI and as the two Apps through their
// keys, it is never the install path or the factory harness (SEC-9), and it is not part of the offline bill of
// materials (NFR-8). Every change it makes to the repository goes through [Guard] and is recorded in the [Ledger]
// before it happens, so it can be undone.
package dogfood
