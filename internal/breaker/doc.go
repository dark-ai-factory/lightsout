// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package breaker is the per-change circuit breaker (COST-4, COST-7). It is a library: nothing in production calls
// it yet.
//
// A change trips when its agent fails the same gate of record N times in a row (COST-4), when K settled heads pass
// no newly passing gate, or when the feature's spend passes F times its plan estimate (COST-7). N, K and F come from
// the install timers, read fresh on every call. A trip is terminal: only the contract owner's resume command clears
// it. A tripped change is stopped (a [Stopper]) and escalated (a [Pager], deferred while the installation is halted).
//
// The state is one store row per change. The counting rules are pure functions in step.go, so every trip is
// decided and audited in the transaction that moves the counters. See docs/design/breaker.md.
package breaker
