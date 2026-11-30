// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package onboard drafts a repository's first contract from its CI configuration, CODEOWNERS and .gitattributes (CON-10).
//
// The draft is a proposal: a current owner sponsors it and activates it through the protected review path. Prepare only
// reads the repository at a full commit SHA and writes nothing.
//
// The mapping rule is the one docs/design/gates.md fixes. Only a caller job that uses a reusable workflow pinned at a
// full commit SHA can ever match a gate, because an in-repo workflow always runs at the candidate commit. Every value
// of a drafted gate (producer, workflow ID, revision, check ID) comes from the install config's gate registry, never
// from the repository, and a caller job that is not registered is reported, not drafted. See docs/design/onboard.md.
package onboard
