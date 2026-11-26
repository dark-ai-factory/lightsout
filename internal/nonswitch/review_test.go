// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/shape"
)

const (
	repo    = forge.RepoID("acme/app")
	head    = "1111111111111111111111111111111111111111"
	cand    = "cccccccccccccccccccccccccccccccccccccccc"
	base    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	changed = "db/migrations/001.sql"
	roleSec = "security-reviewer"
	rolePR  = "pr-reviewer"
)

var (
	now  = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	gref = contract.GateRef{ProducerID: "github-app:1", WorkflowID: "42/.github/workflows/v.yml", WorkflowRevision: head, CheckID: "unit"}
	oref = contract.GateRef{ProducerID: "github-app:1", WorkflowID: "42/.github/workflows/o.yml", WorkflowRevision: head, CheckID: "oracle"}
)

// fixture is one declared change at one head, with the inputs of nonswitch and of review.
type fixture struct {
	t    *testing.T
	eff  *contract.Effective
	in   nonswitch.Input
	hist nonswitch.History
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	tgt := gate.Target{Forge: "github", Repo: repo, PR: 7, HeadSHA: head, CandidateSHA: cand}
	decl := &nonswitch.Declaration{
		Change: "change-7", PR: 7, Category: nonswitch.CategorySchema, Rationale: "adds a column",
		Paths: []string{"db/migrations/**"}, Effects: []string{"orders gains a column"},
		Callers: []string{"svc-a", "svc-b"}, RolloutOrder: []string{"svc-b", "svc-a"},
		Recovery: nonswitch.Recovery{Kind: nonswitch.RecoveryRollback, Steps: []string{"drop the column"}},
	}
	h, err := nonswitch.History{}.Observe(decl)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{
		t: t,
		eff: &contract.Effective{
			Revision: "pol-1", InstallRevision: "inst-1",
			Reviewers:        []contract.Requirement{{Role: rolePR}, {Role: roleSec}},
			SecurityReviewer: roleSec,
			VerifyGates:      []contract.Obligation{{Gate: contract.Gate{GateRef: gref, Mandatory: true}}},
			Oracles:          []contract.OracleObligation{{Oracle: contract.Oracle{GateRef: oref, CaseManifest: contract.CaseManifest{SHA256: "m1"}}}},
			Paths:            []contract.PathPolicy{{Path: changed, Covered: true}},
		},
		in: nonswitch.Input{
			Change: "change-7", Target: tgt, BaselineSHA: base, Kind: oracle.KindTask, Issue: 12,
			Declaration: decl, History: h,
			Gate: gate.Decision{
				Target: tgt, PolicyRevision: "pol-1", InstallRevision: "inst-1", Disposition: gate.Pass,
				Obligations: []gate.ObligationResult{{Gate: gref, Mandatory: true, Disposition: gate.Pass, RunID: "1", RunAttempt: "1", JobID: "2"}},
			},
			Oracle: &oracle.Decision{
				Target: tgt, BaselineSHA: base, PolicyRevision: "pol-1", InstallRevision: "inst-1", Kind: oracle.KindTask, Issue: 12,
				Disposition: oracle.Pass,
				Oracles:     []oracle.Result{{Gate: oref, ManifestSHA256: "m1", Disposition: oracle.Pass, RunID: "3", RunAttempt: "1", JobID: "4"}},
			},
		},
		hist: h,
	}
}

// gap makes the oracle disclose a gap on the changed path.
func (f *fixture) gap(missing ...contract.Observable) {
	f.in.Oracle.Reasons = []oracle.Reason{oracle.ReasonOracleIncomplete}
	f.in.Oracle.Disposition = oracle.Blocked
	f.in.Oracle.Gaps = []oracle.Gap{{Path: changed, Missing: missing}}
}

func (f *fixture) decide() nonswitch.Decision {
	f.t.Helper()
	return nonswitch.Evaluate(f.eff, f.in)
}

