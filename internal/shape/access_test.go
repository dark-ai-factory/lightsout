// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
)

func TestPathAccess_AllWritablePasses(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	d := r.eval(r.edit(put("svc/a/main.go", "package a // x\n"), put("svc/a/new.go", "package a\n")))
	d.want(t, GatePathAccess, Pass, ReasonNone)
	if d.Disposition != Pass || len(d.RequiredApprovals) != 0 {
		t.Errorf("decision = %s, approvals %v: %+v", d.Disposition, d.RequiredApprovals, d.Results)
	}
}

func TestPathAccess_MixedWritableAndReadOnlyFails(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	d := r.eval(r.edit(put("svc/a/main.go", "package a // x\n"), put("api/billing/spec.yml", "openapi: 4\n")))
	res := d.want(t, GatePathAccess, Blocked, ReasonMixedAccess)
	if diff := cmp.Diff([]string{"api/billing/spec.yml"}, res.Paths); diff != "" {
		t.Errorf("paths (-want +got):\n%s", diff)
	}
	if d.Disposition != Blocked || len(d.RequiredApprovals) != 0 {
		t.Errorf("decision = %s with approvals %v: a mixed change must not ask for an approval", d.Disposition, d.RequiredApprovals)
	}
}

func TestPathAccess_AllReadOnlyNeedsOwnerApproval(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	s := r.snap(r.edit(put("api/billing/spec.yml", "openapi: 4\n"), put("api/other/spec.yml", "openapi: 4\n"), put("api/other/more.yml", "x\n")))
	d := Evaluate(s, nil)
	res := d.want(t, GatePathAccess, NeedsAuthorization, ReasonPathException)
	if diff := cmp.Diff([]string{"api/billing/spec.yml", "api/other/more.yml", "api/other/spec.yml"}, res.Paths); diff != "" {
		t.Errorf("paths (-want +got):\n%s", diff)
	}
	if d.Disposition != NeedsAuthorization {
		t.Fatalf("decision = %s, want needs-authorization (never pass)", d.Disposition)
	}
	subject := audit.Subject{Kind: audit.SubjectChange, Repo: string(r.repo), ID: changeNode}
	scope := authz.Scope{Kind: authz.ScopeRepo, ID: string(r.repo)}
	want := []authz.Target{
		// rule 1 is "* @carol", rule 4 is "/api/billing/ @bob": groups come in rule order.
		{Operation: authz.OpApprovePathException, Scope: scope, Subject: subject, Revision: s.exceptionRevision("rule:1", []string{"api/other/more.yml", "api/other/spec.yml"}), Paths: []string{"api/other/more.yml", "api/other/spec.yml"}},
		{Operation: authz.OpApprovePathException, Scope: scope, Subject: subject, Revision: s.exceptionRevision("rule:4", []string{"api/billing/spec.yml"}), Paths: []string{"api/billing/spec.yml"}},
	}
	if diff := cmp.Diff(want, d.RequiredApprovals); diff != "" {
		t.Errorf("RequiredApprovals (-want +got):\n%s", diff)
	}
	for _, tg := range d.RequiredApprovals {
		if len(tg.Revision) != 64 || strings.Trim(tg.Revision, "0123456789abcdef") != "" {
			t.Errorf("revision %q is not a lowercase hex SHA-256", tg.Revision)
		}
	}
	if diff := cmp.Diff(d, Evaluate(s, nil)); diff != "" {
		t.Errorf("Evaluate is not deterministic (-first +second):\n%s", diff)
	}
}

