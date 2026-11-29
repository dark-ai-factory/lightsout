// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/store"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func mustEncode(t *testing.T, s *state) json.RawMessage {
	t.Helper()
	raw, err := encode(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// dg is the nth well-formed execution key.
func dg(n int) string { return fmt.Sprintf("%032x", n) }

func manyFails(n int) []failState {
	out := make([]failState, n)
	for i := range out {
		out[i].Key = dg(i + 1)
	}
	return out
}

func sampleState() state {
	return state{
		V: stateVersion, Head: headB, HeadSeq: 2, HeadProgress: true, Iterations: 2, NoProgress: 1,
		Gates: []gateState{{
			Key: idOf(gkey("ci")), Passed: true, Flakes: 1, PassSeq: 1, FailSeq: 2, FlakeSeq: 1,
			LastPassAt: epoch.UnixMicro(), LastPassKey: dg(0), Fails: []failState{{Key: dg(1), At: epoch.UnixMicro()}, {Key: dg(2), At: epoch.UnixMicro(), Undated: true}}, Cleared: []string{dg(3)},
		}},
		Trip: &tripState{
			Reasons: []string{"same-gate-failures", "spend-over-estimate"}, At: epoch, Head: headB, Feature: testFeature, Number: testNumber,
			Node: testNode, Gate: ptr(idOf(gkey("ci"))), Count: 2, Limit: 2, Over: []string{"tokens"}, PlanRevision: "plan-rev-1", Factor: 3,
		},
		Stopped: true,
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	in := sampleState()
	out, err := decode(mustEncode(t, &in))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(in, out, cmp.AllowUnexported(state{})); diff != "" {
		t.Errorf("round trip (-in +out):\n%s", diff)
	}
	if _, err := decode(mustEncode(t, &state{})); err != nil {
		t.Errorf("the empty state does not round trip: %v", err)
	}
}

func TestDecodeState_Strict(t *testing.T) { // COST-4, COST-7
	t.Parallel()
	good := sampleState()
	mut := func(f func(s *state)) []byte {
		s := good.clone()
		f(&s)
		raw, err := json.Marshal(&s)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	base, err := json.Marshal(&good)
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string][]byte{
		"unknown field":       []byte(strings.Replace(string(base), `{"v":1,`, `{"v":1,"extra":true,`, 1)),
		"v2":                  mut(func(s *state) { s.V = 2 }),
		"v0":                  mut(func(s *state) { s.V = 0 }),
		"trailing data":       append(append([]byte{}, base...), []byte(` {}`)...),
		"not json":            []byte(`nope`),
		"duplicate gate":      mut(func(s *state) { s.Gates = append(s.Gates, s.Gates[0]) }),
		"bad head":            mut(func(s *state) { s.Head = "ABC" }),
		"head without seq":    mut(func(s *state) { s.HeadSeq = 0 }),
		"seq without head":    mut(func(s *state) { s.Head, s.HeadSeq = "", 3 }),
		"oversize Gates":      mut(func(s *state) { s.Gates = make([]gateState, maxGates+1) }),
		"duplicate Fails":     mut(func(s *state) { s.Gates[0].Fails = []failState{{Key: dg(1)}, {Key: dg(1)}} }),
		"empty fail key":      mut(func(s *state) { s.Gates[0].Fails = []failState{{Key: ""}} }),
		"long fail key":       mut(func(s *state) { s.Gates[0].Fails = []failState{{Key: strings.Repeat("e", 33)}} }),
		"negative fail at":    mut(func(s *state) { s.Gates[0].Fails = []failState{{Key: dg(1), At: -1}} }),
		"negative pass at":    mut(func(s *state) { s.Gates[0].LastPassAt = -1 }),
		"non-hex pass key":    mut(func(s *state) { s.Gates[0].LastPassKey = strings.Repeat("p", 32) }),
		"cleared duplicates":  mut(func(s *state) { s.Gates[0].Cleared = []string{dg(3), dg(3)} }),
		"cleared bad key":     mut(func(s *state) { s.Gates[0].Cleared = []string{"nope"} }),
		"cleared also failed": mut(func(s *state) { s.Gates[0].Cleared = []string{dg(1)} }),
		"too many with Cleared": mut(func(s *state) {
			s.Gates[0].Fails, s.Gates[0].Cleared = manyFails(maxTotalFails), []string{dg(maxTotalFails + 1)}
		}),
		"pass seq past head":     mut(func(s *state) { s.Gates[0].PassSeq = s.HeadSeq + 1 }),
		"fail seq past head":     mut(func(s *state) { s.Gates[0].FailSeq = s.HeadSeq + 1 }),
		"flake seq past head":    mut(func(s *state) { s.Gates[0].FlakeSeq = s.HeadSeq + 1 }),
		"too many Fails":         mut(func(s *state) { s.Gates[0].Fails = manyFails(maxTotalFails + 1) }),
		"negative count":         mut(func(s *state) { s.NoProgress = -1 }),
		"green unsettled head":   mut(func(s *state) { s.HeadSettled, s.HeadGreen = false, true }),
		"counted unsettled head": mut(func(s *state) { s.HeadSettled, s.HeadCounted = false, true }),
		"flags without a head":   mut(func(s *state) { s.Head, s.HeadSeq, s.HeadProgress = "", 0, true }),
		"huge count":             mut(func(s *state) { s.Iterations = maxCount + 1 }),
		"stopped without trip":   mut(func(s *state) { s.Trip, s.Stopped, s.Escalated = nil, true, false }), // COST-4
		"escalated without trip": mut(func(s *state) { s.Trip, s.Stopped, s.Escalated = nil, false, true }), // COST-4
		"trip without number":    mut(func(s *state) { s.Trip.Number = 0 }),
		"trip without feature":   mut(func(s *state) { s.Trip.Feature = "" }),
		"trip bad node":          mut(func(s *state) { s.Trip.Node = "a b" }),
		"trip long feature":      mut(func(s *state) { s.Trip.Feature = strings.Repeat("f", 257) }),
		"empty gate field":       mut(func(s *state) { s.Gates[0].Key.Check = "" }),
		"non-ASCII gate key":     mut(func(s *state) { s.Gates[0].Key.Check = "café" }),
		"long gate key":          mut(func(s *state) { s.Gates[0].Key.Check = strings.Repeat("c", 513) }),
		"unknown reason":         mut(func(s *state) { s.Trip.Reasons = []string{"vibes"} }),
		"no reasons":             mut(func(s *state) { s.Trip.Reasons = nil }),
		"unknown dimension":      mut(func(s *state) { s.Trip.Over = []string{"mana"} }),
		"bad trip head":          mut(func(s *state) { s.Trip.Head = "zz" }),
	}
	if _, err := decode(base); err != nil {
		t.Fatalf("the good state does not decode: %v", err)
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := decode(raw); !errors.Is(err, ErrCorrupt) {
				t.Errorf("decode err = %v, want ErrCorrupt", err)
			}
		})
	}
}

