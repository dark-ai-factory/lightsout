// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/switches"
	"github.com/elliott-davis/lightsout/internal/union"
)

func TestTrain_PolicyChangeAborts(t *testing.T) { // PIP-14
	t.Parallel()
	r, a := oneFeatureTrain(t)
	v := r.startTrain()
	jobs := len(r.disp.all())
	// The policy is activated at a new revision while the train runs.
	r.pol.set(policyView(sha(20), sha(11), unionGate("unit", sha(12), true), unionGate("e2e", sha(13), true)))
	r.setActive(sha(20))
	r.ci(allSuccess)
	r.tick()
	aborted := r.wantState(1, "aborted")
	if aborted.Reason != "policy-changed" {
		t.Errorf("reason = %q", aborted.Reason)
	}
	if len(r.disp.all()) != jobs || r.results.readCount() != 0 {
		t.Error("an aborted train kept working: it dispatched or read results")
	}
	s := r.sched()
	if s.Current != "" || s.LastRun != nil || s.LastAbort == nil || s.LastAbort.Fingerprint != v.Fingerprint {
		t.Errorf("schedule = %+v", s)
	}
	if got := r.pager.keys(); !slices.Equal(got, []string{"union-page:aborted:" + v.Fingerprint}) {
		t.Errorf("pages = %v", got)
	}
	if got := r.labels(a); len(got) != 0 {
		t.Errorf("labels = %v: the running label stayed on an aborted train", got)
	}
	// The slot was given back: the next train runs at the new revision at once, and nothing of the old one counts.
	r.tick()
	next := r.wantState(2, "running")
	r.tick() // its first attempts
	if next.Fingerprint == v.Fingerprint {
		t.Error("the new train has the aborted train's fingerprint")
	}
	if m := r.disp.all()[len(r.disp.all())-1]; m.Train != next.ID {
		t.Errorf("the last job is for train %s", m.Train)
	}
	// Results recorded under the old revision cannot qualify the new manifest.
	done := r.finishTrain()
	if done.State != "qualified" {
		t.Errorf("state = %s", done.State)
	}
}

func TestTrain_PolicyFromActiveRevisionNotCandidate(t *testing.T) { // CON-2
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	// The candidate's own tree declares a contract that would drop every Union gate. The train never reads it:
	// the gates are the active policy's.
	r.trees.set(sha(3), mkTreeFiles(t, map[string]string{
		flagsPath:       flagdDoc(r.flags),
		".factory.yaml": "apiVersion: factory/v1alpha1\nkind: Contract\npaths:\n  writable: ['**']\n",
	}))
	v := r.startTrain()
	m := r.manifest(v.Legs["exact"])
	if got := m.Policy(); got.Revision != sha(10) || got.InstallRevision != sha(11) || len(got.UnionGates) != 3 {
		t.Errorf("manifest policy = %+v: it is not the active policy view", got)
	}
	// The verdict is held against the active row: a policy activation that commits first redoes the transaction.
	r.ci(allSuccess)
	fn, err := r.fn()
	if err != nil {
		t.Fatal(err)
	}
	r.setActive(sha(21)) // activation commits between the read and the transaction
	if err = r.st.Tx(t.Context(), fn); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict: a verdict was recorded under a revision that is no longer active", err)
	}
	if r.sched().Current == "" {
		t.Error("the train finished under a moved policy")
	}
}

func TestTrain_StartIsHeldAgainstActivationToo(t *testing.T) { // CON-2
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	fn, err := r.fn()
	if err != nil {
		t.Fatal(err)
	}
	r.setActive(sha(21))
	if err = r.st.Tx(t.Context(), fn); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if r.hasTrain(1) {
		t.Error("a train row was written under a revision that moved")
	}
}

func TestTrain_RejectedLegAbortsAndEscapesReceipt(t *testing.T) { // PIP-14, SEC-1
	t.Parallel()
	r := newRig(t)
	// The plan's key is repository text: the candidate has no such switch, and the receipt escapes it.
	hostile := "<img src=x onerror=1> @everyone [x](http://evil.test) `code` \u200b\x1b[31m"
	a := r.newFeature("a", hostile)
	r.pass(a, "run-a")
	r.mustReread()
	v := r.wantState(1, "aborted")
	if v.Reason != "rejected" || len(v.Rejections) == 0 || v.Rejections[0].Code != "unknown-flag" {
		t.Fatalf("train = %s %q %+v", v.State, v.Reason, v.Rejections)
	}
	if len(r.disp.all()) != 0 || len(v.Manifests) != 0 {
		t.Error("a rejected train dispatched jobs or kept manifests")
	}
	cs := r.comments(a)
	if len(cs) != 1 {
		t.Fatalf("receipts = %d", len(cs))
	}
	body := cs[0].Body
	for _, raw := range []string{"<img", "@everyone", "](http", "\u200b", "\x1b", "`code`"} {
		if strings.Contains(body, raw) {
			t.Errorf("the receipt holds %q unescaped:\n%s", raw, body)
		}
	}
	if !strings.Contains(body, "unknown-flag") || !strings.Contains(body, "aborted") {
		t.Errorf("receipt:\n%s", body)
	}
	if got := r.labels(a); len(got) != 0 {
		t.Errorf("an aborted train set labels %v", got)
	}
}

