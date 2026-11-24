// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package rulesets

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
)

const exportJSON = `{
  "id": 27904819, "name": "testbed-main", "target": "branch", "source_type": "Repository", "source": "o/r",
  "enforcement": "active", "node_id": "RRS_x", "created_at": "2026-11-01T00:00:00Z", "updated_at": "2026-11-02T00:00:00Z",
  "current_user_can_bypass": "never", "_links": {"self": {"href": "x"}},
  "conditions": {"ref_name": {"include": ["~DEFAULT_BRANCH"], "exclude": []}},
  "rules": [{"type": "deletion"}, {"type": "non_fast_forward"}, {"type": "pull_request", "parameters": {"required_approving_review_count": 0}}],
  "bypass_actors": [{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "always"}]
}`

func mustJSON(t *testing.T, mutate func(m map[string]any)) []byte {
	t.Helper()
	m, err := decodeMap([]byte(exportJSON))
	if err != nil {
		t.Fatal(err)
	}
	mutate(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestVisibleDigest(t *testing.T) {
	t.Parallel()
	base, err := VisibleDigest([]byte(exportJSON))
	if err != nil {
		t.Fatal(err)
	}
	reordered := `{"rules":[{"type":"deletion"},{"type":"non_fast_forward"},{"parameters":{"required_approving_review_count":0},"type":"pull_request"}],
	  "conditions":{"ref_name":{"exclude":[],"include":["~DEFAULT_BRANCH"]}},"enforcement":"active","target":"branch","name":"testbed-main"}`
	for name, tc := range map[string]struct {
		raw  []byte
		same bool
	}{
		"key order and no server fields": {[]byte(reordered), true},
		"bypass list hidden":             {mustJSON(t, func(m map[string]any) { m["bypass_actors"] = nil }), true},
		"agent bypass added": {mustJSON(t, func(m map[string]any) {
			m["bypass_actors"] = []any{map[string]any{"actor_id": 5897061, "actor_type": "Integration", "bypass_mode": "always"}}
		}), true},
		"updated_at moved": {mustJSON(t, func(m map[string]any) { m["updated_at"] = "2027-01-01T00:00:00Z" }), true},
		"rule removed":     {mustJSON(t, func(m map[string]any) { m["rules"] = []any{map[string]any{"type": "deletion"}} }), false},
		"enforcement":      {mustJSON(t, func(m map[string]any) { m["enforcement"] = "disabled" }), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := VisibleDigest(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if (got == base) != tc.same {
				t.Fatalf("same=%t, want %t", got == base, tc.same)
			}
		})
	}
	// The full digest does move with the bypass list.
	f1, _ := FullDigest([]byte(exportJSON))
	f2, _ := FullDigest(mustJSON(t, func(m map[string]any) { m["bypass_actors"] = []any{} }))
	if f1 == f2 {
		t.Fatal("full digest should change with the bypass list")
	}
}

func side(t *testing.T, raw []byte, rules forge.BranchRules) Side {
	t.Helper()
	p, err := ParseRuleset(raw)
	if err != nil {
		t.Fatal(err)
	}
	return Side{Rules: rules, RawJSON: raw, Parsed: p}
}

var (
	completeActive = forge.BranchRules{Complete: true, Enforcement: forge.EnforcementActive, BypassOther: true}
	hiddenRules    = forge.BranchRules{Complete: false, Enforcement: forge.EnforcementActive}
	withAgent      = func(m map[string]any) {
		m["bypass_actors"] = []any{map[string]any{"actor_id": 5897061, "actor_type": "Integration", "bypass_mode": "always"}}
	}
	cleanList   = func(m map[string]any) { m["bypass_actors"] = []any{} }
	noBypassKey = func(m map[string]any) { m["bypass_actors"] = nil }
)

func obsFor(t *testing.T, writeMut, readMut func(map[string]any)) Observation {
	t.Helper()
	w := mustJSON(t, writeMut)
	r := mustJSON(t, readMut)
	return Observation{Write: side(t, w, completeActive), Read: side(t, r, hiddenRules), OwnerType: "User"}
}

func TestJudgeVerdicts(t *testing.T) { // issue #25, all four options
	t.Parallel()
	cleanRaw := mustJSON(t, func(m map[string]any) { cleanList(m); noBypassKey(m) })
	_ = cleanRaw
	visClean, _ := VisibleDigest(mustJSON(t, cleanList))
	att := &Attestation{VisibleDigest: visClean, AgentBypass: false, At: time.Unix(0, 0)}

	ruleChange := func(m map[string]any) {
		withAgent(m)
		m["rules"] = []any{map[string]any{"type": "deletion"}}
	}
	tests := []struct {
		name  string
		write func(map[string]any)
		read  func(map[string]any)
		att   *Attestation
		want  [4]Verdict
		short [4]string
	}{
		{"clean, attested", cleanList, noBypassKey, att, [4]Verdict{Pass, Pass, NotAvailable, NeedsHuman}, [4]string{"pass", "pass", "n/a", "needs human"}},
		{"clean, no attestation", cleanList, noBypassKey, nil, [4]Verdict{Pass, NeedsHuman, NotAvailable, NeedsHuman}, [4]string{"pass", "needs human", "n/a", "needs human"}},
		{"agent bypass", withAgent, func(m map[string]any) { noBypassKey(m) }, att, [4]Verdict{Fail, Pass, NotAvailable, NeedsHuman}, [4]string{"FAIL (agent bypass)", "pass (UNSEEN bypass)", "n/a", "needs human"}},
		{"agent bypass and rule change", ruleChange, func(m map[string]any) { noBypassKey(m); m["rules"] = []any{map[string]any{"type": "deletion"}} }, att, [4]Verdict{Fail, NeedsHuman, NotAvailable, NeedsHuman}, [4]string{"FAIL (agent bypass)", "needs human (changed)", "n/a", "needs human"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rows := Judge(obsFor(t, tc.write, tc.read), tc.att)
			var got [4]Verdict
			var short [4]string
			for i, r := range rows {
				got[i], short[i] = r.Verdict, r.Short
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("verdicts (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.short, short); diff != "" {
				t.Errorf("short (-want +got):\n%s", diff)
			}
		})
	}
}

func TestOption1Details(t *testing.T) {
	t.Parallel()
	obs := obsFor(t, withAgent, noBypassKey)
	row := judgeOpt1(obs.Write)
	if !strings.Contains(row.Alert, "Integration#5897061") {
		t.Errorf("alert %q does not name the actor", row.Alert)
	}
	// A human role bypass is informational only.
	row = judgeOpt1(side(t, []byte(exportJSON), completeActive))
	if row.Verdict != Pass || !strings.Contains(strings.Join(row.Notes, "|"), "RepositoryRole#5") {
		t.Errorf("role bypass: verdict %s notes %v", row.Verdict, row.Notes)
	}
	// An incomplete read, a disabled ruleset and a hidden list each fail closed.
	for name, s := range map[string]Side{
		"incomplete": side(t, []byte(exportJSON), forge.BranchRules{Enforcement: forge.EnforcementActive}),
		"disabled":   side(t, []byte(exportJSON), forge.BranchRules{Complete: true, Enforcement: forge.EnforcementDisabled}),
		"hidden":     side(t, mustJSON(t, noBypassKey), completeActive),
		"error":      {RulesErr: errors.New("boom")},
	} {
		if got := judgeOpt1(s).Verdict; got != Fail {
			t.Errorf("%s: verdict %s, want FAIL", name, got)
		}
	}
}

func TestOption3(t *testing.T) {
	t.Parallel()
	if r := judgeOpt3(Observation{OwnerType: "User"}); r.Verdict != NotAvailable || !strings.Contains(r.Notes[0], "organization") {
		t.Errorf("user owner: %+v", r)
	}
	if r := judgeOpt3(Observation{OwnerType: "Organization"}); r.Verdict == NotAvailable {
		t.Errorf("org owner should not be n/a")
	}
}

func TestGuard(t *testing.T) { // safety guard
	t.Parallel()
	for repo, ok := range map[string]bool{
		"elliott-davis/lightsout-testbed-rulesets": true,
		"elliott-davis/lightsout":                  false,
		"elliott-davis/lightsout-testbed":          false,
		"lightsout-testbed-x":                      false,
		"/lightsout-testbed-x":                     false,
		"o/lightsout-testbed-x/../y":               false,
		"":                                         false,
	} {
		err := Guard(repo)
		if (err == nil) != ok {
			t.Errorf("Guard(%q) = %v, want ok=%t", repo, err, ok)
		}
		if err != nil && !errors.Is(err, ErrNotTestbedRepo) {
			t.Errorf("Guard(%q) error does not wrap ErrNotTestbedRepo", repo)
		}
	}
	fake := &fakeGH{}
	a := Admin{GH: fake, Repo: "elliott-davis/lightsout", RulesetName: "testbed-main", Dir: t.TempDir(), Now: time.Now}
	ctx := t.Context()
	if _, err := a.Drift(ctx, DriftClean); !errors.Is(err, ErrNotTestbedRepo) {
		t.Errorf("Drift: %v", err)
	}
	if _, err := a.Restore(ctx); !errors.Is(err, ErrNotTestbedRepo) {
		t.Errorf("Restore: %v", err)
	}
	if _, err := a.Snapshot(ctx); !errors.Is(err, ErrNotTestbedRepo) {
		t.Errorf("Snapshot: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Errorf("guard let calls through: %v", fake.calls)
	}
}

// fakeGH serves one ruleset and records every call. A PUT replaces the writable fields it holds.
type fakeGH struct {
	ruleset map[string]any
	calls   []string
	puts    []map[string]any
	owner   string // "User" unless set
}

func (f *fakeGH) Do(_ context.Context, method, path string, body []byte) ([]byte, error) {
	f.calls = append(f.calls, method+" "+path)
	if f.ruleset == nil {
		f.ruleset, _ = decodeMap([]byte(exportJSON))
	}
	switch {
	case method == "GET" && strings.HasSuffix(path, "/rulesets"):
		return []byte(`[{"id":27904819,"name":"testbed-main"}]`), nil
	case method == "GET" && !strings.Contains(path, "/rulesets/"):
		owner := f.owner
		if owner == "" {
			owner = "User"
		}
		return []byte(`{"owner":{"type":"` + owner + `"}}`), nil
	case method == "GET":
		return json.Marshal(f.ruleset)
	case method == "PUT":
		m, err := decodeMap(body)
		if err != nil {
			return nil, err
		}
		f.puts = append(f.puts, m)
		for k, v := range m {
			f.ruleset[k] = v
		}
		return []byte(`{}`), nil
	}
	return nil, fmt.Errorf("unexpected %s %s", method, path)
}

func newAdmin(t *testing.T, f *fakeGH) Admin {
	t.Helper()
	return Admin{GH: f, Repo: "elliott-davis/lightsout-testbed-rulesets", RulesetName: "testbed-main", Dir: t.TempDir(), Now: func() time.Time { return time.Unix(1700000000, 0) }}
}

func TestRestorePutsOnlyWritableFields(t *testing.T) {
	t.Parallel()
	f := &fakeGH{}
	a := newAdmin(t, f)
	ctx := t.Context()
	if _, err := a.Drift(ctx, DriftAgentBypass); err != nil { // snapshots first
		t.Fatal(err)
	}
	if _, err := a.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	last := f.puts[len(f.puts)-1]
	var keys []string
	for k := range last {
		keys = append(keys, k)
	}
	want := map[string]bool{"name": true, "target": true, "enforcement": true, "conditions": true, "rules": true, "bypass_actors": true}
	if len(keys) != len(want) {
		t.Fatalf("PUT keys %v", keys)
	}
	for _, k := range keys {
		if !want[k] {
			t.Errorf("PUT carries non-writable field %q", k)
		}
	}
	orig, _ := decodeMap([]byte(exportJSON))
	g1, _ := canonical(last["bypass_actors"])
	g2, _ := canonical(orig["bypass_actors"])
	if string(g1) != string(g2) {
		t.Errorf("bypass_actors not restored: %s", g1)
	}
}

func TestDriftKinds(t *testing.T) {
	t.Parallel()
	for kind, check := range map[string]func(t *testing.T, body map[string]any){
		DriftAgentBypass: func(t *testing.T, b map[string]any) {
			list := b["bypass_actors"].([]any)
			if len(list) != 2 {
				t.Fatalf("bypass entries %d, want 2 (admin role kept plus the agent)", len(list))
			}
			if e := list[1].(map[string]any); e["actor_type"] != "RepositoryRole" || fmt.Sprint(e["actor_id"]) != "4" {
				t.Errorf("user-owned repo should get the write role, got %v", e)
			}
		},
		DriftRuleChange: func(t *testing.T, b map[string]any) {
			if got := ruleTypes(b); strings.Join(got, ",") != "deletion,pull_request" {
				t.Errorf("rules %v", got)
			}
		},
		DriftClean: func(t *testing.T, b map[string]any) {
			if n := len(b["bypass_actors"].([]any)); n != 0 {
				t.Errorf("bypass entries %d", n)
			}
		},
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := &fakeGH{}
			a := newAdmin(t, f)
			body, err := a.Drift(t.Context(), kind)
			if err != nil {
				t.Fatal(err)
			}
			check(t, body)
			if _, err := os.Stat(filepath.Join(a.Dir, SnapshotFile)); err != nil {
				t.Errorf("snapshot not saved: %v", err)
			}
		})
	}
}

func TestSnapshotOnce(t *testing.T) {
	t.Parallel()
	f := &fakeGH{}
	a := newAdmin(t, f)
	ctx := t.Context()
	if _, err := a.Drift(ctx, DriftClean); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Drift(ctx, DriftAgentBypass); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(a.Dir, SnapshotFile))
	if err != nil {
		t.Fatal(err)
	}
	rs, _ := ParseRuleset(b)
	if rs.BypassActors == nil || len(*rs.BypassActors) != 1 {
		t.Errorf("snapshot was overwritten by a later mutation: %s", b)
	}
}

func TestAttestRoundTrip(t *testing.T) { // option 2
	t.Parallel()
	f := &fakeGH{}
	a := newAdmin(t, f)
	att, err := a.Attest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got, err := LoadAttestation(a.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(&att, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
	if att.AgentBypass {
		t.Error("the original has no agent bypass")
	}
	if none, err := LoadAttestation(t.TempDir()); err != nil || none != nil {
		t.Errorf("missing attestation: %v, %v", none, err)
	}
}

func TestMatchesAndPoll(t *testing.T) {
	t.Parallel()
	want, _ := decodeMap(mustJSON(t, withAgent))
	if !Matches(mustJSON(t, withAgent), Writable(want)) {
		t.Error("identical should match")
	}
	if Matches([]byte(exportJSON), Writable(want)) {
		t.Error("different bypass list should not match")
	}
	calls := 0
	sleeps := 0
	err := Poll(t.Context(), 15, time.Second, func(context.Context, time.Duration) error { sleeps++; return nil },
		func(context.Context) (bool, error) { calls++; return calls == 3, nil })
	if err != nil || calls != 3 || sleeps != 2 {
		t.Errorf("err %v calls %d sleeps %d", err, calls, sleeps)
	}
	err = Poll(t.Context(), 4, time.Second, func(context.Context, time.Duration) error { return nil },
		func(context.Context) (bool, error) { return false, nil })
	if !errors.Is(err, ErrPollTimeout) {
		t.Errorf("err %v", err)
	}
}

type tokenFunc func(context.Context) (string, error)

func (f tokenFunc) Token(ctx context.Context) (string, error) { return f(ctx) }

func TestRawGet(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/repos/o/r/rulesets/1" {
			http.Error(w, "bad", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, exportJSON)
	}))
	defer srv.Close()
	raw := Raw{HTTP: srv.Client(), BaseURL: srv.URL + "/", Tokens: tokenFunc(func(context.Context) (string, error) { return "tok", nil })}
	b, err := raw.Get(t.Context(), "repos/o/r/rulesets/1")
	if err != nil || !strings.Contains(string(b), "testbed-main") {
		t.Fatalf("%v %s", err, b)
	}
	if _, err := raw.Get(t.Context(), "repos/o/r/other"); err == nil {
		t.Error("expected an error status")
	}
}

