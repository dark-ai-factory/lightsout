// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"errors"
	"strconv"
	"testing"

	"github.com/elliott-davis/lightsout/internal/authz"
)

func TestVerify_CandidateCapKeepsPublished(t *testing.T) { // PIP-2
	var st prState
	live := map[string]bool{"pub": true, "intent": true, "revoked": true}
	st.addCandidate(candidateState{SHA: "pub", State: statePublished}, live)
	st.addCandidate(candidateState{SHA: "intent", State: stateIntent}, live)
	st.addCandidate(candidateState{SHA: "revoked", State: stateRevoked}, live)
	for i := range 40 {
		st.addCandidate(candidateState{SHA: "c" + strconv.Itoa(i), State: stateEvaluated}, live)
	}
	if len(st.Candidates) != maxCandidates {
		t.Fatalf("candidates = %d, want %d", len(st.Candidates), maxCandidates)
	}
	for _, sha := range []string{"pub", "intent", "revoked"} {
		if st.candidate(sha) == nil {
			t.Errorf("%s was evicted", sha)
		}
	}
	if st.candidate("c0") != nil || st.candidate("c39") == nil {
		t.Error("the oldest evaluated candidate must go first, the newest stay")
	}
	// Full of candidates that must stay: no room, and the caller blocks with candidate-limit.
	var full prState
	allLive := map[string]bool{}
	for i := range maxCandidates {
		sha := "p" + strconv.Itoa(i)
		allLive[sha] = true
		full.addCandidate(candidateState{SHA: sha, State: statePublished}, allLive)
	}
	if full.addCandidate(candidateState{SHA: "new", State: stateEvaluated}, allLive) || len(full.Candidates) != maxCandidates {
		t.Error("a candidate was added over sixteen that must stay")
	}
	// A protected candidate that is in no current group can no longer merge: the oldest of those makes room.
	delete(allLive, "p3")
	if !full.addCandidate(candidateState{SHA: "new", State: stateEvaluated}, allLive) || full.candidate("p3") != nil || full.candidate("new") == nil || len(full.Candidates) != maxCandidates {
		t.Errorf("a protected candidate that is in no group was not evicted: %+v", full.Candidates)
	}
}

func TestVerify_PendingCapPerArea(t *testing.T) { // SEC-10
	var st prState
	for i := range maxPendingPerArea {
		if !st.addPending(pendingApproval{Comment: "a" + strconv.Itoa(i), Op: "approve-lights-on", Revision: "r", Principal: "p" + strconv.Itoa(i), Area: "A"}) {
			t.Fatalf("entry %d refused", i)
		}
	}
	if st.addPending(pendingApproval{Comment: "late", Op: "approve-lights-on", Revision: "r", Principal: "late", Area: "A"}) {
		t.Error("a ninth entry in area A was accepted")
	}
	if !st.addPending(pendingApproval{Comment: "b1", Op: "approve-lights-on", Revision: "r", Principal: "p0", Area: "B"}) {
		t.Error("area A being full blocked area B")
	}
	if !st.addPending(pendingApproval{Comment: "x1", Op: "approve-path-exception", Revision: "r", Principal: "p0", Area: "A"}) {
		t.Error("a full lights-on area blocked a path exception for the same paths")
	}
	// A newer comment of the same principal for the same revision replaces its older one, even in a full area.
	if !st.addPending(pendingApproval{Comment: "a0-newer", Op: "approve-lights-on", Revision: "r", Principal: "p0", Area: "A"}) {
		t.Error("a principal's newer comment was refused in a full area")
	}
}

func TestVerify_UsedRingEvictsOldest(t *testing.T) { // SEC-10
	var st prState
	for i := range maxUsed + 10 {
		st.markUsed("c" + strconv.Itoa(i))
	}
	if len(st.Used) != maxUsed || st.Used[0] != "c10" {
		t.Errorf("used = %d entries from %s, want %d from c10", len(st.Used), st.Used[0], maxUsed)
	}
}

