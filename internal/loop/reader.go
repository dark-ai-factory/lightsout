// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// Reader is the part of the forge the loop re-reads authoritative objects through. [forge.IssueReader] adapters
// and the forge fake satisfy it. Events are hints and never authority (NFR-5): everything the loop acts on comes
// from these calls, made at execution time.
type Reader interface {
	// GetComment re-reads one comment, including its author and current edit state. A deleted comment is
	// [forge.ErrNotFound].
	GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error)
	// GetIssue re-reads one issue by number. Its NodeID is the stable key of the store row.
	GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error)
}
