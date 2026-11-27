// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// driftCases move what a pass rests on. Each gets the same two outcomes: before the publish the pass is withdrawn,
// after it a failure supersedes the pass.
var driftCases = []struct {
	name string
	// lightsOn makes the change need an owner's approval, so an approval is among what can drift.
	lightsOn bool
	drift    func(r *rig, pr int)
}{
	{"policy revision advance", false, func(r *rig, _ int) { r.advancePolicy() }},
	{"pull request body edit", false, func(r *rig, pr int) { r.setBody(pr, "an edit\n") }},
	{"owner revoked", true, func(r *rig, _ int) {
		if err := r.fg.RevokeActor(r.t.Context(), r.carol.ID); err != nil {
			r.t.Fatal(err)
		}
	}},
}

// approvedChange builds a lights-on change whose owner approved the exact head.
func approvedChange(t *testing.T, r *rig) (pr int, cand string) {
	t.Helper()
	pr, cand = ready(t, r)
	r.setBody(pr, declaration)
	r.tick(pr)
	for _, tg := range r.targetsOf(pr) {
		if err := r.approve(pr, r.carol, "approve-lights-on", tg.Revision); err != nil {
			t.Fatal(err)
		}
	}
	return pr, cand
}

func TestVerify_PublishRechecksDrift(t *testing.T) { // SEC-10, CON-2
	t.Parallel()
	for i := range driftCases {
		tc := &driftCases[i]
		t.Run(tc.name+" before the publish", func(t *testing.T) {
			t.Parallel()
			r, pr, cand := driftRig(t, tc.lightsOn)
			r.tick(pr) // the intent
			if st := r.candidateState(pr, cand); st != "intent" {
				t.Fatalf("setup: state %s", st)
			}
			tc.drift(r, pr)
			r.tick(pr)
			if r.successes(cand) != 0 || r.candidateState(pr, cand) != "withdrawn" {
				t.Fatalf("state %s with %d successes, want withdrawn and none", r.candidateState(pr, cand), r.successes(cand))
			}
			if r.auditCount("verify-pass-withdrawn") != 1 {
				t.Errorf("withdrawn records = %d", r.auditCount("verify-pass-withdrawn"))
			}
		})
		t.Run(tc.name+" after the publish", func(t *testing.T) {
			t.Parallel()
			r, pr, cand := driftRig(t, tc.lightsOn)
			r.ticks(2, pr)
			if r.successes(cand) != 1 {
				t.Fatalf("setup: no pass published: %+v", r.runs(cand))
			}
			tc.drift(r, pr)
			r.tick(pr)
			latest := r.latest(cand)
			if latest.Conclusion != forge.ConclusionFailure || !strings.Contains(latest.Output.Title, "revoked") {
				t.Fatalf("latest run = %+v, want a failure that revokes the pass", latest)
			}
			if r.candidateState(pr, cand) != "revoked" || r.auditCount("verify-pass-revoked") != 1 {
				t.Errorf("state %s, %d revocations", r.candidateState(pr, cand), r.auditCount("verify-pass-revoked"))
			}
		})
	}
}

// driftRig is a change ready to pass, on the lights-on route with the owner's approval when lightsOn.
func driftRig(t *testing.T, lightsOn bool) (r *rig, pr int, cand string) {
	t.Helper()
	r = newRig(t, memStore, func(o *rigOpts) {
		if lightsOn {
			o.unaudited, o.rules = true, lightsOnRules
		}
	})
	if lightsOn {
		pr, cand = approvedChange(t, r)
	} else {
		pr, cand = ready(t, r)
	}
	return r, pr, cand
}

func TestVerify_HaltPreventsEnqueueIntentAndPublish(t *testing.T) { // SEC-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		r.halt.set(true)
		factory := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		r.tick(factory)
		if es, _ := r.fg.QueueEntries(t.Context(), r.repo); len(es) != 0 {
			t.Fatalf("a pull request was queued while halted: %+v", es)
		}
		r.halt.set(false)
		pr, cand := ready(t, r)
		r.halt.set(true)
		r.ticks(3, pr)
		if st := r.candidateState(pr, cand); st == "intent" || st == "published" || r.successes(cand) != 0 {
			t.Fatalf("an intent or a pass while halted: state %s, %+v", st, r.runs(cand))
		}
		r.halt.set(false)
		r.tick(pr) // the intent
		r.halt.set(true)
		r.ticks(2, pr)
		if r.successes(cand) != 0 || r.candidateState(pr, cand) == "published" {
			t.Fatalf("published while halted: %+v", r.runs(cand))
		}
	})
}