func TestVerify_ConsumedCommentIsNotPendingAgain(t *testing.T) { // SEC-10
	var st prState
	st.markUsed("spent")
	if !st.addPending(pendingApproval{Comment: "spent", Op: "approve-lights-on", Revision: "r", Principal: "p", Area: "A"}) || len(st.Pending) != 0 {
		t.Errorf("a consumed comment became pending evidence again: %+v", st.Pending)
	}
}

func TestVerify_CommentIsPendingOnce(t *testing.T) { // SEC-10, CON-8
	var st prState
	st.addPending(pendingApproval{Comment: "c1", Op: "approve-lights-on", Revision: "r", Principal: "p", Area: "A"})
	st.addPending(pendingApproval{Comment: "c2", Op: "approve-lights-on", Revision: "r", Principal: "p", Area: "B"})
	// c2 comes again, naming the first area, and then c1 comes again naming the second: no ID is ever in two entries.
	st.addPending(pendingApproval{Comment: "c2", Op: "approve-lights-on", Revision: "r", Principal: "p", Area: "A"})
	st.addPending(pendingApproval{Comment: "c1", Op: "approve-lights-on", Revision: "r", Principal: "p", Area: "B"})
	st.addPending(pendingApproval{Comment: "c3", Op: "approve-lights-on", Revision: "r", Principal: "p", Area: "B"})
	st.addPending(pendingApproval{Comment: "c1", Op: "approve-lights-on", Revision: "r", Principal: "q", Area: "C"})
	seen := map[string]bool{}
	for _, p := range st.Pending {
		if seen[p.Comment] {
			t.Fatalf("comment %s is pending twice: %+v", p.Comment, st.Pending)
		}
		seen[p.Comment] = true
	}
	// A comment routed again replaces its own entry and no other.
	var two prState
	two.addPending(pendingApproval{Comment: "c1", Op: "approve-lights-on", Revision: "r", Principal: "p", Area: "A"})
	two.addPending(pendingApproval{Comment: "c2", Op: "approve-lights-on", Revision: "r", Principal: "p", Area: "B"})
	two.addPending(pendingApproval{Comment: "c2", Op: "approve-lights-on", Revision: "r", Principal: "p", Area: "B"})
	if len(two.Pending) != 2 || two.Pending[0].Comment != "c1" || two.Pending[1].Comment != "c2" {
		t.Errorf("pending = %+v, want c1 and c2 untouched by the redelivery", two.Pending)
	}
}

func TestVerify_OneDecisionNeverStandsForTwoTargets(t *testing.T) { // SEC-10, CON-8
	t.Parallel()
	ta := authz.Target{Operation: authz.OpApproveLightsOn, Revision: "r", Paths: []string{"a"}}
	tb := authz.Target{Operation: authz.OpApproveLightsOn, Revision: "r", Paths: []string{"b"}}
	ea := pendingApproval{Comment: "c1", Op: string(authz.OpApproveLightsOn), Revision: "r", Area: areaKey(ta.Paths)}
	eb := pendingApproval{Comment: "c1", Op: string(authz.OpApproveLightsOn), Revision: "r", Area: areaKey(tb.Paths)}
	// The same comment recorded for both areas fills one target only: the intent is incomplete, not two requests.
	if got, err := chooseApprovals([]authz.Target{ta, tb}, []pendingApproval{ea, eb}); !errors.Is(err, errIncompleteApprovals) {
		t.Errorf("a duplicated comment gave %+v, %v; want errIncompleteApprovals", got, err)
	}
	eb.Comment = "c2"
	got, err := chooseApprovals([]authz.Target{ta, tb}, []pendingApproval{ea, eb})
	if err != nil || len(got) != 2 || got[0].Comment != "c1" || got[1].Comment != "c2" {
		t.Errorf("two comments gave %+v, %v", got, err)
	}
}
