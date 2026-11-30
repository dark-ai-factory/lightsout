// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
)

const (
	nsRepo = forge.RepoID("acme/app")
	nsPR   = 5
)

func nsSHA(c string) string { return strings.Repeat(c, 40) }

func nsStore(t *testing.T) store.Store {
	t.Helper()
	st, err := memstore.New(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// nsRec is a record of candidate cand of pull request pr. The unsorted lists are the point: only a faithful codec
// keeps them.
func nsRec(cand string) nonswitch.Record {
	pr := nsPR
	return nonswitch.Record{
		Forge: "fake", Repo: nsRepo, Change: "node-" + strconv.Itoa(pr), PR: pr, CandidateSHA: cand, HeadSHA: nsSHA("a"),
		Generation: 1, Disposition: nonswitch.Pass,
		Declaration: nonswitch.Declaration{
			Change: "node-" + strconv.Itoa(pr), PR: pr, Callers: []string{"z", "a"}, Paths: []string{"b", "a"},
			Effects: []string{"y", "x"}, RolloutOrder: []string{"z", "a"},
		},
	}
}

// applyIntent applies the work of one intent of candidate cand of pull request pr, on top of what the row holds.
func applyIntent(t *testing.T, v *Verifier, st store.Store, pr int, cand string, rec *nonswitch.Record) {
	t.Helper()
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, row, err := getPR(ctx, tx, nsRepo, pr)
		if err != nil {
			return err
		}
		prs.PR, prs.Head = pr, nsSHA("a")
		cs := candidateState{SHA: cand, State: stateIntent, NonswitchRecord: rec.Digest()}
		prs.Candidates = append(prs.Candidates, cs)
		w := &work{repo: nsRepo, pr: pr, next: prs, base: row, nsRecord: rec, nsCandidate: cand}
		if w.nsRow, err = storableNonswitchRow(pr, cand, rec); err != nil {
			return err
		}
		return v.applyWork(ctx, tx, w)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func readNS(t *testing.T, st store.Store, pr int, cand, digest string) (nonswitch.Record, error) {
	t.Helper()
	var rec nonswitch.Record
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		var rerr error
		rec, rerr = readNonswitchRecord(ctx, tx, nsRepo, pr, cand, digest)
		return rerr
	})
	return rec, err
}

func TestApplyWork_PersistsNonswitchRecordAtIntent(t *testing.T) { // PIP-9, NFR-4
	t.Parallel()
	st := nsStore(t)
	v := &Verifier{d: Deps{Store: st}}
	rec := nsRec(nsSHA("c"))
	applyIntent(t, v, st, 5, nsSHA("c"), &rec)
	got, err := readNS(t, st, 5, nsSHA("c"), rec.Digest())
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(rec, got); diff != "" {
		t.Errorf("record (-want +got):\n%s", diff)
	}
	// The row is the factory's: another digest, candidate or pull request does not read it.
	for _, tt := range []struct {
		name   string
		pr     int
		cand   string
		digest string
	}{
		{"other digest", 5, nsSHA("c"), "sha256:x"},
		{"other candidate", 5, nsSHA("d"), rec.Digest()},
		{"other pr", 6, nsSHA("c"), rec.Digest()},
	} {
		if _, err := readNS(t, st, tt.pr, tt.cand, tt.digest); !errors.Is(err, ErrNonswitchRecordDamaged) {
			t.Errorf("%s: err = %v, want ErrNonswitchRecordDamaged", tt.name, err)
		}
	}
}

func TestApplyWork_RecordRowIsOnePerPR(t *testing.T) { // PIP-9, NFR-4
	t.Parallel()
	st := nsStore(t)
	v := &Verifier{d: Deps{Store: st}}
	var recs []nonswitch.Record
	for i := range 4 {
		cand := nsSHA(string(rune('c' + i)))
		rec := nsRec(cand)
		rec.Generation = i + 1 // each candidate's record differs
		recs = append(recs, rec)
		applyIntent(t, v, st, 5, cand, &rec)
	}
	last := recs[len(recs)-1]
	if _, err := readNS(t, st, 5, last.CandidateSHA, last.Digest()); err != nil {
		t.Fatalf("the last record: %v", err)
	}
	for _, old := range recs[:len(recs)-1] {
		if _, err := readNS(t, st, 5, old.CandidateSHA, old.Digest()); !errors.Is(err, ErrNonswitchRecordDamaged) {
			t.Errorf("an earlier candidate's record still reads: %v", err)
		}
	}
}

func TestNonswitchRecordOf_UndeclaredHasNoRecord(t *testing.T) { // PIP-9
	t.Parallel()
	rec := nsRec(nsSHA("c"))
	withRecord := &nonswitch.Decision{Record: &rec}
	tests := map[string]struct {
		declared bool
		ns       *nonswitch.Decision
		want     bool
	}{
		"undeclared with a record":    {false, withRecord, false},
		"declared without a decision": {true, nil, false},
		"declared without a record":   {true, &nonswitch.Decision{}, false},
		"declared with a record":      {true, withRecord, true},
	}
	for name, tt := range tests {
		c := &collected{}
		c.in.Declared, c.in.Nonswitch = tt.declared, tt.ns
		if got := nonswitchRecordOf(c) != nil; got != tt.want {
			t.Errorf("%s: record present = %v, want %v", name, got, tt.want)
		}
	}
}

// nsForge is a forge that knows one repository; every other call panics on the nil embedded interface.
type nsForge struct{ Forge }

func (nsForge) GetRepo(_ context.Context, id forge.RepoID) (forge.Repo, error) {
	return forge.Repo{ID: id, DefaultBranch: "main"}, nil
}

// nsRules reads incomplete rules, so the repository is refused and its digest is the empty rules' digest.
type nsRules struct{}

func (nsRules) BranchRules(context.Context, forge.RepoID, string) (forge.BranchRules, error) {
	return forge.BranchRules{}, forge.ErrIncomplete
}

// tryIntentCase drives a declared change with record rec through tryIntent, and applies the intent's work the way the
// intent transaction does. It returns the verdict, the candidate, whether an intent was made, the work and the store.
func tryIntentCase(t *testing.T, rec *nonswitch.Record) (*Verdict, *candidateState, bool, *work, store.Store) {
	t.Helper()
	st := nsStore(t)
	v := &Verifier{
		d:   Deps{Store: st, Forge: nsForge{}, Clock: time.Now},
		cfg: Config{Forge: "fake", FactoryActorID: "factory", TemplateVersion: "test"}, rules: nsRules{},
	}
	c := &collected{}
	c.in.Declared = true
	c.in.Nonswitch = &nonswitch.Decision{Record: rec}
	verdict := &Verdict{Disposition: Pass, Stages: []Stage{{ID: StageNonswitch, Disposition: Pass}}} // as Decide produces it
	w := &work{repo: nsRepo, pr: nsPR, next: prState{PR: nsPR, Node: "node-5", Head: nsSHA("a")}}
	w.next.Candidates = []candidateState{{SHA: nsSHA("c"), Head: nsSHA("a"), State: stateEvaluated}}
	cs := &w.next.Candidates[0]
	rs := &repoState{RulesMode: string(RulesRefused), RulesDigest: RulesDigest(forge.BranchRules{})}
	q := forge.QueueMember{PR: nsPR, HeadSHA: nsSHA("a"), CandidateSHA: nsSHA("c")}
	g := &forge.MergeGroup{Members: []forge.QueueMember{q}}
	next, err := v.tryIntent(t.Context(), w, c, verdict, q, cs, g, 0, rs)
	if err != nil {
		t.Fatal(err)
	}
	if next {
		// The wake and the policy and install checks of applyWork are not under test here (the subject rules refuse the
		// slash in the repository ID the other tests of this file use).
		w.policyRevision, w.installRevision, w.wake = "", "", nil
	}
	err = st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, row, gerr := getPR(ctx, tx, nsRepo, nsPR)
		if gerr != nil {
			return gerr
		}
		w.base = row
		return v.applyWork(ctx, tx, w)
	})
	if err != nil {
		t.Fatal(err)
	}
	return verdict, &w.next.Candidates[0], next, w, st
}

