// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"reflect"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

// Bounds of the state. decode enforces the same ones.
const (
	stateVersion = 1
	maxGates     = 256
	maxCount     = 1_000_000
	maxKeyField  = 512
	maxExecPart  = 128
	// maxTotalFails bounds the failure keys stored across all gates. It is chosen so that a maximal state (every gate
	// key field at its bound and made of characters JSON escapes, the longest trip) encodes under
	// store.MaxPayloadBytes; TestState_MaximalStateFitsThePayload proves it.
	maxTotalFails = 1024
)

// state is the payload of a breaker row.
type state struct {
	V    int    `json:"v"`
	Head string `json:"head,omitempty"`
	// HeadSeq is the caller's generation of Head (Observation.HeadSeq).
	HeadSeq uint64 `json:"head_seq,omitempty"`
	// HeadProgress says a gate passed for the first time while Head was current.
	// HeadSettled says a current decision settled the head, HeadGreen that the latest such decision had every mandatory
	// gate passing, and HeadCounted that the head was counted as an iteration of the no-progress rule (at most once).
	HeadProgress bool        `json:"head_progress,omitempty"`
	HeadSettled  bool        `json:"head_settled,omitempty"`
	HeadGreen    bool        `json:"head_green,omitempty"`
	HeadCounted  bool        `json:"head_counted,omitempty"`
	Iterations   int         `json:"iterations,omitempty"`
	NoProgress   int         `json:"no_progress,omitempty"`
	Gates        []gateState `json:"gates,omitempty"`
	Trip         *tripState  `json:"trip,omitempty"`
	Stopped      bool        `json:"stopped,omitempty"`
	Escalated    bool        `json:"escalated,omitempty"`

	// tripNew says Trip was set by the current call, so a spend trip of the same call merges into it. overCap says a
	// failure did not fit in the state. Neither is ever stored.
	tripNew, overCap bool
}

// gateState is the breaker's memory of one mandatory gate, keyed without its revision.
type gateState struct {
	Key    gateID `json:"key"`
	Passed bool   `json:"passed,omitempty"`
	Flakes int    `json:"flakes,omitempty"`
	// PassSeq, FailSeq and FlakeSeq are the last head generations the gate passed on, failed on and was counted as a
	// flake on. Only decisions of the current head set them.
	PassSeq  uint64 `json:"pass_seq,omitempty"`
	FailSeq  uint64 `json:"fail_seq,omitempty"`
	FlakeSeq uint64 `json:"flake_seq,omitempty"`
	// LastPassAt (microseconds since the epoch, 0 for none) and LastPassKey are the latest effective pass.
	LastPassAt  int64  `json:"last_pass_at,omitempty"`
	LastPassKey string `json:"last_pass_key,omitempty"`
	// Fails are the failed executions counted since the last effective pass. The streak is their number. A pass drops
	// the ones strictly before it, a head change drops none.
	Fails []failState `json:"fails,omitempty"`
	// Cleared are the keys of undated failures that a pass dropped. They stay so that a redelivery of such a failure is
	// still a replay, and they count toward maxTotalFails: nothing is ever evicted.
	Cleared []string `json:"cleared,omitempty"`
}

// failState is one counted failed execution: its key and when it completed (0 when unknown, then the latest time
// the gate knew, and Undated is set).
type failState struct {
	Key     string `json:"key"`
	At      int64  `json:"at,omitempty"`
	Undated bool   `json:"undated,omitempty"`
}

func (g *gateState) streak() int { return len(g.Fails) }

// stamp is t in microseconds since the epoch, or 0 for a zero time or one before the epoch.
func stamp(t time.Time) int64 {
	if t.IsZero() || t.Before(time.Unix(0, 0)) {
		return 0
	}
	return t.UnixMicro()
}

type tripState struct {
	Reasons []string  `json:"reasons"`
	At      time.Time `json:"at"`
	Head    string    `json:"head,omitempty"`
	// Feature, Number and Node are the change as it was when it tripped, so settling pages the same destination
	// whatever the caller passes later.
	Feature      string   `json:"feature"`
	Number       int      `json:"number"`
	Node         string   `json:"node"`
	Gate         *gateID  `json:"gate,omitempty"`
	Count        int      `json:"count,omitempty"`
	Limit        int      `json:"limit,omitempty"`
	Over         []string `json:"over,omitempty"`
	PlanRevision string   `json:"plan_revision,omitempty"`
	Factor       int      `json:"factor,omitempty"`
}

