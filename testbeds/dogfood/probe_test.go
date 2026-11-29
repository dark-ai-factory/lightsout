// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/testbeds/dogfood"
)

const probeHead = "1111111111111111111111111111111111111111"

// fakeGitHub answers the probe's calls the way GitHub does, from a few switches.
type fakeGitHub struct {
	*fakeGH
	t       *testing.T
	mu2     sync.Mutex
	noGuard bool // main's ci.yml lacks the guard step
	noDCO   bool // the live ruleset does not require dco
	// ciOverride, when set, is main's whole ci.yml; refNameJSON, when set, is the ruleset's conditions.ref_name.
	ciOverride  string
	refNameJSON string
	// failClose makes closing the pull request fail.
	failClose  bool
	dcoAppID   int // the integration_id of the dco entry; 0 means GitHub Actions
	trees      []map[string]any
	ciGreenAt  int // the poll (1-based) from which the five checks succeed; 0 means never
	polls      int
	greenSent  bool
	commits    []map[string]any
	enqueuedOK bool
	enqueueBad []string // problems seen
	cancelAt   func()   // called on the first check-run poll
	leakedCtx  []string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{fakeGH: &fakeGH{}, t: t, ciGreenAt: 2}
	f.rest = f.handleREST
	f.graphql = f.handleGraphQL
	return f
}

func (f *fakeGitHub) handleREST(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	f.mu2.Lock()
	defer f.mu2.Unlock()
	rel := strings.TrimPrefix(path, repoBase)
	switch {
	case method == http.MethodGet && strings.HasPrefix(rel, "contents/.github/workflows/ci.yml"):
		if f.ciOverride != "" {
			return contentsAnswer(f.ciOverride), nil
		}
		return contentsAnswer(ciText(!f.noGuard)), nil
	case method == http.MethodGet && strings.HasPrefix(rel, "rulesets?"):
		return []byte(`[{"id":9,"name":"x","target":"branch"}]`), nil
	case method == http.MethodGet && rel == "rulesets/9":
		app := f.dcoAppID
		if app == 0 {
			app = dogfood.ActionsAppID
		}
		checks := fmt.Sprintf(`[{"context":"lint"},{"context":"dco","integration_id":%d}]`, app)
		if f.noDCO {
			checks = `[{"context":"lint"}]`
		}
		refName := `{"include":["refs/heads/main"]}`
		if f.refNameJSON != "" {
			refName = f.refNameJSON
		}
		return []byte(`{"enforcement":"active","conditions":{"ref_name":` + refName + `},"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":` + checks + `}}]}`), nil
	case method == http.MethodGet && rel == "git/ref/heads/main":
		return []byte(`{"object":{"sha":"` + probeHead + `"}}`), nil
	case method == http.MethodGet && strings.HasPrefix(rel, "git/commits/"):
		return []byte(`{"tree":{"sha":"treebase"}}`), nil
	case method == http.MethodPost && rel == "git/blobs":
		return []byte(`{"sha":"blob1"}`), nil
	case method == http.MethodPost && rel == "git/trees":
		var tr map[string]any
		if err := json.Unmarshal(body, &tr); err != nil {
			return nil, err
		}
		f.trees = append(f.trees, tr)
		return []byte(`{"sha":"tree1"}`), nil
	case method == http.MethodPost && rel == "git/commits":
		var c map[string]any
		if err := json.Unmarshal(body, &c); err != nil {
			return nil, err
		}
		f.commits = append(f.commits, c)
		return []byte(fmt.Sprintf(`{"sha":"%040d"}`, len(f.commits))), nil
	case method == http.MethodPost && rel == "git/refs":
		return []byte(`{"ref":"refs/heads/dogfood-probe/x"}`), nil
	case method == http.MethodPost && rel == "pulls":
		return []byte(`{"number":42,"node_id":"PR_42"}`), nil
	case method == http.MethodGet && strings.HasPrefix(rel, "commits/") && strings.Contains(rel, "/check-runs"):
		f.polls++
		if f.cancelAt != nil && f.polls == 1 {
			f.cancelAt()
		}
		return f.checkRuns(strings.Split(rel, "/")[1]), nil
	case method == http.MethodGet && strings.HasPrefix(rel, "git/matching-refs/"):
		return []byte(`[]`), nil
	case method == http.MethodPatch && f.failClose && strings.HasPrefix(rel, "pulls/"):
		return nil, errors.New("HTTP 500: boom")
	case method == http.MethodPatch || method == http.MethodDelete:
		if ctx.Err() != nil {
			f.leakedCtx = append(f.leakedCtx, method+" "+rel)
		}
		return []byte(`{}`), nil
	}
	return nil, fmt.Errorf("fake github: unexpected %s %s", method, path)
}

