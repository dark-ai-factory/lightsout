// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// auditorTarget is the target of the record of a ruleset auditor read.
const auditorTarget = "ruleset-auditor:branch-rules"

// AuditedRules wraps the ruleset auditor's reader (#25). Each BranchRules call first appends an
// [audit.ActionPrivilegedRead] record on the repository branch, in a transaction of its own, and reads only when the
// append succeeded: a read that cannot be audited is not made (SEC-2).
type AuditedRules struct {
	store    store.Store
	inner    forge.RulesReader
	actor    string
	template string
}

// NewAuditedRules wraps inner. actor is the factory's workload identity and template its build version.
func NewAuditedRules(s store.Store, inner forge.RulesReader, actor, template string) *AuditedRules {
	return &AuditedRules{store: s, inner: inner, actor: actor, template: template}
}

// BranchRules implements [forge.RulesReader].
func (a *AuditedRules) BranchRules(ctx context.Context, repo forge.RepoID, branch string) (forge.BranchRules, error) {
	rec := audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: a.actor},
		TemplateVersion: a.template,
		Subject:         audit.Subject{Kind: audit.SubjectRepo, Repo: string(repo), ID: branch},
		Action:          audit.ActionPrivilegedRead,
		Target:          auditorTarget,
		Outcome:         "attempted",
	}
	err := a.store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		_, aerr := tx.Append(ctx, rec)
		return aerr
	})
	if err != nil {
		return forge.BranchRules{}, fmt.Errorf("audit the ruleset read: %w", err)
	}
	rules, err := a.inner.BranchRules(ctx, repo, branch)
	if err != nil {
		return forge.BranchRules{}, fmt.Errorf("read branch rules: %w", err)
	}
	return rules, nil
}