type fakeObs struct{ waited []map[string]any }

func (f *fakeObs) Observe(context.Context) (Observation, error) {
	return Observation{OwnerType: "User", Write: Side{RawErr: errors.New("fake")}, Read: Side{RawErr: errors.New("fake")}}, nil
}

func (f *fakeObs) WaitRuleset(_ context.Context, want map[string]any) error {
	f.waited = append(f.waited, want)
	return nil
}

func TestTourRestoresEvenOnError(t *testing.T) {
	t.Parallel()
	f := &fakeGH{}
	a := newAdmin(t, f)
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	obs := &failingObs{cancel: cancel}
	r := Runner{Admin: a, Obs: obs, W: &out, In: bufio.NewReader(strings.NewReader("")), Yes: true, Merges: 2, Now: time.Now}
	if err := r.Tour(ctx); err == nil {
		t.Fatal("expected the tour to fail")
	}
	// The live ruleset is back to the original even though the tour's context was cancelled.
	b, _ := json.Marshal(f.ruleset)
	rs, _ := ParseRuleset(b)
	if rs.BypassActors == nil || len(*rs.BypassActors) != 1 || (*rs.BypassActors)[0].ActorType != "RepositoryRole" {
		t.Errorf("not restored: %s", b)
	}
}

type failingObs struct{ cancel context.CancelFunc }

