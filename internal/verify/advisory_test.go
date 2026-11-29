// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// dropVerify removes the requirement for lightsout/verify: the advisory repository's rules.
func dropVerify(r *forge.BranchRules) {
	r.RequiredChecks = slices.DeleteFunc(r.RequiredChecks, func(c forge.RequiredCheck) bool { return c.Context == verify.CheckName })
}

func advisoryRig(t *testing.T, mk storeMaker) *rig {
	t.Helper()
	return newRig(t, mk, func(o *rigOpts) { o.rules, o.advisory = dropVerify, []string{"self"} })
}

const advisoryPhrase = "not a required check on this branch"

func TestVerify_AdvisoryCandidateBlocksOnNoActivePolicy(t *testing.T) { // PIP-1, INTG-1
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := advisoryRig(t, mk)
		pr, cand := ready(t, r)
		r.pol.mu.Lock()
		r.pol.err = activation.ErrNoActivePolicy
		r.pol.mu.Unlock()
		r.ticks(3, pr)
		l := r.latest(cand)
		if r.successes(cand) != 0 || l.Conclusion != forge.ConclusionFailure || !strings.Contains(l.Output.Title, "blocked") {
			t.Fatalf("candidate check = %+v, want a failure titled blocked", r.runs(cand))
		}
		if lb := r.labels(pr); len(lb) != 1 || lb[0] != "blocked" {
			t.Errorf("labels = %v, want the verify-blocked label", lb)
		}
		for _, want := range []string{"`rules`: pass (" + verify.ReasonVerifyAdvisory, "no-active-policy", advisoryPhrase} {
			if !strings.Contains(l.Output.Summary, want) {
				t.Errorf("summary lacks %q:\n%s", want, l.Output.Summary)
			}
		}
	})
}

// TestVerify_AdvisoryWithoutAuditorRefuses: advisory needs the auditor's view of the bypass list; an unaudited reader
// is refused, so no pass is published and nothing is enqueued.
func TestVerify_AdvisoryWithoutAuditorRefuses(t *testing.T) { // SEC-2, SEC-11
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) { o.rules, o.advisory, o.unaudited = dropVerify, []string{"self"}, true })
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		mode, reasons, _ := r.repoRowOf()
		if mode != string(verify.RulesRefused) {
			t.Fatalf("mode = %s %v, want refused", mode, reasons)
		}
		for _, want := range []string{verify.ReasonVerifyNotRequired, verify.ReasonListHidden} {
			if !slices.Contains(reasons, want) {
				t.Errorf("reasons = %v, want %s", reasons, want)
			}
		}
		if r.successes(cand) != 0 {
			t.Errorf("a success was written on the candidate: %+v", r.runs(cand))
		}
		if r.flaky.enqueues != 0 {
			t.Errorf("Enqueue was called %d times", r.flaky.enqueues)
		}
	})
}

func TestVerify_AdvisoryOnlyForListedRepo(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, _ *rig) {
		t.Helper()
		r := newRig(t, memStore, func(o *rigOpts) { o.rules, o.advisory = dropVerify, []string{"99999"} })
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		l := r.latest(cand)
		if r.successes(cand) != 0 || l.Conclusion != forge.ConclusionFailure || !strings.Contains(l.Output.Summary, verify.ReasonVerifyNotRequired) {
			t.Fatalf("an unlisted repository without the requirement = %+v, want refused", r.runs(cand))
		}
	})
}

func controlRig(t *testing.T, mk storeMaker) *rig {
	t.Helper()
	return newRig(t, mk)
}

func TestVerify_AdvisoryNeverEnqueues(t *testing.T) { // SEC-2
	t.Parallel()
	tests := []struct {
		name         string
		rig          func(t *testing.T, mk storeMaker) *rig
		wantEnqueues int
	}{
		// The control shows the same setup does enqueue when the rules are dark, so the zero below is the mode's doing.
		{"control: dark rules enqueue", controlRig, 1},
		{"advisory rules never enqueue", advisoryRig, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			memOnly(t, func(t *testing.T, _ *rig) {
				t.Helper()
				r := tc.rig(t, memStore)
				// addPR with factory=true registers the plan itself.
				pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, true)
				r.ticks(4, pr)
				if r.flaky.enqueues != tc.wantEnqueues {
					t.Fatalf("Enqueue was called %d times, want %d", r.flaky.enqueues, tc.wantEnqueues)
				}
				if tc.wantEnqueues == 0 {
					es, err := r.fg.QueueEntries(t.Context(), r.repo)
					if err != nil || len(es) != 0 {
						t.Fatalf("queue entries = %v, %v, want none", es, err)
					}
				}
			})
		})
	}
}