func TestEncode_RefusesWhatDecodeRefuses(t *testing.T) { // COST-7
	t.Parallel()
	s := sampleState()
	s.Trip.PlanRevision = strings.Repeat("p", 600)
	if raw, err := encode(&s); !errors.Is(err, ErrCorrupt) || raw != nil {
		t.Errorf("encode = %q, %v, want nothing and ErrCorrupt: an unreadable row must not be written", raw, err)
	}
	flags := sampleState()
	flags.Trip = nil
	if _, err := encode(&flags); !errors.Is(err, ErrCorrupt) {
		t.Errorf("encode of flags without a trip = %v, want ErrCorrupt", err)
	}
}

// worstCaseState is a state with every field at its bound, made of characters JSON escapes.
func worstCaseState() state {
	q := func(n int) string { return strings.Repeat(`"`, n) }
	h := strings.Repeat("f", 64)
	s := state{V: stateVersion, Head: h, HeadSeq: math.MaxUint64, HeadProgress: true, HeadSettled: true, HeadGreen: true, HeadCounted: true, Iterations: maxCount, NoProgress: maxCount, Stopped: true, Escalated: true}
	for i := range maxGates {
		g := gateState{
			Key:    gateID{Producer: q(maxKeyField), Workflow: q(maxKeyField), Check: q(maxKeyField-12) + fmt.Sprintf("%012d", i)},
			Passed: true, Flakes: maxCount, PassSeq: math.MaxUint64, FailSeq: math.MaxUint64, FlakeSeq: math.MaxUint64, LastPassAt: math.MaxInt64, LastPassKey: dg(i),
		}
		s.Gates = append(s.Gates, g)
	}
	for i := range maxTotalFails {
		g := &s.Gates[i%maxGates]
		g.Fails = append(g.Fails, failState{Key: dg(i + 1), At: math.MaxInt64, Undated: true})
	}
	gk := s.Gates[0].Key
	s.Trip = &tripState{
		Reasons: []string{"same-gate-failures", "no-progress", "state-capacity", "spend-over-estimate"}, At: epoch, Head: h,
		Feature: q(maxNodeBytes), Number: math.MaxInt32, Node: q(maxNodeBytes), Gate: &gk, Count: maxCount, Limit: maxCount,
		Over: []string{"tokens", "gpu_seconds", "ci_minutes"}, PlanRevision: q(maxKeyField), Factor: maxCount,
	}
	return s
}