func TestTrain_AbortDoesNotLivelock(t *testing.T) { // P6
	t.Parallel()
	r, a := oneFeatureTrain(t)
	r.anc.denyPair(a.sha, sha(3))
	for range 10 {
		r.tick()
	}
	if n := r.trainRows(); n != 1 {
		t.Fatalf("%d train rows after 10 ticks, want one aborted row", n)
	}
	r.wantState(1, "aborted")
	if got := r.pager.keys(); len(got) != 1 {
		t.Errorf("pages = %v, want one", got)
	}
	if n := r.fg.comments.Load(); n != 1 {
		t.Errorf("%d receipts", n)
	}
	// Changed inputs are a new attempt, once.
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.anc.denyPair(a.sha, sha(4))
	r.clock.Advance(2 * time.Hour) // past the backoff that follows an abort
	for range 5 {
		r.tick()
	}
	if n := r.trainRows(); n != 2 {
		t.Fatalf("%d train rows, want a second aborted row for the new inputs", n)
	}
	r.wantState(2, "aborted")
	if got := r.pager.keys(); len(got) != 2 || got[0] == got[1] {
		t.Errorf("pages = %v, want one per distinct fingerprint", got)
	}
}

func TestTrain_UnverifiedArtifactAborts(t *testing.T) { // PIP-14
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.ver.deny = true
	r.mustReread()
	if v := r.wantState(1, "aborted"); v.Reason != "unverified-artifact" {
		t.Errorf("reason = %q", v.Reason)
	}
	// A verifier that cannot answer is not a denial: the train waits and writes no row.
	r2, _ := oneFeatureTrain(t)
	r2.ver.err = errors.New("verifier down")
	r2.mustReread()
	if r2.hasTrain(1) {
		t.Error("an unreachable verifier aborted the train")
	}
	if r2.sched().After == "" {
		t.Error("no wait time was set")
	}
	r2.ver.err = nil
	r2.tick()
	r2.wantState(1, "running")
}

func TestTrain_CandidateUnavailableWaitsWithoutRow(t *testing.T) {
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.cands.set(union.Candidate{}, fmt.Errorf("none yet: %w", union.ErrCandidateUnavailable))
	for range 4 {
		r.tick()
	}
	if r.hasTrain(1) || r.sched().Seq != 0 {
		t.Fatalf("a row was written for a train with no candidate")
	}
	if want := r.now().Add(time.Minute).Format(time.RFC3339Nano); r.sched().After != want {
		t.Errorf("After = %s, want %s", r.sched().After, want)
	}
	if n := len(r.pager.keys()); n != 0 {
		t.Errorf("%d pages for a candidate that is merely not ready", n)
	}
	r.cands.set(union.Candidate{SHA: sha(3), ArtifactDigest: digest(1)}, nil)
	r.tick()
	r.wantState(1, "running")
	// A malformed candidate is an error, not a train.
	r2, _ := oneFeatureTrain(t)
	r2.cands.set(union.Candidate{SHA: "main", ArtifactDigest: digest(1)}, nil)
	if err := r2.reread(); !errors.Is(err, union.ErrBadCandidate) {
		t.Errorf("err = %v, want ErrBadCandidate", err)
	}
}

func TestTrain_CandidateWithoutAcceptanceCommitAborts(t *testing.T) { // PIP-3
	t.Parallel()
	r, a := oneFeatureTrain(t)
	r.anc.denyPair(a.sha, sha(3))
	r.mustReread()
	if v := r.wantState(1, "aborted"); v.Reason != "candidate-not-containing" {
		t.Errorf("reason = %q", v.Reason)
	}
	if len(r.disp.all()) != 0 {
		t.Error("jobs were dispatched for a candidate that lacks a feature's commit")
	}
	for range 3 {
		r.tick()
	}
	if r.trainRows() != 1 || len(r.pager.keys()) != 1 {
		t.Errorf("rows = %d, pages = %d", r.trainRows(), len(r.pager.keys()))
	}
	// A candidate that is asked to contain the feature's commit is told so.
	if got := r.cands.last().Contains; !slices.Equal(got, []string{a.sha}) {
		t.Errorf("Contains = %v", got)
	}
}