func TestPathAccess_ExceptionRevisionBindsEveryInput(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	tr := r.edit(put("api/billing/spec.yml", "openapi: 4\n"))
	rev := func(s *Snapshot) string {
		t.Helper()
		d := Evaluate(s, nil)
		if len(d.RequiredApprovals) != 1 {
			t.Fatalf("approvals = %v", d.RequiredApprovals)
		}
		return d.RequiredApprovals[0].Revision
	}
	base := r.snap(tr)
	want := rev(base)

	// The same input read again gives the same revision.
	in := r.change(tr)
	again, err := r.collect(in)
	if err != nil {
		t.Fatal(err)
	}
	first, err := r.collect(in)
	if err != nil {
		t.Fatal(err)
	}
	if rev(again) != rev(first) {
		t.Error("the revision is not deterministic for one input")
	}

	changes := map[string]func(Input, *rig) (Input, *rig){
		"pull request head": func(_ Input, r *rig) (Input, *rig) {
			in := r.change(tr)
			return in, r
		},
		"pull request number": func(in Input, r *rig) (Input, *rig) {
			in.PR = 8
			in.Group.Members[0].PR = 8
			return in, r
		},
		"change node": func(in Input, r *rig) (Input, *rig) { in.Change = "PR_node_2"; return in, r },
		"forge":       func(in Input, r *rig) (Input, *rig) { in.Forge = "other"; return in, r },
		"extra path in the group": func(_ Input, r *rig) (Input, *rig) {
			in := r.change(tr.clone().put("api/billing/extra.yml", "x\n"))
			return in, r
		},
		"another path": func(_ Input, r *rig) (Input, *rig) {
			in := r.change(r.edit(put("api/billing/other.yml", "x\n")))
			return in, r
		},
		"install revision": func(_ Input, _ *rig) (Input, *rig) {
			r2 := standard(t)
			b := baseline()
			b.InstallRevision = strings.Repeat("d", 40)
			r2.retrust(b)
			in := r2.change(r2.edit(put("api/billing/spec.yml", "openapi: 4\n")))
			return in, r2
		},
		"policy revision": func(_ Input, _ *rig) (Input, *rig) {
			r2 := newRigAt(t, newTree(baseFiles()), "another baseline")
			in := r2.change(r2.edit(put("api/billing/spec.yml", "openapi: 4\n")))
			return in, r2
		},
	}
	for name, mod := range changes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in2, r2 := mod(r.change(tr), r)
			s2, err := r2.collect(in2)
			if err != nil {
				t.Fatal(err)
			}
			if got := rev(s2); got == want {
				t.Errorf("revision did not change when the %s changed", name)
			}
		})
	}
}

func TestPathAccess_ReadOnlyWithoutOwnerFails(t *testing.T) { // CON-7
	t.Parallel()
	tests := []struct{ name, path string }{
		{"rule without owners", "api/open/spec.yml"},
		{"rule with only an email owner", "api/mail/spec.yml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := standard(t)
			d := r.eval(r.edit(put(tt.path, "x\n")))
			res := d.want(t, GatePathAccess, Blocked, ReasonNoPathOwner)
			if diff := cmp.Diff([]string{tt.path}, res.Paths); diff != "" {
				t.Errorf("paths (-want +got):\n%s", diff)
			}
			if len(d.RequiredApprovals) != 0 {
				t.Errorf("approvals = %v", d.RequiredApprovals)
			}
		})
	}
}

func TestPathAccess_OneUnownedPathBlocksTheWholeException(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	d := r.eval(r.edit(put("api/billing/spec.yml", "x\n"), put("api/open/spec.yml", "x\n")))
	d.want(t, GatePathAccess, Blocked, ReasonNoPathOwner)
	if d.Disposition != Blocked || len(d.RequiredApprovals) != 0 {
		t.Errorf("decision %s with approvals %v", d.Disposition, d.RequiredApprovals)
	}
}

func TestPathAccess_ForbiddenAndNotWritableFail(t *testing.T) { // CON-7
	t.Parallel()
	files := baseFiles()
	files["svc/c/.factory.yaml"] = contractHead + "paths:\n  writable: ['src/**']\n"
	files["deploy/x.yml"] = "x\n"
	r := newRig(t, newTree(files))
	tests := []struct {
		name   string
		mod    func(*tree)
		reason Reason
	}{
		{"forbidden path", put("deploy/x.yml", "y\n"), ReasonForbidden},
		{"path outside writable", put("svc/c/other.go", "y\n"), ReasonNotWritable},
		{"removal of a forbidden path", rm("deploy/x.yml"), ReasonForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := r.eval(r.edit(tt.mod))
			d.want(t, GatePathAccess, Blocked, tt.reason)
		})
	}
}

func TestPathAccess_UncoveredFails(t *testing.T) { // CON-7, CON-1
	t.Parallel()
	files := baseFiles()
	delete(files, ".factory.yaml")
	r := newRig(t, newTree(files))
	d := r.eval(r.edit(put("README.md", "x\n")))
	res := d.want(t, GatePathAccess, Blocked, ReasonUncovered)
	if diff := cmp.Diff([]string{"README.md"}, res.Paths); diff != "" {
		t.Errorf("paths (-want +got):\n%s", diff)
	}
}

