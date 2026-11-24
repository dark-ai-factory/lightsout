// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// twoMembers forms a merge group of two pull requests: candidate 1 is the merge of the baseline and head 1,
// candidate 2 the merge of candidate 1 and head 2. Each candidate has the cumulative tree.
type twoMembers struct {
	r          *rig
	head1      string
	head2      string
	cand1      string
	cand2      string
	t1, t2     *tree
	in1, in2   Input
	candidates forge.MergeGroup
}

func newTwoMembers(t *testing.T) *twoMembers {
	t.Helper()
	r := standard(t)
	m := &twoMembers{r: r}
	m.t1 = r.edit(put("svc/a/one.go", "package a\n"))
	m.t2 = m.t1.clone().put("svc/a/two.go", "package a\n")
	m.head1 = r.commit([]string{r.base}, m.t1)
	m.head2 = r.commit([]string{r.base}, r.edit(put("svc/a/two.go", "package a\n")))
	m.cand1 = r.commit([]string{r.base, m.head1}, m.t1)
	m.cand2 = r.commit([]string{m.cand1, m.head2}, m.t2)
	m.candidates = forge.MergeGroup{
		Repo: r.repo, BaseSHA: r.base, CandidateSHA: m.cand2,
		Members: []forge.QueueMember{
			{PR: 1, HeadSHA: m.head1, CandidateSHA: m.cand1},
			{PR: 2, HeadSHA: m.head2, CandidateSHA: m.cand2},
		},
		State: forge.GroupActive,
	}
	mk := func(pr int) Input {
		g := m.candidates
		g.Members = slices.Clone(g.Members)
		return Input{Forge: forgeName, Repo: r.repo, Change: "node", PR: pr, Group: g}
	}
	m.in1, m.in2 = mk(1), mk(2)
	return m
}

func TestCollect_MemberOfAChainIsJudgedOnItsOwnDelta(t *testing.T) { // SEC-10
	t.Parallel()
	m := newTwoMembers(t)
	s1, err := m.r.collect(m.in1)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := m.r.collect(m.in2)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"svc/a/one.go"}, s1.touched); diff != "" {
		t.Errorf("member 1 touched (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"svc/a/two.go"}, s2.touched); diff != "" {
		t.Errorf("member 2 touched (-want +got):\n%s", diff)
	}
	if s1.baseline != m.r.base || s2.baseline != m.cand1 || s2.candidate != m.cand2 || s2.prHead != m.head2 {
		t.Errorf("identity = %+v", s2)
	}
}

func TestCollect_RefusesACandidateThatIsNotTheMembers(t *testing.T) { // SEC-10
	t.Parallel()
	m := newTwoMembers(t)
	tests := []struct {
		name string
		in   func() Input
	}{
		{"a wrong but valid ancestor as the previous candidate", func() Input {
			in := m.in2
			in.Group.Members = slices.Clone(in.Group.Members)
			in.Group.Members[0].CandidateSHA = m.r.base // candidate 2 has parents [cand1, head2], not [base, head2]
			return in
		}},
		{"another member's candidate", func() Input {
			in := m.in2
			in.Group.Members = slices.Clone(in.Group.Members)
			in.Group.Members[1].CandidateSHA = m.cand1
			in.Group.CandidateSHA = m.cand1
			return in
		}},
		{"a rebuilt candidate with the parents swapped", func() Input {
			swapped := m.r.commit([]string{m.head2, m.cand1}, m.t2)
			in := m.in2
			in.Group.Members = slices.Clone(in.Group.Members)
			in.Group.Members[1].CandidateSHA = swapped
			in.Group.CandidateSHA = swapped
			return in
		}},
		{"a rebuilt candidate with an extra parent", func() Input {
			extra := m.r.commit([]string{m.cand1, m.head2, m.head1}, m.t2)
			in := m.in2
			in.Group.Members = slices.Clone(in.Group.Members)
			in.Group.Members[1].CandidateSHA = extra
			in.Group.CandidateSHA = extra
			return in
		}},
		{"a head that is not the candidate's second parent", func() Input {
			in := m.in2
			in.Group.Members = slices.Clone(in.Group.Members)
			in.Group.Members[1].HeadSHA = m.head1
			return in
		}},
		{"a first member judged against the wrong base", func() Input {
			in := m.in1
			in.Group.BaseSHA = m.head2
			return in
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, err := m.r.collect(tt.in())
			if !errors.Is(err, ErrNotMember) || s != nil {
				t.Errorf("Collect = %v, %v; want ErrNotMember and no snapshot", s, err)
			}
		})
	}
}

