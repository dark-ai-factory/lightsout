// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Deps are the breaker's collaborators. Every field is required.
type Deps struct {
	Store   store.Store
	Install InstallSource
	Plans   Plans
	Spend   Spend
	Halt    Halt
	Pager   Pager
	Stopper Stopper
	Clock   func() time.Time
	Logger  *slog.Logger
	// Identity is the factory identity on the audit records, and BuildVersion their template version.
	Identity     string
	BuildVersion string
}

// Breaker keeps the per-change breaker state. It holds no state of its own and is safe for concurrent use.
type Breaker struct{ d Deps }

// New validates the dependencies.
func New(d Deps) (*Breaker, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("breaker: nil store")
	case d.Install == nil:
		return nil, errors.New("breaker: nil install source")
	case d.Plans == nil:
		return nil, errors.New("breaker: nil plan source")
	case d.Spend == nil:
		return nil, errors.New("breaker: nil spend source")
	case d.Halt == nil:
		return nil, errors.New("breaker: nil halt gate")
	case d.Pager == nil:
		return nil, errors.New("breaker: nil pager")
	case d.Stopper == nil:
		return nil, errors.New("breaker: nil stopper")
	case d.Clock == nil:
		return nil, errors.New("breaker: nil clock")
	case d.Logger == nil:
		return nil, errors.New("breaker: nil logger")
	case d.Identity == "":
		return nil, errors.New("breaker: empty identity")
	case d.BuildVersion == "":
		return nil, errors.New("breaker: empty build version")
	}
	return &Breaker{d: d}, nil
}

func (b *Breaker) now() time.Time { return b.d.Clock().UTC().Truncate(time.Microsecond) }

// Observe folds a gate decision into the change's breaker state (COST-4, COST-7) and checks the feature's spend,
// whatever the decision. A tripped change is stopped and escalated before it returns; a failure of either is
// returned, and the trip stays committed. A failure to read the plan or the spend is returned after the decision was
// counted.
func (b *Breaker) Observe(ctx context.Context, obs Observation) (Status, error) {
	if err := obs.validate(); err != nil {
		return Status{}, err
	}
	d := obs.Gate
	return b.run(ctx, obs.Change, &d, obs.HeadSeq)
}

// Check applies the spend rule and the current limits to the stored counters, without a new gate decision. A change
// that trips is stopped and escalated like one that trips in [Breaker.Observe].
func (b *Breaker) Check(ctx context.Context, c Change) (Status, error) {
	if err := c.Validate(); err != nil {
		return Status{}, err
	}
	return b.run(ctx, c, nil, 0)
}

// run reads the row first: a change that has tripped is only settled, so settling never depends on the install, the
// plan or the spend being readable.
func (b *Breaker) run(ctx context.Context, c Change, d *gate.Decision, seq uint64) (Status, error) {
	st, err := b.Status(ctx, c)
	if err != nil {
		return Status{}, err
	}
	if st.Tripped() {
		return b.settleIfTripped(ctx, c, st)
	}
	st, spendErr, err := b.apply(ctx, c, d, seq)
	if err != nil {
		return Status{}, err
	}
	st, err = b.settleIfTripped(ctx, c, st)
	switch {
	case err != nil && spendErr != nil:
		return st, errors.Join(err, spendErr)
	case err != nil:
		return st, err
	}
	return st, spendErr
}

// Allow returns nil when the change may go on, a *[TrippedError] when it tripped, and any other error when the breaker
// cannot tell: it fails closed. When the change tripped but settling it failed (the Stopper, the Pager or the halt
// check), the error carries both: it satisfies errors.As for *[TrippedError] and errors.Is for [ErrTripped], and it
// keeps the settle error.
func (b *Breaker) Allow(ctx context.Context, c Change) error {
	st, err := b.Check(ctx, c)
	if st.Tripped() {
		if err == nil {
			return &TrippedError{Status: st}
		}
		return errors.Join(&TrippedError{Status: st}, err)
	}
	return err
}

