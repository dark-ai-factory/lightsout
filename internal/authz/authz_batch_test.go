// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package authz

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// batchReqs returns n valid owner-area requests with the given decision IDs, each on its own area path.
func batchReqs(ids ...string) []Request {
	reqs := make([]Request, 0, len(ids))
	for i, id := range ids {
		d, tg := caseFor(OpActivateContract)
		d.ID = id
		tg.Paths = []string{fmt.Sprintf("area-%d/", i)}
		reqs = append(reqs, Request{Decision: d, Target: tg})
	}
	return reqs
}

func wantPlainError(t *testing.T, err error) {
	t.Helper()
	if err == nil || errors.Is(err, ErrDenied) {
		t.Fatalf("err = %v, want a plain non-denial error", err)
	}
}

func TestAuthorizeAll_ConsumesSortedBeforeAppend(t *testing.T) { // SEC-10, CON-2
	t.Parallel()
	e := newEnv(t, Config{})
	e.allRoles()
	reqs := batchReqs("id-c", "id-a", "id-b")
	tx := e.store.Begin()
	grants, err := e.az.AuthorizeAll(t.Context(), tx, reqs)
	if err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{"consume:id-a", "consume:id-b", "consume:id-c", "append", "append", "append"}
	if diff := cmp.Diff(wantCalls, tx.calls); diff != "" {
		t.Errorf("call order (-want +got):\n%s", diff)
	}
	if len(grants) != 3 {
		t.Fatalf("%d grants, want 3", len(grants))
	}
	for i, g := range grants {
		if g.DecisionID != reqs[i].Decision.ID || !slices.Equal(g.Target.Paths, reqs[i].Target.Paths) {
			t.Errorf("grant %d = %+v, want decision %s and target %+v", i, g, reqs[i].Decision.ID, reqs[i].Target)
		}
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	es := e.granted(t)
	if len(es) != 3 {
		t.Fatalf("%d grant entries, want 3", len(es))
	}
	for i, en := range es {
		if en.Attrs["decision_id"] != reqs[i].Decision.ID {
			t.Errorf("entry %d decision_id = %q, want %q", i, en.Attrs["decision_id"], reqs[i].Decision.ID)
		}
	}
	if len(e.denied(t)) != 0 {
		t.Error("a denial was audited on success")
	}
}

func TestAuthorizeAll_DeniedRequestConsumesNothing(t *testing.T) { // SEC-10, SEC-11, CON-2
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(e *env, r *Request)
		reason Reason
	}{
		{"stale revision", func(_ *env, r *Request) { r.Decision.Revision = revB }, ReasonStale},
		{"no role", func(e *env, _ *Request) { e.roles.set(RoleContractOwner, false) }, ReasonNoRole},
		{"bot principal", func(_ *env, r *Request) { r.Decision.Principal.Kind = PrincipalBot }, ReasonNotAPerson},
		{"edited", func(_ *env, r *Request) { r.Decision.Integrity = IntegrityEdited }, ReasonEdited},
		{"wrong place", func(_ *env, r *Request) {
			r.Decision.Location.Scope = Scope{Kind: ScopeRepo, ID: repoB}
		}, ReasonWrongPlace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{})
			e.allRoles()
			reqs := batchReqs("id-a", "id-b", "id-c")
			// The second request fails. For no-role the role is revoked for everyone, so the first fails instead.
			tt.mutate(e, &reqs[1])
			tx := e.store.Begin()
			grants, err := e.az.AuthorizeAll(t.Context(), tx, reqs)
			wantDenied(t, err, tt.reason)
			if grants != nil {
				t.Errorf("grants = %v, want nil", grants)
			}
			if len(tx.calls) != 0 || tx.consumeCalls != 0 {
				t.Errorf("tx calls = %v, want none", tx.calls)
			}
			es := e.denied(t)
			if len(es) != 1 || es[0].Decision.Reason != string(tt.reason) {
				t.Errorf("denials = %+v, want one %q", es, tt.reason)
			}
		})
	}
}

func TestAuthorizeAll_RoleSourceErrorOnSecondRequest(t *testing.T) { // SEC-10: fail closed
	t.Parallel()
	e := newEnv(t, Config{})
	e.allRoles()
	cause := errors.New("directory unavailable")
	e.roles.hook = func(tg Target) {
		if slices.Equal(tg.Paths, []string{"area-1/"}) {
			e.roles.setErr(cause)
		}
	}
	tx := e.store.Begin()
	_, err := e.az.AuthorizeAll(t.Context(), tx, batchReqs("id-a", "id-b", "id-c"))
	wantDenied(t, err, ReasonRoleError)
	if !errors.Is(err, cause) {
		t.Error("cause not visible to the caller")
	}
	if len(tx.calls) != 0 {
		t.Errorf("tx calls = %v, want none", tx.calls)
	}
	if es := e.denied(t); len(es) != 1 || es[0].Decision.Reason != "role-error" {
		t.Errorf("denials = %+v", es)
	}
}

