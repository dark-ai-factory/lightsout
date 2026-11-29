// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/testbeds/dogfood"
)

// okGH answers every change with a plausible body.
func okGH() *fakeGH {
	f := &fakeGH{}
	f.rest = func(_ context.Context, method, path string, _ []byte) ([]byte, error) {
		switch {
		case method == http.MethodGet && strings.Contains(path, "/labels"):
			return []byte(`[]`), nil
		case method == http.MethodPost && strings.HasSuffix(path, "/rulesets"):
			return []byte(`{"id":4242}`), nil
		case method == http.MethodPost && strings.HasSuffix(path, "/issues"):
			return []byte(`{"number":7,"node_id":"I_7"}`), nil
		case method == http.MethodPost && strings.HasSuffix(path, "/pulls"):
			return []byte(`{"number":9,"node_id":"PR_9"}`), nil
		}
		return []byte(`{}`), nil
	}
	f.graphql = func(context.Context, string, map[string]any) ([]byte, error) { return []byte(`{"data":{}}`), nil }
	return f
}

// rulesetBodyJSON is the ruleset the tool creates, with mutate applied to its decoded form.
func rulesetBodyJSON(t *testing.T, mutate func(m map[string]any)) []byte {
	t.Helper()
	raw, err := dogfood.RulesetBody()
	if err != nil {
		t.Fatal(err)
	}
	if mutate == nil {
		return raw
	}
	var m map[string]any
	if err = json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	mutate(m)
	return jsonBody(t, m)
}

func newGuard(t *testing.T, gh *fakeGH) *dogfood.Guard {
	t.Helper()
	l, _ := newLedger(t)
	return &dogfood.Guard{Target: dogfood.DogfoodTarget(), GH: gh, Ledger: l, SnapshotLabels: map[string]bool{"lightsout:verify-existing": true, "bug": true}}
}