func TestTrain_HaltDefersEveryWrite(t *testing.T) { // SEC-6
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.halt.halted.Store(true)
	// The train row is the factory's own state: it is written, running, with nothing sent.
	r.mustReread()
	r.wantState(1, "running")
	for range 3 {
		err := r.reread()
		var re *loop.RetryError
		if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
			t.Fatalf("err = %v, want a halt deferral", err)
		}
	}
	if len(r.disp.all()) != 0 || r.fg.comments.Load() != 0 || r.fg.adds.Load() != 0 || len(r.pager.keys()) != 0 {
		t.Fatal("a write was made while halted")
	}
	r.halt.halted.Store(false)
	r.mustReread()
	r.wantState(1, "running")
	// A halt in the middle: results arrive, and nothing is recorded or paid for.
	r.halt.halted.Store(true)
	r.ci(allSuccess)
	jobs, comments := len(r.disp.all()), r.fg.comments.Load()
	if err := r.reread(); !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("err = %v", err)
	}
	r.costs.mu.Lock()
	calls := len(r.costs.calls)
	r.costs.mu.Unlock()
	if calls != 0 || len(r.disp.all()) != jobs || r.fg.comments.Load() != comments {
		t.Error("a write was made while halted, with a train running")
	}
	for _, j := range r.train(1).Jobs {
		if j.Recorded != nil {
			t.Error("a result was recorded while halted")
		}
	}
	r.halt.halted.Store(false)
	r.finishTrain()
	r.wantState(1, "qualified")
	// An abort's page and receipt are behind the halt too.
	r2, a2 := oneFeatureTrain(t)
	r2.anc.denyPair(a2.sha, sha(3))
	r2.halt.halted.Store(true)
	if err := r2.reread(); !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("err = %v", err)
	}
	if len(r2.pager.keys()) != 0 || r2.hasTrain(1) {
		t.Error("an abort wrote while halted")
	}
}

// tamper rewrites a stored row's payload with fn.
func (r *rig) tamper(id string, fn func(m jsonObject)) {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindTrain, id)
		if err != nil {
			return err
		}
		var m map[string]any
		if uerr := json.Unmarshal(row.Payload, &m); uerr != nil {
			return uerr
		}
		fn(jsonObject{t: r.t, m: m})
		if row.Payload, err = json.Marshal(m); err != nil {
			return err
		}
		_, err = tx.Put(ctx, row, row.Version, row.CurrentRevision)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// plant stores a row with the payload, replacing the row of the ID if there is one.
func (r *rig) plant(id string, payload any) {
	r.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		r.t.Fatal(err)
	}
	err = r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		row := store.Row{Kind: store.KindTrain, ID: id, Repo: string(r.repo), SchemaVersion: 1, Payload: raw}
		var expect store.Version
		if old, gerr := tx.Get(ctx, store.KindTrain, id); gerr == nil {
			expect, row.CurrentRevision = old.Version, old.CurrentRevision
		} else if !errors.Is(gerr, store.ErrNotFound) {
			return gerr
		}
		_, perr := tx.Put(ctx, row, expect, row.CurrentRevision)
		return perr
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// jsonObject is a decoded JSON object the tamper functions edit; a wrong shape fails the test.
type jsonObject struct {
	t *testing.T
	m map[string]any
}

func (o jsonObject) set(key string, v any) { o.m[key] = v }

func (o jsonObject) str(key string) string {
	o.t.Helper()
	v, ok := o.m[key].(string)
	if !ok {
		o.t.Fatalf("%s is not a string", key)
	}
	return v
}

func (o jsonObject) object(key string) jsonObject {
	o.t.Helper()
	v, ok := o.m[key].(map[string]any)
	if !ok {
		o.t.Fatalf("%s is not an object", key)
	}
	return jsonObject{t: o.t, m: v}
}

func (o jsonObject) first(key string) jsonObject {
	o.t.Helper()
	list, ok := o.m[key].([]any)
	if !ok || len(list) == 0 {
		o.t.Fatalf("%s is not a list", key)
	}
	v, ok := list[0].(map[string]any)
	if !ok {
		o.t.Fatalf("%s[0] is not an object", key)
	}
	return jsonObject{t: o.t, m: v}
}