func (s *state) clone() state {
	out := *s
	out.Gates = slices.Clone(s.Gates)
	for i := range out.Gates {
		out.Gates[i].Fails = slices.Clone(out.Gates[i].Fails)
		out.Gates[i].Cleared = slices.Clone(out.Gates[i].Cleared)
	}
	if s.Trip != nil {
		t := *s.Trip
		t.Reasons = slices.Clone(t.Reasons)
		t.Over = slices.Clone(t.Over)
		if t.Gate != nil {
			g := *t.Gate
			t.Gate = &g
		}
		out.Trip = &t
	}
	return out
}

// execKey identifies one execution of a gate job: the run, its attempt and the job. It is a 128-bit digest of the
// three parts, each length-prefixed so no two triples share a key. It reports false when a part is missing, too long or
// not printable ASCII: such a failure cannot be told from a replay, so it is not counted.
func execKey(o gate.ObligationResult) (string, bool) {
	var buf []byte
	for _, p := range [...]string{o.RunID, o.RunAttempt, o.JobID} {
		if p == "" || len(p) > maxExecPart || !printable(p, false) {
			return "", false
		}
		buf = binary.AppendUvarint(buf, uint64(len(p)))
		buf = append(buf, p...)
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:16]), true
}

func validKeyField(s string) bool { return s != "" && len(s) <= maxKeyField && printable(s, true) }

// gateID is [contract.GateKey] with the JSON names the payload uses.
type gateID struct {
	Producer string `json:"producer"`
	Workflow string `json:"workflow"`
	Check    string `json:"check"`
}

func idOf(k contract.GateKey) gateID {
	return gateID{Producer: k.ProducerID, Workflow: string(k.WorkflowID), Check: k.CheckID}
}

func (g gateID) key() contract.GateKey {
	return contract.GateKey{ProducerID: g.Producer, WorkflowID: contract.WorkflowID(g.Workflow), CheckID: g.Check}
}

func validGateKey(k contract.GateKey) bool {
	return validKeyField(k.ProducerID) && validKeyField(string(k.WorkflowID)) && validKeyField(k.CheckID)
}

func inc(n int) int { return min(n+1, maxCount) }

// applyGate folds a gate decision into st. It does nothing once st has tripped, and for a decision whose aggregate is
// not pass, blocked, pending or error. It reports whether st changed and which gates were just counted as flakes. On an
// error st is unchanged.
//
// seq orders the heads (Observation.HeadSeq). A higher one is a new head even when its commit was seen before and even
// when its aggregate is error, the same one is the same head (a different commit under it is [ErrInvalid]), and a lower
// one is stale. A stale decision, and one whose aggregate is error, is not current: it settles nothing and does no flake
// detection (an error decision at a higher seq still moves the head). Its terminal failures still count, because an
// execution is a real gate result whatever order it arrives in (COST-4), but its passes are ignored: a pass of a
// superseded head or of a snapshot that could not be trusted is not progress and does not break a streak.
//
// The no-progress threshold is checked at supersession, before the new decision's obligations are folded, so the new
// head's first passes cannot reset a count the superseded head already completed (COST-7).
func applyGate(st *state, d gate.Decision, seq uint64, lim Limits, now time.Time) (changed bool, flakes []contract.GateKey, err error) {
	if st.Trip != nil || (d.Disposition != gate.Pass && d.Disposition != gate.Blocked && d.Disposition != gate.Pending && d.Disposition != gate.Error) {
		return false, nil, nil
	}
	h := d.HeadSHA
	w := st.clone()
	var current bool
	switch {
	case seq > w.HeadSeq:
		w.newHead(h, seq)
		current = d.Disposition != gate.Error
		if w.NoProgress >= lim.NoProgressIterations {
			w.checkTrip(lim, now)
			changed = !reflect.DeepEqual(w, *st)
			if changed {
				*st = w
			}
			return changed, nil, nil
		}
	case seq == w.HeadSeq && h == w.Head:
		current = d.Disposition != gate.Error
	case seq == w.HeadSeq:
		return false, nil, fmt.Errorf("%w: head sequence %d names two commits", ErrInvalid, seq)
	default:
		current = false
	}
	for i := range d.Obligations {
		o := &d.Obligations[i]
		if !o.Mandatory {
			continue
		}
		flaked, oerr := w.applyObligation(o, current, now)
		if oerr != nil {
			return false, nil, oerr
		}
		if flaked {
			flakes = append(flakes, o.Gate.Key())
		}
	}
	if current && settles(d) {
		w.HeadSettled, w.HeadGreen = true, allPass(d)
		if !w.HeadGreen && !w.HeadProgress && !w.HeadCounted {
			w.HeadCounted = true
			w.NoProgress = inc(w.NoProgress)
		}
	}
	w.checkTrip(lim, now)
	changed = !reflect.DeepEqual(w, *st)
	if changed {
		*st = w
	}
	return changed, flakes, nil
}