func TestGuard_RefusesForeignRepoAndUnlistedMutations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ghm := okGH()
	g := newGuard(t, ghm)
	// Something the ledger owns, so an undo of it is allowed and the others are not.
	if _, err := g.Do(ctx, http.MethodPost, repoBase+"rulesets", rulesetBodyJSON(t, nil)); err != nil {
		t.Fatal(err)
	}
	before := len(ghm.mutations())
	probeRef := `{"ref":"refs/heads/dogfood-probe/x","sha":"abc"}`
	tests := []struct {
		name, method, path, body string
	}{
		{"foreign owner", "POST", "repos/other/lightsout/rulesets", `{"name":"` + dogfood.RulesetName + `"}`},
		{"foreign repo name", "POST", "repos/dark-ai-factory/other/rulesets", `{"name":"` + dogfood.RulesetName + `"}`},
		{"foreign repo ID", "POST", "repositories/1/rulesets", `{"name":"` + dogfood.RulesetName + `"}`},
		{"not a repo path", "POST", "orgs/dark-ai-factory/rulesets", `{"name":"x"}`},
		{"the right name with an extra bypass actor", "POST", repoBase + "rulesets", string(rulesetBodyJSON(t, func(m map[string]any) {
			m["bypass_actors"] = append(m["bypass_actors"].([]any), map[string]any{"actor_id": 1, "actor_type": "Integration", "bypass_mode": "always"})
		}))},
		{"the right name with enforcement disabled", "POST", repoBase + "rulesets", string(rulesetBodyJSON(t, func(m map[string]any) { m["enforcement"] = "disabled" }))},
		{"another ruleset name", "POST", repoBase + "rulesets", `{"name":"mine"}`},
		{"delete a ruleset the ledger does not own", "DELETE", repoBase + "rulesets/1", ``},
		{"other issue", "POST", repoBase + "issues", `{"title":"hello"}`},
		{"close an issue the ledger does not own", "PATCH", repoBase + "issues/3", `{"state":"closed"}`},
		{"edit an issue", "PATCH", repoBase + "issues/7", `{"title":"x"}`},
		{"ref on main", "POST", repoBase + "git/refs", `{"ref":"refs/heads/main","sha":"abc"}`},
		{"ref in the factory namespace", "POST", repoBase + "git/refs", `{"ref":"refs/heads/lightsout/x","sha":"abc"}`},
		{"tag", "POST", repoBase + "git/refs", `{"ref":"refs/tags/dogfood-probe/x","sha":"abc"}`},
		{"ref with dotdot", "POST", repoBase + "git/refs", `{"ref":"refs/heads/dogfood-probe/../main","sha":"abc"}`},
		{"move main", "PATCH", repoBase + "git/refs/heads/main", `{"sha":"abc"}`},
		{"delete main", "DELETE", repoBase + "git/refs/heads/main", ``},
		{"delete a probe ref the ledger does not own", "DELETE", repoBase + "git/refs/heads/dogfood-probe/x", ``},
		{"delete a probe ref with no ledger entry at all", "DELETE", repoBase + "git/refs/heads/dogfood-probe/other", ``},
		{"pull request from main", "POST", repoBase + "pulls", `{"head":"main","base":"main","title":"x"}`},
		{"pull request from the factory namespace", "POST", repoBase + "pulls", `{"head":"lightsout/x","base":"main","title":"x"}`},
		{"pull request from a fork", "POST", repoBase + "pulls", `{"head":"fork:dogfood-probe/x","base":"main","title":"x"}`},
		{"pull request into another branch", "POST", repoBase + "pulls", `{"head":"dogfood-probe/x","base":"dev","title":"x"}`},
		{"merge a pull request", "PUT", repoBase + "pulls/9/merge", `{}`},
		{"close a pull request the ledger does not own", "PATCH", repoBase + "pulls/9", `{"state":"closed"}`},
		{"delete a label outside the verify prefix", "DELETE", repoBase + "labels/bug", ``},
		{"delete a label with an encoded traversal", "DELETE", repoBase + "labels/lightsout:verify-x%2F%2E%2E%2F%2E%2E", ``},
		{"delete a label with an encoded newline", "DELETE", repoBase + "labels/lightsout:verify-x%0Ay", ``},
		{"delete a verify label that was in the snapshot", "DELETE", repoBase + "labels/lightsout:verify-existing", ``},
		{"change the repository", "PATCH", "repos/dark-ai-factory/lightsout", `{"private":true}`},
		{"delete the repository", "DELETE", "repos/dark-ai-factory/lightsout", ``},
		{"branch protection", "PUT", repoBase + "branches/main/protection", `{}`},
		{"query string", "DELETE", repoBase + "rulesets/4242?x=1", ``},
		{"dotdot", "DELETE", repoBase + "rulesets/../issues/1", ``},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			if tc.body != "" {
				body = []byte(tc.body)
			}
			_, err := g.Do(ctx, tc.method, tc.path, body)
			if !errors.Is(err, dogfood.ErrRefused) {
				t.Fatalf("%s %s = %v, want ErrRefused", tc.method, tc.path, err)
			}
		})
	}
	// GraphQL: a mutation that is not listed, and an enqueue of a pull request the ledger does not own.
	if _, err := g.GraphQL(ctx, `mutation{mergePullRequest(input:{pullRequestId:"x"}){clientMutationId}}`, nil); !errors.Is(err, dogfood.ErrRefused) {
		t.Errorf("another mutation = %v, want ErrRefused", err)
	}
	if _, err := g.GraphQL(ctx, dogfood.EnqueueMutation, map[string]any{"pr": "PR_unknown", "oid": "abc"}); !errors.Is(err, dogfood.ErrRefused) {
		t.Errorf("enqueue of an unowned pull request = %v, want ErrRefused", err)
	}
	if _, err := g.GraphQL(ctx, dogfood.DequeueMutation, map[string]any{"pr": "PR_unknown"}); !errors.Is(err, dogfood.ErrRefused) {
		t.Errorf("dequeue of an unowned pull request = %v, want ErrRefused", err)
	}
	if got := len(ghm.mutations()); got != before {
		t.Fatalf("%d changes reached GitHub after the refusals, want none", got-before)
	}
	// With no snapshot no label may be deleted at all.
	g.SnapshotLabels = nil
	if _, err := g.Do(ctx, "DELETE", repoBase+"labels/lightsout:verify-new", nil); !errors.Is(err, dogfood.ErrRefused) {
		t.Errorf("label delete with no snapshot = %v, want ErrRefused", err)
	}
	// The listed changes pass.
	g.SnapshotLabels = map[string]bool{}
	for _, tc := range []struct{ method, path, body string }{
		{"POST", repoBase + "issues", `{"title":"` + dogfood.ControlIssueTitle + `"}`},
		{"POST", repoBase + "git/refs", probeRef},
		{"POST", repoBase + "pulls", `{"head":"dogfood-probe/x","base":"main","title":"x"}`},
		{"DELETE", repoBase + "labels/lightsout:verify-new", ``},
		{"DELETE", repoBase + "rulesets/4242", ``},
		{"PATCH", repoBase + "pulls/9", `{"state":"closed"}`},
		{"PATCH", repoBase + "git/refs/heads/dogfood-probe/x", `{"sha":"def"}`},
		{"DELETE", repoBase + "git/refs/heads/dogfood-probe/x", ``},
	} {
		var body []byte
		if tc.body != "" {
			body = []byte(tc.body)
		}
		if _, err := g.Do(ctx, tc.method, tc.path, body); err != nil {
			t.Errorf("%s %s = %v, want it allowed", tc.method, tc.path, err)
		}
	}
	for _, id := range []string{"PR_9"} {
		if _, err := g.GraphQL(ctx, dogfood.EnqueueMutation, map[string]any{"pr": id, "oid": "abc"}); err != nil {
			t.Errorf("enqueue of the owned pull request: %v", err)
		}
	}
}