func TestVerify_AdvisoryAdmissionSaysAdvisory(t *testing.T) { // PIP-1
	memOnly(t, func(t *testing.T, _ *rig) {
		t.Helper()
		r := advisoryRig(t, memStore)
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		r.ticks(2, pr)
		l := r.latest(r.headOf(pr))
		if !strings.Contains(l.Output.Title, "Admitted") || !strings.Contains(l.Output.Summary, advisoryPhrase) {
			t.Fatalf("admission = %+v, want Admitted with the advisory note", l.Output)
		}
	})
}

func TestVerify_AdvisoryFlipIsDrift(t *testing.T) { // SEC-2
	memOnly(t, func(t *testing.T, _ *rig) {
		t.Helper()
		r := advisoryRig(t, memStore)
		pr, cand := ready(t, r)
		r.tick(pr) // the intent
		if r.candidateState(pr, cand) != "intent" {
			t.Fatalf("setup: state %s", r.candidateState(pr, cand))
		}
		// The rules gain the requirement before the publish: the mode is no longer the one the intent decided under.
		rules := goodRulesFor(r.fg.FactoryAppID())
		rules.RequiredChecks = append(rules.RequiredChecks, forge.RequiredCheck{Context: "ci", AppID: "15368"})
		if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", rules); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(1)
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		if n := r.successes(cand); n != 0 {
			t.Fatalf("a success published under rules that moved from advisory: %+v", r.runs(cand))
		}
	})
}

func TestVerify_AdvisoryMergeRecordsMode(t *testing.T) { // SEC-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := advisoryRig(t, mk)
		pr, cand := ready(t, r)
		r.tick(pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		found := false
		for _, e := range r.entries() {
			if e.Target == "merge-without-verdict" {
				found = true
				if e.Attrs["rules_mode"] != string(verify.RulesAdvisory) || e.Attrs["prev_mode"] != string(verify.RulesAdvisory) {
					t.Errorf("rules_mode = %q, prev_mode = %q, want advisory for both", e.Attrs["rules_mode"], e.Attrs["prev_mode"])
				}
			}
		}
		if !found {
			t.Fatal("no merge-without-verdict record")
		}
	})
}

// TestVerify_MergeBreachCarriesBothModes: one repository pass sees a merge without a pass and the move from dark to
// advisory, and the breach says both.
func TestVerify_MergeBreachCarriesBothModes(t *testing.T) { // SEC-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) { o.advisory = []string{"self"} })
		pr, cand := ready(t, r)
		r.tick(pr) // the row holds dark; the intent is recorded but no pass is published
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		rules := goodRulesFor(r.fg.FactoryAppID())
		dropVerify(&rules)
		if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", rules); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range r.entries() {
			if e.Target == "merge-without-verdict" {
				found = true
				if e.Attrs["prev_mode"] != string(verify.RulesDark) || e.Attrs["rules_mode"] != string(verify.RulesAdvisory) {
					t.Errorf("prev_mode = %q, rules_mode = %q, want dark and advisory", e.Attrs["prev_mode"], e.Attrs["rules_mode"])
				}
			}
		}
		if !found {
			t.Fatal("no merge-without-verdict record")
		}
	})
}

func TestVerify_AdvisoryTransitionAudited(t *testing.T) { // SEC-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := advisoryRig(t, mk)
		r.tick()
		if n := r.auditCount("rules-mode"); n != 1 {
			t.Fatalf("rules-mode records = %d after entering advisory, want 1", n)
		}
		r.tick()
		if n := r.auditCount("rules-mode"); n != 1 {
			t.Fatalf("rules-mode records = %d with no change, want 1", n)
		}
		rules := goodRulesFor(r.fg.FactoryAppID())
		if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", rules); err != nil {
			t.Fatal(err)
		}
		r.tick()
		var got []string
		for _, e := range r.entries() {
			if e.Target == "rules-mode" {
				got = append(got, e.Attrs["prev_mode"]+">"+e.Outcome)
			}
		}
		if want := []string{">advisory", "advisory>dark"}; !slices.Equal(got, want) {
			t.Fatalf("rules-mode records = %v, want %v", got, want)
		}
	})
}

// TestVerify_EnqueueReadsRulesAgain: the rules move between the repository pass and the enqueue. The mode the row
// holds is stale, so nothing is enqueued and the repository pass is woken to decide again.
func TestVerify_EnqueueReadsRulesAgain(t *testing.T) { // SEC-2, SEC-10
	t.Parallel()
	tests := []struct {
		name   string
		listed bool // the repository is in verify.advisoryRepos
		drift  bool // the requirement for lightsout/verify is dropped after the repository pass
	}{
		{"control: rules unchanged", true, false},
		{"dark to advisory", true, true},
		{"dark to refused", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			forEachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				checkEnqueueRereadsRules(t, mk, tc.listed, tc.drift)
			})
		})
	}
}