// settles reports whether d settles its head: the aggregate is pass or blocked, it has a mandatory gate, every
// mandatory gate has a terminal verdict (pass, failed or not run: a missing, incomplete or ambiguous one may still
// become something else) and no running record is unattributed (which could still turn into a newer verdict).
func settles(d gate.Decision) bool {
	if (d.Disposition != gate.Pass && d.Disposition != gate.Blocked) || slices.Contains(d.Reasons, gate.ReasonUnattributedRun) {
		return false
	}
	mandatory := 0
	for i := range d.Obligations {
		o := &d.Obligations[i]
		if !o.Mandatory {
			continue
		}
		mandatory++
		terminal := o.Disposition == gate.Pass ||
			(o.Disposition == gate.Blocked && (o.Reason == gate.ReasonFailed || o.Reason == gate.ReasonNotRun))
		if !terminal {
			return false
		}
	}
	return mandatory > 0
}

// allPass reports whether every mandatory gate of d passed. A head blocked only by a change-level reason, such as a
// policy conflict, is not a head where the agent failed to make progress.
func allPass(d gate.Decision) bool {
	return !slices.ContainsFunc(d.Obligations, func(o gate.ObligationResult) bool {
		return o.Mandatory && o.Disposition != gate.Pass
	})
}

// newHead moves the state to head h at generation seq. A previous head that made no progress, was not counted yet and
// did not last settle green counts as an iteration of the no-progress rule: otherwise an agent that keeps pushing
// before Verify settles could never trip it. Failures are kept: they are cleared only by a pass.
func (s *state) newHead(h string, seq uint64) {
	if s.Head != "" && !s.HeadProgress && !s.HeadCounted && (!s.HeadSettled || !s.HeadGreen) {
		s.NoProgress = inc(s.NoProgress)
	}
	s.Head, s.HeadSeq, s.HeadProgress, s.HeadSettled, s.HeadGreen, s.HeadCounted = h, seq, false, false, false, false
	s.Iterations = inc(s.Iterations)
}

// totalFails is the number of failure keys stored across all gates, cleared ones included.
func (s *state) totalFails() int {
	n := 0
	for i := range s.Gates {
		n += len(s.Gates[i].Fails) + len(s.Gates[i].Cleared)
	}
	return n
}

// applyObligation folds one mandatory obligation into the gate's memory. Only terminal verdicts count: a pass, and a
// failure. A pass is ignored unless the decision is current. It reports whether the gate was just counted as a flake: it
// passed and failed on the current head, in either order. Execution times are clamped to now, so a pass dated in the
// future cannot hide later failures.
func (s *state) applyObligation(o *gate.ObligationResult, current bool, now time.Time) (flaked bool, err error) {
	at := stamp(o.Completed)
	clamped := false
	if n := stamp(now); at > n {
		at, clamped = n, true
	}
	switch {
	case o.Disposition == gate.Pass && current:
		return s.applyPass(o, at)
	case o.Disposition == gate.Blocked && o.Reason == gate.ReasonFailed:
		if clamped {
			// A failure dated in the future has no trustworthy time: it is undated, so a pass that drops it keeps its
			// key in Cleared and a redelivery stays a replay.
			at = 0
		}
		return s.applyFailure(o, current, at)
	}
	return false, nil
}