func TestTryIntent_PassingDeclaredChangeStoresRecordAndDigest(t *testing.T) { // PIP-9, NFR-4
	t.Parallel()
	rec := nsRec(nsSHA("c"))
	verdict, cs, next, w, st := tryIntentCase(t, &rec)
	if !next || cs.State != stateIntent || verdict.Disposition != Pass {
		t.Fatalf("intent = %v, state %q, verdict %s", next, cs.State, verdict.Disposition)
	}
	if cs.NonswitchRecord != rec.Digest() {
		t.Errorf("candidate digest = %q, want %q", cs.NonswitchRecord, rec.Digest())
	}
	got, err := readNS(t, st, nsPR, nsSHA("c"), rec.Digest())
	if err != nil {
		t.Fatalf("the row: %v", err)
	}
	if diff := cmp.Diff(rec, got); diff != "" {
		t.Errorf("stored record (-want +got):\n%s", diff)
	}
	var attr string
	var n int
	for i := range w.audit {
		if w.audit[i].Target == targetIntent {
			n++
			attr = w.audit[i].Attrs["nonswitch_record"]
		}
	}
	if n != 1 || attr != rec.Digest() {
		t.Errorf("intent audit records = %d with nonswitch_record %q, want 1 with %q", n, attr, rec.Digest())
	}
}