func TestState_MaximalStateFitsThePayload(t *testing.T) { // COST-4
	t.Parallel()
	s := worstCaseState()
	raw, err := encode(&s)
	if err != nil {
		t.Fatalf("a maximal state does not encode: %v", err)
	}
	if len(raw) >= store.MaxPayloadBytes {
		t.Errorf("a maximal state is %d bytes, the bound is %d", len(raw), store.MaxPayloadBytes)
	}
	t.Logf("maximal state: %d of %d bytes", len(raw), store.MaxPayloadBytes)
	if _, err := decode(raw); err != nil {
		t.Errorf("a maximal state does not decode: %v", err)
	}
}

func TestRowID_Golden(t *testing.T) { // COST-4
	t.Parallel()
	cases := []struct{ repo, node string }{
		{"repo-1", "PR_node1"},
		{"repo-1", "PR_node2"},
		{"repo-2", "PR_node1"},
		{"repo-", "1PR_node1"}, // the same bytes joined differently
		{"repo-1PR", "_node1"},
	}
	var b strings.Builder
	seen := map[string]bool{}
	for _, c := range cases {
		id := rowID(forgeRepo(c.repo), c.node)
		if len(id) != 64 || seen[id] {
			t.Errorf("rowID(%q, %q) = %q: wrong shape or a collision", c.repo, c.node, id)
		}
		seen[id] = true
		fmt.Fprintf(&b, "%s %s %s\n", c.repo, c.node, id)
	}
	const path = "testdata/row_ids.golden"
	if *update {
		if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(string(want), b.String()); diff != "" {
		t.Errorf("row IDs changed (-want +got); stored rows would be orphaned:\n%s", diff)
	}
}

// putState writes st as the change's row, replacing what is there.
func (r *rig) putState(st state) {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, version, err := load(ctx, tx, r.change, true)
		if err != nil {
			return err
		}
		return r.b.put(ctx, tx, r.change, &st, version)
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

func TestSettle_KeysArePerTrip(t *testing.T) { // COST-4
	t.Parallel()
	r := newRig(t, testTimers)
	tripAt := func(at time.Time) state {
		return state{V: stateVersion, Trip: &tripState{
			Reasons: []string{"same-gate-failures"}, At: at, Feature: testFeature, Number: testNumber, Node: testNode,
		}}
	}
	r.stopper.failN, r.pager.failN = 1, 1
	r.putState(tripAt(epoch))
	if err := r.b.Settle(t.Context(), r.change); err == nil {
		t.Fatal("Settle hid the failed stop and page")
	}
	if err := r.b.Settle(t.Context(), r.change); err != nil {
		t.Fatalf("retry: %v", err)
	}
	stops, _ := r.stopper.snapshot()
	pages, _ := r.pager.snapshot()
	if len(stops) != 2 || stops[0].Key != stops[1].Key || len(pages) != 2 || pages[0].Key != pages[1].Key {
		t.Fatalf("stops = %v pages = %v, want one key per trip across retries", stops, pages)
	}
	// The same change trips again, later: another stop and another page.
	r.putState(tripAt(epoch.Add(time.Second)))
	if err := r.b.Settle(t.Context(), r.change); err != nil {
		t.Fatal(err)
	}
	stops2, _ := r.stopper.snapshot()
	pages2, _ := r.pager.snapshot()
	if len(stops2) != 3 || stops2[2].Key == stops[0].Key || len(pages2) != 3 || pages2[2].Key == pages[0].Key {
		t.Errorf("stops = %v pages = %v, want new keys for the second trip", stops2, pages2)
	}
	for _, k := range []string{stops2[2].Key, pages2[2].Key} {
		if !strings.Contains(k, rowID(testRepo, testNode)) || !strings.HasSuffix(k, ":"+strconv.FormatInt(epoch.Add(time.Second).UnixMicro(), 10)) {
			t.Errorf("key %q does not name the change and the trip", k)
		}
	}
}
