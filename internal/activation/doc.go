// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package activation activates contracts and the protected policy path (CON-2, CON-6, CON-10).
//
// A protected change (contract files, CODEOWNERS and the install's protected patterns) is a proposal, never a
// product change. The previously trusted policy governs it: classification, validation, ownership and gate evidence
// all come from the active revision, never from the proposal. Approval and merge are separate steps, and a
// proposal changes nothing until the forge reports that the approved head landed and the landed protected files
// match what was approved.
//
// [Activator.Prepare] reads and computes a [Plan]. [Activator.HandleChangeCommand] is the intake of an owner's
// approval comment (it implements [loop.ChangeHandler]), [Activator.Approve] is the execution step that authorizes
// every pending approval together with the state change, and [Activator.Observe] adopts the landed policy. The
// transitions return a function for the caller to run in its store transaction, so the caller owns commit and
// rollback. The design is docs/design/activation.md.
package activation