func checkEnqueueRereadsRules(t *testing.T, mk storeMaker, listed, drift bool) {
	t.Helper()
	r := newRig(t, mk, func(o *rigOpts) {
		if listed {
			o.advisory = []string{"self"}
		}
	})
	pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
	r.tick() // the repository pass writes the dark row
	if drift {
		rules := goodRulesFor(r.fg.FactoryAppID())
		dropVerify(&rules)
		if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", rules); err != nil {
			t.Fatal(err)
		}
	}
	key := loop.VerifySubject(forgeName, r.repo)
	before := r.wanted(key)
	r.clock.Advance(time.Second)
	if err := r.reread(pr); err != nil { // no repository pass first: the row is stale
		t.Fatal(err)
	}
	if !drift {
		if r.flaky.enqueues != 1 {
			t.Fatalf("control: %d enqueues, want exactly 1", r.flaky.enqueues)
		}
		return
	}
	if r.flaky.enqueues != 0 {
		t.Errorf("Enqueue was called %d times on rules that moved out of dark", r.flaky.enqueues)
	}
	if r.wanted(key) == before {
		t.Error("the repository subject was not woken")
	}
}

// TestVerify_EnqueueSkipOnStaleDigestWakesThePullRequest: the branch rules move in a way that keeps the mode dark but
// changes the digest, between the repository pass and the pull request's re-read. The row is stale, so nothing is
// enqueued; the repository subject and the pull request itself are woken, so the next pass enqueues exactly once
// instead of waiting for an unrelated event.
func TestVerify_EnqueueSkipOnStaleDigestWakesThePullRequest(t *testing.T) { // PIP-2, SEC-10
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		r.tick() // the repository pass writes the dark row
		rules := goodRulesFor(r.fg.FactoryAppID())
		rules.RequiredChecks = append(rules.RequiredChecks, forge.RequiredCheck{Context: "ci", AppID: "15368"}, forge.RequiredCheck{Context: "lint", AppID: "15368"})
		if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", rules); err != nil {
			t.Fatal(err)
		}
		repoKey, prKey := loop.VerifySubject(forgeName, r.repo), verify.PRSubject(forgeName, r.repo, pr)
		repoBefore, prBefore := r.wanted(repoKey), r.wanted(prKey)
		r.clock.Advance(time.Second)
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		if r.flaky.enqueues != 0 {
			t.Fatalf("Enqueue was called %d times on a stale row", r.flaky.enqueues)
		}
		if r.wanted(repoKey) == repoBefore {
			t.Error("the repository subject was not woken")
		}
		if r.wanted(prKey) == prBefore {
			t.Error("the pull request was not woken")
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		if r.flaky.enqueues != 1 {
			t.Fatalf("%d enqueues after the repository pass and the woken re-read, want exactly 1", r.flaky.enqueues)
		}
	})
}

// TestVerify_EnqueueRereadFailureDoesNotEnqueue: the rules read succeeds for the repository pass and fails on the
// enqueue's own read. Nothing is enqueued. An incomplete read counts as refused rules and wakes the repository pass; any
// other error is returned so the re-read is retried.
func TestVerify_EnqueueRereadFailureDoesNotEnqueue(t *testing.T) { // SEC-10
	t.Parallel()
	errBoom := errors.New("the rules read broke")
	tests := []struct {
		name     string
		err      error
		wantErr  bool
		wantWake bool
	}{
		{"incomplete", forge.ErrIncomplete, false, true},
		{"generic error", errBoom, true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			forEachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				r := newRig(t, mk)
				pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
				r.tick() // the repository pass reads the rules and writes the dark row
				key := loop.VerifySubject(forgeName, r.repo)
				before, reads := r.wanted(key), r.rules.readCount()
				r.rules.fail(tc.err)
				r.clock.Advance(time.Second)
				err := r.reread(pr)
				if (err != nil) != tc.wantErr || (tc.wantErr && !errors.Is(err, tc.err)) {
					t.Fatalf("re-read = %v, want an error %t wrapping %v", err, tc.wantErr, tc.err)
				}
				if r.rules.readCount() == reads {
					t.Fatal("setup: the re-read never read the rules")
				}
				if r.flaky.enqueues != 0 {
					t.Errorf("Enqueue was called %d times after the rules read failed", r.flaky.enqueues)
				}
				if woken := r.wanted(key) != before; woken != tc.wantWake {
					t.Errorf("repository subject woken = %t, want %t", woken, tc.wantWake)
				}
			})
		})
	}
}

