// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package fix is the data model and the authorization of an unflagged Fix (INT-17, INT-10). The package is pure: it
// does no I/O, reads no clock and keeps no state.
//
// QE writes a [Record] for a Fix: the report, the callers that rely on the old behavior, the correction, the
// reproducer test and the oracle deltas the correction causes. The record is untrusted input (SEC-1): [Decode] and
// [Record.Validate] fail closed with a typed [*Error] that never echoes a value. [Authorize] checks the record against
// the current effective contract: the owner's authority is the contract field fixes.unflagged, narrow-only down the
// tree, and fixes.requireSwitch forces a switched Feature. An authorized record becomes an oracle.FixAuthorization,
// re-derived every time it is needed and never cached. [EvaluateReproducer] checks the harness-signed report that
// the reproducer fails on the baseline and passes on the candidate, bound to the oracle comparison. [Reroute] says
// when a refusal or a difference should send the change back to classification. The design is docs/design/fixes.md.
package fix