// reviewTargets runs review.Evaluate on the approval data of d and returns its required approvals.
func (f *fixture) reviewTargets(d nonswitch.Decision) []authz.Target {
	f.t.Helper()
	if d.Approval == nil {
		f.t.Fatal("no approval data")
	}
	seed := sha256.Sum256([]byte("key"))
	priv := ed25519.NewKeyFromSeed(seed[:])
	pub := ed25519.PublicKey(priv[32:])
	gd := f.in.Gate
	snap := review.Snapshot{
		Manifests: map[string]review.Manifest{}, CoderSessions: []string{"coder"},
		NonSwitchable: d.Approval,
		ChangedPaths:  []review.ChangedPath{{Path: changed, Status: forge.FileAdded}},
		OwnerAreas:    [][]string{{changed}},
		Gate:          &gd, StateVersion: "sv-1", Complete: true,
	}
	cfg := review.Config{ReviewRounds: 3, VerifyAttempts: 3, VerifyTimeout: time.Hour, SizeGateID: shape.GateReviewBudget, PRReviewer: rolePR}
	keys := review.Keys{"k": review.Key{Pub: pub, Session: "s", Kind: review.KeyReviewer}}
	rd := review.Evaluate(f.eff, review.Target{Forge: "github", Repo: repo, PR: 7, Change: "PR_node7", HeadSHA: head}, snap, cfg, keys, now)
	if len(rd.RequiredApprovals) == 0 {
		f.t.Fatalf("review returned no required approvals: %+v", rd)
	}
	return rd.RequiredApprovals
}

func TestApproval_MatchesReviewRequiredApprovals(t *testing.T) { // PIP-9
	t.Parallel()
	f := newFixture(t)
	d := f.decide()
	if d.Record == nil {
		t.Fatalf("no record: %+v", d)
	}
	targets := f.reviewTargets(d)
	for _, tg := range targets {
		if tg.Operation != authz.OpApproveLightsOn {
			t.Errorf("operation = %s", tg.Operation)
		}
		if tg.Revision != d.Record.ApprovalRevision {
			t.Errorf("revision = %s, want the record's %s", tg.Revision, d.Record.ApprovalRevision)
		}
	}
	if len(targets) != 1 || len(targets[0].Paths) != 1 || targets[0].Paths[0] != changed {
		t.Errorf("targets = %+v", targets)
	}
}

type roles struct{}

func (roles) HasRole(_ context.Context, p authz.Principal, r authz.Role, _ authz.Target) (bool, error) {
	return p.ID == "42" && r == authz.RoleCodeOwner, nil
}

type auditor struct{ n uint64 }

func (a *auditor) Append(context.Context, audit.Record) (audit.Entry, error) {
	a.n++
	return audit.Entry{Seq: a.n}, nil
}

type tx struct{ used map[string]bool }

func (x *tx) Consume(_ context.Context, id string) error {
	if x.used[id] {
		return authz.ErrReplayed
	}
	x.used[id] = true
	return nil
}

func (x *tx) Append(context.Context, audit.Record) (audit.Entry, error) {
	return audit.Entry{Seq: uint64(len(x.used))}, nil
}