func TestTryIntent_UnstorableNonswitchRecordBlocks(t *testing.T) { // PIP-9, NFR-4
	t.Parallel()
	big := nsRec(nsSHA("c"))
	big.Declaration.Rationale = strings.Repeat("a", store.MaxPayloadBytes)
	nul := nsRec(nsSHA("c"))
	nul.Gates = []nonswitch.GateResult{{Gate: contract.GateRef{CheckID: "unit"}, Disposition: nonswitch.Pass, RunID: "1\x002"}}
	for name, rec := range map[string]nonswitch.Record{"over 1 MiB": big, "NUL in a run ID": nul} {
		verdict, cs, next, w, st := tryIntentCase(t, &rec)
		if next || cs.State == stateIntent || cs.NonswitchRecord != "" {
			t.Errorf("%s: intent = %v, state %q, digest %q: an unstorable record became an intent", name, next, cs.State, cs.NonswitchRecord)
		}
		var blocked bool
		var stages int
		for _, s := range verdict.Stages {
			if s.ID == StageNonswitch {
				stages++
				blocked = s.Disposition == Blocked && slices.Equal(s.Reasons, []string{ReasonNonswitchRecordUnstorable})
			}
		}
		if verdict.Disposition != Blocked || !blocked || stages != 1 {
			t.Errorf("%s: verdict = %s %+v, want blocked at the nonswitch stage with %s", name, verdict.Disposition, verdict.Stages, ReasonNonswitchRecordUnstorable)
		}
		if w.nsRecord != nil || len(w.audit) != 0 {
			t.Errorf("%s: work holds a record %v and %d audit records", name, w.nsRecord != nil, len(w.audit))
		}
		if _, err := readNS(t, st, nsPR, nsSHA("c"), rec.Digest()); !errors.Is(err, ErrNonswitchRecordDamaged) {
			t.Errorf("%s: a row exists for an unstorable record: %v", name, err)
		}
	}
	ok := nsRec(nsSHA("c"))
	if _, err := storableNonswitchRow(5, nsSHA("c"), &ok); err != nil {
		t.Errorf("a storable record: %v", err)
	}
}

// revalidateCase runs revalidate on an otherwise unchanged intent whose stored record digest is stored.
func revalidateCase(t *testing.T, stored string, fresh *nonswitch.Record) string {
	t.Helper()
	v := &Verifier{d: Deps{Store: nsStore(t)}}
	c := &collected{}
	c.in.Declared = fresh != nil
	if fresh != nil {
		c.in.Nonswitch = &nonswitch.Decision{Record: fresh}
	}
	verdict := &Verdict{Disposition: Pass}
	cs := &candidateState{TargetsDigest: verdict.TargetsDigest(), NonswitchRecord: stored}
	reason, err := v.revalidate(t.Context(), &work{repo: nsRepo, pr: 5}, c, verdict, forge.QueueMember{}, cs, &forge.MergeGroup{}, false)
	if err != nil {
		t.Fatal(err)
	}
	return reason
}

func TestRevalidate_NonswitchRecordChangedWithdraws(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	rec := nsRec(nsSHA("c"))
	if got := revalidateCase(t, "sha256:stale", &rec); got != ReasonNonswitchChanged {
		t.Errorf("another record: reason = %q, want %q", got, ReasonNonswitchChanged)
	}
	if got := revalidateCase(t, rec.Digest(), nil); got != ReasonNonswitchChanged {
		t.Errorf("the record vanished: reason = %q, want %q", got, ReasonNonswitchChanged)
	}
	if got := revalidateCase(t, "", &rec); got != ReasonNonswitchChanged {
		t.Errorf("a record appeared: reason = %q, want %q", got, ReasonNonswitchChanged)
	}
}