func TestPathAccess_InvalidPathFails(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	// The forge never lists an invalid path, but an adapter could: Resolve must refuse it, never allow it.
	in := r.change(r.edit(put("svc/a/main.go", "x\n")))
	s, err := Collect(t.Context(), badPaths{r.fg, "svc/../deploy/x"}, in, r.trusted)
	if err != nil {
		t.Fatal(err)
	}
	d := Evaluate(s, nil)
	for _, g := range []string{GatePathAccess, GateOwnerArea, GateGeneratedSource} {
		d.want(t, g, Blocked, ReasonInvalidPath)
	}
	d.want(t, GateProtectedPath, Blocked, ReasonInvalidPath)
	d.want(t, GateReviewBudget, Blocked, ReasonBudgetUnknown)
	if d.Disposition != Blocked {
		t.Errorf("decision = %s", d.Disposition)
	}
}

func TestPathAccess_TooComplexFails(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	tr := r.edit()
	for i := range 20001 {
		tr.put("svc/a/gen/f"+strconv.Itoa(i), "x\n")
	}
	d := r.eval(tr)
	d.want(t, GatePathAccess, Blocked, ReasonTooComplex)
	d.want(t, GateReviewBudget, Blocked, ReasonBudgetUnknown)
}

func TestPathAccess_EmptyChangeFails(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	d := r.eval(r.edit())
	d.want(t, GatePathAccess, Blocked, ReasonEmptyChange)
	if d.Disposition != Blocked {
		t.Errorf("decision = %s", d.Disposition)
	}
}

func TestPathAccess_OldSideOfRenameCounts(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	tr := r.edit(rm("api/other/spec.yml"), put("svc/a/spec.yml", "openapi: 3\n"))
	in := r.change(tr)
	if err := r.fg.DeclareRename(t.Context(), r.repo, in.Group.CandidateSHA, "api/other/spec.yml", "svc/a/spec.yml"); err != nil {
		t.Fatal(err)
	}
	s, err := r.collect(in)
	if err != nil {
		t.Fatal(err)
	}
	d := Evaluate(s, nil)
	// The new path is writable, the old one read-only: a mix.
	res := d.want(t, GatePathAccess, Blocked, ReasonMixedAccess)
	if diff := cmp.Diff([]string{"api/other/spec.yml"}, res.Paths); diff != "" {
		t.Errorf("paths (-want +got):\n%s", diff)
	}
}

func TestPathAccess_RemovingAReadOnlyFileNeedsApproval(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	d := r.eval(r.edit(rm("api/billing/spec.yml")))
	d.want(t, GatePathAccess, NeedsAuthorization, ReasonPathException)
}

func TestCodeowners_UnavailableBlocksOwnershipGates(t *testing.T) { // CON-7
	t.Parallel()
	r := standard(t)
	ok := r.eval(r.edit(put("README.md", "x\n")))
	ok.want(t, GateCodeowners, Pass, ReasonNone)
	r.trusted.Owners = nil
	r.trusted.OwnersErr = errOwners
	s := r.snap(r.edit(put("api/billing/spec.yml", "x\n")))
	d := Evaluate(s, nil)
	d.want(t, GateCodeowners, Blocked, ReasonCodeownersInvalid)
	d.want(t, GatePathAccess, Blocked, ReasonCodeownersUnavailable)
	d.want(t, GateOwnerArea, Blocked, ReasonCodeownersUnavailable)
	if len(d.RequiredApprovals) != 0 {
		t.Errorf("approvals = %v", d.RequiredApprovals)
	}
}

var errOwners = errors.New("codeowners unavailable")

// badPaths is a forge whose comparison also lists one path that is not valid.
type badPaths struct {
	Forge
	path string
}

func (b badPaths) Compare(ctx context.Context, repo forge.RepoID, base, head string) ([]forge.ChangedFile, error) {
	files, err := b.Forge.Compare(ctx, repo, base, head)
	return append(files, forge.ChangedFile{Path: b.path, Status: forge.FileModified}), err
}