func (s *state) applyPass(o *gate.ObligationResult, at int64) (flaked bool, err error) {
	g, ok, err := s.gateFor(o.Gate.Key())
	if err != nil || !ok {
		return false, err
	}
	if !g.Passed {
		g.Passed, s.HeadProgress, s.NoProgress = true, true, 0
	}
	k, _ := execKey(*o) // "" when it has no usable identity
	// A replayed pass, or one older than the effective pass, does not reset the streak.
	replay := k != "" && k == g.LastPassKey
	older := at != 0 && at <= g.LastPassAt
	if !replay && !older {
		g.LastPassKey = k
		if at != 0 {
			g.LastPassAt = at
			g.dropFailsBefore(at)
		}
	}
	g.PassSeq = s.HeadSeq
	return g.PassSeq == g.FailSeq && g.markFlake(s.HeadSeq), nil
}

func (s *state) applyFailure(o *gate.ObligationResult, current bool, at int64) (flaked bool, err error) {
	k, ok := execKey(*o)
	if !ok {
		return false, nil
	}
	g, ok, err := s.gateFor(o.Gate.Key())
	if err != nil || !ok {
		return false, err
	}
	if g.hasFail(k) {
		// A replay is not counted again, but on a current decision it still tells flake detection what the head did.
		if !current {
			return false, nil
		}
		g.FailSeq = s.HeadSeq
		return g.PassSeq == g.FailSeq && g.markFlake(s.HeadSeq), nil
	}
	// The time filter is for streaks only: the failure still tells flake detection what the head did.
	if at == 0 || at >= g.LastPassAt {
		s.addFail(g, k, at)
	}
	if !current {
		return false, nil
	}
	g.FailSeq = s.HeadSeq
	return g.PassSeq == g.FailSeq && g.markFlake(s.HeadSeq), nil
}

// hasFail reports whether the execution k was already counted, or was counted and then cleared undated.
func (g *gateState) hasFail(k string) bool {
	return slices.ContainsFunc(g.Fails, func(f failState) bool { return f.Key == k }) || slices.Contains(g.Cleared, k)
}

// dropFailsBefore drops the failures strictly before a pass at at. An undated one moves to Cleared, so its redelivery
// is still a replay: it has no time of its own to be compared with the pass.
func (g *gateState) dropFailsBefore(at int64) {
	g.Fails = slices.DeleteFunc(g.Fails, func(f failState) bool {
		if f.At >= at {
			return false
		}
		if f.Undated {
			g.Cleared = append(g.Cleared, f.Key)
		}
		return true
	})
}

// addFail stores a failed execution of g. An undated one gets the latest time the gate knows, so only a strictly later
// pass clears it. When the state is full it stores nothing and sets overCap: evidence is never evicted.
func (s *state) addFail(g *gateState, k string, at int64) {
	if s.totalFails() >= maxTotalFails {
		s.overCap = true
		return
	}
	undated := at == 0
	if undated {
		at = g.LastPassAt
		for _, f := range g.Fails {
			at = max(at, f.At)
		}
	}
	g.Fails = append(g.Fails, failState{Key: k, At: at, Undated: undated})
}

// markFlake counts the gate as a flake on head generation seq, once per generation, and reports whether it did.
func (g *gateState) markFlake(seq uint64) bool {
	if g.FlakeSeq == seq {
		return false
	}
	g.Flakes, g.FlakeSeq = inc(g.Flakes), seq
	return true
}

// checkTrip trips the state with every reason that holds, in precedence order. The primary reason's count and limit
// are recorded, capped at maxCount so the trip is always storable whatever the install limits are (the comparison uses
// the real limit). It does nothing for a tripped state.
func (s *state) checkTrip(lim Limits, now time.Time) {
	if s.Trip != nil {
		return
	}
	var reasons []string
	var tr tripState
	if gi := worstStreak(s.Gates); gi >= 0 && s.Gates[gi].streak() >= lim.SameGateFailures {
		k := s.Gates[gi].Key
		reasons = append(reasons, string(ReasonSameGate))
		tr.Gate, tr.Count, tr.Limit = &k, s.Gates[gi].streak(), min(lim.SameGateFailures, maxCount)
	}
	if s.NoProgress >= lim.NoProgressIterations {
		if len(reasons) == 0 {
			tr.Count, tr.Limit = s.NoProgress, min(lim.NoProgressIterations, maxCount)
		}
		reasons = append(reasons, string(ReasonNoProgress))
	}
	if s.overCap {
		if len(reasons) == 0 {
			tr.Count, tr.Limit = s.totalFails(), maxTotalFails
			if tr.Count < maxTotalFails {
				tr.Count, tr.Limit = len(s.Gates), maxGates // the gate list is what ran out
			}
		}
		reasons = append(reasons, string(ReasonCapacity))
	}
	if len(reasons) > 0 {
		tr.Reasons, tr.At, tr.Head = reasons, now, s.Head
		s.Trip, s.tripNew = &tr, true
	}
}