func TestRevalidate_PublishedPassWithoutStoredDigestIsRevoked(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	// A pass published by a build from before the record was stored has no digest; a declared change's fresh record
	// differs from "", so the pass is revoked (keepPublished revokes on any non-empty reason) and must be queued again.
	rec := nsRec(nsSHA("c"))
	v := &Verifier{d: Deps{Store: nsStore(t)}}
	c := &collected{}
	c.in.Declared, c.in.Nonswitch = true, &nonswitch.Decision{Record: &rec}
	verdict := &Verdict{Disposition: Pass}
	cs := &candidateState{State: statePublished, TargetsDigest: verdict.TargetsDigest()}
	reason, err := v.revalidate(t.Context(), &work{repo: nsRepo, pr: nsPR}, c, verdict, forge.QueueMember{}, cs, &forge.MergeGroup{}, false)
	if err != nil || reason != ReasonNonswitchChanged {
		t.Errorf("reason = %q, %v, want %q", reason, err, ReasonNonswitchChanged)
	}
}

func TestRevalidate_UnchangedNonswitchRecordKeeps(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	rec := nsRec(nsSHA("c"))
	if got := revalidateCase(t, rec.Digest(), &rec); got != "" {
		t.Errorf("the same record: reason = %q, want it to hold", got)
	}
	if got := revalidateCase(t, "", nil); got != "" {
		t.Errorf("no record either way: reason = %q, want it to hold", got)
	}
}

func recordMergeCase(t *testing.T, v *Verifier, st store.Store, pr int, cand, state string, hadPass bool) mergedState {
	t.Helper()
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, row, err := getPR(ctx, tx, nsRepo, pr)
		if err != nil {
			return err
		}
		prs.PR, prs.Node, prs.Head = pr, "node-"+strconv.Itoa(pr), nsSHA("a")
		prs.Candidates = []candidateState{{SHA: cand, State: state, NonswitchRecord: "sha256:" + strings.Repeat("7", 64)}}
		if perr := putPR(ctx, tx, nsRepo, &prs, row); perr != nil {
			return perr
		}
		om := &observedMerge{
			merge:   forge.ObservedMerge{Repo: nsRepo, PR: pr, HeadSHA: nsSHA("a"), MergedCommit: cand, At: time.Now()},
			node:    prs.Node,
			hadPass: hadPass,
		}
		return v.recordMerge(ctx, tx, nsRepo, om, time.Now(), "dark", "dark")
	})
	if err != nil {
		t.Fatal(err)
	}
	var out mergedState
	err = st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, _, gerr := getPR(ctx, tx, nsRepo, pr)
		if prs.Merged != nil {
			out = *prs.Merged
		}
		return gerr
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRecordMerge_CopiesRecordDigestOnlyWithPass(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	st := nsStore(t)
	v := &Verifier{d: Deps{Store: st}, cfg: Config{FactoryActorID: "factory", TemplateVersion: "test"}}
	want := "sha256:" + strings.Repeat("7", 64)
	if got := recordMergeCase(t, v, st, 5, nsSHA("c"), statePublished, true); got.NonswitchRecord != want || !got.HadPass {
		t.Errorf("with a pass: %+v, want the digest %s", got, want)
	}
	if got := recordMergeCase(t, v, st, 6, nsSHA("d"), statePublished, false); got.NonswitchRecord != "" || got.HadPass {
		t.Errorf("without a pass: %+v, want no digest", got)
	}
}

func TestRecordMerge_CopiesNoDigestFromOtherStates(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	st := nsStore(t)
	v := &Verifier{d: Deps{Store: st}, cfg: Config{FactoryActorID: "factory", TemplateVersion: "test"}}
	want := "sha256:" + strings.Repeat("7", 64)
	if got := recordMergeCase(t, v, st, 5, nsSHA("c"), stateIntent, true); got.NonswitchRecord != want {
		t.Errorf("an intent candidate: %+v, want the digest", got)
	}
	// An ejected pass may still merge (the merge listing lagged the repository pass that ejected it): it keeps its digest.
	if got := recordMergeCase(t, v, st, 9, nsSHA("e"), stateEjected, true); got.NonswitchRecord != want {
		t.Errorf("an ejected candidate with a pass: %+v, want the digest", got)
	}
	for i, state := range []string{stateWithdrawn, stateRevoked, stateBlocked, stateEvaluated} {
		pr := 10 + i
		got := recordMergeCase(t, v, st, pr, nsSHA("d"), state, true)
		if got.NonswitchRecord != "" || !got.HadPass {
			t.Errorf("a %s candidate with a pass: %+v, want no digest", state, got)
		}
		// A row for that pull request's record is not read either: the merge holds no record (final in union).
		mc, ok, err := v.MergedChange(t.Context(), nsRepo, pr)
		if err != nil || !ok || mc.Record != nil {
			t.Errorf("%s: MergedChange = %+v, %v, %v, want a merge without a record", state, mc, ok, err)
		}
	}
}

