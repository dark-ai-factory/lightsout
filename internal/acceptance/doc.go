// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package acceptance runs the approved private holdout suite against a feature that is merged, with the feature
// enabled, and decides whether the feature qualifies (PIP-3, PIP-15, SEC-11).
//
// The [Service] is the scheduler: it keeps a row per feature (state, repair budget, the run in flight), reads what
// verify recorded of each merge, picks a candidate commit, issues the run's grant, dispatches the runner and reads the
// result back. The [Runner] is the other half: it opens the suite for one attempt, drives the private tests and
// records only public data (scenario IDs and a symptom from a closed set). Nothing private reaches a log, an issue, an
// artifact or a prompt: the coder gets the public scenario ID, the expected outcome the approved scenario states, a
// fixed symptom text and the run reference, and nothing else.
//
// See docs/design/acceptance.md.
package acceptance
