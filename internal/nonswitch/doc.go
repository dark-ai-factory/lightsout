// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package nonswitch decides the gates of a non-switchable change (PIP-9): a schema, data, proto, API, configuration
// or dependency change that cannot sit behind a feature switch. The plan declares it before merge. Verify isolates
// it (INT-18, through [Declaration.Isolation]) and an owner approves the exact head, effects, coverage gap and
// recovery plan with a lights-on approval.
//
// The package is pure and authorizes nothing: it does no I/O, reads no clock and makes no forge call. [Evaluate]
// judges the declaration, the gate decision and the oracle decision, and returns a [review.Approval] for
// [review.Snapshot].NonSwitchable and a [Record] for the audit trail. WI-18 authorizes the targets that
// [review.Evaluate] returns (authz.OpApproveLightsOn, one per owner area) at execution time, in the merge
// transaction. Nothing here can satisfy them.
//
// Every string in a [Decision], [Declaration] or [Record] is raw, untrusted text: the declaration is plan data,
// and a path, effect or caller can carry markup, control characters or bidi overrides. Escape it before it reaches a
// check run, comment or log. See docs/design/nonswitch.md.
package nonswitch
