// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package candidate builds the immutable candidate manifest (PIP-14): one pinned description of what would be
// released. It pins the source commit, the customer CI artifact digest, the effective policy revision, the
// release defaults, the complete resolved flag values and the dependencies between flags. A change to any pinned
// input is a new manifest with a new ID, so a result recorded for one manifest never counts for another.
//
// The package is pure. It reads a source tree and verifies an artifact through interfaces it defines, and it
// does no HTTP, storage, audit or clock work. [Build] rejects what PIP-14 forbids: an artifact whose source and
// digest are not verified, a flag without a value, an unsatisfied dependency, and (with [Qualify]) a failing
// exact configuration. Repository content is untrusted (SEC-1), so every repository-derived string in an error
// is quoted.
package candidate
