// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"errors"
	"fmt"
	"strconv"
	"testing"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// A read of a landed protected file that fails for a reason a retry may clear (an unknown forge error, a forbidden
// answer, a network failure) is a plain, retryable error, never a landed-mismatch: otherwise one 502 would
// permanently refuse the approved merge. A failure that says the content cannot be read (a symlink on the path, too
// large) still blocks. CON-6, SEC-10.
func TestObserve_RetryableReadErrorIsNotLandedMismatch_CON6(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		err     error
		blocked bool
	}{
		{"unknown status", errors.New("github: get blob: unexpected status 502"), false},
		{"forbidden", fmt.Errorf("get blob: %w", forge.ErrForbidden), false},
		{"network", errors.New("dial tcp: connection reset by peer"), false},
		{"symlink on the path", forge.ErrSymlink, true},
		{"too large", forge.ErrTooLarge, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			forEachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				r, spy := newSpyRig(t, mk)
				tree := r.edit(map[string]*string{".factory.yaml": s(contractYAML(""))})
				pr, head := r.pr(r.onboarder, tree)
				r.approveArea(pr, r.carol, ".factory.yaml")
				if err := r.approve(pr, head); err != nil {
					t.Fatal(err)
				}
				m := r.merge(pr, head, tree)
				spy.fileErr = func(sha, path string) error {
					if sha == m.MergedCommit && path == ".factory.yaml" {
						return tc.err
					}
					return nil
				}
				requireObserveOutcome(t, r.observe(m), tc.blocked)
				if _, ok := r.repoRow(); ok {
					t.Error("a failed observation activated a policy")
				}
				// Control: the same observation without the fault activates.
				spy.fileErr = nil
				if err := r.observe(m); err != nil {
					t.Fatalf("Observe without the fault: %v", err)
				}
				if _, ok := r.repoRow(); !ok {
					t.Error("the retried observation did not activate")
				}
			})
		})
	}
}

func requireObserveOutcome(t *testing.T, err error, wantBlocked bool) {
	t.Helper()
	var be *activation.BlockedError
	isBlocked := errors.As(err, &be)
	switch {
	case wantBlocked && (!isBlocked || be.Reason != activation.ReasonLandedMismatch):
		t.Fatalf("Observe = %v, want landed-mismatch", err)
	case !wantBlocked && (err == nil || isBlocked):
		t.Fatalf("Observe = %v, want a plain retryable error", err)
	}
}

// Prepare, Approve and Observe never call the forge's own ReadFile (the GitHub adapter rebuilds the commit tree per
// call): every read goes through the one memoized tree per (repository, SHA). NFR-5, SEC-10.
func TestPrepareApproveObserve_NeverCallForgeReadFile_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, spy := newSpyRig(t, mk, func(o *rigOpts) { o.extra = map[string]string{"oracle/cases.yaml": manifestJSON} })
		tree := r.edit(map[string]*string{
			"svc-a/.factory.yaml": s(contractYAML(oracleGate("oracle/cases.yaml", sum(manifestJSON)))),
		})
		pr, head := r.pr(r.onboarder, tree)
		spy.reset()
		r.prepare(pr)
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		if err := r.approve(pr, head); err != nil {
			t.Fatal(err)
		}
		if err := r.observe(r.merge(pr, head, tree)); err != nil {
			t.Fatal(err)
		}
		spy.mu.Lock()
		defer spy.mu.Unlock()
		if len(spy.files) != 0 {
			t.Errorf("forge.ReadFile was called: %v", spy.files)
		}
		if len(spy.treeFiles) == 0 {
			t.Error("no file was read through a tree, the test measures nothing")
		}
	})
}

// More distinct case manifest paths than MaxCaseManifests blocks the plan, and exactly the maximum does not. CON-10.
func TestPrepare_TooManyCaseManifestsBlocks_CON10(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		n    int
		want activation.Reason
	}{{activation.MaxCaseManifests, ""}, {activation.MaxCaseManifests + 1, activation.ReasonTooManyManifests}} {
		t.Run(strconv.Itoa(tc.n), func(t *testing.T) {
			t.Parallel()
			forEachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				r := newRig(t, mk)
				changes := map[string]*string{}
				for i := range tc.n {
					path := fmt.Sprintf("oracle/m%d.yaml", i)
					changes[path] = s(manifestJSON)
					changes[fmt.Sprintf("svc-%d/.factory.yaml", i)] = s(contractYAML(oracleGate(path, sum(manifestJSON))))
				}
				pr, _ := r.pr(r.onboarder, r.edit(changes))
				_, err := r.act.Prepare(t.Context(), r.repo, pr)
				if got := blockedReason(err); got != tc.want {
					t.Fatalf("Prepare = %v, want reason %q", err, tc.want)
				}
			})
		})
	}
}

// A truncated Commits answer (forge.ErrIncomplete) is today a plain retryable error, not a block, even though a
// non-empty answer already proves "not an ancestor". Issue #32 changes the adapter and this behavior with it. CON-2.
func TestRequireAncestor_IncompleteIsRetryable_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, spy := newSpyRig(t, mk)
		r.bootstrap()
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
		spy.commitsErr = func() error { return fmt.Errorf("commits: %w", forge.ErrIncomplete) }
		_, err := r.act.Prepare(t.Context(), r.repo, pr)
		var be *activation.BlockedError
		if err == nil || errors.As(err, &be) || !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("Prepare = %v, want a plain error wrapping ErrIncomplete", err)
		}
	})
}

// A proposal approved for a plan that has since moved, with its head unchanged, cannot be reset by intake (it is in
// the merge queue). Approve says so with its own reason instead of incomplete-approvals. CON-6.
func TestApprove_StaleApprovedRowIsStaleApproval_CON6(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		pr, head := r.pr(r.onboarder, r.edit(map[string]*string{".factory.yaml": s(contractYAML(""))}))
		r.approveArea(pr, r.carol, ".factory.yaml")
		if err := r.approve(pr, head); err != nil {
			t.Fatal(err)
		}
		r.main["README.md"] = "hello again\n"
		r.setMain(r.commit(r.mainSHA(), r.main))
		if err := r.approve(pr, head); blockedReason(err) != activation.ReasonStaleApproval {
			t.Fatalf("Approve = %v, want stale-approval", err)
		}
	})
}
