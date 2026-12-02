// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package holdouttest is the holdout Store scenario suite: the tests of [holdout.Store] (authorization, the
// lifecycle, freeze and correction rules, run results, halt and audit routing) written against a backend
// factory and an audit source instead of one backend. Run it from the package of any [holdout.Backend] that can
// back a Store: memholdout runs it in package holdout and pgstore runs it under the runtime role. It checks the
// Store over the backend, as backendtest checks the backend alone, and it is not part of a production binary.
package holdouttest
