// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/testbeds/dogfood"
)

type setupRig struct {
	gh      *fakeGH
	factory *fakeApp
	auditor *fakeApp
	env     *dogfood.Env
	out     *bytes.Buffer
	// protection is what the branch protection read answers; rulesets is the list and details by ID.
	protection error
	rulesets   string
	detail     string
	labels     string // the labels answer; empty means one label, "bug"
	ci         string // main's ci.yml; empty means one with merge_group and the guard step
}

func newSetupRig(t *testing.T) *setupRig {
	t.Helper()
	r := &setupRig{
		factory: &fakeApp{
			app:     dogfood.AppInfo{ID: 5978872, Events: []string{"pull_request", "merge_group", "check_run", "issue_comment"}},
			insts:   map[int64]dogfood.InstallationInfo{187156627: {ID: 187156627, AppID: 5978872}},
			gqlBody: `{"data":{"repository":{"mergeQueue":null}}}`, gqlCode: 200,
		},
		auditor:    &fakeApp{app: dogfood.AppInfo{ID: 5978899, Permissions: map[string]string{"administration": "write", "metadata": "read"}}, insts: map[int64]dogfood.InstallationInfo{187156483: {ID: 187156483, AppID: 5978899}}},
		out:        &bytes.Buffer{},
		rulesets:   `[]`,
		protection: errors.New("gh api: HTTP 404: Branch not protected"),
	}
	ghm := okGH()
	base := ghm.rest
	ghm.rest = func(ctx context.Context, method, path string, body []byte) ([]byte, error) {
		if method != http.MethodGet {
			return base(ctx, method, path, body)
		}
		switch {
		case path == "repos/dark-ai-factory/lightsout":
			return []byte(`{"id":1467020095,"full_name":"dark-ai-factory/lightsout","owner":{"type":"Organization"},"allow_merge_commit":true,"default_branch":"main"}`), nil
		case strings.Contains(path, "/rulesets?"):
			return []byte(r.rulesets), nil
		case strings.Contains(path, "/rulesets/"):
			return []byte(r.detail), nil
		case strings.HasSuffix(path, "/branches/main/protection"):
			if r.protection != nil {
				return nil, r.protection
			}
			return []byte(`{}`), nil
		case strings.Contains(path, "/labels"):
			if r.labels != "" {
				return []byte(r.labels), nil
			}
			return []byte(`[{"name":"bug"}]`), nil
		case strings.Contains(path, "/git/ref/heads/main"):
			return []byte(`{"object":{"sha":"341124186c2e2001710a92034133eb899a838464"}}`), nil
		case strings.Contains(path, "/contents/.github/workflows/ci.yml"):
			if r.ci != "" {
				return contentsAnswer(r.ci), nil
			}
			return contentsAnswer(ciText(true)), nil
		}
		return nil, errors.New("unexpected GET " + path)
	}
	r.gh = ghm
	l, dir := newLedger(t)
	r.env = &dogfood.Env{
		Target: dogfood.DogfoodTarget(), GH: ghm, Guard: &dogfood.Guard{Target: dogfood.DogfoodTarget(), GH: ghm, Ledger: l},
		Factory: r.factory, Auditor: r.auditor, FactoryAppID: 5978872, FactoryInstallation: 187156627, AuditorAppID: 5978899, AuditorInstallation: 187156483,
		StateDir: dir, Now: fixedClock(), Out: r.out,
	}
	return r
}