func TestTrain_EnvelopeTamperIsError(t *testing.T) { // FLG-3
	t.Parallel()
	manifestRow := func(r *rig, v trainView) string {
		return "manifest:" + repoHex(r.repo) + ":" + strings.TrimPrefix(v.Manifests[0].ID, "sha256:")
	}
	trainRow := func(r *rig) string { return "train:" + repoHex(r.repo) + ":1" }
	tests := map[string]func(r *rig, v trainView){
		"canonical": func(r *rig, v trainView) {
			r.tamper(manifestRow(r, v), func(m jsonObject) {
				c := m.str("canonical")
				m.set("canonical", c[:len(c)-4]+"AAAA")
			})
		},
		"digest": func(r *rig, v trainView) {
			r.tamper(manifestRow(r, v), func(m jsonObject) { m.set("digest", "sha256:"+strings.Repeat("1", 64)) })
		},
		"provenance": func(r *rig, v trainView) {
			r.tamper(manifestRow(r, v), func(m jsonObject) { m.object("provenance").set("evidence", "forged") })
		},
		"envelope digest on the train": func(r *rig, _ trainView) {
			r.tamper(trainRow(r), func(m jsonObject) { m.first("manifests").set("envelope_digest", "sha256:"+strings.Repeat("2", 64)) })
		},
		"missing manifest": func(r *rig, _ trainView) {
			r.tamper(trainRow(r), func(m jsonObject) { m.first("manifests").set("id", "sha256:"+strings.Repeat("3", 64)) })
		},
		"unknown field on the train": func(r *rig, _ trainView) {
			r.tamper(trainRow(r), func(m jsonObject) { m.set("surprise", 1) })
		},
		"leg of an unlisted manifest": func(r *rig, _ trainView) {
			r.tamper(trainRow(r), func(m jsonObject) { m.object("legs").set("exact", "sha256:"+strings.Repeat("4", 64)) })
		},
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := oneFeatureTrain(t)
			v := r.startTrain()
			r.ci(allSuccess)
			jobs, reads := len(r.disp.all()), r.results.readCount()
			mut(r, v)
			r.mustReread()
			if s := r.sched(); s.Stop == nil || s.Stop.Reason != "train-row-damaged" || s.Current != "" {
				t.Fatalf("schedule = %+v, want the line stopped on a damaged train row", s)
			}
			if len(r.disp.all()) != jobs || r.results.readCount() != reads {
				t.Error("a train was judged on corrupted data")
			}
		})
	}
}

func TestTrain_ManifestTooLargeAborts(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxManifestBytes = 200 }})
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.mustReread()
	v := r.wantState(1, "aborted")
	if v.Reason != "manifest-too-large" || len(v.Manifests) != 0 || len(r.disp.all()) != 0 {
		t.Errorf("train = %+v", v)
	}
	if _, ok := r.rowRaw("manifest:" + repoHex(r.repo) + ":" + strings.Repeat("0", 64)); ok {
		t.Error("unexpected manifest row")
	}
}

func TestTrain_TooManyJobsAborts(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	var gates []contract.Obligation
	for i := range 400 {
		gates = append(gates, unionGate(fmt.Sprintf("g%03d", i), sha(12), true))
	}
	r.pol.set(policyView(sha(10), sha(11), gates...))
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.mustReread()
	if v := r.wantState(1, "aborted"); v.Reason != "too-many-jobs" {
		t.Errorf("reason = %q", v.Reason)
	}
}

func TestTrain_NoMandatoryGatesBlocks(t *testing.T) { // PIP-14
	t.Parallel()
	r := newRig(t)
	r.pol.set(policyView(sha(10), sha(11), unionGate("lint", sha(14), false)))
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.mustReread()
	v := r.finishTrain()
	if v.State != "blocked" || !slices.Contains(v.Reasons, candidate.ReasonNoUnionGates) {
		t.Errorf("state = %s, reasons = %v", v.State, v.Reasons)
	}
}

func TestTrain_ForeignReceiptMarkerDoesNotSuppressTheReceipt(t *testing.T) { // SEC-1
	t.Parallel()
	r, a := oneFeatureTrain(t)
	fakeAuthor, err := r.fg.AddActor(t.Context(), "mallory", forge.ActorUser)
	if err != nil {
		t.Fatal(err)
	}
	id := "t:" + repoHex(r.repo) + ":1"
	body := "<!-- lightsout:union:" + id + ":running -->\nforged"
	if _, err = r.fg.AddComment(t.Context(), r.repo, a.issue.Number, fakeAuthor, body); err != nil {
		t.Skipf("the fake forge cannot add a comment as another author: %v", err)
	}
	r.startTrain()
	var factory int
	for _, c := range r.comments(a) {
		if c.Author.ID == r.fg.FactoryActor().ID {
			factory++
		}
	}
	if factory != 1 {
		t.Errorf("%d factory receipts, want 1 despite the forged marker", factory)
	}
}