func TestRevokeHalted_SupersedesPublishedAndIntent(t *testing.T) { // SEC-6
	t.Parallel()
	t.Run("a published pass", func(t *testing.T) {
		t.Parallel()
		forEachStore(t, func(t *testing.T, mk storeMaker) { t.Helper(); revokePublished(t, newRig(t, mk)) })
	})
	t.Run("an intent and a late success", func(t *testing.T) {
		t.Parallel()
		forEachStore(t, func(t *testing.T, mk storeMaker) { t.Helper(); revokeIntent(t, newRig(t, mk)) })
	})
}

func revokePublished(t *testing.T, r *rig) {
	t.Helper()
	{
		pubPR, pub := ready(t, r)
		r.ticks(2, pubPR)
		if r.successes(pub) != 1 {
			t.Fatalf("setup: %+v", r.runs(pub))
		}
		// Another required check starts again after the pass: the pass stands until the halt revokes it.
		if _, err := r.fg.AddCheckRun(t.Context(), forge.CheckRun{
			Repo: r.repo, HeadSHA: pub, Name: "ci", ProducerAppID: "15368", Status: forge.CheckInProgress, Started: r.clock.Now().Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		r.halt.set(true)
		before := r.successes(pub)
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		latest := r.latest(pub)
		if latest.Conclusion != forge.ConclusionFailure || !strings.Contains(latest.Output.Summary, "halted") {
			t.Fatalf("latest = %+v, want a halted failure", latest)
		}
		if r.candidateState(pubPR, pub) != "revoked" || r.successes(pub) != before {
			t.Errorf("state %s, successes %d (was %d)", r.candidateState(pubPR, pub), r.successes(pub), before)
		}
		// Idempotent: a second tick writes nothing more.
		n := len(r.runs(pub))
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(r.runs(pub)) != n {
			t.Errorf("a second revocation wrote %d more runs", len(r.runs(pub))-n)
		}
		// Nothing is dequeued.
		if es, _ := r.fg.QueueEntries(t.Context(), r.repo); len(es) == 0 {
			t.Error("the queue was emptied")
		}
	}
}

func revokeIntent(t *testing.T, r *rig) {
	t.Helper()
	{
		pr, cand := ready(t, r)
		r.tick(pr) // an intent
		r.halt.set(true)
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if r.latest(cand).Conclusion != forge.ConclusionFailure || r.candidateState(pr, cand) != "revoked" {
			t.Fatalf("intent not revoked: %+v, state %s", r.runs(cand), r.candidateState(pr, cand))
		}
		// A success that lands after the halt, from a publish already in flight, is undone on the next tick.
		if _, err := r.fg.CreateCheckRun(t.Context(), r.repo, forge.CheckRunInput{
			HeadSHA: cand, Name: "lightsout/verify", Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess,
		}); err != nil {
			t.Fatal(err)
		}
		if r.latest(cand).Conclusion != forge.ConclusionSuccess {
			t.Fatal("setup: the late success did not land")
		}
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := r.latest(cand); got.Conclusion != forge.ConclusionFailure {
			t.Errorf("the late success stands: %+v", got)
		}
	}
}

func TestRevokeHalted_NoopWhenRunning(t *testing.T) { // SEC-6
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(2, pr)
		n := len(r.runs(cand))
		if err := r.v.RevokeHalted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(r.runs(cand)) != n || r.successes(cand) != 1 {
			t.Errorf("a running installation was revoked: %+v", r.runs(cand))
		}
	})
}

func TestVerifier_TaskRunsRevokeHalted_SEC6(t *testing.T) {
	t.Parallel()
	r := newRig(t, memStore)
	task := r.v.Task()
	if task.Name != "verify-revoke-halted" || task.Every != 2*time.Second || task.Run == nil {
		t.Fatalf("Task = %+v, want verify-revoke-halted every 2s", task)
	}
	pr, cand := ready(t, r)
	r.ticks(2, pr)
	if r.successes(cand) != 1 {
		t.Fatalf("setup: %+v", r.runs(cand))
	}
	if err := task.Run(t.Context()); err != nil || r.latest(cand).Conclusion != forge.ConclusionSuccess {
		t.Fatalf("an unhalted run changed the pass: %v %+v", err, r.latest(cand))
	}
	r.halt.set(true)
	if err := task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if latest := r.latest(cand); latest.Conclusion != forge.ConclusionFailure || !strings.Contains(latest.Output.Summary, "halted") {
		t.Fatalf("latest = %+v, want a halted failure", latest)
	}
	if st := r.candidateState(pr, cand); st != "revoked" {
		t.Errorf("state = %s, want revoked", st)
	}
}