func TestIntentToMergedChange_RecordSurvives(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	st := nsStore(t)
	v := &Verifier{d: Deps{Store: st}, cfg: Config{FactoryActorID: "factory", TemplateVersion: "test"}}
	const pr = 5
	cand := nsSHA("c")
	rec := sealedExpandRecord(t, pr, "node-5", cand)
	if err := rec.CheckExpand(); err != nil {
		t.Fatalf("the fixture is not a sealed expand record: %v", err)
	}
	// The intent writes the PR row (with the node) and the record row.
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, row, err := getPR(ctx, tx, nsRepo, pr)
		if err != nil {
			return err
		}
		prs.PR, prs.Node, prs.Head = pr, "node-5", rec.HeadSHA
		prs.Candidates = []candidateState{{SHA: cand, State: statePublished, NonswitchRecord: rec.Digest()}}
		w := &work{repo: nsRepo, pr: pr, next: prs, base: row, nsRecord: &rec, nsCandidate: cand}
		if w.nsRow, err = storableNonswitchRow(pr, cand, &rec); err != nil {
			return err
		}
		return v.applyWork(ctx, tx, w)
	})
	if err != nil {
		t.Fatal(err)
	}
	err = st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, _, gerr := getPR(ctx, tx, nsRepo, pr)
		if gerr != nil {
			return gerr
		}
		om := &observedMerge{
			merge:   forge.ObservedMerge{Repo: nsRepo, PR: pr, HeadSHA: rec.HeadSHA, MergedCommit: cand, At: time.Now()},
			node:    prs.Node,
			hadPass: true,
		}
		return v.recordMerge(ctx, tx, nsRepo, om, time.Now(), "dark", "dark")
	})
	if err != nil {
		t.Fatal(err)
	}
	mc, ok, err := v.MergedChange(t.Context(), nsRepo, pr)
	if err != nil || !ok || mc.Record == nil {
		t.Fatalf("MergedChange = %+v, %v, %v", mc, ok, err)
	}
	if mc.Node != mc.Record.Change {
		t.Errorf("node %q != record change %q", mc.Node, mc.Record.Change)
	}
	if mc.Record.Digest() != rec.Digest() {
		t.Error("the digest changed")
	}
	if err := mc.Record.CheckExpand(); err != nil {
		t.Errorf("the stored record is not a well-formed expand record: %v", err)
	}
}

// sealedExpandRecord is a well-formed expand-phase record of candidate cand, with unsorted lists, sealed the way
// nonswitch seals its own.
func sealedExpandRecord(t *testing.T, pr int, change, cand string) nonswitch.Record {
	t.Helper()
	rec := nonswitch.Record{
		Forge: "fake", Repo: nsRepo, Change: change, PR: pr, HeadSHA: nsSHA("a"), BaselineSHA: nsSHA("b"), CandidateSHA: cand,
		Generation: 1, Disposition: nonswitch.Pass,
		Declaration: nonswitch.Declaration{
			Change: change, PR: pr, Category: nonswitch.CategorySchema,
			Rationale: "adds a column; a column cannot sit behind a switch",
			Paths:     []string{"db/migrations/**", "db/another/**"},
			Effects:   []string{"orders gains a nullable column", "a backfill job runs"},
			Callers:   []string{"svc-z", "svc-a"}, RolloutOrder: []string{"svc-z", "svc-a"},
			Recovery:  nonswitch.Recovery{Kind: nonswitch.RecoveryRollback, Steps: []string{"drop the column"}},
			Migration: &nonswitch.Migration{ID: "m1", Phase: nonswitch.PhaseExpand},
		},
	}
	rec.DeclarationDigest = rec.Declaration.Digest()
	rec.ApprovalRevision = review.ApprovalManifest{
		Forge: rec.Forge, Repo: string(rec.Repo), PR: rec.PR, Generation: rec.Generation, HeadSHA: rec.HeadSHA,
		ImpactRevision: rec.ImpactRevision, RecoveryRevision: rec.RecoveryRevision, Callers: rec.Declaration.Callers,
		RolloutOrder: rec.Declaration.RolloutOrder,
	}.Digest()
	return rec
}