func TestSetup_RefusesExistingMainRulesetOrProtection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mut  func(r *setupRig)
	}{
		{"ruleset on the default branch", func(r *setupRig) {
			r.rulesets = `[{"id":5,"name":"theirs","target":"branch"}]`
			r.detail = `{"conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"]}}}`
		}},
		{"ruleset on main by name", func(r *setupRig) {
			r.rulesets = `[{"id":5,"name":"theirs","target":"branch"}]`
			r.detail = `{"conditions":{"ref_name":{"include":["refs/heads/main"]}}}`
		}},
		{"ruleset with a wildcard", func(r *setupRig) {
			r.rulesets = `[{"id":5,"name":"theirs","target":"branch"}]`
			r.detail = `{"conditions":{"ref_name":{"include":["refs/heads/*"]}}}`
		}},
		{"ruleset whose conditions are not shown", func(r *setupRig) {
			r.rulesets = `[{"id":5,"name":"theirs","target":"branch"}]`
			r.detail = `{}`
		}},
		{"branch protection", func(r *setupRig) { r.protection = nil }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			tc.mut(r)
			_, err := r.env.Setup(t.Context())
			var stop *dogfood.StopError
			if !errors.As(err, &stop) {
				t.Fatalf("Setup = %v, want a StopError", err)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made before the stop: %+v", got)
			}
			if n := len(r.env.Guard.Ledger.Entries()); n != 0 {
				t.Fatalf("%d ledger entries, want none", n)
			}
		})
	}
	t.Run("a ruleset the ledger owns is not a conflict", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		res, err := r.env.Setup(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if res.RulesetID != "4242" || res.ControlIssue != 7 {
			t.Fatalf("Setup = %+v, want ruleset 4242 and issue 7", res)
		}
		r.rulesets = `[{"id":4242,"name":"` + dogfood.RulesetName + `","target":"branch"}]`
		r.detail = `{"conditions":{"ref_name":{"include":["refs/heads/main"]}}}`
		if _, err = r.env.Preflight(t.Context()); err != nil {
			t.Fatalf("Preflight with the tool's own ruleset = %v", err)
		}
		// But a second setup is refused: the ledger already holds one.
		if _, err = r.env.Setup(t.Context()); err == nil {
			t.Fatal("a second Setup was accepted")
		}
	})
}

func TestPreflight_StopsWhenFactoryAppCanWrite(t *testing.T) { // SEC-2
	t.Parallel()
	for _, perm := range []string{"contents", "administration", "workflows"} {
		t.Run(perm, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			r.factory.app.Permissions = map[string]string{perm: "write", "checks": "write"}
			_, err := r.env.Setup(t.Context())
			var stop *dogfood.StopError
			if !errors.As(err, &stop) || !strings.Contains(stop.Reason, perm) || stop.OwnerAction == "" {
				t.Fatalf("Setup = %v, want a StopError naming %s with an owner action", err, perm)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made: %+v", got)
			}
		})
	}
	t.Run("read is fine", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		r.factory.app.Permissions = map[string]string{"contents": "read", "checks": "write", "issues": "write"}
		if _, err := r.env.Preflight(t.Context()); err != nil {
			t.Fatalf("Preflight = %v", err)
		}
	})
}

func TestPreflight_WarnsWhenProbeGuardMissing(t *testing.T) { // SEC-2
	t.Parallel()
	r := newSetupRig(t)
	r.ci = ciText(false)
	snap, err := r.env.Preflight(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if snap.CIHasProbeGuard || len(snap.Warnings) == 0 || !strings.Contains(snap.Warnings[0], dogfood.ProbeGuardStep) {
		t.Fatalf("snapshot = %+v, want a warning naming the guard step", snap)
	}
}

// TestSetup_StopsWithoutMergeGroupCI: with no merge_group trigger and guard on main, a merge queue would time out every
// entry, so Setup stops before it changes anything.
func TestSetup_StopsWithoutMergeGroupCI(t *testing.T) { // SEC-2
	t.Parallel()
	for name, ci := range map[string]string{
		"no merge_group trigger": strings.Replace(ciText(true), "  merge_group:\n", "", 1),
		"no guard step":          ciText(false),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			r.ci = ci
			_, err := r.env.Setup(t.Context())
			var stop *dogfood.StopError
			if !errors.As(err, &stop) || !strings.Contains(stop.Reason, "ci.yml") || !strings.Contains(stop.OwnerAction, "merge_group") {
				t.Fatalf("Setup = %v, want a StopError naming ci.yml and the merge_group trigger", err)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made: %+v", got)
			}
			if n := len(r.env.Guard.Ledger.Entries()); n != 0 {
				t.Fatalf("%d ledger entries, want none", n)
			}
		})
	}
}