func TestTrain_TrainRowTooBigAborts(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	var gates []contract.Obligation
	for i := range 150 {
		gates = append(gates, unionGate(fmt.Sprintf("%03d%s", i, strings.Repeat("c", 1000)), sha(12), true))
	}
	r.pol.set(policyView(sha(10), sha(11), gates...))
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.mustReread()
	if v := r.wantState(1, "aborted"); v.Reason != "too-many-jobs" {
		t.Errorf("reason = %q: a train row that could outgrow a payload must not start", v.Reason)
	}
}

func TestPropose_MemberNodeNumberMismatchNeverQualifies(t *testing.T) { // PIP-3, FLG-3, SEC-10
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	a := r.newFeature("a", "featA")
	x := r.newFeature("x", "featB") // never passes Acceptance
	r.pass(a, "run-a")
	// X's node with A's number: the number is the issue whose Acceptance passed, the node is another feature's.
	if err := r.svc.Propose(ctx, r.repo, union.ProposalRequest{
		Ref: "p", Members: []union.FeatureRef{{Node: x.issue.NodeID, Number: a.issue.Number}},
		Values: map[string]string{"featA": "on", "featB": "on"},
	}); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	r.ci(allSuccess)
	if done := r.finishTrain(); done.State != "qualified" {
		t.Fatalf("train = %s (%v)", done.State, done.Reasons)
	}
	if q, err := r.svc.SwitchQualification(ctx, r.repo, x.issue.NodeID); err != nil || q != (switches.Qualification{}) {
		t.Errorf("X (never accepted) qualification = %+v, %v; want none", q, err)
	}
	for seq := 1; seq <= r.sched().Seq; seq++ {
		for _, f := range r.train(seq).Features {
			if f.Node == x.issue.NodeID {
				t.Errorf("train %d carries X", seq)
			}
		}
		if nodes, err := r.svc.TrainFeatures(ctx, r.repo, trainID(r, seq)); err != nil || slices.Contains(nodes, x.issue.NodeID) {
			t.Errorf("TrainFeatures(%d) = %v, %v", seq, nodes, err)
		}
	}
	if len(r.sched().Proposals) != 0 {
		t.Error("a proposal whose member is not bound stayed in the queue")
	}
	if got := r.audits("proposal-dropped"); len(got) != 1 || got[0].Attrs["reason"] != "member-not-bound" {
		t.Errorf("audit records = %+v", got)
	}
}

// trainID is the ID of the seq-th train of the rig's repository.
func trainID(r *rig, seq int) string { return "t:" + repoHex(r.repo) + ":" + strconv.Itoa(seq) }

func TestPropose_DuplicateNumbersRejected(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	err := r.svc.Propose(t.Context(), r.repo, union.ProposalRequest{
		Ref: "dup", Values: map[string]string{},
		Members: []union.FeatureRef{{Node: a.issue.NodeID, Number: a.issue.Number}, {Node: b.issue.NodeID, Number: a.issue.Number}},
	})
	if !errors.Is(err, union.ErrInvalidProposal) {
		t.Errorf("two members of one issue number: err = %v, want ErrInvalidProposal", err)
	}
	if len(r.sched().Proposals) != 0 {
		t.Error("an invalid proposal was queued")
	}
}

func TestPropose_RefusesCharactersJSONEscapes(t *testing.T) { // NFR-5
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	for name, req := range map[string]union.ProposalRequest{
		"value":          r.aloneRequest("p1", a, map[string]string{"featA": "<"}),
		"key":            r.aloneRequest("p2", a, map[string]string{"feat&A": "on"}),
		"quote":          r.aloneRequest("p3", a, map[string]string{"featA": `o"n`}),
		"backslash":      r.aloneRequest("p4", a, map[string]string{"featA": `o\n`}),
		"control":        r.aloneRequest("p5", a, map[string]string{"featA": "o\nn"}),
		"non-ascii":      r.aloneRequest("p6", a, map[string]string{"featA": "é"}),
		"dependency":     {Ref: "p7", Members: r.aloneRequest("p7", a, nil).Members, Values: map[string]string{}, Dependencies: []candidate.Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "<off>"}}},
		"node with html": {Ref: "p8", Members: []union.FeatureRef{{Node: "<b>", Number: a.issue.Number}}, Values: map[string]string{}},
	} {
		if err := r.svc.Propose(t.Context(), r.repo, req); !errors.Is(err, union.ErrInvalidProposal) {
			t.Errorf("%s: err = %v, want ErrInvalidProposal", name, err)
		}
	}
	if err := r.svc.Propose(t.Context(), r.repo, r.aloneRequest("ok", a, map[string]string{"feat.A:1/x-y_z": "on"})); err != nil {
		t.Errorf("a key in the flagd charset: %v", err)
	}
}

