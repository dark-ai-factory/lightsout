// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package shape decides the change-level gates of one merge-group member: protected paths (CON-6), path access
// (CON-7), the shape rules (INT-18) and the soft review budget (INT-19). See docs/design/shape.md.
//
// There are two layers. [Collect] does all the I/O: it checks that the candidate really is the member's candidate,
// reads the changed files, resolves them under the trusted policy and gathers the evidence the gates need into an
// opaque [Snapshot]. [Evaluate] is pure: it turns a snapshot and the plan's item into a [Decision] with one [Result]
// per gate. Nothing here authorizes anything: a needs-authorization decision lists the approvals that the merge
// transaction must authorize (WI-18).
//
// Paths and reasons in a snapshot and a decision are raw repository text. A consumer that writes them to a comment,
// a check run or a log must escape them first.
package shape
