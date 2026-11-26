// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package halt is the installation's halt and resume (SEC-6).
//
// The halt state is one store row (kind "halt") whose current revision is derived from the installation, a random
// epoch and a generation counter that every transition increments: odd generations are halted. A halt or resume
// command binds to that revision, so it is valid for exactly one state: a replay, a command for an earlier halt and
// a command posted while the installation is in the wrong state are all denied and audited by authz.
//
// The Gate reads the row and fences queued loop work, agent sessions (through [Fencer]s) and, through a hook for
// WI-18, merges. See docs/design/halt.md.
package halt