func TestPropose_QualifiedProposalDoesNotActivate(t *testing.T) { // PIP-5
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	before := r.manifestOf(sha(3), digest(1), nil)
	if err := r.svc.Propose(t.Context(), r.repo, r.aloneRequest("p", a, map[string]string{"featA": "on"})); err != nil {
		t.Fatal(err)
	}
	r.startTrain()
	r.ci(allSuccess)
	done := r.finishTrain()
	if done.State != "qualified" || done.ProposalRef != "p" {
		t.Fatalf("train = %s, proposal %q", done.State, done.ProposalRef)
	}
	// The factory only wrote receipts and labels: it activated nothing, and enabled no switch.
	if r.fg.comments.Load() == 0 || r.fg.adds.Load() == 0 {
		t.Errorf("writes: %d comments, %d labels added", r.fg.comments.Load(), r.fg.adds.Load())
	}
	if got := r.labels(a); !slices.Equal(got, []string{"lightsout:union-qualified"}) {
		t.Errorf("labels = %v", got)
	}
	after := r.manifestOf(sha(3), digest(1), nil)
	if after.ID() != before.ID() || after.ID() != done.Legs["release-defaults"] {
		t.Errorf("release defaults moved: %s then %s (train %s)", before.ID(), after.ID(), done.Legs["release-defaults"])
	}
	rd := r.manifest(done.Legs["release-defaults"])
	if diff := cmp.Diff(rd.ReleaseDefaults(), rd.Flags()); diff != "" {
		t.Errorf("the release-defaults leg is not the release defaults (-defaults +flags):\n%s", diff)
	}
	tree, err := r.trees.Tree(t.Context(), r.repo, sha(3))
	if err != nil {
		t.Fatal(err)
	}
	if raw, rerr := fs.ReadFile(tree, flagsPath); rerr != nil || string(raw) != flagdDoc(r.flags) {
		t.Errorf("the tree's flags changed: %v\n%s", rerr, raw)
	}
}

func TestTrain_ManifestTooLargeSecondManifestLeavesNoPartialRow(t *testing.T) {
	t.Parallel()
	// The manifests are put in ID order: size the limit so that the first fits and a later one does not.
	probe, _ := oneFeatureTrain(t)
	var sizes []int
	var ids []string
	for _, values := range []map[string]string{nil, {"featA": "on"}, {"featA": "off"}} {
		m := probe.manifestOf(sha(3), digest(1), values)
		env, err := m.Envelope()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(ids, m.ID()) {
			ids = append(ids, m.ID())
			sizes = append(sizes, len(raw))
		}
	}
	order := make([]int, len(ids))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(x, y int) int { return strings.Compare(ids[x], ids[y]) })
	limit := sizes[order[0]]
	if !slices.ContainsFunc(order[1:], func(i int) bool { return sizes[i] > limit }) {
		t.Skip("no manifest is larger than the first by ID")
	}
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxManifestBytes = limit }})
	f := r.newFeature("a", "featA")
	r.pass(f, "run-a")
	r.mustReread()
	v := r.wantState(1, "aborted")
	if v.Reason != "manifest-too-large" || len(v.Manifests) != 0 || len(v.Legs) != 0 || len(r.disp.all()) != 0 {
		t.Errorf("train = %s %q with %d manifests and %d legs", v.State, v.Reason, len(v.Manifests), len(v.Legs))
	}
	for _, id := range ids {
		if _, ok := r.rowRaw("manifest:" + repoHex(r.repo) + ":" + strings.TrimPrefix(id, "sha256:")); ok {
			t.Errorf("manifest row %s was written by an aborted train", id)
		}
	}
}

func TestTrain_PlanOfAnotherIssueLeavesFeatureOut(t *testing.T) { // SEC-10
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	// A's plan reads back as the plan of B's issue.
	r.plans.mu.Lock()
	r.plans.numbers[a.issue.NodeID] = b.issue.Number
	r.plans.mu.Unlock()
	v := r.startTrain()
	if len(v.Features) != 1 || v.Features[0].SwitchKey != "featB" {
		t.Fatalf("features = %+v, want only B", v.Features)
	}
	if len(v.LeftOut) != 1 || v.LeftOut[0].Number != a.issue.Number || v.LeftOut[0].Reason != "plan-mismatch" {
		t.Errorf("left out = %+v", v.LeftOut)
	}
}

