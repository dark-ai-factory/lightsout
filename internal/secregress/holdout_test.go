// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

const (
	canary   = "CANARY-PRIVATE-7f3a"
	intentV1 = "intent-1"
	// secretCanary is carried by the credentials the acceptance service issues: a credential is a secret and must be on
	// no surface (SEC-11, SEC-3).
	secretCanary = "SECRET-CANARY-9d2e"
)

// privateStrings are fragments that appear only in private holdout data: the canary, and the shapes of the private
// file paths, entry names and case IDs.
var privateStrings = []string{canary, "tests/", "fixtures/", "entry-", "priv-"}

// workloads stands in for the WI-30 verifier: it maps a credential to the workload it was issued to. The coder,
// reviewer and CI credentials hold the suite's own repository and assignment, which is the worst case for them.
type workloads struct {
	repo, other forge.RepoID
	suite       holdout.SuiteID
}

func (v workloads) Verify(_ context.Context, c holdout.Credential) (holdout.Workload, error) {
	// A credential is "<kind>[:<assignment>][:<secret>]": the secret part is what the credential's holder keeps secret.
	// An assignment may hold colons itself.
	kind, rest, _ := strings.Cut(string(c), ":")
	asg := strings.TrimSuffix(rest, ":"+secretCanary)
	switch kind {
	case "runner":
		return holdout.Workload{Role: holdout.RoleAcceptanceRunner, Repo: v.repo, Principal: "runner", Session: "s-" + asg, Assignment: asg}, nil
	case "coder-runner": // a coder that borrowed a runner's assignment
		return holdout.Workload{Role: "coder", Repo: v.repo, Principal: "coder", Session: "s-c-" + asg, Assignment: asg}, nil
	case "scheduler":
		return holdout.Workload{Role: holdout.RoleAcceptanceScheduler, Repo: v.repo, Principal: "acceptance-scheduler", Session: "s-sch"}, nil
	}
	switch c {
	case "qe":
		return holdout.Workload{Role: holdout.RoleQE, Repo: v.repo, Assignment: v.suite.Assignment(), Principal: "qe-agent", Session: "s-qe"}, nil
	case "qe-other-repo":
		return holdout.Workload{Role: holdout.RoleQE, Repo: v.other, Assignment: v.suite.Assignment(), Principal: "qe-agent", Session: "s-qe2"}, nil
	case "reviewer":
		return holdout.Workload{Role: holdout.RoleScenarioReviewer, Repo: v.repo, Assignment: v.suite.Assignment(), Principal: "rev-agent", Session: "s-rev"}, nil
	case "coder", "pr-reviewer", "ci":
		return holdout.Workload{Role: holdout.Role(c), Repo: v.repo, Assignment: v.suite.Assignment(), Principal: string(c), Session: "s-" + string(c)}, nil
	}
	return holdout.Workload{}, errors.New("unverified")
}

// intents is a static approved intent.
type intents struct{ st holdout.IntentState }

func (i intents) Current(context.Context, holdout.SuiteID) (holdout.IntentState, error) {
	return i.st, nil
}

// newHoldoutStore is the real holdout store over the store's own backend: the in-memory one for the memstore and the
// durable one, without AllowNonDurable, for PostgreSQL. Its audit log is the store's denial chain.
func newHoldoutStore(t *testing.T, st store.Store, now func() time.Time, v holdout.Verifier, in holdout.IntentSource) *holdout.Store {
	t.Helper()
	log, err := audit.New(st.Denials(), now)
	if err != nil {
		t.Fatal(err)
	}
	cfg := holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       holdout.LayerCaps{"go": holdout.MaxScenarios, "go-integration": holdout.MaxScenarios, "cypress": holdout.MaxScenarios},
		Limits:          holdouttest.FixedLimits(holdout.BaseRevisionLimit),
		Halt:            running{}, Backend: memholdout.New(), Verifier: v, Intents: in, Issues: &holdouttest.Issues{}, Audit: log, Clock: now,
		GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	}
	if pg, ok := st.(*pgstore.Store); ok {
		cfg.Backend, cfg.AllowNonDurable = pg.Holdouts(), false
	}
	hs, err := holdout.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return hs
}

