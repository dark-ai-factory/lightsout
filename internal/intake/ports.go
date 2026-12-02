// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"

	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

// ReplanNote is one pending request to plan again, as the spec writer sees it. Its text is untrusted.
type ReplanNote struct {
	Role      string
	Principal string
	Kind      string
	PR        string
	GateID    string
	Reason    string
}

// PlanRequest asks the spec writer for a plan, or for a new one. Key identifies the request, so a writer that sees it
// twice does the work once.
type PlanRequest struct {
	Key    string
	Repo   forge.RepoID
	Number int
	NodeID string
	// Round grows with every request for a new plan.
	Round                  int
	ClassificationRevision string
	ScenarioRevision       string
	// Scenarios are the approved scenarios of a feature, ScenarioIDs their IDs.
	ScenarioIDs []string
	Scenarios   []specplan.Scenario
	// Kind is feature, task or fix. SwitchKey is the key the feature already has (fixed across replans), "" before the
	// first plan of a feature, when the writer proposes one through PlanDraft.SwitchID; a task or fix is keyed by its
	// issue.
	Kind      string
	SwitchKey string
	// PreviousPlanRevision is the revision of the plan being replaced, "" for the first.
	PreviousPlanRevision string
	// Requests are the pending requests to replan, with the reasons their requesters gave.
	Requests []ReplanNote
	// Fix is the recorded fix a fix is planned for (INT-17), nil for a feature or a task. It is a copy.
	Fix *FixPlanInput
}

// FixPlanInput is what the spec writer plans a fix from: the record QE made, authorized against the owner's policy,
// and its one visible scenario. The text in it is untrusted (SEC-1).
type FixPlanInput struct {
	Revision string
	Scenario specplan.Scenario
	Record   fix.Record
}

// SpecWriter starts the writing of a plan. The writer answers by calling [Service.SubmitPlan]. It must be idempotent on
// PlanRequest.Key.
type SpecWriter interface {
	RequestPlan(ctx context.Context, req PlanRequest) error
}

// SwitchCatalog lists the switch keys a repository already has, from its flag definitions (FLG-1). A key that is
// taken there is never minted again, whatever its case.
type SwitchCatalog interface {
	Keys(ctx context.Context, repo forge.RepoID) ([]string, error)
}

// SpecCommit is what [SpecCommitter.CommitSpec] writes.
type SpecCommit struct {
	// Key is "spec/<feature node>/<plan revision>".
	Key         string
	Repo        forge.RepoID
	FeatureNode string
	Number      int
	// SwitchKey is the feature's key, or issue-<n> for a task or fix.
	SwitchKey        string
	PlanRevision     string
	ScenarioRevision string
	// SuiteHead is the raw content address of the private holdout suite's head at the time, "" for a task or fix. A
	// committer must never write it to the forge, a commit message, a trailer or a file (SEC-11): use no suite
	// identifier, or the public holdout HeadNumber.
	SuiteHead string
	Files     []forge.FileWrite
}

// SpecRef is where a spec was committed.
type SpecRef struct {
	Ref string
	SHA string
}

// SpecCommitter commits the spec of a plan revision to the repository (INT-5).
//
// CommitSpec is idempotent on SpecCommit.Key ("spec/<node>/<planRevision>"): a retry, after a crash or a lost
// answer, returns the same [SpecRef]. It writes only to the ref [specplan.SpecRef] names for the key and the plan
// revision, and never moves a ref another revision wrote, so a slow hand-off of an old revision can not change what a
// newer one committed. The production committer is WI-20a.
type SpecCommitter interface {
	CommitSpec(ctx context.Context, c SpecCommit) (SpecRef, error)
}

// Holdouts reports the hand-off state of a suite (INT-9). [HoldoutView] adapts a [holdout.Store].
type Holdouts interface {
	Status(ctx context.Context, suite holdout.SuiteID) (holdout.SuiteStatus, error)
}

// HoldoutView is [Holdouts] over a holdout store, presenting the credential of the factory's scheduler.
type HoldoutView struct {
	Store      *holdout.Store
	Credential holdout.Credential
}

// Status implements [Holdouts].
func (h HoldoutView) Status(ctx context.Context, suite holdout.SuiteID) (holdout.SuiteStatus, error) {
	return h.Store.Status(ctx, h.Credential, suite) //nolint:wrapcheck // the store's errors are already wrapped
}