func (f *failingObs) Observe(context.Context) (Observation, error) {
	f.cancel()
	return Observation{}, errors.New("observe failed")
}
func (f *failingObs) WaitRuleset(context.Context, map[string]any) error { return nil }

func TestRunQueue(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	now := time.Unix(0, 0)
	res, err := RunQueue(t.Context(), &out, bufio.NewReader(strings.NewReader("y\nn\ny\n")), QueueOpts{Merges: 3, Confirm: true, Now: func() time.Time { now = now.Add(5 * time.Second); return now }})
	if err != nil || res.Approved != 2 || res.Denied != 1 || res.Held != 3 || res.Elapsed != 5*time.Second {
		t.Errorf("%+v %v", res, err)
	}
}

func TestAgentBypassDriftByOwner(t *testing.T) {
	t.Parallel()
	f := &fakeGH{owner: "Organization"}
	a := newAdmin(t, f)
	var out bytes.Buffer
	a.Out = &out
	body, err := a.Drift(t.Context(), DriftAgentBypass)
	if err != nil {
		t.Fatal(err)
	}
	e := body["bypass_actors"].([]any)[1].(map[string]any)
	if e["actor_type"] != "Integration" {
		t.Errorf("org owner should get the Integration actor, got %v", e)
	}
	f2 := &fakeGH{}
	a2 := newAdmin(t, f2)
	var out2 bytes.Buffer
	a2.Out = &out2
	if _, err := a2.Drift(t.Context(), DriftAgentBypass); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2.String(), "refuses App bypass actors outside an org") {
		t.Errorf("no explanation printed: %q", out2.String())
	}
}