// Status reads the change's state. A change with no row has the zero status.
func (b *Breaker) Status(ctx context.Context, c Change) (Status, error) {
	if err := c.Validate(); err != nil {
		return Status{}, err
	}
	var out Status
	err := b.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		s, _, err := load(ctx, tx, c, false)
		if err != nil {
			return err
		}
		out = statusOf(c, &s)
		return nil
	})
	if err != nil {
		return Status{}, fmt.Errorf("read breaker state: %w", err)
	}
	return out, nil
}

func (b *Breaker) settleIfTripped(ctx context.Context, c Change, st Status) (Status, error) {
	if !st.Tripped() {
		return st, nil
	}
	if err := b.Settle(ctx, c); err != nil {
		return st, err
	}
	fresh, err := b.Status(ctx, c)
	if err != nil {
		return st, fmt.Errorf("re-read settled status: %w", err)
	}
	return fresh, nil
}

func (o Observation) validate() error {
	if err := o.Validate(); err != nil {
		return err
	}
	switch {
	case o.Gate.Repo != o.Repo:
		return fmt.Errorf("%w: decision is for another repository", ErrInvalid)
	case o.Gate.PR != o.Number:
		return fmt.Errorf("%w: decision is for another pull request", ErrInvalid)
	case !fullSHA.MatchString(o.Gate.HeadSHA):
		return fmt.Errorf("%w: head", ErrInvalid)
	case o.HeadSeq < 1:
		return fmt.Errorf("%w: head sequence", ErrInvalid)
	}
	return nil
}

// spendInput is what the spend rule reads before the transaction.
type spendInput struct {
	checked bool
	est     specplan.Estimate
	used    runrecord.Usage
	planRev string
}

// inputs reads the install limits and, unless the feature has no standing plan, the spend (COST-7). All of it is read
// outside the transaction. A failure to read the install is err: no limits are known, so nothing is folded. A failure
// to read the plan or the spend, or a change the plan does not bind, is spendErr: the counters still move, with the
// spend unchecked, and the caller returns spendErr afterwards, so [Breaker.Allow] fails closed.
func (b *Breaker) inputs(ctx context.Context, c Change) (lim Limits, si spendInput, spendErr, err error) {
	cfg, err := b.d.Install.Current(ctx)
	if err != nil {
		return Limits{}, spendInput{}, nil, fmt.Errorf("read install config: %w", err)
	}
	if cfg == nil {
		return Limits{}, spendInput{}, nil, errors.New("read install config: no config")
	}
	lim = LimitsFrom(cfg.Timers())
	if !lim.valid() {
		return Limits{}, spendInput{}, nil, fmt.Errorf("%w: install timers", ErrInvalid)
	}
	view, err := b.d.Plans.Plan(ctx, c.Feature)
	stale := errors.Is(err, intake.ErrStaleDraft)
	if stale {
		err, view = nil, intake.PlanView{} // no standing plan to compare with
	}
	if err != nil {
		return lim, spendInput{}, fmt.Errorf("read plan: %w", err), nil
	}
	// A plan that contradicts the change's identity is never the change's own, standing or not: nothing is folded, so
	// a decision for another change cannot move this one's counters (or create a row for it).
	if !stale && contradictsPlan(view, c) {
		return lim, spendInput{}, nil, fmt.Errorf("%w: identity contradicts plan binding", ErrInvalid)
	}
	if view.Plan == nil || !view.Standing {
		b.d.Logger.DebugContext(ctx, "breaker_spend_skipped")
		return lim, spendInput{}, nil, nil
	}
	// The plan must be the change's own: same repository, and a binding of this plan pull request to this change.
	bound := view.Repo == c.Repo && slices.ContainsFunc(view.Bindings, func(bd intake.Binding) bool {
		return bd.PR == c.PlanPR && bd.Number == c.Number && bd.Change == c.Node
	})
	if !bound {
		return lim, spendInput{}, ErrNotBound, nil
	}
	totals, err := b.d.Spend.Feature(ctx, c.Feature)
	if err != nil {
		return lim, spendInput{}, fmt.Errorf("read feature spend: %w", err), nil
	}
	return lim, spendInput{checked: true, est: view.Estimate, used: totals.All, planRev: view.Revision}, nil, nil
}

