// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package deployment parses the deployment manifest, the document that pins what an installation needs from its
// cluster and every artifact it deploys, and verifies an install config and a mirror against it (RUN-1, NFR-8).
//
// [Parse] reads untrusted YAML with the same bounded pipeline as the install config: [yamlsafe], the embedded
// schema, a strict decode and then the semantic rules in docs/design/deployment.md. A [Manifest] is immutable.
//
// [Verify] resolves the manifest an install config pins from a [Mirror], re-hashes it and every component it lists,
// checks every role's pins against it and every role's qualification record, and returns the problems it found. A
// [Verified] result, the input of the bill of materials, exists only when there were none. The mirror is untrusted
// (SEC-1): everything it returns is re-hashed and size-bounded, so a hostile mirror can only deny.
package deployment