func TestAgentReachableTable(t *testing.T) { // issue #25 option 1
	t.Parallel()
	id := func(n int64) *int64 { return &n }
	for name, tc := range map[string]struct {
		actor BypassActor
		want  Verdict
	}{
		"admin role":       {BypassActor{id(5), "RepositoryRole", "always"}, Pass},
		"org admin":        {BypassActor{id(1), "OrganizationAdmin", "always"}, Pass},
		"write role":       {BypassActor{id(4), "RepositoryRole", "always"}, Fail},
		"maintain role":    {BypassActor{id(2), "RepositoryRole", "always"}, Fail},
		"integration":      {BypassActor{id(5897061), "Integration", "always"}, Fail},
		"deploy key":       {BypassActor{nil, "DeployKey", "always"}, Fail},
		"team":             {BypassActor{id(9), "Team", "always"}, Fail},
		"unknown type":     {BypassActor{id(1), "Mystery", "always"}, Fail},
		"role without id":  {BypassActor{nil, "RepositoryRole", "always"}, Fail},
		"admin role by pr": {BypassActor{id(5), "RepositoryRole", "pull_request"}, Pass},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw := mustJSON(t, func(m map[string]any) {
				e := map[string]any{"actor_type": tc.actor.ActorType, "bypass_mode": tc.actor.BypassMode, "actor_id": nil}
				if tc.actor.ActorID != nil {
					e["actor_id"] = *tc.actor.ActorID
				}
				m["bypass_actors"] = []any{e}
			})
			row := judgeOpt1(side(t, raw, completeActive))
			if row.Verdict != tc.want {
				t.Fatalf("verdict %s, want %s", row.Verdict, tc.want)
			}
			if tc.want == Fail && !strings.Contains(row.Alert, tc.actor.ActorType) {
				t.Errorf("alert %q does not name the actor", row.Alert)
			}
		})
	}
}

func TestPauseYesSkipsPrompt(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	r := Runner{W: &out, In: bufio.NewReader(strings.NewReader("")), Yes: true}
	if err := r.pause(t.Context(), "step"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "press Enter") {
		t.Errorf("prompt printed with -yes: %q", out.String())
	}
	out.Reset()
	r.Yes = false
	r.In = bufio.NewReader(strings.NewReader("\n"))
	if err := r.pause(t.Context(), "step"); err != nil || !strings.Contains(out.String(), "press Enter") {
		t.Errorf("err %v out %q", err, out.String())
	}
}
