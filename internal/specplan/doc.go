// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package specplan is the data model of the spec writer's plan and of the QE scenarios it covers (INT-4, INT-5,
// INT-14, INT-16, INT-21, FLG-1, COST-1). The package is pure: it does no I/O, reads no clock and authorizes nothing.
//
// A [Plan] is untrusted input (SEC-1), written by a model. [Validate] fails closed with a typed [*Error] that names the
// field and never echoes a value. [Ready] and [ReadyForAcceptance] read the dependency graph, [CheckSwitchIntroduction]
// judges the switch a pull request introduces against the plan, [PlanRevision] binds a plan to its feature and
// sequence number, and [SpecFiles] renders what the factory commits to the repository. Every string rendered is escaped
// with internal/markdown. The service that records plans is internal/intake; the design is docs/design/specplan.md.
package specplan
