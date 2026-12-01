// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package candidates is the production [acceptance.Candidates]: it picks the commit Acceptance runs against (PIP-3).
//
// The [Picker] finds the newest feature merge, then the earliest default-branch commit that contains it and has a
// verified artifact and a switch that can be served on. [acceptance.SwitchConfig] (format v2) is the pinned
// configuration the candidate is run with: the feature switch served on, and every other flag as the tree defines it.
// The picker returns its canonical text with the digest, and the factory's driver re-derives it with [SwitchConfigAt]
// and requires the same bytes, so a job cannot name one configuration and run another.
//
// The picker remembers definitive git-ancestry answers (commits are immutable) in a bounded cache; qualification reads
// (artifact claim, verifier, tree) and the listing of commits after the newest merge are not cached.
//
// Everything the package reads from the forge is untrusted (SEC-1). It never logs tree content, a claim or forge error
// text: its logs use fixed messages only. The errors it returns wrap port errors with %w so callers can branch with
// errors.Is; callers must not log their text, and the loop logs only the error type.
package candidates