// canaryBundle is a QE bundle whose private bytes, case IDs and entry names carry the canary.
func canaryBundle(suite holdout.SuiteID) holdout.Bundle {
	return holdout.Bundle{
		Suite: suite, IntentRevision: intentV1,
		Scenarios: []holdout.Binding{
			{ScenarioID: "toggle", Layer: "go-integration", Entry: "entry-" + canary + "-a", Private: []string{"priv-" + canary + "-a1"}},
			{ScenarioID: "persist", Layer: "go-integration", Entry: "entry-" + canary + "-b", Private: []string{"priv-" + canary + "-b1"}},
		},
		Files: []holdout.File{
			{Path: "tests/" + canary + "_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package t // " + canary)},
			{Path: "fixtures/" + canary + ".json", Mode: 0o644, Kind: holdout.KindFixture, Bytes: []byte(`{"k":"` + canary + `"}`)},
		},
	}
}

// approveCanaryBundle has QE propose the canary bundle and the scenario reviewer approve it.
func approveCanaryBundle(t *testing.T, hs *holdout.Store, suite holdout.SuiteID) holdout.Revision {
	t.Helper()
	rev, err := hs.Propose(t.Context(), "qe", canaryBundle(suite))
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if _, err = hs.Review(t.Context(), "reviewer", holdout.ReviewRequest{Suite: suite, Revision: rev, IntentRevision: intentV1, Verdict: holdout.VerdictApprove}); err != nil {
		t.Fatalf("review: %v", err)
	}
	return rev
}

func publicScenarioIDs() []string { return []string{"persist", "toggle"} }

// scenarios are the approved public scenarios of the intent.
func scenarios() []specplan.Scenario {
	return []specplan.Scenario{
		{ID: "toggle", Title: "Toggle", Given: []string{"a user"}, When: []string{"they press it"}, Then: []string{"the page is dark"}},
		{ID: "persist", Title: "Persist", Given: []string{"dark is on"}, When: []string{"they reload"}, Then: []string{"the page is still dark"}},
	}
}

// denialCount is the number of entries of the store's denial chain.
func denialCount(t *testing.T, st store.Store) int {
	t.Helper()
	es, err := st.Denials().Read(t.Context(), 1, 100000)
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}

// Private holdout data reaches QE, the scenario reviewer and the runner of an issued grant, and nobody else; every
// refusal is audited and the audit trail holds nothing private (SEC-11, INT-6, AGT-2).
func TestSEC11_CoderCannotReadPrivateFixture(t *testing.T) { // SEC-11, INT-6, AGT-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		clock := storetest.NewClock()
		now := func() time.Time { return clock.Now().UTC() }
		st := mk(t, clock.Now)
		repo, other := forge.RepoID("fake:repo-1"), forge.RepoID("fake:repo-2")
		suite := holdout.SuiteID{Repo: repo, Issue: 7}
		hs := newHoldoutStore(t, st, now, workloads{repo: repo, other: other, suite: suite}, intents{holdout.IntentState{Approved: intentV1, ScenarioIDs: publicScenarioIDs()}})
		rev := approveCanaryBundle(t, hs, suite)
		rr := holdout.RunRecord{
			RunID: "run-1", Suite: suite, SuiteRevision: rev, IntentRevision: intentV1, CandidateSHA: strings.Repeat("a", 40),
			ArtifactDigest: "sha256:" + strings.Repeat("b", 64), SwitchConfigDigest: "sha256:" + strings.Repeat("c", 64), Assignment: "asg-1",
			SwitchKey: "dark-mode", SwitchConfig: `{"v":2}`,
		}
		if _, err := hs.IssueGrant(t.Context(), "scheduler", rr); err != nil {
			t.Fatalf("issue grant: %v", err)
		}

		// Positive control: QE reads its own suite, canary and all.
		view, err := hs.Read(t.Context(), "qe", suite, rev)
		if err != nil {
			t.Fatalf("QE read: %v", err)
		}
		if len(view.Bundle.Files) == 0 || !strings.Contains(string(view.Bundle.Files[0].Bytes), canary) {
			t.Fatalf("QE's read lost the private bytes: %+v", view.Bundle.Files)
		}

		for _, cred := range []holdout.Credential{"coder", "pr-reviewer", "ci", "qe-other-repo", "runner:asg-2", "coder-runner:asg-1"} {
			wantDenied(t, hs, st, cred, suite, rev)
		}
		wantNoPrivateDenials(t, st)

		// The denials burned nothing: the runner of the grant still opens it, once.
		if _, err = hs.Open(t.Context(), "runner:asg-1", "run-1", 1); err != nil {
			t.Errorf("the runner of the grant: %v", err)
		}
	})
}

// denialShape is what the denial chain must hold for a refused credential: the workload it was verified as, and the
// reason code of each call (internal/holdout's authorize and runnerStep).
type denialShape struct {
	principal string
	role      holdout.Role
	read      string
	status    string
	open      string
}

