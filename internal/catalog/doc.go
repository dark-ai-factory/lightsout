// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package catalog is the factory's catalog of agent templates (AGD-1, AGD-3): the ten v1 roles, each a definition
// (stage, whether it may block, class, the permissions it may hold) and the instructions text the launcher gives its
// sessions. A template is identified by the SHA-256 digest of its canonical blob, which an install config pins in each
// role's profile (NFR-2), so changing a template's instructions changes the digest and invalidates the qualification of
// every role on it. See docs/design/catalog.md.
//
// The templates are embedded and parsed strictly: they are repository content, so they go through the same untrusted
// input pipeline as any other file (SEC-1).
package catalog