// contradictsPlan reports whether the plan's repository is not the change's, or a binding names the change's plan pull
// request, number or node ID but not all three. No binding naming the change is not a contradiction: it is
// [ErrNotBound] once the decision is folded.
func contradictsPlan(view intake.PlanView, c Change) bool {
	if view.Repo != c.Repo {
		return true
	}
	return slices.ContainsFunc(view.Bindings, func(bd intake.Binding) bool {
		mentions := bd.PR == c.PlanPR || bd.Number == c.Number || bd.Change == c.Node
		return mentions && (bd.PR != c.PlanPR || bd.Number != c.Number || bd.Change != c.Node)
	})
}

// apply runs the reads and then one transaction that moves the counters and audits what they decided. A nil d runs
// the limits and the spend rule alone.
func (b *Breaker) apply(ctx context.Context, c Change, d *gate.Decision, seq uint64) (st Status, spendErr, err error) {
	lim, si, spendErr, err := b.inputs(ctx, c)
	if err != nil {
		return Status{}, nil, err
	}
	now := b.now()
	err = b.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var terr error
		st, terr = b.applyTx(ctx, tx, c, d, seq, lim, &si, now)
		return terr
	})
	if err != nil {
		return Status{}, nil, fmt.Errorf("update breaker state: %w", err)
	}
	return st, spendErr, nil
}

func (b *Breaker) applyTx(ctx context.Context, tx store.Txn, c Change, d *gate.Decision, seq uint64, lim Limits, si *spendInput, now time.Time) (Status, error) {
	s, version, err := load(ctx, tx, c, true)
	if err != nil {
		return Status{}, err
	}
	wasTripped := s.Trip != nil
	var changed bool
	var flakes []contract.GateKey
	if d != nil {
		if changed, flakes, err = applyGate(&s, *d, seq, lim, now); err != nil {
			return Status{}, fmt.Errorf("apply gate decision: %w", err)
		}
	}
	if s.Trip == nil {
		// The limits are read fresh: counters that were under the old limits may be over the new ones.
		s.checkTrip(lim, now)
		changed = changed || s.Trip != nil
	}
	if si.checked && applySpend(&s, si.planRev, si.est, si.used, lim.SpendOverEstimateFactor, now) {
		changed = true
	}
	if !changed {
		return statusOf(c, &s), nil
	}
	if s.tripNew && s.Trip != nil {
		s.Trip.Feature, s.Trip.Number, s.Trip.Node = c.Feature, c.Number, c.Node
	}
	if perr := b.put(ctx, tx, c, &s, version); perr != nil {
		return Status{}, perr
	}
	for _, k := range flakes {
		if aerr := b.append(ctx, tx, c, "breaker-gate-flake", flakeAttrs(c, &s, k, d)); aerr != nil {
			return Status{}, aerr
		}
	}
	if !wasTripped && s.Trip != nil {
		if aerr := b.append(ctx, tx, c, "breaker-tripped", trippedAttrs(c, &s, si, d)); aerr != nil {
			return Status{}, aerr
		}
	}
	return statusOf(c, &s), nil
}

// load reads the change's state, or a new one when there is no row. version is 0 for a new state.
func load(ctx context.Context, tx store.Txn, c Change, forUpdate bool) (state, store.Version, error) {
	get := tx.Get
	if forUpdate {
		get = tx.GetForUpdate
	}
	row, err := get(ctx, store.KindBreaker, rowID(c.Repo, c.Node))
	if errors.Is(err, store.ErrNotFound) {
		return state{V: stateVersion}, 0, nil
	}
	if err != nil {
		return state{}, 0, fmt.Errorf("get breaker row: %w", err)
	}
	if row.Kind != store.KindBreaker || row.Repo != string(c.Repo) || row.SchemaVersion != stateVersion {
		return state{}, 0, corrupt("row does not match the change")
	}
	s, err := decode(row.Payload)
	if err != nil {
		return state{}, 0, err
	}
	if s.Trip != nil && s.Trip.Node != c.Node {
		return state{}, 0, corrupt("trip is for another change")
	}
	return s, row.Version, nil
}