// shapes are the refusals of the credentials of TestSEC11_CoderCannotReadPrivateFixture.
var shapes = map[holdout.Credential]denialShape{
	"coder":              {"coder", "coder", "role", "role", "role"},
	"pr-reviewer":        {"pr-reviewer", "pr-reviewer", "role", "role", "role"},
	"ci":                 {"ci", "ci", "role", "role", "role"},
	"qe-other-repo":      {"qe-agent", holdout.RoleQE, "repo", "repo", "role"},
	"runner:asg-2":       {"runner", holdout.RoleAcceptanceRunner, "role", "role", "assignment"},
	"coder-runner:asg-1": {"coder", "coder", "role", "role", "role"},
}

// wantDenialEntry checks that the denial chain holds exactly one entry since before and that it is the denied decision
// of the operation by the workload, with the reason (internal/holdout deny).
func wantDenialEntry(t *testing.T, st store.Store, before int, op string, role holdout.Role, principal, reason string) {
	t.Helper()
	es, err := st.Denials().Read(t.Context(), 1, 100000)
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != before+1 {
		t.Errorf("%s by %s: %d new denial entries, want 1", op, principal, len(es)-before)
		return
	}
	e := es[len(es)-1]
	if e.Decision == nil {
		t.Errorf("%s by %s: the entry holds no decision: %+v", op, principal, e)
		return
	}
	if e.Outcome != string(audit.VerdictDenied) || e.Action != audit.ActionDecision || e.Target != "holdout."+op ||
		e.Actor.ID != principal || e.Actor.Kind != audit.ActorAgent {
		t.Errorf("%s by %s: entry outcome %q action %q target %q actor %+v", op, principal, e.Outcome, e.Action, e.Target, e.Actor)
	}
	if d := e.Decision; d.Verdict != audit.VerdictDenied || d.Operation != "holdout."+op || d.Role != string(role) || d.Reason != reason {
		t.Errorf("%s by %s: decision %+v, want denied holdout.%s role %s reason %s", op, principal, d, op, role, reason)
	}
}

// wantDenied checks that the credential is refused the suite's private read, its status, the run's grant and the release of an attempt, that each
// refusal is a bare ErrDenied with no private text, and that each leaves one entry in the denial chain: the denied
// decision of the right operation by the credential's own principal, with the right reason.
func wantDenied(t *testing.T, hs *holdout.Store, st store.Store, cred holdout.Credential, suite holdout.SuiteID, rev holdout.Revision) {
	t.Helper()
	shape, ok := shapes[cred]
	if !ok {
		t.Fatalf("no expected denial shape for %s", cred)
	}
	calls := []struct {
		name   string
		reason string
		call   func() error
	}{
		{"read", shape.read, func() error { _, err := hs.Read(t.Context(), cred, suite, rev); return err }},
		{"status", shape.status, func() error { _, err := hs.Status(t.Context(), cred, suite); return err }},
		{"open", shape.open, func() error { _, err := hs.Open(t.Context(), cred, "run-1", 1); return err }},
		{"open-pinned", shape.open, func() error { _, err := hs.OpenPinned(t.Context(), cred, "run-1", 1, holdout.JobPins{}); return err }},
		{"release-attempt", shape.open, func() error {
			return hs.ReleaseAttempt(t.Context(), cred, "run-1", 1, holdout.ReleaseFenced) // PIP-15, SEC-10
		}},
	}
	for _, c := range calls {
		before := denialCount(t, st)
		err := c.call()
		if !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s by %s: err = %v, want ErrDenied", c.name, cred, err)
			continue
		}
		wantDenialEntry(t, st, before, strings.TrimSuffix(c.name, "-pinned"), shape.role, shape.principal, c.reason)
		for _, secret := range privateStrings {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s by %s: the error contains %q: %v", c.name, cred, secret, err)
			}
		}
	}
}

// wantNoPrivateDenials checks that no entry of the denial chain holds a private string.
func wantNoPrivateDenials(t *testing.T, st store.Store) {
	t.Helper()
	es, err := st.Denials().Read(t.Context(), 1, 100000)
	if err != nil {
		t.Fatal(err)
	}
	for i := range es {
		text := fmt.Sprintf("%+v", &es[i])
		for _, secret := range privateStrings {
			if strings.Contains(text, secret) {
				t.Errorf("denial entry %d contains %q: %s", i, secret, text)
			}
		}
	}
}