func (f *fakeGitHub) checkRuns(sha string) []byte {
	type run struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		App        struct {
			ID int64 `json:"id"`
		} `json:"app"`
		Output struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		} `json:"output"`
	}
	var runs []run
	verify := run{Name: "lightsout/verify", Status: "completed", Conclusion: "failure"}
	verify.App.ID = 5978872
	verify.Output.Title = "Lightsout verify: blocked"
	verify.Output.Summary = "no-active-policy"
	runs = append(runs, verify)
	green := f.ciGreenAt != 0 && f.polls >= f.ciGreenAt
	for _, j := range dogfood.RequiredJobs() {
		r := run{Name: j, Status: "in_progress"}
		r.App.ID = dogfood.ActionsAppID
		if green {
			r.Status, r.Conclusion = "completed", "success"
		}
		runs = append(runs, r)
	}
	if green && sha != "" {
		f.greenSent = true
	}
	b, _ := json.Marshal(map[string]any{"check_runs": runs})
	return b
}

func (f *fakeGitHub) handleGraphQL(_ context.Context, query string, vars map[string]any) ([]byte, error) {
	f.mu2.Lock()
	defer f.mu2.Unlock()
	switch {
	case query == dogfood.EnqueueMutation:
		if !f.greenSent {
			f.enqueueBad = append(f.enqueueBad, "enqueue before the required checks were green")
		}
		if vars["oid"] == strings.Repeat("0", 40) {
			return []byte(`{"data":null,"errors":[{"type":"UNPROCESSABLE","message":"Head sha does not match"}]}`), errors.New("graphql answered errors")
		}
		if f.enqueuedOK {
			return []byte(`{"data":null,"errors":[{"type":"UNPROCESSABLE","message":"already queued"}]}`), errors.New("graphql answered errors")
		}
		f.enqueuedOK = true
		return []byte(`{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"id":"E1","state":"QUEUED"}}}}`), nil
	case query == dogfood.DequeueMutation:
		f.enqueuedOK = false
		return []byte(`{"data":{"dequeuePullRequest":{"mergeQueueEntry":{"id":"E1"}}}}`), nil
	}
	// the queue read
	if f.enqueuedOK {
		return []byte(`{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[{"id":"E1","state":"QUEUED","headCommit":{"oid":"cand"},"pullRequest":{"id":"PR_42","number":42}}]}}}}}`), nil
	}
	return []byte(`{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[]}}}}}`), nil
}

// probeRig wires a probe to a fake GitHub and a fake clock.
type probeRig struct {
	gh    *fakeGitHub
	cfg   dogfood.ProbeConfig
	guard *dogfood.Guard
	now   time.Time
}

func newProbeRig(t *testing.T) *probeRig {
	t.Helper()
	r := &probeRig{gh: newFakeGitHub(t), now: epoch}
	l, _ := newLedger(t)
	r.guard = &dogfood.Guard{Target: dogfood.DogfoodTarget(), GH: r.gh, Ledger: l}
	r.cfg = dogfood.ProbeConfig{
		Target: dogfood.DogfoodTarget(), GH: r.gh, Guard: r.guard, RepoRoot: "/repo",
		GitConfig: func(_ context.Context, _, key string) (string, error) {
			return map[string]string{"user.name": "Ada Example", "user.email": "ada@example.org"}[key], nil
		},
		Now: func() time.Time { return r.now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			r.now = r.now.Add(d)
			return nil
		},
		CaptureDir: t.TempDir(), Out: &strings.Builder{}, FactoryAppID: 5978872,
		Timeouts: dogfood.ProbeTimeouts{VerifyRun: time.Minute, CI: 10 * time.Minute, Candidate: time.Minute, Queue: time.Minute, Poll: 10 * time.Second, Cleanup: time.Minute},
	}
	return r
}