// manifestRowOf is the row of a manifest of the train.
func manifestRowOf(r *rig, id string) string {
	return "manifest:" + repoHex(r.repo) + ":" + strings.TrimPrefix(id, "sha256:")
}

func TestQuery_DamagedManifestIsCorrupt(t *testing.T) { // PIP-5, FLG-3
	t.Parallel()
	// otherLeg is a manifest of the train that is not the exact one: the old reads never looked at it.
	otherLeg := func(v trainView) string {
		for _, id := range v.Legs {
			if id != v.Legs["exact"] {
				return id
			}
		}
		return ""
	}
	tests := map[string]func(r *rig, v trainView){
		"exact manifest digest": func(r *rig, v trainView) {
			r.tamper(manifestRowOf(r, v.Legs["exact"]), func(m jsonObject) { m.set("digest", "sha256:"+strings.Repeat("1", 64)) })
		},
		"exact envelope digest on the train": func(r *rig, _ trainView) {
			r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) { m.first("manifests").set("envelope_digest", "sha256:"+strings.Repeat("2", 64)) })
		},
		"another leg's manifest": func(r *rig, v trainView) {
			id := otherLeg(v)
			if id == "" {
				r.t.Fatal("the train has a single manifest")
			}
			r.tamper(manifestRowOf(r, id), func(m jsonObject) { m.set("digest", "sha256:"+strings.Repeat("1", 64)) })
		},
		"candidate of the train row": func(r *rig, _ trainView) {
			r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) { m.object("candidate").set("sha", sha(9)) })
		},
		"policy revision of the train row": func(r *rig, _ trainView) {
			r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) { m.object("policy").set("revision", sha(9)) })
		},
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, a := oneFeatureTrain(t)
			r.startTrain()
			r.ci(allSuccess)
			v := r.finishTrain()
			if v.State != "qualified" {
				t.Fatalf("state = %s", v.State)
			}
			exact := v.Legs["exact"]
			if q, err := r.svc.Qualified(t.Context(), r.repo, exact); err != nil || !q {
				t.Fatalf("before the damage: %v, %v", q, err)
			}
			mut(r, v)
			if q, err := r.svc.Qualified(t.Context(), r.repo, exact); !errors.Is(err, union.ErrCorrupt) || q {
				t.Errorf("Qualified = %v, %v, want ErrCorrupt", q, err)
			}
			if q, err := r.svc.SwitchQualification(t.Context(), r.repo, a.issue.NodeID); !errors.Is(err, union.ErrCorrupt) || q.Status != "" {
				t.Errorf("SwitchQualification = %+v, %v, want ErrCorrupt", q, err)
			}
		})
	}
}

// TestTrain_RowCandidateMustMatchManifests: a train row whose candidate or policy is not the one its manifests pin is
// damaged, and the train is never judged on it: no expand merge is bound to it either.
func TestTrain_RowCandidateMustMatchManifests(t *testing.T) { // PIP-5, PIP-9
	t.Parallel()
	tests := map[string]func(m jsonObject){
		"candidate sha":           func(m jsonObject) { m.object("candidate").set("sha", sha(9)) },
		"candidate artifact":      func(m jsonObject) { m.object("candidate").set("artifact", digest(9)) },
		"policy revision":         func(m jsonObject) { m.object("policy").set("revision", sha(9)) },
		"policy install revision": func(m jsonObject) { m.object("policy").set("install_revision", sha(9)) },
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := oneFeatureTrain(t)
			if _, err := r.svc.AssignContractTrain(t.Context(), r.repo, "c", expandMerge); !errors.Is(err, union.ErrExpandNotQualified) {
				t.Fatal(err)
			}
			r.startTrain()
			r.ci(allSuccess)
			jobs, reads := len(r.disp.all()), r.results.readCount()
			r.tamper("train:"+repoHex(r.repo)+":1", mut)
			r.mustReread()
			if s := r.sched(); s.Stop == nil || s.Stop.Reason != "train-row-damaged" || s.Current != "" {
				t.Fatalf("schedule = %+v, want the line stopped on a damaged train row", s)
			}
			if len(r.disp.all()) != jobs || r.results.readCount() != reads {
				t.Error("a train was judged on corrupted data")
			}
			if _, ok := r.rowRaw(expandRowOf(r, expandMerge)); ok {
				t.Error("an expand merge was bound to a train that does not pin what it ran")
			}
		})
	}
}