func TestApproval_ReplayAcrossCoverageIsStale(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	az, err := authz.New(authz.Config{Forge: "github", InstallID: "inst-1"}, roles{}, &auditor{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	store := &tx{used: map[string]bool{}}
	n := 0
	// decision is the owner's decision on revision rev for target tg.
	decision := func(tg authz.Target, rev string) authz.Decision {
		n++
		return authz.Decision{
			ID: "evt-" + strconv.Itoa(n), Channel: authz.ChannelAPI,
			Principal:     authz.Principal{Forge: "github", ID: "42", Kind: authz.PrincipalUser},
			Authenticated: true, Location: authz.Location{Scope: tg.Scope, Subject: tg.Subject},
			Operation: tg.Operation, Revision: rev, Integrity: authz.IntegrityOriginal, Created: now,
		}
	}
	wantStale := func(err error) {
		t.Helper()
		var de *authz.DeniedError
		if !errors.As(err, &de) || de.Reason != authz.ReasonStale {
			t.Fatalf("err = %v, want a stale denial", err)
		}
	}
	f := newFixture(t)

	// R1: full coverage.
	d1 := f.decide()
	t1 := f.reviewTargets(d1)[0]
	r1 := t1.Revision
	if _, err := az.Authorize(t.Context(), store, decision(t1, r1), t1); err != nil {
		t.Fatalf("R1 decision: %v", err)
	}

	// R2: a queued-jobs gap at the same head and declaration.
	f.gap(contract.ObservableQueuedJobs)
	d2 := f.decide()
	t2 := f.reviewTargets(d2)[0]
	r2 := t2.Revision
	if r2 == r1 {
		t.Fatal("a coverage gap must change the revision")
	}
	wantStale(func() error { _, err := az.Authorize(t.Context(), store, decision(t2, r1), t2); return err }())
	if _, err := az.Authorize(t.Context(), store, decision(t2, r2), t2); err != nil {
		t.Fatalf("R2 decision: %v", err)
	}

	// R3: the gap moves to reads.
	f.gap(contract.ObservableReads)
	d3 := f.decide()
	t3 := f.reviewTargets(d3)[0]
	if t3.Revision == r1 || t3.Revision == r2 {
		t.Fatal("moving the gap must change the revision")
	}
	wantStale(func() error { _, err := az.Authorize(t.Context(), store, decision(t3, r2), t3); return err }())
	if _, err := az.Authorize(t.Context(), store, decision(t3, t3.Revision), t3); err != nil {
		t.Fatalf("R3 decision: %v", err)
	}

	// An errant side effect blocks even though a fresh approval would authorize.
	f.in.Oracle.Oracles = []oracle.Result{{Gate: oref, ManifestSHA256: "m1", Disposition: oracle.Blocked, Reason: oracle.ReasonDifference}}
	f.in.Oracle.Disposition = oracle.Blocked
	d4 := f.decide()
	if d4.Disposition != nonswitch.Blocked {
		t.Fatalf("disposition = %s, want blocked", d4.Disposition)
	}
	t4 := f.reviewTargets(d4)[0]
	if _, err := az.Authorize(t.Context(), store, decision(t4, t4.Revision), t4); err != nil {
		t.Fatalf("fresh approval of the blocked change: %v", err)
	}
	if d4.Disposition != nonswitch.Blocked {
		t.Error("an approval must not lift the block")
	}
}

func TestApproval_ReplayAcrossChangeIDIsStale(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	az, err := authz.New(authz.Config{Forge: "github", InstallID: "inst-1"}, roles{}, &auditor{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	store := &tx{used: map[string]bool{}}
	f := newFixture(t)
	t1 := f.reviewTargets(f.decide())[0]
	d1 := authz.Decision{
		ID: "evt-a", Channel: authz.ChannelAPI,
		Principal:     authz.Principal{Forge: "github", ID: "42", Kind: authz.PrincipalUser},
		Authenticated: true, Location: authz.Location{Scope: t1.Scope, Subject: t1.Subject},
		Operation: t1.Operation, Revision: t1.Revision, Integrity: authz.IntegrityOriginal, Created: now,
	}
	if _, err = az.Authorize(t.Context(), store, d1, t1); err != nil {
		t.Fatalf("original approval: %v", err)
	}

	// The same declaration is re-declared under another change ID for the same PR, generation and head.
	f.in.Change = "change-7b"
	f.in.Declaration.Change = "change-7b"
	f.in.History, err = nonswitch.History{}.Observe(f.in.Declaration)
	if err != nil {
		t.Fatal(err)
	}
	t2 := f.reviewTargets(f.decide())[0]
	if t2.Revision == t1.Revision {
		t.Fatal("the change ID must change the approval revision")
	}
	d2 := d1
	d2.ID = "evt-b" // the old approval, replayed against the new change
	var de *authz.DeniedError
	if _, err := az.Authorize(t.Context(), store, d2, t2); !errors.As(err, &de) || de.Reason != authz.ReasonStale {
		t.Fatalf("err = %v, want a stale denial", err)
	}
}