// putRawNSRow writes a record row whose payload is raw.
func putRawNSRow(t *testing.T, st store.Store, raw string) {
	t.Helper()
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, store.Row{
			Kind: store.KindVerify, ID: nsRowID(nsRepo, nsPR), Repo: string(nsRepo), CurrentRevision: nsSHA("c"),
			SchemaVersion: payloadVersion, Payload: json.RawMessage(raw),
		}, 0, "")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestReadNonswitchRecord_RejectsDuplicateAndCasedMembers(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	rec := nsRec(nsSHA("c"))
	good, err := encodeNonswitchRow(nsPR, nsSHA("c"), &rec)
	if err != nil {
		t.Fatal(err)
	}
	s := string(good)
	tests := map[string]string{
		"cased pr":       strings.Replace(s, `"pr":5`, `"PR":5`, 1),
		"cased digest":   strings.Replace(s, `"digest":`, `"Digest":`, 1),
		"unknown member": strings.Replace(s, `{"v"`, `{"x":1,"v"`, 1),
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st := nsStore(t)
			putRawNSRow(t, st, raw)
			if _, rerr := readNS(t, st, nsPR, nsSHA("c"), rec.Digest()); !errors.Is(rerr, ErrNonswitchRecordDamaged) {
				t.Errorf("err = %v, want ErrNonswitchRecordDamaged", rerr)
			}
		})
	}
	// The store normalizes a duplicate member before it holds the row, so the decoder is checked on the bytes: a
	// duplicate name, trailing data and a differently cased name are all refused.
	for name, raw := range map[string]string{
		"duplicate pr":     strings.Replace(s, `"pr":5`, `"pr":5,"pr":9`, 1),
		"duplicate record": strings.Replace(s, `"record":`, `"record":{},"record":`, 1),
		"cased pr":         strings.Replace(s, `"pr":5`, `"PR":9`, 1),
		"trailing data":    s + `{}`,
	} {
		var p nsPayload
		if derr := decodeStrictNS(json.RawMessage(raw), &p); derr == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	st := nsStore(t)
	putRawNSRow(t, st, s)
	if _, rerr := readNS(t, st, nsPR, nsSHA("c"), rec.Digest()); rerr != nil {
		t.Errorf("the unmodified row: %v", rerr)
	}
}

// ejectCase stores a row whose candidate has state and digest, runs recordEjected for it and returns the candidate.
func ejectCase(t *testing.T, v *Verifier, st store.Store, pr int, state, digest string) candidateState {
	t.Helper()
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, row, err := getPR(ctx, tx, nsRepo, pr)
		if err != nil {
			return err
		}
		prs.PR, prs.Node, prs.Head = pr, "node-"+strconv.Itoa(pr), nsSHA("a")
		prs.Candidates = []candidateState{{SHA: nsSHA("c"), State: state, NonswitchRecord: digest}}
		if err := putPR(ctx, tx, nsRepo, &prs, row); err != nil {
			return err
		}
		return v.recordEjected(ctx, tx, nsRepo, pr)
	})
	if err != nil {
		t.Fatal(err)
	}
	var out candidateState
	err = st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, _, gerr := getPR(ctx, tx, nsRepo, pr)
		if len(prs.Candidates) == 1 {
			out = prs.Candidates[0]
		}
		return gerr
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRecordEjected_KeepsDigestOnlyOfAPass(t *testing.T) { // PIP-9
	t.Parallel()
	st := nsStore(t)
	v := &Verifier{d: Deps{Store: st}, cfg: Config{FactoryActorID: "factory", TemplateVersion: "test"}}
	d := "sha256:" + strings.Repeat("7", 64)
	for i, tt := range []struct {
		state string
		want  string
	}{
		{statePublished, d}, {stateIntent, d}, {stateEvaluated, ""},
	} {
		got := ejectCase(t, v, st, 20+i, tt.state, d)
		if got.State != stateEjected || got.NonswitchRecord != tt.want {
			t.Errorf("%s: ejected candidate = %s %q, want ejected with digest %q", tt.state, got.State, got.NonswitchRecord, tt.want)
		}
	}
}

// createCheckForge accepts every check run the verdict publish writes.
type createCheckForge struct{ Forge }

