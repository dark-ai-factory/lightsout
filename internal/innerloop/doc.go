// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package innerloop keeps the repository recipes a coder uses for its inner loop (AGT-1, AGT-8).
//
// A recipe is advisory. It tells a coder how to build and test a repository in its own sandbox before it pushes, so
// the coder finds failures early and spends fewer CI minutes. A recipe result is never a gate result: it is not a check,
// a status or evidence for any gate, and nothing that decides a merge reads this package. The boundary test
// (TestInnerLoopNeverAGate) allows only internal/coder and cmd/ to import it, and forbids it and the coder to import the
// gate, verify, union and GitHub packages.
//
// A recipe is accepted only after a session reproduced it at a SHA whose CI run was green, recently, on the recipe's
// branch (AGT-8). Gate-of-record CI stays the only authority for merging.
package innerloop