// cleaned asserts that the probe's pull request is closed, its ref deleted and the ledger undone.
func (r *probeRig) cleaned(t *testing.T) {
	t.Helper()
	var closed, deleted bool
	for _, c := range r.gh.mutations() {
		closed = closed || (c.Method == http.MethodPatch && strings.HasSuffix(c.Path, "pulls/42") && strings.Contains(c.Body, `"closed"`))
		deleted = deleted || (c.Method == http.MethodDelete && strings.Contains(c.Path, "git/refs/heads/dogfood-probe/"))
	}
	if !closed || !deleted {
		t.Errorf("cleanup: pull request closed = %t, ref deleted = %t", closed, deleted)
	}
	for _, e := range r.guard.Ledger.Entries() {
		if e.Status != dogfood.StatusUndone && e.Status != dogfood.StatusFailed {
			t.Errorf("ledger entry %d %s is %s, want undone", e.Seq, e.Action, e.Status)
		}
	}
	if len(r.gh.leakedCtx) > 0 {
		t.Errorf("cleanup ran on a cancelled context: %v", r.gh.leakedCtx)
	}
}

func TestProbe_RefusesWhenGuardIsMissing(t *testing.T) { // SEC-2
	t.Parallel()
	tests := []struct {
		name string
		mut  func(f *fakeGitHub)
	}{
		{"main's ci.yml lacks the guard step", func(f *fakeGitHub) { f.noGuard = true }},
		{"the live ruleset does not require dco", func(f *fakeGitHub) { f.noDCO = true }},
		{"the live ruleset requires dco from another App", func(f *fakeGitHub) { f.dcoAppID = 99 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newProbeRig(t)
			tc.mut(r.gh)
			_, err := dogfood.RunProbe(t.Context(), r.cfg)
			if !errors.Is(err, dogfood.ErrProbeGuardMissing) {
				t.Fatalf("RunProbe = %v, want ErrProbeGuardMissing", err)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made: %+v", got)
			}
		})
	}
}

func TestProbe_ProceedsWithGuardAndAddsMarker(t *testing.T) { // SEC-2
	t.Parallel()
	r := newProbeRig(t)
	if _, err := dogfood.RunProbe(t.Context(), r.cfg); err != nil {
		t.Fatalf("RunProbe = %v", err)
	}
	if len(r.gh.trees) == 0 {
		t.Fatal("no tree was created")
	}
	var paths []string
	entries, _ := r.gh.trees[0]["tree"].([]any)
	for _, e := range entries {
		m, _ := e.(map[string]any)
		p, _ := m["path"].(string)
		paths = append(paths, p)
	}
	if !slices.Contains(paths, dogfood.ProbeMarkerPath) {
		t.Fatalf("tree paths %v lack the marker %s", paths, dogfood.ProbeMarkerPath)
	}
	r.cleaned(t)
}

// TestCI_GuardStepInDCOJobAndRulesetRequiresDCO keeps the repository's ci.yml and the ruleset the tool creates
// together: the probe relies on both.
func TestCI_GuardStepInDCOJobAndRulesetRequiresDCO(t *testing.T) { // SEC-2
	t.Parallel()
	ci, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !dogfood.CIHasProbeGuard(ci) {
		t.Errorf("the repository's ci.yml has no %q step mentioning %s in the dco job", dogfood.ProbeGuardStep, dogfood.ProbeMarkerPath)
	}
	if !slices.Contains(dogfood.RequiredJobs(), "dco") {
		t.Errorf("RequiredJobs = %v, want dco", dogfood.RequiredJobs())
	}
	if dogfood.CIHasProbeGuard([]byte(ciText(false))) {
		t.Error("a ci.yml without the guard step passed")
	}
}

