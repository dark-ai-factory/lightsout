// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package intake is the intake state machine on GitHub issues (INT-1, INT-2, INT-3, INT-8, INT-11, INT-12).
//
// An issue becomes a row of kind issue keyed by its node ID. The row binds the ideator (the issue's author, when a
// person with enough access), tracks the refinement conversation, holds the open proposal and, once the ideator
// confirms, the classification or the split. Everything is re-read from the forge at execution time: a webhook only
// says "re-read issue N" ([Service.RereadIssue], a [loop.IssueRereader]), and a command is authorized against the
// current identity, the exact proposal revision and the live repository permission ([Service.HandleIssueCommand],
// a [loop.IssueHandler]). The design is docs/design/intake.md.
package intake