func (createCheckForge) CreateCheckRun(context.Context, forge.RepoID, forge.CheckRunInput) (forge.CheckRun, error) {
	return forge.CheckRun{ID: "run-1"}, nil
}

func TestEvaluate_NonPassClearsStaleDigest(t *testing.T) { // PIP-9
	t.Parallel()
	for _, disp := range []Disposition{Pending, Blocked} {
		v := &Verifier{d: Deps{Store: nsStore(t), Forge: createCheckForge{}, Clock: time.Now}, cfg: Config{Forge: "fake", FactoryActorID: "factory", TemplateVersion: "test"}}
		w := &work{repo: nsRepo, pr: nsPR, next: prState{PR: nsPR, Node: "node-5", Head: nsSHA("a")}}
		w.next.Candidates = []candidateState{{SHA: nsSHA("c"), Head: nsSHA("a"), State: stateEvaluated, NonswitchRecord: "sha256:" + strings.Repeat("7", 64)}}
		q := forge.QueueMember{PR: nsPR, HeadSHA: nsSHA("a"), CandidateSHA: nsSHA("c")}
		verdict := &Verdict{Disposition: disp}
		if err := v.evaluate(t.Context(), w, &collected{}, verdict, q, &w.next.Candidates[0], &forge.MergeGroup{}, 0, &repoState{}, false); err != nil {
			t.Fatal(err)
		}
		if got := w.next.Candidates[0].NonswitchRecord; got != "" {
			t.Errorf("%s: a non-pass keeps the digest %q", disp, got)
		}
	}
}