// gateFor returns the state of key, adding it if new. It is [ErrInvalid] for a key decode would refuse. When the state
// holds too many gates it reports false and sets overCap, so the caller skips the obligation, folds the rest and the
// change trips with [ReasonCapacity]: an error here would let a flood of new gate keys block the fold of a failing
// gate and keep the breaker from ever tripping.
func (s *state) gateFor(key contract.GateKey) (g *gateState, ok bool, err error) {
	id := idOf(key)
	if i := slices.IndexFunc(s.Gates, func(o gateState) bool { return o.Key == id }); i >= 0 {
		return &s.Gates[i], true, nil
	}
	if !validGateKey(key) {
		return nil, false, fmt.Errorf("%w: gate key", ErrInvalid)
	}
	if len(s.Gates) >= maxGates {
		s.overCap = true
		return nil, false, nil
	}
	s.Gates = append(s.Gates, gateState{Key: id})
	return &s.Gates[len(s.Gates)-1], true, nil
}

// worstStreak is the index of the gate with the longest streak, the first on a tie, or -1 for no gates.
func worstStreak(gs []gateState) int {
	best := -1
	for i := range gs {
		if best < 0 || gs[i].streak() > gs[best].streak() {
			best = i
		}
	}
	return best
}

// applySpend trips st with [ReasonSpend] when the feature's total passes factor times the plan's estimate in any
// dimension. An estimate of 0 is real, so any use is over it. A spend trip of the same call as a trip by applyGate
// merges into it. It reports whether st changed.
func applySpend(st *state, planRevision string, est specplan.Estimate, total runrecord.Usage, factor int, now time.Time) bool {
	if st.Trip != nil && !st.tripNew {
		return false
	}
	f := int64(factor)
	var over []string
	if overFactor(total.Tokens, est.Tokens, f) {
		over = append(over, string(cost.DimTokens))
	}
	if overFactor(total.GPUSeconds, est.GPUSeconds, f) {
		over = append(over, string(cost.DimGPUSeconds))
	}
	if ciOverFactor(total.CISeconds, est.CIMinutes, f) {
		over = append(over, string(cost.DimCIMinutes))
	}
	if len(over) == 0 {
		return false
	}
	if st.Trip == nil {
		st.Trip = &tripState{At: now, Head: st.Head}
		st.tripNew = true
	}
	st.Trip.Reasons = append(st.Trip.Reasons, string(ReasonSpend))
	st.Trip.Over, st.Trip.PlanRevision, st.Trip.Factor = over, storableRevision(planRevision), min(factor, maxCount)
	return true
}

// overFactor reports actual > est*factor. A product that would overflow is never exceeded, and a negative estimate
// is always exceeded.
func overFactor(actual, est, factor int64) bool {
	switch {
	case est < 0:
		return true
	case est == 0:
		return actual > 0
	case factor < 1 || est > math.MaxInt64/factor:
		return false
	}
	return actual > est*factor
}

// ciOverFactor is [overFactor] for CI time: seconds against minutes*60*factor, each product checked.
func ciOverFactor(seconds, minutes, factor int64) bool {
	if minutes > math.MaxInt64/60 {
		return false
	}
	if minutes < 0 {
		return true
	}
	return overFactor(seconds, minutes*60, factor)
}

// storableRevision is rev when the state can hold it, and a digest of it otherwise, so a spend trip is always
// committable whatever the plan's revision looks like.
func storableRevision(rev string) string {
	if len(rev) <= maxKeyField && printable(rev, true) {
		return rev
	}
	sum := sha256.Sum256([]byte(rev))
	return "sha256:" + hex.EncodeToString(sum[:])
}
