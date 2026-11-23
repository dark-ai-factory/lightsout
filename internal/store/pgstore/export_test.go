// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

// DirtySubjectsQuery exposes the repair scan's SQL to the external tests, which EXPLAIN it.
func DirtySubjectsQuery() string { return dirtySubjectsQuery() }