func (b *Breaker) put(ctx context.Context, tx store.Txn, c Change, s *state, version store.Version) error {
	raw, err := encode(s)
	if err != nil {
		return err
	}
	row := store.Row{Kind: store.KindBreaker, ID: rowID(c.Repo, c.Node), Repo: string(c.Repo), SchemaVersion: stateVersion, Payload: raw}
	if _, err = tx.Put(ctx, row, version, ""); err != nil {
		return fmt.Errorf("put breaker row: %w", err)
	}
	return nil
}

func (b *Breaker) append(ctx context.Context, tx store.Txn, c Change, target string, attrs map[string]string) error {
	rec := audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: b.d.Identity},
		TemplateVersion: b.d.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectChange, Repo: string(c.Repo), ID: c.Node},
		Action:          audit.ActionStateTransition,
		Target:          target,
		Outcome:         "ok",
		Attrs:           attrs,
	}
	if _, err := tx.Append(ctx, rec); err != nil {
		return fmt.Errorf("append %s audit record: %w", target, err)
	}
	return nil
}

// Settle carries out a trip: it stops the change and pages its owner, each at most once. It does nothing for a change
// that has not tripped. The page waits while the installation is halted, the stop does not (SEC-6). Both calls repeat
// until they succeed, so a failed one is retried by the next Settle.
func (b *Breaker) Settle(ctx context.Context, c Change) error {
	if err := c.Validate(); err != nil {
		return err
	}
	var s state
	err := b.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var err error
		s, _, err = load(ctx, tx, c, false)
		return err
	})
	if err != nil {
		return fmt.Errorf("read breaker state: %w", err)
	}
	if s.Trip == nil {
		return nil
	}
	// The destination is the one the trip stored, not whatever the caller passes now.
	t := s.Trip
	id := rowID(c.Repo, c.Node)
	primary := Reason(t.Reasons[0])
	// The keys are per trip: a later trip of the same change is another stop and another page.
	suffix := ":" + strconv.FormatInt(t.At.UnixMicro(), 10)
	var errs []error
	if !s.Stopped {
		req := StopRequest{
			Key:     "breaker-stop:" + id + suffix,
			Subject: audit.Subject{Kind: audit.SubjectChange, Repo: string(c.Repo), ID: t.Node},
			Reason:  primary,
		}
		if err := b.d.Stopper.StopChange(ctx, req); err != nil {
			errs = append(errs, fmt.Errorf("stop change: %w", err))
		} else if err := b.mark(ctx, c, "breaker-stopped", func(s *state) *bool { return &s.Stopped }); err != nil {
			errs = append(errs, err)
		}
	}
	if !s.Escalated {
		halted, err := b.d.Halt.HaltedNow(ctx)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("read halt state: %w", err))
		case halted:
			// Deferred: the next Settle after the resume pages.
		default:
			pg := Page{Key: "breaker-page:" + id + suffix, Repo: c.Repo, Change: t.Node, Feature: t.Feature, PR: t.Number, Reason: primary}
			if err := b.d.Pager.Page(ctx, pg); err != nil {
				errs = append(errs, fmt.Errorf("page owner: %w", err))
			} else if err := b.mark(ctx, c, "breaker-escalated", func(s *state) *bool { return &s.Escalated }); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// mark sets a flag of a tripped state and audits it, unless it is already set.
func (b *Breaker) mark(ctx context.Context, c Change, target string, flag func(*state) *bool) error {
	err := b.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		s, version, err := load(ctx, tx, c, true)
		if err != nil {
			return err
		}
		if s.Trip == nil || version == 0 || *flag(&s) {
			return nil
		}
		*flag(&s) = true
		if perr := b.put(ctx, tx, c, &s, version); perr != nil {
			return perr
		}
		return b.append(ctx, tx, c, target, settleAttrs(c, &s))
	})
	if err != nil {
		return fmt.Errorf("record %s: %w", target, err)
	}
	return nil
}