func TestLedger_RecordsIntentBeforeMutation(t *testing.T) {
	t.Parallel()
	ghm := okGH()
	l, dir := newLedger(t)
	g := &dogfood.Guard{Target: dogfood.DogfoodTarget(), GH: ghm, Ledger: l}
	var seen []dogfood.Entry
	ghm.before = func(method, path string) {
		data, err := os.ReadFile(filepath.Join(dir, dogfood.LedgerFile))
		if err != nil {
			t.Errorf("the ledger is not on disk when %s %s is sent: %v", method, path, err)
			return
		}
		var es []dogfood.Entry
		if err = jsonUnmarshal(data, &es); err != nil {
			t.Error(err)
			return
		}
		seen = es
	}
	if _, err := g.Do(t.Context(), http.MethodPost, repoBase+"rulesets", rulesetBodyJSON(t, nil)); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Status != dogfood.StatusIntended || seen[0].Action != dogfood.ActCreateRuleset || seen[0].Seq != 1 {
		t.Fatalf("the ledger when the request was sent = %+v, want one intended create-ruleset", seen)
	}
	got := l.Entries()
	if len(got) != 1 || got[0].Status != dogfood.StatusDone || got[0].ID != "4242" || got[0].At.IsZero() {
		t.Fatalf("the ledger after = %+v, want done with ID 4242", got)
	}
	// A failed request is recorded as failed, and a reopened ledger sees it.
	ghm.rest = func(context.Context, string, string, []byte) ([]byte, error) { return nil, errors.New("boom") }
	if _, err := g.Do(t.Context(), http.MethodPost, repoBase+"issues", []byte(`{"title":"`+dogfood.ControlIssueTitle+`"}`)); err == nil {
		t.Fatal("a failed request returned no error")
	}
	l2, err := dogfood.OpenLedger(dir, fixedClock())
	if err != nil {
		t.Fatal(err)
	}
	if es := l2.Entries(); len(es) != 2 || es[1].Status != dogfood.StatusFailed {
		t.Fatalf("reopened ledger = %+v, want the second entry failed", es)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("state directory = %v, %v, want mode 0700", info, err)
	}
}