// publishedIntent makes a declared candidate's intent through applyWork (which stores the /ns row) and returns its record.
func publishedIntent(t *testing.T, v *Verifier, st store.Store, pr int, cand string) nonswitch.Record {
	t.Helper()
	rec := sealedExpandRecord(t, pr, "node-"+strconv.Itoa(pr), cand)
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, row, err := getPR(ctx, tx, nsRepo, pr)
		if err != nil {
			return err
		}
		prs.PR, prs.Node, prs.Head = pr, rec.Change, rec.HeadSHA
		prs.Candidates = append(prs.Candidates, candidateState{SHA: cand, State: statePublished, NonswitchRecord: rec.Digest()})
		w := &work{repo: nsRepo, pr: pr, next: prs, base: row, nsRecord: &rec, nsCandidate: cand}
		if w.nsRow, err = storableNonswitchRow(pr, cand, &rec); err != nil {
			return err
		}
		return v.applyWork(ctx, tx, w)
	})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func ejectThenMerge(t *testing.T, v *Verifier, st store.Store, pr int, cand, head string) {
	t.Helper()
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		if err := v.recordEjected(ctx, tx, nsRepo, pr); err != nil {
			return err
		}
		om := &observedMerge{
			merge:   forge.ObservedMerge{Repo: nsRepo, PR: pr, HeadSHA: head, MergedCommit: cand, At: time.Now()},
			node:    "node-" + strconv.Itoa(pr),
			hadPass: true,
		}
		return v.recordMerge(ctx, tx, nsRepo, om, time.Now(), "dark", "dark")
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestEjectedThenMerged_RecordSurvives(t *testing.T) { // PIP-9
	t.Parallel()
	st := nsStore(t)
	v := &Verifier{d: Deps{Store: st}, cfg: Config{FactoryActorID: "factory", TemplateVersion: "test"}}
	cand := nsSHA("c")
	rec := publishedIntent(t, v, st, nsPR, cand)
	// A repository pass ejected the member before the merge listing showed the merge.
	ejectThenMerge(t, v, st, nsPR, cand, rec.HeadSHA)
	mc, ok, err := v.MergedChange(t.Context(), nsRepo, nsPR)
	if err != nil || !ok || mc.Record == nil || mc.Record.Digest() != rec.Digest() {
		t.Fatalf("MergedChange = %+v, %v, %v; want the stored record", mc, ok, err)
	}
}

func TestEjectedThenMerged_OverwrittenRowIsDamaged(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	st := nsStore(t)
	v := &Verifier{d: Deps{Store: st}, cfg: Config{FactoryActorID: "factory", TemplateVersion: "test"}}
	cand := nsSHA("c")
	rec := publishedIntent(t, v, st, nsPR, cand)
	// A later intent of another candidate overwrote the row before the ejected one merged.
	later := sealedExpandRecord(t, nsPR, "node-5", nsSHA("d"))
	applyIntent(t, v, st, nsPR, nsSHA("d"), &later)
	ejectThenMerge(t, v, st, nsPR, cand, rec.HeadSHA)
	mc, ok, err := v.MergedChange(t.Context(), nsRepo, nsPR)
	if !errors.Is(err, ErrNonswitchRecordDamaged) || ok || mc.Record != nil {
		t.Fatalf("MergedChange = %+v, %v, %v; want ErrNonswitchRecordDamaged", mc, ok, err)
	}
}

func TestWithdraw_ClearsDigest(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	for _, tt := range []struct {
		disp  Disposition
		state string
	}{{Pending, stateWithdrawn}, {Blocked, stateBlocked}} {
		v := &Verifier{d: Deps{Store: nsStore(t), Forge: createCheckForge{}, Clock: time.Now}, cfg: Config{Forge: "fake", FactoryActorID: "factory", TemplateVersion: "test"}}
		w := &work{repo: nsRepo, pr: nsPR, next: prState{PR: nsPR, Node: "node-5", Head: nsSHA("a")}}
		w.next.Candidates = []candidateState{{SHA: nsSHA("c"), Head: nsSHA("a"), State: stateIntent, NonswitchRecord: "sha256:" + strings.Repeat("7", 64)}}
		q := forge.QueueMember{PR: nsPR, HeadSHA: nsSHA("a"), CandidateSHA: nsSHA("c")}
		if err := v.withdraw(t.Context(), w, &Verdict{Disposition: tt.disp}, q, &w.next.Candidates[0], "test"); err != nil {
			t.Fatal(err)
		}
		if got := w.next.Candidates[0]; got.State != tt.state || got.NonswitchRecord != "" {
			t.Errorf("%s: candidate = %s with digest %q, want %s with none", tt.disp, got.State, got.NonswitchRecord, tt.state)
		}
	}
}

// emptyRunsForge lists no check runs and accepts the check run a revocation writes.
type emptyRunsForge struct{ createCheckForge }

func (emptyRunsForge) ListCheckRuns(context.Context, forge.RepoID, string) ([]forge.CheckRun, error) {
	return nil, nil
}

func TestRevokeCandidate_ClearsDigest(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	v := &Verifier{d: Deps{Store: nsStore(t), Forge: emptyRunsForge{}, Clock: time.Now}, cfg: Config{Forge: "fake", FactoryActorID: "factory", TemplateVersion: "test"}}
	w := &work{repo: nsRepo, pr: nsPR, next: prState{PR: nsPR, Node: "node-5", Head: nsSHA("a")}}
	w.next.Candidates = []candidateState{{SHA: nsSHA("c"), Head: nsSHA("a"), State: statePublished, NonswitchRecord: "sha256:" + strings.Repeat("7", 64)}}
	q := forge.QueueMember{PR: nsPR, HeadSHA: nsSHA("a"), CandidateSHA: nsSHA("c")}
	if err := v.revokeCandidate(t.Context(), w, q, &w.next.Candidates[0], &forge.MergeGroup{Members: []forge.QueueMember{q}}, 0, "test"); err != nil {
		t.Fatal(err)
	}
	if got := w.next.Candidates[0]; got.State != stateRevoked || got.NonswitchRecord != "" {
		t.Errorf("candidate = %s with digest %q, want revoked with none", got.State, got.NonswitchRecord)
	}
}

func TestRecordRevoked_ClearsDigest(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	st := nsStore(t)
	v := &Verifier{d: Deps{Store: st}, cfg: Config{FactoryActorID: "factory", TemplateVersion: "test"}}
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, row, err := getPR(ctx, tx, nsRepo, nsPR)
		if err != nil {
			return err
		}
		prs.PR, prs.Node, prs.Head = nsPR, "node-5", nsSHA("a")
		prs.Candidates = []candidateState{{SHA: nsSHA("c"), State: statePublished, NonswitchRecord: "sha256:" + strings.Repeat("7", 64)}}
		return putPR(ctx, tx, nsRepo, &prs, row)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, rerr := v.recordRevoked(t.Context(), nsRepo, nsPR, []string{nsSHA("c")}); rerr != nil {
		t.Fatal(rerr)
	}
	var got candidateState
	err = st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, _, gerr := getPR(ctx, tx, nsRepo, nsPR)
		got = prs.Candidates[0]
		return gerr
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != stateRevoked || got.NonswitchRecord != "" {
		t.Errorf("candidate = %s with digest %q, want revoked with none", got.State, got.NonswitchRecord)
	}
}
