// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/store"
)

func wantQueued(t *testing.T, err error, position int) {
	t.Helper()
	_ = queuedOf(t, err, position)
}

func queuedOf(t *testing.T, err error, position int) *QueuedError {
	t.Helper()
	var qe *QueuedError
	if !errors.Is(err, ErrQueued) || !errors.As(err, &qe) {
		t.Fatalf("err = %v, want a QueuedError", err)
	}
	if qe.Position != position {
		t.Fatalf("queue position = %d, want %d", qe.Position, position)
	}
	return qe
}

func TestChargeFor_ListedRepoPaysTheTeam(t *testing.T) { // COST-2
	t.Parallel()
	q := loadInstall(t, 5, 6, 2).Quotas()
	got := ChargeFor(q, "112")
	if got.Team != teamA || got.Limit != (install.TeamLimit{AgentSessions: 5, CIRuns: 6}) {
		t.Fatalf("ChargeFor(112) = %+v", got)
	}
}

func TestChargeFor_UnlistedRepoIsItsOwnTeam(t *testing.T) { // COST-2
	t.Parallel()
	q := loadInstall(t, 1, 1, 2).Quotas()
	a, b := ChargeFor(q, "900"), ChargeFor(q, "901")
	if a.Team == b.Team || a != ChargeFor(q, "900") {
		t.Fatalf("repo teams %q, %q", a.Team, b.Team)
	}
	if !repoTeamPattern.MatchString(string(a.Team)) {
		t.Errorf("team %q is not a repo team", a.Team)
	}
	if a.Limit != q.DefaultTeam {
		t.Errorf("limit = %+v, want the default team's", a.Limit)
	}
	if teamIDPattern.MatchString(string(a.Team)) {
		t.Error("a repo team looks like a configured teamId")
	}
}

func TestCIRowID_FieldsCannotShift(t *testing.T) { // COST-3
	t.Parallel()
	a := ciRowID(CIRun{Repo: "ab", Change: "c"})
	b := ciRowID(CIRun{Repo: "a", Change: "bc"})
	if a == b {
		t.Fatal("(ab, c) and (a, bc) share a row")
	}
	if !strings.HasPrefix(a, "ci:") || !ciKeyPattern.MatchString(a[3:]) {
		t.Errorf("row id %q", a)
	}
}