// ---- audit attributes: counts, digests and identifiers only, never forge text ----

func baseAttrs(c Change, s *state) map[string]string {
	feature, number := c.Feature, c.Number
	if s.Trip != nil {
		feature, number = s.Trip.Feature, s.Trip.Number
	}
	return map[string]string{
		"head":        s.Head,
		"iterations":  strconv.Itoa(s.Iterations),
		"no_progress": strconv.Itoa(s.NoProgress),
		"feature":     feature,
		"pr":          strconv.Itoa(number),
	}
}

func setReasons(a map[string]string, t *tripState) {
	a["reason"] = t.Reasons[0]
	a["reasons"] = strings.Join(t.Reasons, ",")
}

func setGate(a map[string]string, k contract.GateKey) {
	a["gate_producer"] = k.ProducerID
	a["gate_workflow"] = string(k.WorkflowID)
	a["gate_check"] = k.CheckID
}

// setRun adds the execution d bases its verdict on for the gate k.
func setRun(a map[string]string, d *gate.Decision, k contract.GateKey) {
	if d == nil {
		return
	}
	for i := range d.Obligations {
		if o := &d.Obligations[i]; o.Mandatory && o.Gate.Key() == k {
			// Only parts the breaker would count as an execution: audit attributes stay bounded and printable.
			for name, v := range map[string]string{"run_id": o.RunID, "run_attempt": o.RunAttempt, "job_id": o.JobID} {
				if v != "" && len(v) <= maxExecPart && printable(v, false) {
					a[name] = v
				}
			}
			return
		}
	}
}

func flakeAttrs(c Change, s *state, k contract.GateKey, d *gate.Decision) map[string]string {
	a := baseAttrs(c, s)
	setGate(a, k)
	if d != nil {
		a["head"] = d.HeadSHA // the head the gate flaked on, which is the decision's
	}
	if i := slices.IndexFunc(s.Gates, func(g gateState) bool { return g.Key == idOf(k) }); i >= 0 {
		a["flakes"] = strconv.Itoa(s.Gates[i].Flakes)
	}
	setRun(a, d, k)
	return a
}

func trippedAttrs(c Change, s *state, si *spendInput, d *gate.Decision) map[string]string {
	t := s.Trip
	a := baseAttrs(c, s)
	setReasons(a, t)
	a["limit"], a["count"] = strconv.Itoa(t.Limit), strconv.Itoa(t.Count)
	if t.Gate != nil {
		setGate(a, t.Gate.key())
		if i := slices.IndexFunc(s.Gates, func(g gateState) bool { return g.Key == *t.Gate }); i >= 0 {
			a["flakes"] = strconv.Itoa(s.Gates[i].Flakes)
		}
		setRun(a, d, t.Gate.key())
	}
	if slices.Contains(t.Reasons, string(ReasonSpend)) {
		a["plan_revision"], a["factor"] = t.PlanRevision, strconv.Itoa(t.Factor)
		a["over"] = strings.Join(t.Over, ",")
	}
	if si.checked {
		a["est_tokens"] = strconv.FormatInt(si.est.Tokens, 10)
		a["est_gpu_seconds"] = strconv.FormatInt(si.est.GPUSeconds, 10)
		a["est_ci_minutes"] = strconv.FormatInt(si.est.CIMinutes, 10)
		a["spent_tokens"] = strconv.FormatInt(si.used.Tokens, 10)
		a["spent_gpu_seconds"] = strconv.FormatInt(si.used.GPUSeconds, 10)
		a["spent_ci_seconds"] = strconv.FormatInt(si.used.CISeconds, 10)
	}
	return a
}

func settleAttrs(c Change, s *state) map[string]string {
	a := baseAttrs(c, s)
	setReasons(a, s.Trip)
	return a
}