func TestReview_AdmissionNoteFollowsMode_DarkToAdvisory(t *testing.T) { // PIP-1
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, func(o *rigOpts) { o.advisory = []string{"self"} })
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		r.ticks(2, pr)
		head := r.headOf(pr)
		if l := r.latest(head); !strings.Contains(l.Output.Title, "Admitted") || strings.Contains(l.Output.Summary, advisoryPhrase) {
			t.Fatalf("setup: admission = %+v, want Admitted without the advisory note", l.Output)
		}
		labels := r.labels(pr)
		rules := goodRulesFor(r.fg.FactoryAppID())
		dropVerify(&rules)
		if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", rules); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		if l := r.latest(head); !strings.Contains(l.Output.Summary, advisoryPhrase) {
			t.Errorf("admission after the flip = %+v, want the advisory note", l.Output)
		}
		if got := r.labels(pr); !slices.Equal(got, labels) {
			t.Errorf("labels = %v, want %v unchanged", got, labels)
		}
	})
}

func TestReview_AdmissionNoteFollowsMode_AdvisoryToDark(t *testing.T) { // PIP-1
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := advisoryRig(t, mk)
		pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
		r.ticks(2, pr)
		head := r.headOf(pr)
		if l := r.latest(head); !strings.Contains(l.Output.Summary, advisoryPhrase) {
			t.Fatalf("setup: admission = %+v, want the advisory note", l.Output)
		}
		labels := r.labels(pr)
		if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", goodRulesFor(r.fg.FactoryAppID())); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		l := r.latest(head)
		if strings.Contains(l.Output.Summary, advisoryPhrase) || !strings.Contains(l.Output.Title, "Admitted") {
			t.Errorf("admission after the flip = %+v, want Admitted without the advisory note", l.Output)
		}
		if got := r.labels(pr); !slices.Equal(got, labels) {
			t.Errorf("labels = %v, want %v unchanged", got, labels)
		}
	})
}

func TestVerify_AdvisoryRetryingCarriesNote(t *testing.T) { // PIP-1
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := advisoryRig(t, mk)
		pr, cand := ready(t, r)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		r.setPolicyError(errors.New("the policy store is down"))
		if err := r.reread(pr); err == nil {
			t.Fatal("setup: the re-read did not fail")
		}
		got := r.latest(cand)
		if got.Status != forge.CheckInProgress || !strings.Contains(got.Output.Summary, "retrying") || !strings.Contains(got.Output.Summary, advisoryPhrase) {
			t.Fatalf("the candidate's check = %+v, want in progress, retrying and the advisory note", got)
		}
	})
}

func TestVerify_LeavingAdvisoryDoesNotKeepAdvisoryPass(t *testing.T) { // SEC-2, PIP-2
	t.Parallel()
	tests := []struct {
		name     string
		wantMode verify.RulesMode
		to       func(r *forge.BranchRules, factoryAppID string) // the rules the repository moves to, from advisory
	}{
		{"dark: the requirement is added", verify.RulesDark, func(r *forge.BranchRules, appID string) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: verify.CheckName, AppID: appID})
		}},
		{"lights-on: the requirement is added and the bypass list is not shown", verify.RulesLightsOn, func(r *forge.BranchRules, appID string) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: verify.CheckName, AppID: appID})
			lightsOnRules(r)
		}},
		{"refused: the requirement is pinned to another App", verify.RulesRefused, func(r *forge.BranchRules, _ string) {
			r.RequiredChecks = append(r.RequiredChecks, forge.RequiredCheck{Context: verify.CheckName, AppID: "424242"})
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			forEachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				r := advisoryRig(t, mk)
				pr, cand := ready(t, r)
				r.ticks(2, pr)
				if r.successes(cand) != 1 {
					t.Fatalf("setup: the advisory-era pass was not published: %+v", r.runs(cand))
				}
				before := r.latest(cand)
				rules := goodRulesFor(r.fg.FactoryAppID())
				rules.RequiredChecks = slices.DeleteFunc(rules.RequiredChecks, func(c forge.RequiredCheck) bool { return c.Context == verify.CheckName })
				rules.RequiredChecks = append(rules.RequiredChecks, forge.RequiredCheck{Context: "ci", AppID: "15368"})
				tc.to(&rules, r.fg.FactoryAppID())
				if err := r.fg.SetBranchRules(t.Context(), r.repo, "main", rules); err != nil {
					t.Fatal(err)
				}
				r.tick(pr)
				if mode, reasons, _ := r.repoRowOf(); mode != string(tc.wantMode) {
					t.Fatalf("setup: mode = %s %v, want %s", mode, reasons, tc.wantMode)
				}
				runs := r.runs(cand)
				last := runs[len(runs)-1]
				if last.ID == before.ID && last.Conclusion == forge.ConclusionSuccess && cmp.Equal(last, before) {
					t.Fatalf("the advisory-era success still stands, not decided again under the new rules: %+v", runs)
				}
				for _, run := range runs {
					if run.ID != before.ID && run.Conclusion == forge.ConclusionSuccess && strings.Contains(run.Output.Summary, advisoryPhrase) {
						t.Fatalf("a success written after the move carries the advisory note: %+v", run.Output)
					}
				}
			})
		})
	}
}