func TestCollect_RefusesInvalidInput(t *testing.T) { // SEC-10
	t.Parallel()
	m := newTwoMembers(t)
	good := m.in2
	tests := []struct {
		name string
		mod  func(*Input)
	}{
		{"pull request not in the group", func(in *Input) { in.PR = 3 }},
		{"pull request twice", func(in *Input) {
			in.Group.Members = append(slices.Clone(in.Group.Members), forge.QueueMember{PR: 2, HeadSHA: m.head2, CandidateSHA: m.cand2})
		}},
		{"empty forge", func(in *Input) { in.Forge = "" }},
		{"empty repository", func(in *Input) { in.Repo = "" }},
		{"empty change", func(in *Input) { in.Change = "" }},
		{"zero pull request", func(in *Input) { in.PR = 0 }},
		{"group of another repository", func(in *Input) { in.Group.Repo = "other" }},
		{"short base", func(in *Input) { in.Group.BaseSHA = "abc123" }},
		{"uppercase base", func(in *Input) { in.Group.BaseSHA = "ABCDEF0123456789ABCDEF0123456789ABCDEF01" }},
		{"a ref as the candidate", func(in *Input) { in.Group.CandidateSHA = "main" }},
		{"member head not a SHA", func(in *Input) {
			in.Group.Members = slices.Clone(in.Group.Members)
			in.Group.Members[0].HeadSHA = "head"
		}},
		{"group candidate is not the last member's", func(in *Input) { in.Group.CandidateSHA = m.cand1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := good
			in.Group.Members = slices.Clone(good.Group.Members)
			tt.mod(&in)
			s, err := m.r.collect(in)
			if !errors.Is(err, ErrInvalidInput) || s != nil {
				t.Errorf("Collect = %v, %v; want ErrInvalidInput and no snapshot", s, err)
			}
		})
	}
}

func TestCollect_RefusesInconsistentTrust(t *testing.T) { // CON-6, SEC-10
	t.Parallel()
	m := newTwoMembers(t)
	t.Run("no policy", func(t *testing.T) {
		t.Parallel()
		tr := m.r.trusted
		tr.Policy = nil
		if _, err := Collect(t.Context(), m.r.fg, m.in1, tr); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("owners and its error both set", func(t *testing.T) {
		t.Parallel()
		tr := m.r.trusted
		tr.OwnersErr = errOwners
		if _, err := Collect(t.Context(), m.r.fg, m.in1, tr); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("neither owners nor its error", func(t *testing.T) {
		t.Parallel()
		tr := m.r.trusted
		tr.Owners = nil
		if _, err := Collect(t.Context(), m.r.fg, m.in1, tr); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("owners at another revision", func(t *testing.T) {
		t.Parallel()
		other := newRigAt(t, newTree(baseFiles()), "elsewhere")
		tr := m.r.trusted
		tr.Owners = other.trusted.Owners
		if _, err := Collect(t.Context(), m.r.fg, m.in1, tr); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("policy that does not protect a CODEOWNERS location", func(t *testing.T) {
		t.Parallel()
		r := standard(t)
		b := baseline()
		b.Protected = []string{".github/workflows/**", "CODEOWNERS"}
		r.retrust(b)
		if _, err := Collect(t.Context(), r.fg, r.change(r.edit(put("README.md", "x\n"))), r.trusted); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestCollect_ForgeErrorsAreRetryableAndNeverPartial(t *testing.T) { // SEC-10
	t.Parallel()
	for _, op := range []string{"Compare", "Commits"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			r := standard(t)
			in := r.change(r.edit(put("README.md", "x\n")))
			if err := r.fg.InjectIncomplete(t.Context(), op); err != nil {
				t.Fatal(err)
			}
			s, err := r.collect(in)
			if !errors.Is(err, forge.ErrIncomplete) || s != nil {
				t.Errorf("Collect = %v, %v; want ErrIncomplete and no snapshot", s, err)
			}
		})
	}
}

func TestEvaluate_RefusesAPlanOfAnotherChange(t *testing.T) { // SEC-10
	t.Parallel()
	r := standard(t)
	s := r.snap(r.edit(put("README.md", "x\n")))
	tests := []struct {
		name string
		plan *PlanItem
	}{
		{"another change", &PlanItem{Change: "other", PR: 7, Revision: "plan-1"}},
		{"another pull request", &PlanItem{Change: changeNode, PR: 8, Revision: "plan-1"}},
		{"no plan revision", &PlanItem{Change: changeNode, PR: 7}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := Evaluate(s, tt.plan)
			if d.Disposition != Error || !slices.Equal(d.Reasons, []Reason{ReasonInvalidInput}) || len(d.Results) != 0 {
				t.Errorf("decision = %+v, want error/invalid-input", d)
			}
		})
	}
	if d := Evaluate(nil, nil); d.Disposition != Error || !slices.Equal(d.Reasons, []Reason{ReasonInvalidInput}) {
		t.Errorf("nil snapshot = %+v", d)
	}
	ok := Evaluate(s, &PlanItem{Change: changeNode, PR: 7, Revision: "plan-1"})
	if ok.Disposition != Pass || ok.PlanRevision != "plan-1" {
		t.Errorf("good plan = %s, plan revision %q", ok.Disposition, ok.PlanRevision)
	}
}

func TestEvaluate_DecisionBindsTheCommits(t *testing.T) { // SEC-10
	t.Parallel()
	m := newTwoMembers(t)
	s, err := m.r.collect(m.in2)
	if err != nil {
		t.Fatal(err)
	}
	d := Evaluate(s, nil)
	if d.HeadSHA != m.head2 || d.BaselineSHA != m.cand1 || d.CandidateSHA != m.cand2 || d.PR != 2 || d.Change != "node" ||
		d.PolicyRevision != m.r.base || d.InstallRevision != installRev || d.Forge != forgeName || d.Repo != m.r.repo {
		t.Errorf("decision identity = %+v", d)
	}
	for i := 1; i < len(d.Results); i++ {
		if d.Results[i-1].GateID >= d.Results[i].GateID {
			t.Errorf("results not sorted by gate ID: %v", d.Results)
		}
	}
}