func TestNew_ConfigBounds(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	deps := Deps{Store: r.st, Install: r.src, Now: r.clk.Now, Sleep: func(context.Context, time.Duration) error { return nil }, Jitter: func() float64 { return 0 }, Logger: r.q.d.Logger}
	for name, cfg := range map[string]Config{
		"negative lease":    {SessionLease: -time.Second},
		"negative waiters":  {MaxWaiters: -1},
		"too many waiters":  {MaxWaiters: DefaultMaxWaiters + 1},
		"short ttl":         {QueueTTL: 20 * time.Second, PollInterval: 10 * time.Second},
		"short lease":       {SessionLease: 2 * time.Second},
		"negative retries":  {MaxConflictRetries: -1},
		"negative ci lease": {CIRunLease: -1},
	} {
		if _, err := New(deps, cfg); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
	if _, err := New(deps, Config{MaxWaiters: DefaultMaxWaiters}); err != nil {
		t.Errorf("the maximum of %d waiters was refused: %v", DefaultMaxWaiters, err)
	}
	d := deps
	d.Jitter = nil
	if _, err := New(d, Config{}); err == nil {
		t.Error("New without a jitter succeeded")
	}
}

func TestQuota_InvalidInputNeverTouchesStore(t *testing.T) { // COST-2, COST-3
	t.Parallel()
	r := newRig(t, memStore, Config{})
	cs := &countingStore{Store: r.st}
	q := quotaOver(t, cs, r.clk, r.src, &sleepLog{}, Config{})
	ctx := t.Context()
	long := strings.Repeat("x", 257)
	g := Grant{Team: teamA, Resource: ResourceSession, Key: "req-1", Gen: 1}
	checks := map[string]func() error{
		"empty repo":      func() error { _, err := q.AcquireSession(ctx, "", "req-1"); return err },
		"space in repo":   func() error { _, err := q.AcquireSession(ctx, "a b", "req-1"); return err },
		"long repo":       func() error { _, err := q.AcquireSession(ctx, forge.RepoID(long), "req-1"); return err },
		"bad request id":  func() error { _, err := q.AcquireSession(ctx, "111", "req 1"); return err },
		"withdraw bad id": func() error { return q.WithdrawSession(ctx, "111", "") },
		"empty change":    func() error { _, err := q.ChargeCIRun(ctx, CIRun{Repo: "111"}); return err },
		"long change": func() error {
			_, err := q.ChargeCIRun(ctx, CIRun{Repo: "111", Change: strings.Repeat("c", 101)})
			return err
		},
		"withdraw ci": func() error { return q.WithdrawCIRun(ctx, CIRun{Repo: "", Change: "c"}) },
		"renew no gen": func() error {
			_, err := q.Renew(ctx, Grant{Team: teamA, Resource: ResourceSession, Key: "k"})
			return err
		},
		"renew wrong kind": func() error { g := g; g.Resource = ResourceCIRun; _, err := q.Renew(ctx, g); return err },
		"release bad team": func() error { g := g; g.Team = "nope"; return q.Release(ctx, g) },
		"refund bad key": func() error {
			return q.RefundCIRun(ctx, Grant{Team: teamA, Resource: ResourceCIRun, Key: "zz", Gen: 1, TriggerID: 1})
		},
		"refund no trigger": func() error {
			return q.RefundCIRun(ctx, Grant{Team: teamA, Resource: ResourceCIRun, Key: strings.Repeat("a", 64), Gen: 1})
		},
	}
	for name, f := range checks {
		if err := f(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if n := cs.txs.Load(); n != 0 {
		t.Errorf("%d transactions ran for invalid input", n)
	}
	if n := r.src.count(); n != 0 {
		t.Errorf("the install source was read %d times for invalid input", n)
	}
}

func TestQuota_SessionQueueIsFIFO(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	g1, err := r.q.AcquireSession(ctx, "111", "req-1")
	if err != nil || !g1.New || g1.Team != teamA {
		t.Fatalf("first acquire = %+v, %v", g1, err)
	}
	for i, id := range []string{"req-2", "req-3"} {
		qe := queuedOf(t, acquireErr(r.q, "112", id), i+1)
		if qe.Limit != 1 || qe.RetryAfter != DefaultPollInterval || qe.Team != teamA {
			t.Errorf("queued = %+v", qe)
		}
	}
	if err = r.q.Release(ctx, g1); err != nil {
		t.Fatal(err)
	}
	// req-3 asks first, but req-2 is ahead of it.
	wantQueued(t, acquireErr(r.q, "112", "req-3"), 2)
	g2, err := r.q.AcquireSession(ctx, "112", "req-2")
	if err != nil || !g2.New {
		t.Fatalf("req-2 = %+v, %v", g2, err)
	}
	wantQueued(t, acquireErr(r.q, "111", "req-3"), 1)
	if got := r.team(); len(got.Holders) != 1 || len(got.Queue) != 1 {
		t.Errorf("ledger = %+v", got)
	}
}

func acquireErr(q *Quota, repo forge.RepoID, id string) error {
	_, err := q.AcquireSession(context.Background(), repo, id)
	return err
}

func TestQuota_DuplicateAcquireReturnsTheHeldGrant(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	g1, err := r.q.AcquireSession(t.Context(), "111", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	g2, err := r.q.AcquireSession(t.Context(), "111", "req-1")
	if err != nil || g2.New || g2.Gen != g1.Gen || !g2.Expires.Equal(g1.Expires) {
		t.Fatalf("second acquire = %+v, %v (first %+v)", g2, err, g1)
	}
}

func TestQuota_AbandonedWaiterExpires(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	g1, _ := r.q.AcquireSession(ctx, "111", "req-1")
	wantQueued(t, acquireErr(r.q, "111", "req-2"), 1)
	wantQueued(t, acquireErr(r.q, "111", "req-3"), 2)
	if err := r.q.Release(ctx, g1); err != nil {
		t.Fatal(err)
	}
	// req-2 stops asking. After the queue TTL req-3 is the head, and it takes the slot.
	r.clk.Advance(30 * time.Second)
	wantQueued(t, acquireErr(r.q, "111", "req-3"), 2)
	r.clk.Advance(31 * time.Second)
	if g, err := r.q.AcquireSession(ctx, "111", "req-3"); err != nil || !g.New {
		t.Fatalf("req-3 = %+v, %v", g, err)
	}
}

func TestQuota_WithdrawLeavesTheQueue(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	if _, err := r.q.AcquireSession(ctx, "111", "req-1"); err != nil {
		t.Fatal(err)
	}
	wantQueued(t, acquireErr(r.q, "111", "req-2"), 1)
	wantQueued(t, acquireErr(r.q, "111", "req-3"), 2)
	for range 2 {
		if err := r.q.WithdrawSession(ctx, "111", "req-2"); err != nil {
			t.Fatal(err)
		}
	}
	wantQueued(t, acquireErr(r.q, "111", "req-3"), 1)
}

func TestQuota_QueueIsBounded(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{MaxWaiters: 2})
	ctx := t.Context()
	if _, err := r.q.AcquireSession(ctx, "111", "req-1"); err != nil {
		t.Fatal(err)
	}
	wantQueued(t, acquireErr(r.q, "111", "req-2"), 1)
	wantQueued(t, acquireErr(r.q, "111", "req-3"), 2)
	qe := queuedOf(t, acquireErr(r.q, "111", "req-4"), 0)
	if !qe.Full {
		t.Errorf("queued = %+v, want Full", qe)
	}
	if n := len(r.team().Queue); n != 2 {
		t.Errorf("queue holds %d waiters, want 2", n)
	}
	// A waiter that is already queued still keeps its place when the queue is full.
	wantQueued(t, acquireErr(r.q, "111", "req-3"), 2)
	// The CI queue is a separate bound.
	if _, err := r.q.ChargeCIRun(ctx, CIRun{Repo: "111", Change: "c1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.q.ChargeCIRun(ctx, CIRun{Repo: "111", Change: "c2"}); !errors.Is(err, ErrQueued) {
		t.Fatalf("ci charge = %v, want queued", err)
	}
}

func TestQuota_RenewIsFenced(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	g1, _ := r.q.AcquireSession(ctx, "111", "req-1")
	r.clk.Advance(2 * time.Minute)
	g1b, err := r.q.Renew(ctx, g1)
	if err != nil || !g1b.Expires.Equal(r.clk.Now().Add(DefaultSessionLease)) || g1b.Gen != g1.Gen {
		t.Fatalf("Renew = %+v, %v", g1b, err)
	}
	// The lease runs out, and the same request ID takes a new slot with a new generation.
	r.clk.Advance(4 * time.Minute)
	if _, rerr := r.q.Renew(ctx, g1b); !errors.Is(rerr, ErrLeaseLost) {
		t.Fatalf("Renew after expiry = %v, want ErrLeaseLost", rerr)
	}
	g2, err := r.q.AcquireSession(ctx, "111", "req-1")
	if err != nil || !g2.New || g2.Gen <= g1.Gen {
		t.Fatalf("re-acquire = %+v, %v", g2, err)
	}
	if _, err := r.q.Renew(ctx, g1); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew with the old generation = %v, want ErrLeaseLost", err)
	}
	if err := r.q.Release(ctx, g1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.q.Renew(ctx, g2); err != nil {
		t.Fatalf("the old generation's release freed the new holder: %v", err)
	}
	if err := r.q.Release(ctx, g2); err != nil {
		t.Fatal(err)
	}
	if err := r.q.Release(ctx, g2); err != nil {
		t.Fatalf("second Release = %v, want nil", err)
	}
	if _, err := r.q.Renew(ctx, g2); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew after release = %v", err)
	}
}

func TestQuota_LoweredLimitDoesNotEvictAHolder(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	r.src.set(loadInstall(t, 3, 1, 2))
	var grants []Grant
	for i := range 3 {
		g, err := r.q.AcquireSession(ctx, "111", fmt.Sprintf("req-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		grants = append(grants, g)
	}
	r.src.set(loadInstall(t, 1, 1, 2))
	for _, g := range grants {
		if _, err := r.q.Renew(ctx, g); err != nil {
			t.Fatalf("a holder was evicted by a lower limit: %v", err)
		}
	}
	wantQueued(t, acquireErr(r.q, "111", "req-9"), 1)
	// Two holders leave, and the third still blocks the head: 3 holders, limit 1.
	for _, g := range grants[:2] {
		if err := r.q.Release(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	wantQueued(t, acquireErr(r.q, "111", "req-9"), 1)
	if err := r.q.Release(ctx, grants[2]); err != nil {
		t.Fatal(err)
	}
	if g, err := r.q.AcquireSession(ctx, "111", "req-9"); err != nil || !g.New {
		t.Fatalf("req-9 = %+v, %v", g, err)
	}
}

func TestQuota_UnlistedReposAreSeparateTeams(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	// The default team allows 3 sessions, per repo.
	for i := range 3 {
		if _, err := r.q.AcquireSession(ctx, "900", fmt.Sprintf("req-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	wantQueued(t, acquireErr(r.q, "900", "req-3"), 1)
	if _, err := r.q.AcquireSession(ctx, "901", "req-3"); err != nil {
		t.Fatalf("another repo shares the first repo's quota: %v", err)
	}
}

func TestQuota_CorruptRowIsIsolated(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	err := r.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, store.Row{Kind: store.KindQuota, ID: string(teamA), Repo: string(teamA), SchemaVersion: 1, Payload: []byte(`{"seq":1,"holders":[],"queue":[],"extra":1}`)}, 0, "")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.q.AcquireSession(ctx, "111", "req-1"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("acquire on a corrupt row = %v, want ErrCorrupt", err)
	}
	if _, err := r.q.AcquireSession(ctx, "900", "req-1"); err != nil {
		t.Fatalf("another team is affected by the corrupt row: %v", err)
	}
}

func TestDecode_CorruptRows(t *testing.T) { // COST-2, COST-3
	t.Parallel()
	const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	ts := `"2026-11-25T12:00:00Z"`
	hold := func(r, k string, g int) string {
		return fmt.Sprintf(`{"r":%q,"k":%q,"g":%d,"since":%s,"exp":%s}`, r, k, g, ts, ts)
	}
	wait := func(r, k string) string { return fmt.Sprintf(`{"r":%q,"k":%q,"enq":%s,"seen":%s}`, r, k, ts, ts) }
	team := func(seq int, holders, queue string) string {
		return fmt.Sprintf(`{"seq":%d,"holders":[%s],"queue":[%s]}`, seq, holders, queue)
	}
	tests := map[string]struct {
		version int
		payload string
		key     Team
	}{
		"version":         {2, team(1, hold("agent-session", "a", 1), ""), teamA},
		"bad resource":    {1, team(1, hold("gpu", "a", 1), ""), teamA},
		"session key":     {1, team(1, hold("agent-session", "a b", 1), ""), teamA},
		"ci key":          {1, team(1, hold("ci-run", "abc", 1), ""), teamA},
		"dup holder":      {1, team(2, hold("agent-session", "a", 1)+","+hold("agent-session", "a", 2), ""), teamA},
		"dup waiter":      {1, team(0, "", wait("agent-session", "a")+","+wait("agent-session", "a")), teamA},
		"both":            {1, team(1, hold("agent-session", "a", 1), wait("agent-session", "a")), teamA},
		"g over seq":      {1, team(1, hold("agent-session", "a", 2), ""), teamA},
		"g zero":          {1, team(1, hold("agent-session", "a", 0), ""), teamA},
		"unknown field":   {1, `{"seq":0,"holders":[],"queue":[],"x":1}`, teamA},
		"trailing":        {1, team(0, "", "") + " {}", teamA},
		"bad team key":    {1, team(0, "", ""), "_repo:xyz"},
		"missing times":   {1, `{"seq":1,"holders":[{"r":"agent-session","k":"a","g":1}],"queue":[]}`, teamA},
		"not an object":   {1, `[]`, teamA},
		"null holders ok": {1, `{"seq":0,"holders":null,"queue":null}`, teamA},
	}
	for name, tc := range tests {
		t.Run("team "+name, func(t *testing.T) {
			t.Parallel()
			_, err := decodeTeam(tc.key, store.Row{SchemaVersion: tc.version, Payload: []byte(tc.payload)})
			if name == "null holders ok" {
				if err != nil {
					t.Fatalf("decode = %v", err)
				}
				return
			}
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("decode = %v, want ErrCorrupt", err)
			}
		})
	}
	ci := map[string]struct {
		version int
		payload string
	}{
		"version":         {2, `{"seq":0,"triggers":[],"team":"","g":0,"live":0}`},
		"trigger over":    {1, `{"seq":1,"triggers":[{"id":2,"at":` + ts + `}],"team":"","g":0,"live":0}`},
		"duplicate id":    {1, `{"seq":2,"triggers":[{"id":1,"at":` + ts + `},{"id":1,"at":` + ts + `}],"team":"","g":0,"live":0}`},
		"bad team":        {1, `{"seq":0,"triggers":[],"team":"x y","g":1,"live":1}`},
		"slot no team":    {1, `{"seq":0,"triggers":[],"team":"","g":1,"live":0}`},
		"team g zero":     {1, `{"seq":0,"triggers":[],"team":"github:team:42","g":0,"live":1}`},
		"team live zero":  {1, `{"seq":0,"triggers":[],"team":"github:team:42","g":1,"live":0}`},
		"negative live":   {1, `{"seq":0,"triggers":[],"team":"github:team:42","g":1,"live":-1}`},
		"unknown field":   {1, `{"seq":0,"triggers":[],"team":"","g":0,"live":0,"z":1}`},
		"repo team value": {1, `{"seq":0,"triggers":[],"team":"_repo:` + hex64[:63] + `","g":1,"live":1}`},
	}
	for name, tc := range ci {
		t.Run("ci "+name, func(t *testing.T) {
			t.Parallel()
			if _, err := decodeCI("ci:"+hex64, store.Row{SchemaVersion: tc.version, Payload: []byte(tc.payload)}); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("decode = %v, want ErrCorrupt", err)
			}
		})
	}
	if _, err := decodeCI("ci:"+hex64, store.Row{SchemaVersion: 1, Payload: []byte(`{"seq":3,"triggers":[{"id":3,"at":` + ts + `}],"team":"_repo:` + hex64 + `","g":9,"live":1}`)}); err != nil {
		t.Errorf("a valid ci row: %v", err)
	}
}

func TestLedger_PruneAndFutureTriggers(t *testing.T) { // COST-2, COST-3
	t.Parallel()
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	p := policy{lease: time.Minute, queueTTL: time.Minute, poll: time.Second, maxWaiters: 10}
	l := &teamLedger{
		Seq:     3,
		Holders: []holder{{R: ResourceSession, K: "a", G: 1, Since: now, Exp: now}, {R: ResourceSession, K: "b", G: 2, Since: now, Exp: now.Add(time.Nanosecond)}},
		Queue:   []waiter{{R: ResourceSession, K: "c", Enq: now, Seen: now.Add(-time.Minute)}, {R: ResourceSession, K: "d", Enq: now, Seen: now.Add(-time.Minute + 1)}},
	}
	l.prune(now, p)
	if len(l.Holders) != 1 || l.Holders[0].K != "b" || len(l.Queue) != 1 || l.Queue[0].K != "d" {
		t.Fatalf("pruned ledger = %+v", l)
	}
	c := &ciLedger{Seq: 3, Triggers: []trigger{{1, now.Add(-time.Hour)}, {2, now.Add(-time.Hour + 1)}, {3, now.Add(time.Hour)}}}
	c.prune(now)
	if diff := cmp.Diff([]uint64{2, 3}, []uint64{c.Triggers[0].ID, c.Triggers[1].ID}); diff != "" || len(c.Triggers) != 2 {
		t.Fatalf("pruned triggers = %+v", c.Triggers)
	}
}

func TestQuota_ConflictRetriesBackOffAndGiveUp(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{MaxConflictRetries: 8})
	cs := &countingStore{Store: r.st, err: store.ErrConflict}
	q := quotaOver(t, cs, r.clk, r.src, r.sleeps, Config{MaxConflictRetries: 8})
	_, err := q.AcquireSession(t.Context(), "111", "req-1")
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want the last conflict", err)
	}
	if n := cs.txs.Load(); n != 9 {
		t.Errorf("transactions = %d, want 9", n)
	}
	want := []time.Duration{
		7500 * time.Microsecond, 15 * time.Millisecond, 30 * time.Millisecond, 60 * time.Millisecond,
		120 * time.Millisecond, 240 * time.Millisecond, 375 * time.Millisecond, 375 * time.Millisecond,
	}
	if diff := cmp.Diff(want, r.sleeps.all()); diff != "" {
		t.Errorf("sleeps (-want +got):\n%s", diff)
	}
	cs.err = store.ErrRetry
	if _, err := q.AcquireSession(t.Context(), "111", "req-1"); !errors.Is(err, store.ErrRetry) {
		t.Errorf("err = %v, want ErrRetry", err)
	}
	cs.err = errors.New("disk on fire")
	before := len(r.sleeps.all())
	if _, err := q.AcquireSession(t.Context(), "111", "req-1"); err == nil || len(r.sleeps.all()) != before {
		t.Errorf("a non-conflict error was retried: %v", err)
	}
}

func TestQuota_StripeCollisionDoesNotDeadlock(t *testing.T) { // COST-2, COST-3
	t.Parallel()
	team := string(teamA)
	var ci string
	for i := 0; ; i++ {
		ci = ciRowID(CIRun{Repo: "111", Change: fmt.Sprintf("c%d", i)})
		if stripeOf(ci) == stripeOf(team) {
			break
		}
	}
	r := newRig(t, memStore, Config{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	// Both rows are on one stripe, so the lock must take it once. The other goroutines take the same pair.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			_, err := r.q.AcquireSession(ctx, "111", fmt.Sprintf("req-%d", i))
			if err != nil && !errors.Is(err, ErrQueued) {
				errs <- err
			}
			unlock, lerr := r.q.lock(ctx, ci, team, team, ci)
			if lerr != nil {
				errs <- lerr
				return
			}
			unlock()
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestQuota_LockWaitHonorsCancel(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	unlock, err := r.q.lock(t.Context(), string(teamA))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.q.AcquireSession(ctx, "111", "req-1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	unlock()
	if _, err := r.q.AcquireSession(t.Context(), "111", "req-1"); err != nil {
		t.Fatalf("the stripe stayed locked: %v", err)
	}
}

func TestQuota_LockCancelReleasesWhatItTook(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	// Find two IDs on different stripes, and hold the higher stripe, so a lock of both takes the lower and blocks.
	a, b := "row-a", "row-b"
	for i := 0; stripeOf(a) == stripeOf(b); i++ {
		b = fmt.Sprintf("row-%d", i)
	}
	lo, hi := a, b
	if stripeOf(lo) > stripeOf(hi) {
		lo, hi = hi, lo
	}
	unlock, _ := r.q.lock(t.Context(), hi)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := r.q.lock(ctx, lo, hi); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	unlock()
	ctx2, cancel2 := context.WithTimeout(t.Context(), time.Second)
	defer cancel2()
	u, err := r.q.lock(ctx2, lo)
	if err != nil {
		t.Fatalf("the cancelled lock kept the lower stripe: %v", err)
	}
	u()
}

func TestQuota_FullRowFitsPayloadCap(t *testing.T) { // COST-2
	t.Parallel()
	testFullRow(t, memStore)
}

func TestQuota_FullRowFitsPayloadCap_PG(t *testing.T) { // COST-2
	t.Parallel()
	base := needPG(t)
	testFullRow(t, pgMaker(base))
}

func testFullRow(t *testing.T, mk storeMaker) {
	t.Helper()
	now := time.Date(2026, 11, 25, 12, 0, 0, 123456789, time.UTC)
	exp := now.Add(6 * time.Hour)
	const g = uint64(18446744073709551615 / 10) // 20 digits
	led := &teamLedger{Seq: g}
	for i := range 1000 {
		led.Holders = append(led.Holders,
			holder{R: ResourceSession, K: fmt.Sprintf("%0128d", i), G: g - uint64(i), Since: now, Exp: exp},
			holder{R: ResourceCIRun, K: fmt.Sprintf("%064x", i), G: g - uint64(i) - 1000, Since: now, Exp: exp})
	}
	for i := range 512 {
		led.Queue = append(led.Queue,
			waiter{R: ResourceSession, K: fmt.Sprintf("w%0127d", i), Enq: now, Seen: now},
			waiter{R: ResourceCIRun, K: fmt.Sprintf("%064x", i+5000), Enq: now, Seen: now})
	}
	team := Team("abcdefghijklmnopqrstuvwxyzabcdef:" + strings.Repeat("T", 160))
	if !validTeam(string(team)) {
		t.Fatal("the maximum team key is not a valid team")
	}
	payload, err := led.encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) > store.MaxPayloadBytes {
		t.Fatalf("full row is %d bytes, over the cap %d", len(payload), store.MaxPayloadBytes)
	}
	t.Logf("full team row: %d of %d bytes", len(payload), store.MaxPayloadBytes)
	st := mk(t, func() time.Time { return now })
	ctx := t.Context()
	row := store.Row{Kind: store.KindQuota, ID: string(team), Repo: string(team), SchemaVersion: SchemaVersion, Payload: payload}
	if err := st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, row, 0, "")
		return err
	}); err != nil {
		t.Fatalf("put of a full row: %v", err)
	}
	if err := st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		got, err := tx.Get(ctx, store.KindQuota, string(team))
		if err != nil {
			return err
		}
		back, err := decodeTeam(team, got)
		if err != nil {
			return err
		}
		again, err := back.encode()
		if err != nil {
			return err
		}
		got.Payload = again
		_, err = tx.Put(ctx, got, got.Version, "")
		return err
	}); err != nil {
		t.Fatalf("re-read and re-put of a full row: %v", err)
	}
}

func TestQuota_CrossInstanceContention_PG(t *testing.T) { // COST-2
	t.Parallel()
	base := needPG(t)
	const instances, workers = 4, 16
	clk := newClock()
	st := openPG(t, base, clk.Now)
	src := &source{cfg: loadInstall(t, 5, 1, 2)}
	realSleep := func(ctx context.Context, d time.Duration) error {
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var qs []*Quota
	for range instances {
		q, err := New(Deps{Store: st, Install: src, Now: clk.Now, Sleep: realSleep, Jitter: func() float64 { return 0.5 }, Logger: nopLogger()}, Config{MaxConflictRetries: 200})
		if err != nil {
			t.Fatal(err)
		}
		qs = append(qs, q)
	}
	var granted atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Go(func() {
			<-start
			_, err := qs[i%instances].AcquireSession(t.Context(), "111", fmt.Sprintf("req-%d", i))
			switch {
			case err == nil:
				granted.Add(1)
			case !errors.Is(err, ErrQueued):
				errs <- err
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := granted.Load(); n != 5 {
		t.Errorf("granted %d sessions across instances, want exactly the limit 5", n)
	}
	var led *teamLedger
	if err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindQuota, string(teamA))
		if err != nil {
			return err
		}
		led, err = decodeTeam(teamA, row)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(led.Holders) != 5 || len(led.Queue) != workers-5 {
		t.Errorf("ledger has %d holders and %d waiters", len(led.Holders), len(led.Queue))
	}
}

func TestQuota_FullQueueStillGrantsFreeSlots(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{MaxWaiters: 2})
	r.src.set(loadInstall(t, 3, 1, 2))
	ctx := t.Context()
	var held []Grant
	for _, id := range []string{"req-1", "req-2", "req-3"} {
		g, err := r.q.AcquireSession(ctx, "111", id)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, g)
	}
	wantQueued(t, acquireErr(r.q, "111", "req-4"), 1)
	wantQueued(t, acquireErr(r.q, "111", "req-5"), 2)
	if qe := queuedOf(t, acquireErr(r.q, "111", "req-6"), 0); !qe.Full {
		t.Fatalf("queued = %+v, want Full while every slot is held", qe)
	}
	for _, g := range held {
		if err := r.q.Release(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	g, err := r.q.AcquireSession(ctx, "111", "req-6")
	if err != nil || !g.New {
		t.Fatalf("a request that fits a free slot was refused: %+v, %v", g, err)
	}
}

func TestQuota_RequestIDMovedRepoIsInUse(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	g1, err := r.q.AcquireSession(ctx, "111", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	// The install file moves repo 111 out of team 42: it is now its own team.
	r.src.set(loadInstallWithout(t))
	if _, err = r.q.AcquireSession(ctx, "111", "req-1"); !errors.Is(err, ErrInUse) || !errors.Is(err, ErrHeldElsewhere) {
		t.Fatalf("second acquire = %v, want ErrHeldElsewhere", err)
	}
	if led := r.team(); len(led.Holders) != 1 || led.Holders[0].G != g1.Gen {
		t.Errorf("the refused acquire disturbed the holder: %+v", led.Holders)
	}
	if err = r.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		_, gerr := tx.Get(ctx, store.KindQuota, string(ChargeFor(r.src.cfg.Quotas(), "111").Team))
		if !errors.Is(gerr, store.ErrNotFound) {
			t.Errorf("the refused acquire wrote the new team's row: %v", gerr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = r.q.Release(ctx, g1); err != nil {
		t.Fatal(err)
	}
	g2, err := r.q.AcquireSession(ctx, "111", "req-1")
	if err != nil || g2.Team == teamA || !g2.New {
		t.Fatalf("acquire after the release = %+v, %v", g2, err)
	}
}

func TestQuota_RenewRefusedWhenRequestMovedTeams(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	g1, err := r.q.AcquireSession(ctx, "111", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	// Another factory, a lease and a second ahead, sees the install with repo 111 as its own team and the old
	// lease as lapsed, so it grants req-1 on the other team.
	clkB := newClock()
	clkB.Advance(DefaultSessionLease + time.Second)
	srcB := &source{cfg: loadInstallWithout(t)}
	qb := quotaOver(t, r.st, clkB, srcB, &sleepLog{}, Config{})
	g2, err := qb.AcquireSession(ctx, "111", "req-1")
	if err != nil || !g2.New || g2.Team == g1.Team {
		t.Fatalf("B acquire = %+v, %v, want a new grant on another team", g2, err)
	}
	r.clk.Advance(DefaultSessionLease - time.Second)
	before := r.team()
	if _, err = r.q.Renew(ctx, g1); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew on the old team = %v, want ErrLeaseLost", err)
	}
	if diff := cmp.Diff(before, r.team()); diff != "" {
		t.Errorf("the refused renew changed the team row (-before +after):\n%s", diff)
	}
}

func TestQuota_RenewRefusedWhenRequestIndexCleared(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	g1, err := r.q.AcquireSession(ctx, "111", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		ri, lerr := loadReq(ctx, tx, reqRowID("req-1"))
		if lerr != nil {
			return lerr
		}
		ri.idx = &reqIndex{}
		return ri.save(ctx, tx)
	}); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Second)
	before := r.team()
	if _, err = r.q.Renew(ctx, g1); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew with a cleared index = %v, want ErrLeaseLost", err)
	}
	if diff := cmp.Diff(before, r.team()); diff != "" {
		t.Errorf("the refused renew changed the team row (-before +after):\n%s", diff)
	}
}

// reqIndexOf reads the request index row of a request ID.
func reqIndexOf(t *testing.T, r *rig, requestID string) reqIndex {
	t.Helper()
	var out reqIndex
	if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		ri, err := loadReq(ctx, tx, reqRowID(requestID))
		if err != nil {
			return err
		}
		out = *ri.idx
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func setReqIndex(t *testing.T, r *rig, requestID string, idx reqIndex) {
	t.Helper()
	if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		ri, err := loadReq(ctx, tx, reqRowID(requestID))
		if err != nil {
			return err
		}
		ri.idx = &idx
		return ri.save(ctx, tx)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestQuota_AcquireDoesNotRestoreClearedIndex(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	g1, err := r.q.AcquireSession(ctx, "111", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	setReqIndex(t, r, "req-1", reqIndex{})
	r.clk.Advance(time.Second)
	before := r.team()
	if _, err = r.q.AcquireSession(ctx, "111", "req-1"); !errors.Is(err, ErrHeldElsewhere) {
		t.Fatalf("AcquireSession with a cleared index = %v, want ErrHeldElsewhere", err)
	}
	if diff := cmp.Diff(reqIndex{}, reqIndexOf(t, r, "req-1")); diff != "" {
		t.Errorf("the refused acquire rewrote the index (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(before, r.team()); diff != "" {
		t.Errorf("the refused acquire changed the team row (-before +after):\n%s", diff)
	}
	if _, err = r.q.Renew(ctx, g1); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew(g1) = %v, want ErrLeaseLost", err)
	}
	r.clk.Advance(g1.Expires.Sub(r.clk.Now()) + time.Second)
	g2, err := r.q.AcquireSession(ctx, "111", "req-1")
	if err != nil || !g2.New || g2.Gen <= g1.Gen {
		t.Fatalf("acquire after the stale holder lapsed = %+v, %v, want a new generation above %d", g2, err, g1.Gen)
	}
}

func TestQuota_AcquireDoesNotRestoreIndexOfExpiredOtherTeam(t *testing.T) { // COST-2
	t.Parallel()
	r := newRig(t, memStore, Config{})
	ctx := t.Context()
	g1, err := r.q.AcquireSession(ctx, "111", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	// Another factory moved the request to another team, and this clock already reads that entry as expired while
	// g1's row entry is still live (skew). Another factory's grant always outlives g1 on a consistent clock, so the
	// entry is written directly.
	r.clk.Advance(time.Second)
	moved := reqIndex{Team: "github:team:42", G: 9, Exp: r.clk.Now().Add(-time.Second)}
	setReqIndex(t, r, "req-1", moved)
	before := r.team()
	if _, err = r.q.AcquireSession(ctx, "111", "req-1"); !errors.Is(err, ErrHeldElsewhere) {
		t.Fatalf("AcquireSession on the old team = %v, want ErrHeldElsewhere", err)
	}
	if diff := cmp.Diff(moved, reqIndexOf(t, r, "req-1")); diff != "" {
		t.Errorf("the refused acquire rewrote the index (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(before, r.team()); diff != "" {
		t.Errorf("the refused acquire changed the team row (-before +after):\n%s", diff)
	}
	if _, err = r.q.Renew(ctx, g1); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew(g1) = %v, want ErrLeaseLost", err)
	}
}