// TestPreflight_StopsWhenAuditorHasMorePermissions: the ruleset auditor is limited to Administration and Metadata.
func TestPreflight_StopsWhenAuditorHasMorePermissions(t *testing.T) { // SEC-2
	t.Parallel()
	r := newSetupRig(t)
	r.auditor.app.Permissions = map[string]string{"administration": "write", "metadata": "read", "contents": "write"}
	_, err := r.env.Setup(t.Context())
	var stop *dogfood.StopError
	if !errors.As(err, &stop) || !strings.Contains(stop.Reason, "contents") || !strings.Contains(stop.OwnerAction, "Administration and Metadata only") {
		t.Fatalf("Setup = %v, want a StopError naming contents and the owner action", err)
	}
	if got := r.gh.mutations(); len(got) != 0 {
		t.Fatalf("changes were made: %+v", got)
	}
	t.Run("another App's key", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		r.auditor.app.ID = 1
		var stop *dogfood.StopError
		if _, err := r.env.Setup(t.Context()); !errors.As(err, &stop) {
			t.Fatalf("Setup = %v, want a StopError", err)
		}
	})
}

func TestPreflight_FailsClosedOnAFullLabelPage(t *testing.T) { // WI-40 dogfood undo
	t.Parallel()
	var names []string
	for i := range 100 {
		names = append(names, fmt.Sprintf(`{"name":"l%d"}`, i))
	}
	r := newSetupRig(t)
	r.labels = "[" + strings.Join(names, ",") + "]"
	if _, err := r.env.Preflight(t.Context()); err == nil || !strings.Contains(err.Error(), "more than one page") {
		t.Fatalf("Preflight = %v, want a failure about a full page", err)
	}
	if got := r.gh.mutations(); len(got) != 0 {
		t.Fatalf("changes were made: %+v", got)
	}
	// CleanLabels refuses too, and deletes nothing.
	g := r.env.Guard
	g.SnapshotLabels = map[string]bool{}
	var verify []string
	for i := range 99 {
		verify = append(verify, fmt.Sprintf(`{"name":"lightsout:verify-%d"}`, i))
	}
	r.labels = "[" + strings.Join(append(verify, `{"name":"lightsout:verify-last"}`), ",") + "]"
	if err := g.CleanLabels(t.Context()); err == nil {
		t.Fatal("CleanLabels accepted a full page")
	}
	if got := r.gh.mutations(); len(got) != 0 {
		t.Fatalf("labels were deleted: %+v", got)
	}
}

