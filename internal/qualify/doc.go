// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package qualify is the qualification suite and its grader (NFR-2, RUN-6, INT-2). The suite has positive and negative
// cases for every catalog template. A case names a fixture repository, a prompt and assertions about what the agent
// did and answered. An [Executor] runs a case in a sandbox and reports an [Observation]; [Grade] checks it; [Qualify]
// runs every case of a template for one role of a candidate install config and signs the install.QualificationRecord an install admits.
//
// The production Executor, which launches the role in a qualification mode, is not part of this package (WI-28a,
// WI-30). Everything an Executor reports is untrusted input (SEC-1): grading bounds it and never panics. See
// docs/design/catalog.md.
package qualify
