// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package verify is the verify orchestrator (WI-18): it decides, for each member of a merge group, whether the
// factory may publish the pass that lets the forge's merge queue merge it, and it is the only writer of that pass
// (PIP-1, PIP-2, SEC-2). The pure parts (the install check, the provenance trailers, the declaration, the verdict and
// its rendering) are in this file's siblings; the I/O parts gather evidence, decide and publish in two phases, an
// intent and a publish, that re-check everything between them. See docs/design/verify.md.
package verify