func TestUndo_ReversesInOrder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ghm := okGH()
	g := newGuard(t, ghm)
	steps := []struct {
		method, path, body string
	}{
		{"POST", repoBase + "issues", `{"title":"` + dogfood.ControlIssueTitle + `"}`},
		{"POST", repoBase + "rulesets", string(rulesetBodyJSON(t, nil))},
		{"POST", repoBase + "git/refs", `{"ref":"refs/heads/dogfood-probe/x","sha":"abc"}`},
		{"POST", repoBase + "pulls", `{"head":"dogfood-probe/x","base":"main","title":"x"}`},
	}
	for _, s := range steps {
		if _, err := g.Do(ctx, s.method, s.path, []byte(s.body)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.GraphQL(ctx, dogfood.EnqueueMutation, map[string]any{"pr": "PR_9", "oid": "abc"}); err != nil {
		t.Fatal(err)
	}
	// A second enqueue of the same pull request is not a second ledger entry.
	if _, err := g.GraphQL(ctx, dogfood.EnqueueMutation, map[string]any{"pr": "PR_9", "oid": "abc"}); err != nil {
		t.Fatal(err)
	}
	if n := len(g.Ledger.Entries()); n != 5 {
		t.Fatalf("%d ledger entries, want 5", n)
	}
	ghm.mu.Lock()
	ghm.calls = nil
	ghm.mu.Unlock()
	if err := g.UndoAll(ctx); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range ghm.all() {
		switch {
		case c.Method == "GRAPHQL":
			got = append(got, "dequeue")
		case c.Method == http.MethodGet:
		default:
			got = append(got, c.Method+" "+strings.TrimPrefix(c.Path, repoBase))
		}
	}
	want := []string{"dequeue", "PATCH pulls/9", "DELETE git/refs/heads/dogfood-probe/x", "DELETE rulesets/4242", "PATCH issues/7"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("undo calls (-want +got):\n%s", diff)
	}
	for _, e := range g.Ledger.Entries() {
		if e.Status != dogfood.StatusUndone {
			t.Errorf("entry %d %s is %s, want undone", e.Seq, e.Action, e.Status)
		}
	}
	// A second undo does nothing.
	n := len(ghm.mutations())
	if err := g.UndoAll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(ghm.mutations()) != n {
		t.Errorf("a second undo made changes")
	}
}

// resolveGH is okGH plus the lookups an undo of an unfinished entry makes.
type resolveGH struct {
	*fakeGH
	rulesets, pulls, issues string // answers to the lookups
	refExists               bool
	lookupErr               error
}

func newResolveGH() *resolveGH {
	r := &resolveGH{fakeGH: okGH(), rulesets: `[]`, pulls: `[]`, issues: `[]`}
	base := r.rest
	r.rest = func(ctx context.Context, method, path string, body []byte) ([]byte, error) {
		if method != http.MethodGet {
			return base(ctx, method, path, body)
		}
		if r.lookupErr != nil {
			return nil, r.lookupErr
		}
		switch {
		case strings.Contains(path, "/rulesets?"):
			return []byte(r.rulesets), nil
		case strings.Contains(path, "/git/ref/heads/dogfood-probe/"):
			if r.refExists {
				return []byte(`{"ref":"refs/heads/dogfood-probe/x"}`), nil
			}
			return nil, errors.New("gh api: HTTP 404: Not Found")
		case strings.Contains(path, "/pulls?state=open&head=dark-ai-factory:dogfood-probe/x"):
			return []byte(r.pulls), nil
		case path == "user":
			return []byte(`{"login":"owner"}`), nil
		case strings.Contains(path, "/issues?state=open&creator=owner"):
			return []byte(r.issues), nil
		}
		return base(ctx, method, path, body)
	}
	return r
}

func failEntry(t *testing.T, g *dogfood.Guard, action, target, status string) int {
	t.Helper()
	seq, err := g.Ledger.Begin(action, target, "undo")
	if err != nil {
		t.Fatal(err)
	}
	if status != dogfood.StatusIntended {
		if err = g.Ledger.Finish(seq, status, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	return seq
}

// An entry that never reached "done" may still have created something: undo finds it by name.
func TestUndo_ResolvesUnfinishedEntriesByName(t *testing.T) { // WI-40 dogfood
	t.Parallel()
	const ref = "refs/heads/dogfood-probe/x"
	tests := []struct {
		name       string
		action     string
		target     string
		status     string
		setup      func(r *resolveGH)
		wantWrites []string
	}{
		{
			"a failed create-ref whose ref exists", dogfood.ActCreateRef, ref, dogfood.StatusFailed, func(r *resolveGH) { r.refExists = true },
			[]string{"DELETE git/refs/heads/dogfood-probe/x"},
		},
		{
			"a failed create-ruleset is found by name", dogfood.ActCreateRuleset, dogfood.RulesetName, dogfood.StatusFailed,
			func(r *resolveGH) {
				r.rulesets = `[{"id":1,"name":"other"},{"id":77,"name":"` + dogfood.RulesetName + `"}]`
			},
			[]string{"DELETE rulesets/77"},
		},
		{
			"an intended open-pr is found by head", dogfood.ActOpenPR, "dogfood-probe/x", dogfood.StatusIntended,
			func(r *resolveGH) { r.pulls = `[{"number":31,"node_id":"PR_31"}]` },
			[]string{"PATCH pulls/31"},
		},
		{
			"a failed create-issue is found by title", dogfood.ActCreateIssue, dogfood.ControlIssueTitle, dogfood.StatusFailed,
			func(r *resolveGH) {
				r.issues = `[{"number":5,"title":"other"},{"number":6,"title":"` + dogfood.ControlIssueTitle + `","pull_request":{}},{"number":8,"title":"` + dogfood.ControlIssueTitle + `"}]`
			},
			[]string{"PATCH issues/8"},
		},
		{"an intended create-ref that does not exist", dogfood.ActCreateRef, ref, dogfood.StatusIntended, func(*resolveGH) {}, nil},
		{"an intended create-ruleset that does not exist", dogfood.ActCreateRuleset, dogfood.RulesetName, dogfood.StatusIntended, func(*resolveGH) {}, nil},
		{"an intended open-pr that does not exist", dogfood.ActOpenPR, "dogfood-probe/x", dogfood.StatusIntended, func(*resolveGH) {}, nil},
		{"an intended create-issue that does not exist", dogfood.ActCreateIssue, dogfood.ControlIssueTitle, dogfood.StatusIntended, func(*resolveGH) {}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gh := newResolveGH()
			tc.setup(gh)
			g := newGuard(t, gh.fakeGH)
			seq := failEntry(t, g, tc.action, tc.target, tc.status)
			if err := g.UndoEntry(t.Context(), seq); err != nil {
				t.Fatalf("UndoEntry = %v", err)
			}
			var got []string
			for _, c := range gh.mutations() {
				got = append(got, c.Method+" "+strings.TrimPrefix(c.Path, repoBase))
			}
			if diff := cmp.Diff(tc.wantWrites, got); diff != "" {
				t.Errorf("writes (-want +got):\n%s", diff)
			}
			if e, _ := g.Ledger.Entry(seq); e.Status != dogfood.StatusUndone {
				t.Errorf("entry is %s, want undone", e.Status)
			}
		})
	}
	t.Run("a failed lookup is an error naming the entry and leaves it unresolved", func(t *testing.T) {
		t.Parallel()
		gh := newResolveGH()
		gh.lookupErr = errors.New("gh api: HTTP 502: Bad Gateway")
		g := newGuard(t, gh.fakeGH)
		seq := failEntry(t, g, dogfood.ActCreateRuleset, dogfood.RulesetName, dogfood.StatusFailed)
		err := g.UndoEntry(t.Context(), seq)
		if err == nil || !strings.Contains(err.Error(), dogfood.ActCreateRuleset) || !strings.Contains(err.Error(), "entry 1") {
			t.Fatalf("UndoEntry = %v, want an error naming the entry", err)
		}
		if e, _ := g.Ledger.Entry(seq); e.Status != dogfood.StatusFailed {
			t.Errorf("entry is %s, want it left failed", e.Status)
		}
		if err = g.UndoAll(t.Context()); err == nil {
			t.Error("UndoAll returned nil with an unresolved entry")
		}
	})
	t.Run("a ref with no ledger entry is still refused", func(t *testing.T) {
		t.Parallel()
		gh := newResolveGH()
		gh.refExists = true
		g := newGuard(t, gh.fakeGH)
		failEntry(t, g, dogfood.ActCreateRef, "refs/heads/dogfood-probe/y", dogfood.StatusFailed)
		if _, err := g.Do(t.Context(), http.MethodDelete, repoBase+"git/refs/heads/dogfood-probe/x", nil); !errors.Is(err, dogfood.ErrRefused) {
			t.Fatalf("DELETE = %v, want ErrRefused", err)
		}
		if got := gh.mutations(); len(got) != 0 {
			t.Fatalf("changes reached GitHub: %+v", got)
		}
	})
}