func TestAuthorizeAll_DuplicateDecisionID(t *testing.T) { // SEC-10, CON-2
	t.Parallel()
	e := newEnv(t, Config{})
	e.allRoles()
	tx := e.store.Begin()
	_, err := e.az.AuthorizeAll(t.Context(), tx, batchReqs("id-a", "id-b", "id-a"))
	wantDenied(t, err, ReasonReplayed)
	if len(tx.calls) != 0 {
		t.Errorf("tx calls = %v, want none", tx.calls)
	}
	if es := e.denied(t); len(es) != 1 || es[0].Decision.Reason != "replayed" {
		t.Errorf("denials = %+v", es)
	}
}

func TestAuthorizeAll_ConsumeReplayed(t *testing.T) { // SEC-6, SEC-10
	t.Parallel()
	e := newEnv(t, Config{})
	e.allRoles()
	e.store.consumed["id-b"] = true // consumed by an earlier, committed use
	tx := e.store.Begin()
	_, err := e.az.AuthorizeAll(t.Context(), tx, batchReqs("id-c", "id-b", "id-a"))
	wantDenied(t, err, ReasonReplayed)
	if slices.Contains(tx.calls, "append") {
		t.Errorf("tx calls = %v, want no append", tx.calls)
	}
	tx.Rollback()
	if e.store.isConsumed("id-a") {
		t.Error("id-a stayed consumed after rollback")
	}
	if es := e.denied(t); len(es) != 1 || es[0].Decision.Reason != "replayed" || es[0].Attrs["decision_id"] != "id-b" {
		t.Errorf("denials = %+v", es)
	}
}

func TestAuthorizeAll_AppendFailureIsNotDenial(t *testing.T) { // SEC-10, NFR-4
	t.Parallel()
	e := newEnv(t, Config{})
	e.allRoles()
	e.store.setFail(true)
	tx := e.store.Begin()
	_, err := e.az.AuthorizeAll(t.Context(), tx, batchReqs("id-a", "id-b"))
	wantPlainError(t, err)
	tx.Rollback()
	if e.store.isConsumed("id-a") || len(e.denied(t)) != 0 || len(e.granted(t)) != 0 {
		t.Error("evidence left behind by a failed batch")
	}
}

func TestAuthorizeAll_ConsumeErrorIsNotDenial(t *testing.T) { // SEC-10
	t.Parallel()
	e := newEnv(t, Config{})
	e.allRoles()
	_, err := e.az.AuthorizeAll(t.Context(), &consumeFails{fakeTx{s: e.store}}, batchReqs("id-a", "id-b"))
	wantPlainError(t, err)
	if len(e.denied(t)) != 0 {
		t.Error("a denial was audited")
	}
}

func TestAuthorizeAll_BadBatchShape(t *testing.T) { // SEC-10
	t.Parallel()
	ids := make([]string, MaxBatch+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%03d", i)
	}
	tests := []struct {
		name  string
		nilTx bool
		reqs  []Request
	}{
		{"empty", false, nil},
		{"nil tx", true, batchReqs("id-a")},
		{"over the cap", false, batchReqs(ids...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{})
			e.allRoles()
			tx := e.store.Begin()
			var arg Tx = tx
			if tt.nilTx {
				arg = nil
			}
			_, err := e.az.AuthorizeAll(t.Context(), arg, tt.reqs)
			wantPlainError(t, err)
			if len(tx.calls) != 0 || len(e.denied(t)) != 0 || e.roles.calls != 0 {
				t.Error("batch shape error consumed, audited or checked something")
			}
		})
	}
	t.Run("exactly the cap", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, Config{})
		e.allRoles()
		if _, err := e.az.AuthorizeAll(t.Context(), e.store.Begin(), batchReqs(ids[:MaxBatch]...)); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCheck_PassIsNotAGrant(t *testing.T) { // SEC-10, CON-2
	t.Parallel()
	e := newEnv(t, Config{})
	e.allRoles()
	d, tg := caseFor(OpActivateContract)
	if err := e.az.Check(t.Context(), d, tg); err != nil {
		t.Fatal(err)
	}
	if e.store.isConsumed(d.ID) || len(e.granted(t)) != 0 || len(e.denied(t)) != 0 {
		t.Error("Check consumed, granted or audited on a pass")
	}
	// A pass can be repeated, and the decision still authorizes afterwards.
	if err := e.az.Check(t.Context(), d, tg); err != nil {
		t.Fatal(err)
	}
	if _, err := e.authorize(t, d, tg); err != nil {
		t.Fatal(err)
	}
}