// weakCI builds a ci.yml with the given on: block, dco job header lines (indented four spaces) and dco steps.
func weakCI(on, dcoHeader, dcoSteps, otherSteps string) string {
	return on + "jobs:\n  lint:\n    steps:\n" + otherSteps + "  skipper:\n    if: false\n    runs-on: x\n  dco:\n" + dcoHeader + "    steps:\n" + dcoSteps
}

func guardStep(name, ifExpr, extra, run string) string {
	return "      - name: " + name + "\n        if: " + ifExpr + "\n" + extra + "        run: " + run + "\n"
}

const (
	mergeIf    = "github.event_name == 'merge_group'"
	withMerge  = "on:\n  pull_request:\n  merge_group:\n"
	goodScript = "|\n          if [ -e " + dogfood.ProbeMarkerPath + " ]; then exit 1; fi"
)

// TestCIHasProbeGuard_RejectsWeakGuards: each variant looks like the guard to a text search and does not hold.
func TestCIHasProbeGuard_RejectsWeakGuards(t *testing.T) { // SEC-2
	t.Parallel()
	good := guardRunYAML(guardScript)
	step := guardStep
	tests := map[string]string{
		"if is false":            weakCI(withMerge, "", step(dogfood.ProbeGuardStep, "false", "", good), ""),
		"continue-on-error":      weakCI(withMerge, "", step(dogfood.ProbeGuardStep, mergeIf, "        continue-on-error: true\n", good), ""),
		"exit 0, marker comment": weakCI(withMerge, "", step(dogfood.ProbeGuardStep, mergeIf, "", "|\n          # "+dogfood.ProbeMarkerPath+"\n          exit 0"), ""),
		"outside the dco job":    weakCI(withMerge, "", "      - name: x\n        run: y\n", step(dogfood.ProbeGuardStep, mergeIf, "", good)),
		"wrong name":             weakCI(withMerge, "", step("Something else", mergeIf, "", good), ""),
		"inverted script":        weakCI(withMerge, "", step(dogfood.ProbeGuardStep, mergeIf, "", "|\n          if [ ! -e "+dogfood.ProbeMarkerPath+" ]; then exit 1; fi"), ""),
		"one-line script":        weakCI(withMerge, "", step(dogfood.ProbeGuardStep, mergeIf, "", goodScript), ""),
		"job-level if":           weakCI(withMerge, "    if: github.event_name != 'merge_group'\n", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"job-level continue":     weakCI(withMerge, "    continue-on-error: true\n", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"needs a skipped job":    weakCI(withMerge, "    needs: [skipper]\n", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"strategy":               weakCI(withMerge, "    strategy:\n      matrix:\n        x: []\n", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"on without merge_group": weakCI("on:\n  pull_request:\n  push:\n", "", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"on list without it":     weakCI("on: [push, pull_request]\n", "", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"on string without it":   weakCI("on: push\n", "", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
	}
	for name, ci := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if dogfood.CIHasProbeGuard([]byte(ci)) {
				t.Fatalf("the guard was accepted:\n%s", ci)
			}
		})
	}
	accepted := map[string]string{
		"on as a map":         weakCI(withMerge, "", step(dogfood.ProbeGuardStep, mergeIf, "        continue-on-error: false\n", good), ""),
		"on as a list":        weakCI("on: [push, merge_group]\n", "", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"on as a string":      weakCI("on: merge_group\n", "", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"job continue false":  weakCI(withMerge, "    continue-on-error: false\n", step(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"trailing whitespace": weakCI(withMerge, "", step(dogfood.ProbeGuardStep, mergeIf, "", guardRunYAML(strings.ReplaceAll(guardScript, "then\n", "then  \n"))), ""),
	}
	for name, ci := range accepted {
		t.Run("accepts "+name, func(t *testing.T) {
			t.Parallel()
			if !dogfood.CIHasProbeGuard([]byte(ci)) {
				t.Fatalf("a well formed guard was refused:\n%s", ci)
			}
		})
	}
}

// TestProbe_RefusesWeakCIAndFallbackRulesets: a ci.yml whose guard can be skipped, or a ruleset that requires dco on
// something other than main, must not let the probe write anything.
func TestProbe_RefusesWeakCIAndFallbackRulesets(t *testing.T) { // SEC-2
	t.Parallel()
	good := guardRunYAML(guardScript)
	ciCases := map[string]string{
		"job-level if on dco":    weakCI(withMerge, "    if: github.event_name != 'merge_group'\n", guardStep(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"job-level continue":     weakCI(withMerge, "    continue-on-error: true\n", guardStep(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"needs a skipped job":    weakCI(withMerge, "    needs: [skipper]\n", guardStep(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
		"inverted script":        weakCI(withMerge, "", guardStep(dogfood.ProbeGuardStep, mergeIf, "", "|\n          if [ ! -e "+dogfood.ProbeMarkerPath+" ]; then exit 1; fi"), ""),
		"on without merge_group": weakCI("on:\n  pull_request:\n", "", guardStep(dogfood.ProbeGuardStep, mergeIf, "", good), ""),
	}
	for name, ci := range ciCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newProbeRig(t)
			r.gh.ciOverride = ci
			if _, err := dogfood.RunProbe(t.Context(), r.cfg); !errors.Is(err, dogfood.ErrProbeGuardMissing) {
				t.Fatalf("RunProbe = %v, want ErrProbeGuardMissing", err)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made: %+v", got)
			}
		})
	}
	rulesetCases := map[string]string{
		"include release/*":                   `{"include":["refs/heads/release/*"]}`,
		"include ~ALL, exclude main":          `{"include":["~ALL"],"exclude":["refs/heads/main"]}`,
		"include ~DEFAULT_BRANCH, exclude it": `{"include":["~DEFAULT_BRANCH"],"exclude":["~DEFAULT_BRANCH"]}`,
	}
	for name, refName := range rulesetCases {
		t.Run("ruleset "+name, func(t *testing.T) {
			t.Parallel()
			r := newProbeRig(t)
			r.gh.refNameJSON = refName
			if _, err := dogfood.RunProbe(t.Context(), r.cfg); !errors.Is(err, dogfood.ErrProbeGuardMissing) {
				t.Fatalf("RunProbe = %v, want ErrProbeGuardMissing", err)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made: %+v", got)
			}
		})
	}
}

// TestProbe_CleanupFailureIsReturned: a pull request that cannot be closed makes RunProbe return an error naming the
// ledger entry, not a clean exit.
func TestProbe_CleanupFailureIsReturned(t *testing.T) { // WI-40 dogfood
	t.Parallel()
	r := newProbeRig(t)
	r.gh.failClose = true
	rep, err := dogfood.RunProbe(t.Context(), r.cfg)
	if err == nil || !strings.Contains(err.Error(), "cleanup of ledger entry") || !strings.Contains(err.Error(), dogfood.ActOpenPR) {
		t.Fatalf("RunProbe = %v, want an error naming the open-pr ledger entry", err)
	}
	if rep == nil || !slices.ContainsFunc(rep.Findings, func(f string) bool { return strings.Contains(f, "cleanup of ledger entry") }) {
		t.Errorf("report = %+v, want a cleanup finding", rep)
	}
}

func TestProbe_WaitsForGreenHeadCIBeforeEnqueue(t *testing.T) {
	t.Parallel()
	r := newProbeRig(t)
	r.gh.ciGreenAt = 4
	rep, err := dogfood.RunProbe(t.Context(), r.cfg)
	if err != nil {
		t.Fatalf("RunProbe = %v", err)
	}
	if len(r.gh.enqueueBad) > 0 {
		t.Fatalf("%v", r.gh.enqueueBad)
	}
	if rep.CandidateSHA != "cand" || len(rep.CandVerify) == 0 || rep.CandVerify[0].Title != "Lightsout verify: blocked" {
		t.Fatalf("report = %+v, want the candidate and the factory's blocked check on it", rep)
	}
	var forms int
	for _, c := range r.gh.all() {
		if c.Method == "GRAPHQL" && c.Query == dogfood.EnqueueMutation {
			forms++
		}
	}
	if forms != 3 {
		t.Errorf("%d enqueue calls, want 3 (wrong head, correct, again)", forms)
	}
	r.cleaned(t)
	entries, err := os.ReadDir(r.cfg.CaptureDir)
	if err != nil || len(entries) < 5 {
		t.Errorf("captures = %v, %v, want several files", entries, err)
	}
}

func TestProbe_CapturesArePrivateFilesUnderTheGivenDirectory(t *testing.T) { // WI-40 probe-captures-in-repo
	t.Parallel()
	r := newProbeRig(t)
	r.cfg.CaptureDir = filepath.Join(t.TempDir(), "state", "captures", "2026-11-29")
	if _, err := dogfood.RunProbe(t.Context(), r.cfg); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(r.cfg.CaptureDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("captures = %v, %v, want files under %s", entries, err, r.cfg.CaptureDir)
	}
	for _, e := range entries {
		info, ierr := e.Info()
		if ierr != nil {
			t.Fatal(ierr)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("%s has mode %o, want 600", e.Name(), got)
		}
	}
	if info, serr := os.Stat(r.cfg.CaptureDir); serr != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("capture directory = %v, %v, want mode 700", info, serr)
	}
}

func TestProbe_CommitAuthorMatchesSignoff(t *testing.T) {
	t.Parallel()
	r := newProbeRig(t)
	if _, err := dogfood.RunProbe(t.Context(), r.cfg); err != nil {
		t.Fatal(err)
	}
	if len(r.gh.commits) == 0 {
		t.Fatal("no commit was made")
	}
	c := r.gh.commits[0]
	author, _ := c["author"].(map[string]any)
	committer, _ := c["committer"].(map[string]any)
	msg, _ := c["message"].(string)
	if author["email"] != "ada@example.org" || committer["email"] != "ada@example.org" || author["name"] != "Ada Example" {
		t.Fatalf("author %v committer %v, want the configured identity", author, committer)
	}
	if !strings.Contains(msg, "\nSigned-off-by: Ada Example <ada@example.org>\n") {
		t.Fatalf("message %q lacks the sign-off with the author's email", msg)
	}
	parents, _ := c["parents"].([]any)
	if len(parents) != 1 || parents[0] != probeHead {
		t.Fatalf("parents = %v, want main's head", parents)
	}
}

func TestProbe_CleansUpOnTimeout(t *testing.T) {
	t.Parallel()
	r := newProbeRig(t)
	r.gh.ciGreenAt = 0 // the checks never finish
	_, err := dogfood.RunProbe(t.Context(), r.cfg)
	if err == nil || !strings.Contains(err.Error(), "required checks") {
		t.Fatalf("RunProbe = %v, want a timeout error", err)
	}
	for _, c := range r.gh.all() {
		if c.Method == "GRAPHQL" && c.Query == dogfood.EnqueueMutation {
			t.Fatal("a probe whose checks never passed was enqueued")
		}
	}
	r.cleaned(t)
}

func TestProbe_CleansUpOnCancel(t *testing.T) {
	t.Parallel()
	r := newProbeRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	r.gh.cancelAt = cancel // cancelled while the probe waits for CI
	r.gh.ciGreenAt = 0
	_, err := dogfood.RunProbe(ctx, r.cfg)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("RunProbe = %v, want context.Canceled", err)
	}
	r.cleaned(t)
}

func TestRedact(t *testing.T) {
	t.Parallel()
	in := `{"token":"abc","x":"ghs_0123456789abcdef0123","k":"-----BEGIN RSA PRIVATE KEY-----\nAAA\n-----END RSA PRIVATE KEY-----","ok":"fine"}`
	got := string(dogfood.Redact([]byte(in)))
	for _, bad := range []string{"abc\"", "ghs_0123", "AAA"} {
		if strings.Contains(got, bad) {
			t.Errorf("redacted body still holds %q: %s", bad, got)
		}
	}
	if !strings.Contains(got, `"ok":"fine"`) {
		t.Errorf("redaction removed ordinary content: %s", got)
	}
}