// TestTrain_ManifestForgeAndRepoMustMatch: a manifest of another forge or repository than the service's and the
// train's is damage, even when the train row and the stored envelope agree on its digest: nothing is qualified on it,
// and the line stops on re-read (the train is never judged on it).
func TestTrain_ManifestForgeAndRepoMustMatch(t *testing.T) { // PIP-5, PIP-14, SEC-11
	t.Parallel()
	// otherRepo rebuilds every manifest of the train for another repository, so the matrix stays consistent, and puts
	// them in the train's place: their rows, the train row's envelope digests and legs, and the qual row. Only the pin
	// of the manifests to the train's repository is left to catch it. It returns the new exact manifest's ID.
	otherRepo := func(t *testing.T, r *rig, v trainView, qualified bool) string {
		t.Helper()
		ids := map[string]string{}
		digests := map[string]string{}
		for _, tm := range v.Manifests {
			orig := r.manifest(tm.ID)
			proposal := map[string]string{}
			for _, f := range orig.Flags() {
				proposal[f.Key] = f.Variant
			}
			other, err := candidate.Build(t.Context(), r.trees, r.ver, candidate.Input{
				Forge: forgeName, Repo: "other-repo", Source: orig.Source(), ArtifactDigest: orig.ArtifactDigest(),
				Policy: r.pol.view.Effective, Proposal: proposal, Dependencies: orig.Dependencies(),
			})
			if err != nil {
				t.Fatal(err)
			}
			env, err := other.Envelope()
			if err != nil {
				t.Fatal(err)
			}
			r.plant(manifestRowOf(r, other.ID()), env)
			ids[tm.ID], digests[tm.ID] = other.ID(), env.Digest
		}
		r.tamper("train:"+repoHex(r.repo)+":1", func(m jsonObject) {
			list, _ := m.m["manifests"].([]any)
			for _, item := range list {
				e, _ := item.(map[string]any)
				old, _ := e["id"].(string)
				e["id"], e["envelope_digest"] = ids[old], digests[old]
			}
			legs := m.object("legs")
			for name, id := range legs.m {
				old, _ := id.(string)
				legs.set(name, ids[old])
			}
		})
		exact := ids[v.Legs["exact"]]
		if qualified {
			r.plant("qual:"+repoHex(r.repo)+":"+strings.TrimPrefix(exact, "sha256:"), map[string]any{"v": 1, "manifest": exact, "seq": 1})
		}
		return exact
	}
	denied := func(t *testing.T, r *rig, exact string) {
		t.Helper()
		if ok, err := r.svc.Qualified(t.Context(), r.repo, exact); !errors.Is(err, union.ErrCorrupt) || ok {
			t.Errorf("Qualified = %v, %v, want ErrCorrupt", ok, err)
		}
		if q, err := r.svc.SwitchQualification(t.Context(), r.repo, r.feats["a"].issue.NodeID); !errors.Is(err, union.ErrCorrupt) || q.Status != "" {
			t.Errorf("SwitchQualification = %+v, %v, want ErrCorrupt", q, err)
		}
	}
	stopped := func(t *testing.T, r *rig) {
		t.Helper()
		r.mustReread()
		if s := r.sched(); s.Stop == nil || s.Stop.Reason != "train-row-damaged" || s.Current != "" {
			t.Errorf("schedule = %+v, want the line stopped on a damaged train row", s)
		}
	}
	t.Run("forge, finished train", func(t *testing.T) {
		t.Parallel()
		r, v1 := qualifyTrain1(t)
		r.svc = r.serviceWith(func(c *union.Config) { c.Forge = "gitlab" })
		denied(t, r, v1.Legs["exact"])
	})
	t.Run("forge, running train", func(t *testing.T) {
		t.Parallel()
		r, _ := oneFeatureTrain(t)
		r.startTrain()
		r.ci(allSuccess)
		r.svc = r.serviceWith(func(c *union.Config) { c.Forge = "gitlab" })
		stopped(t, r)
	})
	t.Run("repo, finished train", func(t *testing.T) {
		t.Parallel()
		r, v1 := qualifyTrain1(t)
		denied(t, r, otherRepo(t, r, v1, true))
	})
	t.Run("repo, running train", func(t *testing.T) {
		t.Parallel()
		r, _ := oneFeatureTrain(t)
		r.startTrain()
		r.ci(allSuccess)
		otherRepo(t, r, r.train(1), false)
		stopped(t, r)
	})
}