// denialCases mutates a valid scenarios-approval into each pre-consumption denial.
var denialCases = []struct {
	name   string
	mutate func(e *env, d *Decision, tg *Target)
	reason Reason
}{
	{"unauthenticated", func(_ *env, d *Decision, _ *Target) { d.Authenticated = false }, ReasonUnauthenticated},
	{"not a person", func(_ *env, d *Decision, _ *Target) { d.Principal.Kind = PrincipalBot }, ReasonNotAPerson},
	{"wrong operation", func(_ *env, d *Decision, _ *Target) { d.Operation = OpHalt }, ReasonWrongOperation},
	{"wrong place", func(_ *env, d *Decision, _ *Target) { d.Location.Scope.ID = repoB }, ReasonWrongPlace},
	{"malformed", func(_ *env, d *Decision, _ *Target) { d.ID = "" }, ReasonMalformed},
	{"stale", func(_ *env, d *Decision, _ *Target) { d.Revision = revB }, ReasonStale},
	{"edited", func(_ *env, d *Decision, _ *Target) { d.Integrity = IntegrityEdited }, ReasonEdited},
	{"quoted", func(_ *env, d *Decision, _ *Target) { d.Integrity = IntegrityQuoted }, ReasonQuoted},
	{"expired", func(_ *env, d *Decision, _ *Target) { d.Created = t0.Add(-48 * time.Hour) }, ReasonExpired},
	{"no role", func(e *env, _ *Decision, _ *Target) { e.roles.set(RoleIdeator, false) }, ReasonNoRole},
	{"role error", func(e *env, _ *Decision, _ *Target) { e.roles.setErr(errors.New("down")) }, ReasonRoleError},
}

func TestCheck_DenialsAuditedOnce(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	for _, tt := range denialCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{Expiry: map[Operation]time.Duration{OpApproveScenarios: time.Hour}})
			e.allRoles()
			d, tg := scenariosCase()
			tt.mutate(e, &d, &tg)
			err := e.az.Check(t.Context(), d, tg)
			wantDenied(t, err, tt.reason)
			if es := e.denied(t); len(es) != 1 || es[0].Decision.Reason != string(tt.reason) {
				t.Errorf("denials = %+v, want one %q", es, tt.reason)
			}
			if len(e.granted(t)) != 0 {
				t.Error("a grant was written")
			}
		})
	}
}

func TestCheck_RoleErrorShapeMatchesAuthorize(t *testing.T) { // SEC-10
	t.Parallel()
	e := newEnv(t, Config{})
	e.allRoles()
	cause := errors.New("directory unavailable")
	e.roles.setErr(cause)
	d, tg := scenariosCase()
	err := e.az.Check(t.Context(), d, tg)
	wantDenied(t, err, ReasonRoleError)
	if !errors.Is(err, cause) {
		t.Error("cause not visible to the caller")
	}
	_, aerr := e.authorize(t, d, tg)
	if got, want := strings.Contains(err.Error(), "check role"), strings.Contains(aerr.Error(), "check role"); got != want {
		t.Errorf("Check error %q differs in shape from Authorize error %q", err, aerr)
	}
}

func TestCheck_EquivalentToAuthorize(t *testing.T) { // SEC-10: the shared path can't drift
	t.Parallel()
	for _, tt := range denialCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{Expiry: map[Operation]time.Duration{OpApproveScenarios: time.Hour}})
			e.allRoles()
			d, tg := scenariosCase()
			tt.mutate(e, &d, &tg)
			var cde, ade *DeniedError
			if err := e.az.Check(t.Context(), d, tg); !errors.As(err, &cde) {
				t.Fatalf("Check err = %v, want a denial", err)
			}
			_, err := e.authorize(t, d, tg)
			if !errors.As(err, &ade) {
				t.Fatalf("Authorize err = %v, want a denial", err)
			}
			if cde.Reason != ade.Reason {
				t.Errorf("Check reason %q != Authorize reason %q", cde.Reason, ade.Reason)
			}
		})
	}
}