func TestUndo_DeletesLabelsCreatedBetweenPreflights(t *testing.T) { // WI-40 dogfood undo
	t.Parallel()
	r := newSetupRig(t)
	ctx := t.Context()
	if _, err := r.env.Preflight(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	r.labels = `[{"name":"bug"},{"name":"lightsout:verify-blocked"}]`
	snap, err := r.env.Preflight(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(snap.Labels, "lightsout:verify-blocked") {
		t.Fatalf("the snapshot adopted the factory's label: %v", snap.Labels)
	}
	if err = r.env.Undo(ctx); err != nil {
		t.Fatalf("Undo = %v", err)
	}
	var deleted bool
	for _, c := range r.gh.mutations() {
		deleted = deleted || (c.Method == http.MethodDelete && strings.HasSuffix(c.Path, "/labels/lightsout:verify-blocked"))
	}
	if !deleted {
		t.Fatalf("the verify label was not deleted: %+v", r.gh.mutations())
	}
}

func TestSetup_RetryReusesTheControlIssue(t *testing.T) { // WI-40 dogfood undo
	t.Parallel()
	r := newSetupRig(t)
	base := r.gh.rest
	failed := false
	r.gh.rest = func(ctx context.Context, method, path string, body []byte) ([]byte, error) {
		if method == http.MethodPost && strings.HasSuffix(path, "/rulesets") && !failed {
			failed = true
			return nil, errors.New("gh api: HTTP 500")
		}
		return base(ctx, method, path, body)
	}
	if _, err := r.env.Setup(t.Context()); err == nil {
		t.Fatal("the first Setup should fail at the ruleset")
	}
	res, err := r.env.Setup(t.Context())
	if err != nil {
		t.Fatalf("second Setup = %v", err)
	}
	var issues int
	for _, c := range r.gh.mutations() {
		if c.Method == http.MethodPost && strings.HasSuffix(c.Path, "/issues") {
			issues++
		}
	}
	if issues != 1 || res.ControlIssue != 7 || res.RulesetID != "4242" {
		t.Fatalf("issue POSTs = %d, result %+v, want one POST, issue 7, ruleset 4242", issues, res)
	}
}

func TestPreflight_RunsServesTwoQueueReads(t *testing.T) {
	t.Parallel()
	r := newSetupRig(t)
	if _, err := r.env.Preflight(t.Context()); err != nil {
		t.Fatal(err)
	}
	q := r.factory.gqlQueries
	if len(q) != 2 || !strings.Contains(q[0], "mergeQueue(branch:$b)") || !strings.Contains(q[1], "pullRequests(states:MERGED,baseRefName:$b") {
		t.Fatalf("queries = %q, want serve's merge group read and observed merges read", q)
	}
	r2 := newSetupRig(t)
	r2.factory.gqlErrAfter = 1 // the second query answers a GraphQL error
	_, err := r2.env.Preflight(t.Context())
	var stop *dogfood.StopError
	if !errors.As(err, &stop) || !strings.Contains(err.Error(), "merged pull requests") || !strings.Contains(err.Error(), "FORBIDDEN") {
		t.Fatalf("Preflight = %v, want a StopError about the merged pull requests read", err)
	}
}

func TestPreflight_StopsWhenMergeQueueUnreadable(t *testing.T) {
	t.Parallel()
	for name, mut := range map[string]func(a *fakeApp){
		"graphql error": func(a *fakeApp) {
			a.gqlBody = `{"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}],"data":null}`
		},
		"not 200": func(a *fakeApp) { a.gqlCode, a.gqlBody = 403, `{"message":"forbidden"}` },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			mut(r.factory)
			_, err := r.env.Setup(t.Context())
			var stop *dogfood.StopError
			if !errors.As(err, &stop) || !strings.Contains(stop.OwnerAction, "Merge queues: read") {
				t.Fatalf("Setup = %v, want a StopError naming Merge queues: read", err)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made: %+v", got)
			}
			if n := len(r.env.Guard.Ledger.Entries()); n != 0 {
				t.Fatalf("%d ledger entries, want none", n)
			}
		})
	}
	t.Run("the error type is named", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		r.factory.gqlBody = `{"errors":[{"type":"FORBIDDEN","message":"x"}]}`
		_, err := r.env.Preflight(t.Context())
		if err == nil || !strings.Contains(err.Error(), "FORBIDDEN") {
			t.Fatalf("Preflight = %v, want the error type FORBIDDEN", err)
		}
	})
	t.Run("events", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		r.factory.app.Events = []string{"pull_request"}
		if _, err := r.env.Preflight(t.Context()); err == nil || !strings.Contains(err.Error(), "merge_group") {
			t.Fatalf("Preflight = %v, want a stop naming merge_group", err)
		}
	})
	t.Run("unreadable after setup keeps the ledger", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		r.factory.gqlBody = `{"data":{}}`
		calls := 0
		r.env.Factory = flipApp{fakeApp: r.factory, after: &calls}
		_, err := r.env.Setup(t.Context())
		if err == nil || !strings.Contains(err.Error(), "ledger is kept") {
			t.Fatalf("Setup = %v, want a failure that keeps the ledger", err)
		}
		if n := len(r.env.Guard.Ledger.Entries()); n != 2 {
			t.Fatalf("%d ledger entries, want the issue and the ruleset", n)
		}
		for _, c := range r.gh.mutations() {
			if c.Method == http.MethodDelete || c.Method == http.MethodPatch {
				t.Fatalf("setup undid something automatically: %+v", c)
			}
		}
	})
}

// flipApp answers the first merge queue read (two queries) well and every later one with a GraphQL error.
type flipApp struct {
	*fakeApp
	after *int
}

func (f flipApp) GraphQL(ctx context.Context, id int64, q string, v map[string]any) (int, []byte, error) {
	*f.after++
	if *f.after > 2 { // the first read is two queries
		return 200, []byte(`{"errors":[{"type":"FORBIDDEN"}]}`), nil
	}
	return f.fakeApp.GraphQL(ctx, id, q, v)
}
