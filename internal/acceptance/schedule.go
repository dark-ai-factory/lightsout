// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/suitecap"
)

// pass is one re-read of one feature. Its external effects all come before the function it returns, and every one of
// them is idempotent, so a pass that fails at any point is simply run again (NFR-5).
type pass struct {
	s *Service
	// release gives back the admission reservation the pass holds, if any.
	release func()
	repo    forge.RepoID
	number  int
	issue   forge.Issue
	view    intake.PlanView
	node    string

	// viewRead says the plan was read in this pass: the transfer check and the normal flow share one read.
	viewRead bool
	viewErr  error
	// foreign is the place the stored feature row names when it is not this one: the feature was transferred.
	foreign *place
	// parked says nothing may be written for the feature this pass (see park).
	parked bool
	// live is the live intent, read at most once per pass: by the intent reset (step 3) when the view's intent differs
	// from the row's, or by passStands. keepPassOpen's wait reason depends on whether it was read.
	live *holdout.IntentState

	held heldRow
	row  featureRow
	// startState is the row's state as the pass read it: a label flip with no state change gets its own audit record.
	startState string
	// stateChanged says a record this pass moved the row's state, so a label flip that follows is already explained.
	stateChanged bool
	before       []byte // the row as read, encoded
	ledger       ledgerRow
	// oldLedger is the merge ledger of the place a transferred feature came from, read for the reset (see transfer).
	oldLedger ledgerRow

	merged    map[string]bool
	offenders []int
	contains  []string
	ready     bool

	cred     holdout.Credential
	haveCred bool
	status   *holdout.SuiteStatus

	audits []audit.Record
	after  time.Time // when the feature needs another look; zero means the poll interval
	remove bool      // take the feature out of the open set

	observed *PassObservation // set by a pass for good: the observers are told in the transaction
}

// RereadAcceptance re-reads one feature's acceptance (PIP-3, PIP-15). It reads the issue, the plan, the merge ledger
// and what verify recorded, starts, polls or finishes a run, and returns the function that records the result in the
// loop's transaction.
func (s *Service) RereadAcceptance(ctx context.Context, repo forge.RepoID, number int) (func(ctx context.Context, tx store.Txn) error, error) {
	issue, err := s.d.Forge.GetIssue(ctx, repo, number)
	if errors.Is(err, forge.ErrNotFound) {
		return s.dropFromOpen(repo, number), nil
	}
	if err != nil {
		return nil, fmt.Errorf("get issue: %w", err)
	}
	if issue.IsPullRequest || issue.NodeID == "" || issue.Repo != repo || issue.Number != number {
		// Not a feature at this place: a pull request, or the issue was transferred and the forge answers at its new
		// place (SEC-10).
		return s.dropFromOpen(repo, number), nil
	}
	p := &pass{s: s, repo: repo, number: number, issue: issue, node: issue.NodeID, merged: map[string]bool{}}
	defer p.releaseAdmission()
	if err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error { return p.load(ctx, tx) }); err != nil {
		return nil, err
	}
	if err := p.run(ctx); err != nil {
		return nil, err
	}
	return p.finish(), nil
}

// dropFromOpen is the function of a re-read of a number that is no feature (deleted, transferred away, or a pull
// request): it takes the number out of the repository's open set and writes no feature row, so the poll stops waking it.
func (s *Service) dropFromOpen(repo forge.RepoID, number int) func(ctx context.Context, tx store.Txn) error {
	p := &pass{s: s, repo: repo, number: number, remove: true}
	now := p.now()
	return func(ctx context.Context, tx store.Txn) error { return p.putOpen(ctx, tx, now) }
}

func (p *pass) load(ctx context.Context, tx store.Txn) error {
	var err error
	if p.held, err = getRow(ctx, tx, featureRowID(p.node)); err != nil {
		return err
	}
	if p.row, p.foreign, err = decodeFeature(p.held, p.repo, p.node, p.number); err != nil {
		return err
	}
	p.startState = p.row.State
	if p.foreign != nil {
		old := forge.RepoID(p.foreign.Repo)
		oheld, oerr := getRow(ctx, tx, ledgerRowID(p.node, old, p.foreign.Issue))
		if oerr != nil {
			return oerr
		}
		if p.oldLedger, err = decodeLedger(oheld, old, p.foreign.Issue); err != nil {
			return err
		}
	}
	lheld, err := getRow(ctx, tx, ledgerRowID(p.node, p.repo, p.number))
	if err != nil {
		return err
	}
	if p.ledger, err = decodeLedger(lheld, p.repo, p.number); err != nil {
		return err
	}
	p.before, err = json.Marshal(p.row)
	return err
}

// scope names the feature at its place in page keys and receipt markers, so a transfer starts them again.
func (p *pass) scope() string { return p.node + "@" + string(p.repo) + "#" + strconv.Itoa(p.number) }

// park is the outcome of a pass that must not decide anything: intake's plan does not name this place (yet). It writes
// no feature row, no audit, no observation, no label and no receipt. The number stays in the open set while the issue
// is open, so the next poll looks again, and leaves it when the issue is closed.
func (p *pass) park() {
	p.parked = true
	p.remove = p.issue.State == forge.IssueClosed
	p.after = p.now().Add(p.s.cfg.PollEvery)
}

// readView reads the plan once per pass.
func (p *pass) readView(ctx context.Context) (intake.PlanView, error) {
	if !p.viewRead {
		p.view, p.viewErr = p.s.d.Plans.Plan(ctx, p.node)
		p.viewRead = true
	}
	return p.view, p.viewErr
}

// now is the scheduler's clock in UTC.
func (p *pass) now() time.Time { return p.s.d.Clock().UTC() }

func (p *pass) credential(ctx context.Context) (holdout.Credential, error) {
	if !p.haveCred {
		c, err := p.s.d.Credentials.SchedulerCredential(ctx, p.repo)
		if err != nil {
			return "", fmt.Errorf("scheduler credential: %w", err)
		}
		p.cred, p.haveCred = c, true
	}
	return p.cred, nil
}

func (p *pass) suite() holdout.SuiteID { return holdout.SuiteID{Repo: p.repo, Issue: p.number} }

func (p *pass) suiteStatus(ctx context.Context) (holdout.SuiteStatus, error) {
	if p.status != nil {
		return *p.status, nil
	}
	cred, err := p.credential(ctx)
	if err != nil {
		return holdout.SuiteStatus{}, err
	}
	st, err := p.s.d.Holdouts.Status(ctx, cred, p.suite())
	if err != nil {
		return holdout.SuiteStatus{}, fmt.Errorf("read suite status: %w", err)
	}
	p.status = &st
	return st, nil
}

// run is steps 1 to 4: what state the feature is in and what to do about it.
func (p *pass) run(ctx context.Context) error {
	if p.foreign != nil {
		return p.transfer(ctx) // always ends the pass: the reset commits alone
	}
	if p.row.Transferred != nil {
		// The receipt follows the commit of the reset and is posted before any run. The body is the note alone, so a retry
		// after a conflict or a crash renders the same bytes and the post is skipped. A closed issue still gets it.
		if err := p.s.postReceipt(ctx, p.repo, p.number, p.scope(), eventTransferred, renderTransferred(*p.row.Transferred)); err != nil {
			return err
		}
		p.row.Transferred = nil
	}
	if p.issue.State == forge.IssueClosed {
		// A closed issue stops here: no run, no repair, no page (PIP-15). Reopening it wakes the acceptance subject again: the issues event wakes it beside the issue's own.
		if p.held.exists && p.row.State != stateBlocked && p.row.WaitReason != waitClosed {
			p.row.WaitReason = waitClosed
		}
		p.row.CandidateWait = nil // a reopened issue starts fresh episodes
		p.row.AdmissionWait = nil
		p.remove = true
		return nil
	}
	if p.row.WaitReason == waitClosed {
		p.row.WaitReason = ""
	}
	view, err := p.readView(ctx)
	if errors.Is(err, intake.ErrStaleDraft) {
		p.remove = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("read plan: %w", err)
	}
	if view.Kind != intake.TypeFeature {
		// A fix or a task is never run or qualified here (WI-22a).
		p.remove = true
		return nil
	}
	if view.Repo != p.repo || view.Number != p.number {
		// Intake's feature row still names another place (a transfer not re-approved yet): nothing is read or decided
		// for this one, and the merges of the plan's pull requests are not read in this repository (SEC-10).
		p.park()
		return nil
	}
	p.row.SwitchKey = view.Key
	err = p.readMerges(ctx)
	if err != nil {
		return err
	}
	p.ready = view.AcceptanceReady(p.merged) && view.HandedOff() && view.Intent != nil
	if p.ledger.Overflow || p.row.CarriedOverflow {
		return p.blockLedgerFull(ctx)
	}
	// A recorded offender stays one whatever the fresh facts say: a replan that rebinds the pull request does not excuse
	// it. So does one carried over a transfer, in the repository it merged in.
	p.offenders = unionInts(p.offenders, p.row.Offenders, carriedIn(p.row.Carried, p.repo))
	if len(p.offenders) > 0 {
		return p.blockMergedWithoutPass(ctx)
	}
	held, err := p.resetOnIntentChange(ctx)
	if err != nil {
		return err
	}
	if held && p.row.State == stateBlocked {
		// A block held for want of the live intent stays on the poll, whether it was blocked when the pass began or the
		// pass blocked it. Nothing can start while the view runs ahead of the run's intent, and the reset that lifts or
		// re-budgets the block needs the live intent to confirm.
		p.holdBlockOnPoll()
		return p.syncLabel(ctx)
	}
	if p.row.Lifted != nil && !held {
		if done, err := p.settleOrPostLifted(ctx); done || err != nil {
			return err
		}
	} else if p.row.Lifted == nil && p.row.State == stateBlocked && p.row.WaitReason == waitRunnerGone {
		return p.liftOnRunnerHealthy(ctx) // always ends the pass: the lift commits alone
	}
	return p.dispatchHeld(ctx, held)
}

// dispatchHeld is [pass.dispatch], keeping a block that a held pass sets on the poll.
func (p *pass) dispatchHeld(ctx context.Context, held bool) error {
	if err := p.dispatch(ctx); err != nil {
		return err
	}
	if held && p.row.State == stateBlocked {
		// A run in flight on the old intent failed at the repair cap or lost its runner: the block stays on the poll
		// until the live intent confirms the view (INT-9, SEC-10).
		p.holdBlockOnPoll()
	}
	return nil
}

// holdBlockOnPoll keeps a block on a held pass in the open set until the live intent confirms the view (INT-9, SEC-10): at PollEvery, or at RunnerRecheck for a runner-unavailable block with lifts left.
func (p *pass) holdBlockOnPoll() {
	p.remove = false
	p.after = p.now().Add(p.s.cfg.PollEvery)
	p.pollRunnerBlock()
}

// pollRunnerBlock keeps a runner-unavailable block with lifts left on the poll at RunnerRecheck.
func (p *pass) pollRunnerBlock() {
	if r := &p.row; r.WaitReason == waitRunnerGone && r.RunnerBlock != nil && r.RunnerLifts < p.s.cfg.MaxRunnerLifts {
		p.after = p.now().Add(p.s.cfg.RunnerRecheck)
	}
}

// settleOrPostLifted settles the lift note, or posts its receipt when it needs no settling. It reports true when the
// pass ends (the settle commits alone).
func (p *pass) settleOrPostLifted(ctx context.Context) (bool, error) {
	settled, err := p.settleLifted(ctx)
	if settled || err != nil {
		return settled, err
	}
	return false, p.postLifted(ctx)
}

// settleLifted settles the lift note (or settles it again when it is stale) and ends the pass: the pass commits alone,
// posts nothing and starts no run. It reports false when the note needs nothing: it is settled and current, or stale
// with its receipt already public, which is never rewritten (the posting pass renders the same bytes and skips).
func (p *pass) settleLifted(ctx context.Context) (bool, error) {
	n := p.row.Lifted
	if n.Limit != 0 && n.Repairs == p.row.Repairs && n.Limit == p.s.cfg.Repairs {
		return false, nil
	}
	if n.Limit != 0 {
		public, err := p.s.receiptMarked(ctx, p.repo, p.number, n.BlockRun, eventLifted)
		if err != nil || public {
			return false, err
		}
	}
	n.Repairs = p.row.Repairs
	n.Limit = p.s.cfg.Repairs
	p.after = p.now()
	return true, p.syncLabel(ctx)
}

// postLifted posts the lifted receipt of a lift that committed and clears the note.
//
// The note settles (the repairs charged now and the configured limit) only after the intent reset has decided (not
// held), in a pass that commits alone and posts nothing, so the receipt shows the budget the run starts with. A note
// that went stale since (a reset or a changed limit before the posting pass) settles again first. The one exception is
// a receipt already made public by a pass that later rolled back: it is never rewritten, so the note is left as it is
// and this retry renders the same bytes and skips the post (see Transferred above).
func (p *pass) postLifted(ctx context.Context) error {
	note := p.row.Lifted
	if err := p.s.postReceipt(ctx, p.repo, p.number, note.BlockRun, eventLifted, renderRunnerLifted(*note)); err != nil {
		return err
	}
	p.row.Lifted = nil
	return nil
}

// liftOnRunnerHealthy is the automatic exit of a runner-unavailable block (PIP-15, P6): when a job that started after
// the block recorded an outcome, the runner works again, and the live intent still is the one the view names, the block
// lifts. The lift commits alone: the next pass that is not held settles the note and commits alone, and the pass after posts the receipt and starts the run. The receipt shows the budget the run starts with (a stale settled note settles again; a receipt already public is never rewritten). It always ends the pass.
//
// The block holds, and is looked at again after RunnerRecheck, for want of evidence. It leaves the open set when no
// automatic lift is left, or when the row holds no snapshot of the block (fail closed) or one whose time does not
// parse. A row with no snapshot has no block revision, so an operator cannot clear it: only a transfer (or a new issue)
// gets it out. The others can still be cleared by an admin. A read error is returned and nothing is written. An intent reset in this pass has
// already run (the position of this call), so a renewed approval resets the budget first; it never lifts by itself.
func (p *pass) liftOnRunnerHealthy(ctx context.Context) error {
	r := &p.row
	cfg := p.s.cfg
	if r.RunnerBlock == nil || r.RunnerLifts >= cfg.MaxRunnerLifts {
		p.remove = true
		return p.syncLabel(ctx)
	}
	at, perr := time.Parse(time.RFC3339Nano, r.RunnerBlock.At)
	if perr != nil {
		p.remove = true // a snapshot that does not parse is no evidence to compare with
		return p.syncLabel(ctx)
	}
	hold := func() error {
		p.after = p.now().Add(cfg.RunnerRecheck)
		return p.syncLabel(ctx)
	}
	if !p.ready || p.view.Intent == nil {
		return hold()
	}
	healthy, err := p.s.d.RunnerHealth.RecordedSince(ctx, at)
	if err != nil {
		return fmt.Errorf("read runner health: %w", err)
	}
	if !healthy {
		return hold()
	}
	live, err := p.liveIntent(ctx)
	if err != nil {
		return err
	}
	if !liveConfirms(live, p.view) {
		return hold()
	}
	if _, gerr := p.s.guard(ctx); gerr != nil {
		return gerr
	}
	from := r.liftRunnerBlock(liftRunnerHealthy)
	if r.IntentRevision == "" {
		r.IntentRevision = live.Approved
	}
	note := *r.Lifted
	p.record(from, basisRunnerLifted, nil, map[string]string{
		"lift": note.Kind, "blocked_run": note.BlockRun, "repairs_attempted": strconv.Itoa(note.Attempted),
		"runner_lifts": strconv.Itoa(r.RunnerLifts),
	})
	p.after = p.now()
	return p.syncLabel(ctx)
}

// transfer is the start of a pass over a feature row that names another place. Intake is the authority on place:
// until its plan names this one the pass parks (done). Once it does, acceptance starts over the way a new issue would.
// That happens only after a human re-approved at the new place, and whoever can transfer an issue can close it and
// open a new one, so the reset gives no new power. The repair budget resets, as on an intent change. Offenders persist
// per repository, so the PIP-3 block stays terminal in v1; only the run sequence is kept, so a run ID is never reused.
// The reset commits a frozen note of the prior state and posts nothing; the next pass posts the receipt at the new place
// before any run (owner decision, #263), so it informs the approvals that follow here (plan, pull requests, holdout
// suite) and the owner. It comes after the scenario approval that moved the feature.
func (p *pass) transfer(ctx context.Context) error {
	view, err := p.readView(ctx)
	switch {
	case errors.Is(err, intake.ErrStaleDraft):
		p.park()
		return nil
	case err != nil:
		return fmt.Errorf("read plan: %w", err)
	case view.Kind != intake.TypeFeature || view.Repo != p.repo || view.Number != p.number:
		p.park()
		return nil
	}
	if _, gerr := p.s.guard(ctx); gerr != nil {
		return gerr // a halted pass writes nothing
	}
	old := p.row
	carried := slices.Clone(old.Carried)
	for _, pr := range old.Offenders {
		carried = append(carried, carriedPR{Repo: old.Repo, PR: pr})
	}
	for _, e := range p.oldLedger.Entries {
		if !e.HadPass {
			// Never folded into the row (the old place was not re-read, or closed): the ledger is where it was kept.
			carried = append(carried, carriedPR{Repo: old.Repo, PR: e.PR})
		}
	}
	slices.SortFunc(carried, func(a, b carriedPR) int {
		if c := strings.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		return a.PR - b.PR
	})
	carried = slices.Compact(carried)
	overflow := old.CarriedOverflow || p.oldLedger.Overflow
	if len(carried) > maxLedger {
		carried, overflow = carried[:maxLedger], true
	}
	fromName := ""
	if old.Transferred != nil {
		// A second hop: the intermediate place is only a stop, and the note names the first hop's repository.
		fromName = old.Transferred.FromName
	} else {
		repo, err := p.s.d.Forge.GetRepo(ctx, forge.RepoID(old.Repo))
		switch {
		case err == nil:
			fromName = repo.Owner + "/" + repo.Name
		case errors.Is(err, forge.ErrNotFound), errors.Is(err, forge.ErrForbidden), errors.Is(err, forge.ErrInvalid), errors.Is(err, forge.ErrUnsupported):
			// Permanent answers (forge contract): the receipt names the old repository by ID.
		default:
			return fmt.Errorf("get old repository %s: %w", old.Repo, err)
		}
	}
	blockedHere := len(carriedIn(carried, p.repo)) > 0
	parts := make([]string, len(carried))
	for i, c := range carried {
		parts[i] = c.Repo + "#" + strconv.Itoa(c.PR)
	}
	p.row = featureRow{
		V: payloadVersion, Node: p.node, Repo: string(p.repo), Issue: p.number, State: stateWaiting, Seq: old.Seq,
		Carried: carried, CarriedOverflow: overflow,
	}
	p.before, p.foreign = nil, nil // the reset row is written whatever it looks like
	attrs := map[string]string{
		"from_repo": old.Repo, "from_issue": strconv.Itoa(old.Issue), "prior_state": old.State, "prior_wait_reason": old.WaitReason,
		"repairs_dropped": strconv.Itoa(old.Repairs), "offenders_carried": strings.Join(parts, ","),
	}
	note := &transferNote{
		FromRepo: old.Repo, FromName: fromName, FromIssue: old.Issue, PriorState: old.State, PriorWait: old.WaitReason,
		PriorRepairs: old.Repairs, Limit: p.s.cfg.Repairs, Carried: len(carried) > 0, Overflow: overflow, BlockedHere: blockedHere,
	}
	if pend := old.Transferred; pend != nil {
		// The receipt of the earlier hop was never posted, so nothing ran at the intermediate place: the state the
		// owner needs to see is the one before that hop, and the intermediate place is only a stop on the way.
		attrs["via_repo"], attrs["via_issue"] = old.Repo, strconv.Itoa(old.Issue)
		attrs["from_repo"], attrs["from_issue"] = pend.FromRepo, strconv.Itoa(pend.FromIssue)
		attrs["prior_state"], attrs["prior_wait_reason"] = pend.PriorState, pend.PriorWait
		attrs["repairs_dropped"] = strconv.Itoa(pend.PriorRepairs)
		note.FromRepo, note.FromName, note.FromIssue = pend.FromRepo, pend.FromName, pend.FromIssue
		note.PriorState, note.PriorWait, note.PriorRepairs = pend.PriorState, pend.PriorWait, pend.PriorRepairs
	}
	p.record(old.State, basisTransferred, nil, attrs)
	p.row.Transferred = note
	p.after = p.now() // the next pass posts the receipt, so it runs promptly
	return nil
}

// carriedIn is the pull request numbers of the carried offenders that merged in repo.
func carriedIn(carried []carriedPR, repo forge.RepoID) []int {
	var out []int
	for _, c := range carried {
		if c.Repo == string(repo) {
			out = append(out, c.PR)
		}
	}
	return out
}

// readMerges is step 2: what verify recorded for each plan pull request and what the ledger holds.
func (p *pass) readMerges(ctx context.Context) error {
	f, err := mergeFactsOf(ctx, p.s.d.Merges, p.repo, p.view, p.ledger)
	if err != nil {
		return err
	}
	p.merged, p.offenders, p.contains = f.merged, f.offenders, f.contains
	return nil
}

// mergeFacts is what verify recorded about the feature's merges: for each bound plan pull request that merged, whether
// it had a Verify pass; the pull requests (plan or ledger) that merged without one; and the sorted commits that merged
// with one. The scheduler and Qualification both derive it here, from the same sources (PIP-3).
type mergeFacts struct {
	merged    map[string]bool
	offenders []int
	contains  []string
}

func mergeFactsOf(ctx context.Context, merges Merges, repo forge.RepoID, view intake.PlanView, ledger ledgerRow) (mergeFacts, error) {
	f := mergeFacts{merged: map[string]bool{}}
	commits := map[string]bool{}
	bad := map[int]bool{}
	for _, b := range view.Bindings {
		rec, ok, err := merges.MergedPullRequest(ctx, repo, b.Number)
		if err != nil {
			return mergeFacts{}, fmt.Errorf("read the merge of a plan pull request: %w", err)
		}
		if !ok {
			continue
		}
		f.merged[b.PR] = rec.HadPass
		if rec.HadPass {
			commits[rec.Commit] = true
		} else {
			bad[b.Number] = true
		}
	}
	for _, e := range ledger.Entries {
		if e.HadPass {
			commits[e.Commit] = true
		} else {
			bad[e.PR] = true
		}
	}
	for n := range bad {
		f.offenders = append(f.offenders, n)
	}
	slices.Sort(f.offenders)
	for c := range commits {
		f.contains = append(f.contains, c)
	}
	slices.Sort(f.contains)
	return f, nil
}

func (p *pass) blockLedgerFull(ctx context.Context) error {
	if p.row.State == stateBlocked && p.row.WaitReason == waitLedgerFull {
		p.remove = true
		return p.s.setLabel(ctx, p.repo, p.issue, labelState(&p.row))
	}
	from := p.row.State
	p.row.State, p.row.WaitReason = stateBlocked, waitLedgerFull
	// The block is first set here, so the owner is paged once: nothing else would tell them the feature stopped.
	key := "acceptance-page:ledger-full:" + p.scope()
	if !slices.Contains(p.row.Paged, key) {
		if _, err := p.s.guard(ctx); err != nil {
			return err
		}
		pg := Page{Key: key, Repo: p.repo, Issue: p.number, Feature: p.node, Reason: ReasonLedgerFull}
		if err := p.s.d.Pager.Page(ctx, pg); err != nil {
			return fmt.Errorf("page the owner: %w", err)
		}
		p.row.Paged = append(p.row.Paged, key)
		if n := len(p.row.Paged) - maxPaged; n > 0 {
			p.row.Paged = slices.Clone(p.row.Paged[n:])
		}
	}
	if err := p.s.postReceipt(ctx, p.repo, p.number, p.scope(), "ledger-full", renderWait(waitLedgerFull, nil, p.scope(), "ledger-full")); err != nil {
		return err
	}
	p.record(from, "merge-ledger-full", p.row.Current, nil)
	p.remove = true
	p.row.Shown = labelState(&p.row)
	return p.s.setLabel(ctx, p.repo, p.issue, p.row.Shown)
}

// blockMergedWithoutPass: a pull request of the plan, or one attributed to the feature, merged without a Verify pass.
// No run starts and the owner is paged once per offender. The block is terminal in v1: a new plan revision does not
// excuse the merge (PIP-3, SEC-10), and the owner's way out is a follow-up. A stronger block that is already there
// (repair cap, runner unavailable, ledger full) keeps its reason, and the offenders are recorded beside it, so nothing
// can return the feature to repairing or running.
func (p *pass) blockMergedWithoutPass(ctx context.Context) error {
	r := &p.row
	terminal := r.State == stateBlocked && (r.WaitReason == waitRepairCap || r.WaitReason == waitRunnerGone || r.WaitReason == waitLedgerFull)
	changed := !slices.Equal(r.Offenders, p.offenders) || !terminal && (r.State != stateBlocked || r.WaitReason != waitMergedNoPass)
	for _, n := range p.offenders {
		key := "acceptance-page:merged-without-pass:" + p.scope() + ":" + strconv.Itoa(n)
		if slices.Contains(r.Paged, key) {
			continue
		}
		if _, err := p.s.guard(ctx); err != nil {
			return err
		}
		pg := Page{Key: key, Repo: p.repo, Issue: p.number, Feature: p.node, Reason: ReasonMergedWithoutPass}
		if err := p.s.d.Pager.Page(ctx, pg); err != nil {
			return fmt.Errorf("page the owner: %w", err)
		}
		r.Paged = append(r.Paged, key)
		if n := len(r.Paged) - maxPaged; n > 0 {
			r.Paged = slices.Clone(r.Paged[n:])
		}
	}
	if changed {
		parts := make([]string, len(p.offenders))
		for i, n := range p.offenders {
			parts[i] = strconv.Itoa(n)
		}
		event := boundedEvent(strings.Join(parts, "-"))
		if err := p.s.postReceipt(ctx, p.repo, p.number, p.scope(), event, renderMergedWithoutPass(p.offenders, p.scope(), event)); err != nil {
			return err
		}
		from := r.State
		r.Offenders = slices.Clone(p.offenders)
		if !terminal {
			r.State, r.WaitReason = stateBlocked, waitMergedNoPass
		}
		p.record(from, "merged-without-pass", r.Current, nil)
	}
	r.Shown = labelState(r)
	if err := p.s.setLabel(ctx, p.repo, p.issue, r.Shown); err != nil {
		return err
	}
	p.remove = true
	return nil
}

// resetOnIntentChange is step 3: when the approved scenarios changed, what was learned about the old ones does not
// carry over. The budget, the refunds and the frozen suite revision start again; the history stays. The reset happens
// only when the live intent confirms the new approval (INT-9, SEC-10); a view that runs ahead of it changes nothing and
// reports held, and a failed read fails the pass.
//
// A renewed approval is the decision the repair cap exists to obtain, so it lifts a repair-cap block. A
// runner-unavailable block is an infrastructure cause that re-approving does not fix: lifting it would only retry into
// the same failure and hide the page. That block lifts when the runner is healthy again ([pass.liftOnRunnerHealthy]) or
// an installation admin clears it ([Clearer]); the budget still resets here, and the fresh budget is what the run that
// follows the lift starts with (PIP-15, owner decision, #270). The held branch below never lifts anything: a view that
// runs ahead of the live intent changes nothing.
func (p *pass) resetOnIntentChange(ctx context.Context) (held bool, err error) {
	r := &p.row
	if p.view.Intent == nil || r.IntentRevision == "" || r.IntentRevision == p.view.Intent.Revision {
		return false, nil
	}
	live, err := p.liveIntent(ctx)
	if err != nil {
		return false, err
	}
	if live.Pending || live.Approved != p.view.Intent.Revision {
		return true, nil
	}
	from := r.State
	r.archive()
	r.Repairs, r.Refunded, r.Pinned = 0, nil, ""
	r.IntentRevision, r.PassedPlanRevision = "", ""
	if r.State == stateBlocked && r.WaitReason == waitRunnerGone {
		p.record(from, basisIntentChanged, nil, map[string]string{attrWaitReason: waitRunnerGone})
		return false, nil
	}
	r.State, r.WaitReason = stateWaiting, ""
	p.record(from, basisIntentChanged, nil, nil)
	return false, nil
}

// dispatch is step 4: the case the feature is in.
func (p *pass) dispatch(ctx context.Context) error {
	r := &p.row
	switch {
	case r.State == stateBlocked && r.Current != nil && r.Current.Verdict == verdictRunning:
		// Any block with an undecided run is held as a fail-closed backstop: nothing more to do until the owner acts.
		// A runner-unavailable block never gets here: run() ends the pass in [pass.liftOnRunnerHealthy], which holds
		// it or lifts it (PIP-15, #270).
		p.remove = true
		return p.syncLabel(ctx)
	case r.Current == nil || r.Current.Verdict == verdictPassed && (r.PassedPlanRevision != p.view.Revision || r.Current.Record.SwitchKey != p.view.Key):
		basis := basisInitial
		if r.Current != nil {
			basis = basisPlanChange
		}
		return p.startOrWait(ctx, basis)
	case r.Current.Verdict == verdictAbandoned:
		// The run's suite revision was superseded while its attempts died: it never finishes, so a new one starts.
		return p.startOrWait(ctx, basisSuperseded)
	case r.Current.Verdict == verdictPassed && p.hasNewRepair(r.Current):
		// A feature merge with a Verify pass that the passed candidate does not contain voids the pass (PIP-3).
		return p.startOrWait(ctx, basisFeatureMerge)
	case r.Current.Verdict == verdictRunning:
		return p.poll(ctx)
	case r.Current.Verdict == verdictFailed:
		return p.afterFailure(ctx)
	}
	// Passed at the current plan revision with no new repair (e). The pass is observed once per run, and only while it
	// stands; until then the feature stays open on the poll.
	run := r.Current
	from := r.State
	restored := from == stateWaiting
	if restored {
		// A start for a plan or key change waited (plan not ready, candidate, admission, suite, intent) and the plan
		// came back to the revision this run passed for: the pass is the feature's state again (PIP-3).
		r.State = statePassed
	}
	// The episodes belonged to a start that the revert ended, whatever the row's state: a refused replan start can
	// leave an unpaged admission episode on a passed row, and it must not page a later, unrelated refusal at once.
	r.CandidateWait, r.AdmissionWait = nil, nil
	restoreRecord := func(stands bool) {
		if !restored {
			return
		}
		var extra map[string]string
		if !stands {
			extra = map[string]string{attrWaitReason: r.WaitReason}
		}
		p.record(from, basisPassRestored, run, extra)
	}
	stands, err := p.passStands(ctx, run)
	if err != nil {
		return err
	}
	if r.ObservedRun == run.RunID {
		// Observed already: never again for this run. A pass that no longer stands stays in the open set so it is
		// looked at again; one that stands leaves it (PIP-3, INT-9).
		if stands {
			p.remove = true
			r.WaitReason = ""
		} else {
			p.keepPassOpen(run)
		}
		restoreRecord(stands)
		return p.syncLabel(ctx)
	}
	if stands {
		p.observePass(run)
		r.WaitReason = ""
	} else {
		p.keepPassOpen(run)
	}
	restoreRecord(stands)
	return p.syncLabel(ctx)
}

// passStands says the run's pass is good now: it is for the plan and the approved scenarios in force, the plan is
// ready, no repair is waiting and the live intent still is the one the run was pinned to (PIP-3, INT-9, SEC-10). The
// live intent is read here only when every other condition holds, and not again if the intent reset (step 3) already
// read it in this pass; keepPassOpen's wait reason depends on whether it was read.
func (p *pass) passStands(ctx context.Context, run *runRow) (bool, error) {
	if !p.ready || p.view.Repo != p.repo || p.view.Number != p.number || run.PlanRevision != p.view.Revision || run.Record.SwitchKey != p.view.Key ||
		p.view.Intent == nil || run.Record.IntentRevision != p.view.Intent.Revision || p.hasNewRepair(run) {
		return false, nil
	}
	live, err := p.liveIntent(ctx)
	if err != nil {
		return false, err
	}
	return !live.Pending && live.Approved == run.Record.IntentRevision, nil
}

// liveIntent reads the intent in force once per pass.
func (p *pass) liveIntent(ctx context.Context) (holdout.IntentState, error) {
	if p.live == nil {
		cur, err := p.s.d.Intents.Current(ctx, p.suite())
		if err != nil {
			return holdout.IntentState{}, fmt.Errorf("read live intent: %w", err)
		}
		p.live = &cur
	}
	return *p.live, nil
}

// observePass tells the observers of the run's pass, in the transaction that records it, and remembers the run.
func (p *pass) observePass(run *runRow) {
	p.remove = true
	p.observed = &PassObservation{
		Repo: p.repo, Node: p.node, Number: p.number, RunID: run.RunID, CandidateSHA: run.Record.CandidateSHA,
		PlanRevision: p.view.Revision, IntentRevision: run.Record.IntentRevision,
	}
	p.row.ObservedRun = run.RunID
}

// keepPassOpen keeps a pass that does not stand in the open set on the poll, with the reason in the row and no receipt.
// intent-not-approved covers no intent, a run pinned to an intent other than the view's, and a live intent that is
// pending or different.
func (p *pass) keepPassOpen(run *runRow) {
	reason := waitNotReady
	if p.view.Intent == nil || run.Record.IntentRevision != p.view.Intent.Revision ||
		p.live != nil && (p.live.Pending || p.live.Approved != run.Record.IntentRevision) {
		reason = waitIntent
	}
	p.row.WaitReason = reason
	p.after = p.now().Add(p.s.cfg.PollEvery)
}

// startOrWait starts a run when the plan is ready and says why not otherwise.
func (p *pass) startOrWait(ctx context.Context, basis string) error {
	if !p.ready {
		return p.wait(ctx, waitNotReady, nil)
	}
	return p.start(ctx, basis)
}

// leaveBlocked removes a blocked feature whose plan is not ready from the open set. No correction can start, but the
// capped note that failed() may have deferred behind a failed status read is posted first; the row stays in the open
// set until a status read succeeds.
func (p *pass) leaveBlocked(ctx context.Context) error {
	r := &p.row
	st, err := p.suiteStatus(ctx)
	if err != nil {
		p.s.d.Logger.WarnContext(ctx, "acceptance_suite_cap_note_deferred", "issue", p.number, "class", statusErrClass(err))
		p.remove = false
		p.after = p.now().Add(p.s.cfg.PollEvery)
		return p.syncLabel(ctx)
	}
	if st.Head == r.Pinned && st.AtLimit {
		if nerr := p.noteSuiteCap(ctx, st, capBlocked, false); nerr != nil {
			return nerr
		}
	}
	p.remove = true
	return p.syncLabel(ctx)
}

// afterFailure is cases (c) and (d): a failed run, waiting for a repair that merged through Verify (repairing only) or
// for a corrected suite (both).
func (p *pass) afterFailure(ctx context.Context) error {
	r := &p.row
	run := r.Current
	if r.State == stateBlocked && r.Pinned == "" {
		p.remove = true
		return p.syncLabel(ctx)
	}
	if !p.ready {
		if r.State == stateBlocked {
			return p.leaveBlocked(ctx)
		}
		p.after = p.now().Add(p.s.cfg.PollEvery)
		return p.syncLabel(ctx)
	}
	st, err := p.suiteStatus(ctx)
	if err != nil {
		return err
	}
	if r.Pinned != "" && st.Head == r.Pinned && st.AtLimit {
		// The correction route is closed: the pinned head failed and the suite cannot take a successor. A frozen head
		// stays eligible for retries, so nothing waits and nobody is paged, but the owner is told (PIP-15, INT-9).
		c := capRepairing
		if r.State == stateBlocked {
			c = capBlocked
		}
		if nerr := p.noteSuiteCap(ctx, st, c, false); nerr != nil {
			return nerr
		}
	}
	correction := r.Pinned != "" && st.Head != r.Pinned && st.Eligible && p.view.Intent.Revision == run.Record.IntentRevision
	repair := r.State == stateRepairing && p.hasNewRepair(run)
	switch {
	case correction:
		return p.start(ctx, basisSuiteCorrection)
	case r.State == stateRepairing && r.Pinned != "" && st.Head != r.Pinned && !st.Eligible:
		// A correction is proposed and not reviewed yet: no run starts.
		return p.wait(ctx, waitSuiteNotElig, st.Blocking)
	case repair:
		basis := basisRepair
		if p.view.Revision != run.PlanRevision {
			basis = basisPlanChange // a replan during the repair: the rerun is a plan change
		}
		return p.start(ctx, basis)
	}
	if r.State == stateBlocked {
		p.remove = true
	} else {
		r.WaitReason = waitAwaitingRepair
		p.after = p.now().Add(p.s.cfg.PollEvery)
	}
	return p.syncLabel(ctx)
}

// hasNewRepair says a merge with a Verify pass is attributed to the feature that the failed run did not contain: a
// repair merged through Verify. A merge with no feature never gets here (PIP-15).
func (p *pass) hasNewRepair(run *runRow) bool {
	for _, c := range p.contains {
		if !slices.Contains(run.Contains, c) {
			return true
		}
	}
	return false
}

// wait records why the feature cannot move yet. The state changes to waiting only when no run is in the way.
func (p *pass) wait(ctx context.Context, reason string, blocking []string) error {
	r := &p.row
	from := r.State
	// A reason held on a passed row was set by keepPassOpen, which posts no receipt and changes no state.
	announce := r.WaitReason != reason || r.State == statePassed
	if r.State != stateBlocked {
		r.WaitReason = reason
	}
	if r.Current == nil || r.Current.Verdict == verdictPassed || r.Current.Verdict == verdictAbandoned {
		r.State = stateWaiting
	}
	p.after = p.now().Add(p.s.cfg.PollEvery)
	if announce && reason != waitNotReady && reason != waitSuiteCapped { // the capped receipt is posted by noteSuiteCap
		if err := p.s.postReceipt(ctx, p.repo, p.number, p.scope(), "wait-"+reason, renderWait(reason, blocking, p.scope(), "wait-"+reason)); err != nil {
			return err
		}
	}
	if from != r.State {
		p.record(from, "waiting", r.Current, map[string]string{attrWaitReason: reason})
	}
	return p.syncLabel(ctx)
}

// waitSuite is the wait for a suite that is not eligible after a status read. A suite stuck at its revision limit
// pages the owner and posts the receipt that names the raise (PIP-15, INT-9, P6); any other suite waits as before.
func (p *pass) waitSuite(ctx context.Context, st holdout.SuiteStatus) error {
	if st.Stuck() {
		if err := p.noteSuiteCap(ctx, st, capWait, true); err != nil {
			return err
		}
		return p.wait(ctx, waitSuiteCapped, nil)
	}
	return p.wait(ctx, waitSuiteNotElig, st.Blocking)
}

// statusErrClass is a fixed class for a failed status read, safe to log: never the error text.
func statusErrClass(err error) string {
	switch {
	case errors.Is(err, holdout.ErrDenied):
		return "denied"
	case errors.Is(err, holdout.ErrIntentUnavailable):
		return "intent-unavailable"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	default:
		return "other"
	}
}

// noteSuiteCap tells the owner a suite holds its revision limit. With page it also pages the owner once per limit
// (one audit record with it); the receipt is posted for every path, once per limit and context, because it is idempotent by marker
// (PIP-15, INT-9, P6). At [holdout.MaxRevisions] the receipt carries no command: no raise exists.
func (p *pass) noteSuiteCap(ctx context.Context, st holdout.SuiteStatus, c capContext, page bool) error {
	r := &p.row
	level := strconv.Itoa(st.Limit)
	rev := ""
	if st.Limit < holdout.MaxRevisions {
		rev = suitecap.Revision(p.node, p.suite(), st.Limit)
	}
	key := "acceptance-page:suite-capped:" + p.scope() + ":" + level
	if page && !slices.Contains(r.Paged, key) {
		if _, err := p.s.guard(ctx); err != nil {
			return err
		}
		pg := Page{Key: key, Repo: p.repo, Issue: p.number, Feature: p.node, Reason: ReasonSuiteCapped}
		if err := p.s.d.Pager.Page(ctx, pg); err != nil {
			return fmt.Errorf("page the owner: %w", err)
		}
		r.Paged = append(r.Paged, key)
		if n := len(r.Paged) - maxPaged; n > 0 {
			r.Paged = slices.Clone(r.Paged[n:])
		}
		p.record(r.State, basisSuiteCapped, r.Current, map[string]string{"limit": level})
	}
	// The receipt is posted once per limit and context: the key is recorded in the pass that commits it, so an uncommitted pass
	// posts again and the marker de-duplicates it, and later passes at this limit skip the forge read.
	noted := "acceptance-note:suite-capped:" + p.scope() + ":" + level + ":" + c.String()
	if slices.Contains(r.Paged, noted) {
		return nil
	}
	event := "suite-capped-" + c.String() + "-" + level
	if err := p.s.postReceipt(ctx, p.repo, p.number, p.scope(), event, renderSuiteCapped(c, st.Limit, rev, st.Blocking, p.scope(), event)); err != nil {
		return err
	}
	r.Paged = append(r.Paged, noted)
	if n := len(r.Paged) - maxPaged; n > 0 {
		r.Paged = slices.Clone(r.Paged[n:])
	}
	return nil
}

// attrWaitReason is the audit attribute that names a wait reason.
const attrWaitReason = "wait_reason"

// candidateWait is the wait for a candidate, bounded (PIP-15, P6). The first unavailable answer starts an episode;
// once it has lasted CandidateWait the owner is paged once, with one receipt and one audit record. The page does not
// block: the feature keeps waiting and the run starts when a candidate qualifies. The halt rule comes first, so a
// halted installation defers without a page. The page is idempotent by its key (the episode's start), the receipt's
// marker and the persisted Paged flag.
func (p *pass) candidateWait(ctx context.Context) error {
	r := &p.row
	now := p.now()
	set := mergeSetDigest(p.contains)
	if r.CandidateWait == nil || r.CandidateWait.Set != set {
		// An episode is bound to the merge set: a change in what the candidate must contain starts a fresh one.
		r.CandidateWait = &candidateWait{Since: now.UTC().Format(time.RFC3339Nano), Set: set}
	}
	cw := r.CandidateWait
	since, err := time.Parse(time.RFC3339Nano, cw.Since)
	if err != nil {
		return fmt.Errorf("read the candidate wait start: %w", err)
	}
	if !cw.Paged && !now.Before(since.Add(p.s.cfg.CandidateWait)) {
		if _, err := p.s.guard(ctx); err != nil {
			return err
		}
		nanos := strconv.FormatInt(since.UnixNano(), 10)
		pg := Page{Key: "acceptance-page:candidate-unavailable:" + p.scope() + ":" + nanos, Repo: p.repo, Issue: p.number, Feature: p.node, Reason: ReasonCandidateUnavailable}
		if err := p.s.d.Pager.Page(ctx, pg); err != nil {
			return fmt.Errorf("page the owner: %w", err)
		}
		if err := p.s.postReceipt(ctx, p.repo, p.number, p.scope(), eventCandidatePagedPrefix+nanos, renderCandidatePaged()); err != nil {
			return err
		}
		cw.Paged = true
		p.record(r.State, basisCandidateWaitPaged, nil, map[string]string{attrWaitReason: waitCandidate, "waiting_since": cw.Since})
		p.s.d.Logger.WarnContext(ctx, "acceptance_candidate_wait_paged", "issue", p.number)
	}
	return p.wait(ctx, waitCandidate, nil)
}

// grantNotAdmitted handles a refused admission of a run that would start through grant (PIP-15, P6). A halt-caused
// refusal is the plain deferral: no episode and nothing written. Any other refusal starts or continues an episode that
// is persisted, so the pass commits as an ordinary wait, including whatever it decided before admission. Once the
// episode has lasted AdmissionWait the owner is paged once, with one receipt and one audit record; the page does not
// block and the run starts when admission succeeds. The one guard reads the halt revision with no I/O between it and the
// page, and a different revision restarts the clock of an unpaged episode only. A paged episode with no refusal for more
// than AdmissionWait starts a fresh one, so a later wedge pages again. The page is idempotent by its key (the
// episode's start), the receipt's marker and the persisted Paged flag.
func (p *pass) grantNotAdmitted(ctx context.Context, err error) error {
	if errors.Is(err, loop.ErrHalted) {
		return err
	}
	rev, gerr := p.s.guard(ctx)
	if gerr != nil {
		return gerr
	}
	now := p.now()
	r := &p.row
	stamp := now.UTC().Format(time.RFC3339Nano)
	restart := r.AdmissionWait == nil || (r.AdmissionWait.Halt != rev && !r.AdmissionWait.Paged)
	if !restart && r.AdmissionWait.Paged {
		last, lerr := time.Parse(time.RFC3339Nano, cmp.Or(r.AdmissionWait.LastRefused, r.AdmissionWait.Since))
		if lerr != nil {
			return fmt.Errorf("read the admission wait's last refusal: %w", lerr)
		}
		restart = now.Sub(last) > p.s.cfg.AdmissionWait // a paged episode with no refusal for the bound is over
	}
	switch {
	case restart:
		r.AdmissionWait = &admissionWait{Since: stamp, Halt: rev}
	case r.AdmissionWait.Halt != rev:
		r.AdmissionWait.Halt = rev
	}
	aw := r.AdmissionWait
	since, perr := time.Parse(time.RFC3339Nano, aw.Since)
	if perr != nil {
		return fmt.Errorf("read the admission wait start: %w", perr)
	}
	p.after = now.Add(p.s.cfg.PollEvery)
	switch {
	case !aw.Paged && !now.Before(since.Add(p.s.cfg.AdmissionWait)):
		if err := p.pageAdmissionWedged(ctx, aw, since); err != nil {
			return err
		}
	case aw.Paged:
		p.applyAdmissionWaitState()
	}
	if aw.Paged {
		// Kept only while paged, so an unpaged refused pass that continues the episode (same halt revision) leaves the row unchanged; the gap rule reads it only then.
		aw.LastRefused = stamp
	}
	return p.syncLabel(ctx)
}

// pageAdmissionWedged pages the owner for an admission-wait episode, posts the receipt and marks the episode paged. The
// audit record follows the state change so its Target is the committed state.
func (p *pass) pageAdmissionWedged(ctx context.Context, aw *admissionWait, since time.Time) error {
	nanos := strconv.FormatInt(since.UnixNano(), 10)
	pg := Page{Key: "acceptance-page:admission-wedged:" + p.scope() + ":" + nanos, Repo: p.repo, Issue: p.number, Feature: p.node, Reason: ReasonAdmissionWedged}
	if err := p.s.d.Pager.Page(ctx, pg); err != nil {
		return fmt.Errorf("page the owner: %w", err)
	}
	if err := p.s.postReceipt(ctx, p.repo, p.number, p.scope(), eventAdmissionPagedPrefix+nanos, renderAdmissionPaged()); err != nil {
		return err
	}
	from := p.row.State
	aw.Paged = true
	p.applyAdmissionWaitState()
	p.record(from, basisAdmissionWedged, nil, map[string]string{attrWaitReason: p.row.WaitReason, "waiting_since": aw.Since})
	p.s.d.Logger.WarnContext(ctx, "acceptance_admission_wedged", "issue", p.number)
	return nil
}

// applyAdmissionWaitState is wait()'s state rules without its receipt: the reason is awaiting-runner unless the feature
// is blocked, and the state is waiting when no run is in the way.
func (p *pass) applyAdmissionWaitState() {
	r := &p.row
	if r.State != stateBlocked {
		r.WaitReason = waitAwaitingRunner
	}
	if r.Current == nil || r.Current.Verdict == verdictPassed || r.Current.Verdict == verdictAbandoned {
		r.State = stateWaiting
	}
}

// labelState is the state the label shows: a pass that does not stand is withheld, so it reads waiting (PIP-3).
func labelState(r *featureRow) string {
	if r.State == statePassed && r.WaitReason != "" {
		return stateWaiting
	}
	return r.State
}

// withheldReason is why a passed row's pass is not for the current view, or "" when it is: the wait reason set by
// keepPassOpen, else the plan or key change, else a repair the pass does not contain.
func (p *pass) withheldReason() string {
	r := &p.row
	if r.State != statePassed {
		return ""
	}
	if r.WaitReason != "" {
		return r.WaitReason
	}
	if r.Current == nil {
		return ""
	}
	if r.PassedPlanRevision != p.view.Revision || r.Current.Record.SwitchKey != p.view.Key {
		return basisPlanChange
	}
	if p.hasNewRepair(r.Current) {
		return basisFeatureMerge
	}
	if p.view.Intent != nil && r.Current.Record.IntentRevision != p.view.Intent.Revision {
		return waitIntent
	}
	return ""
}

// labelState is the state the label shows for the pass: a passed row whose pass is withheld reads waiting (PIP-3).
func (p *pass) labelState() string {
	if !p.viewRead {
		return labelState(&p.row)
	}
	if p.withheldReason() != "" {
		return stateWaiting
	}
	return p.row.State
}

// syncLabel sets the acceptance label. A move between passed and waiting that no state change in this pass explains
// gets its own audit record, so the label never changes without one (AGT-6, NFR-4). The flip is decided from the
// label state stored on the row (Shown), which commits in the same transaction as its record. The forge label is only
// a projection: a label edit by a person neither adds nor suppresses a record (SEC-1). The stored decision never
// changes without a record committed alongside it. The label is written before the commit, so it can briefly show an
// uncommitted decision until the next pass sets it back.
func (p *pass) syncLabel(ctx context.Context) error {
	if !p.held.exists && p.rowUnchanged() {
		return nil // nothing was ever decided: no label either
	}
	want := p.labelState()
	prev := p.row.Shown
	if prev == "" {
		prev = p.startState // a legacy row's label was its state
	}
	if p.startState == statePassed && p.row.State == statePassed && !p.stateChanged && prev != want {
		switch {
		case prev == stateWaiting && want == statePassed:
			p.record(statePassed, basisPassStands, p.row.Current, nil)
		case prev == statePassed && want == stateWaiting:
			p.record(statePassed, basisPassWithheld, p.row.Current, map[string]string{attrWaitReason: p.withheldReason()})
		}
	}
	p.row.Shown = want
	return p.s.setLabel(ctx, p.repo, p.issue, want)
}

func (p *pass) rowUnchanged() bool {
	now, err := json.Marshal(p.row)
	return err == nil && bytes.Equal(now, p.before)
}

// grantWait maps the holdout store's refusal of a grant to a wait reason.
func grantWait(err error) (string, bool) {
	switch {
	case errors.Is(err, holdout.ErrNotAttested):
		return waitNotAttested, true
	case errors.Is(err, holdout.ErrStaleIntent), errors.Is(err, holdout.ErrIntentPending):
		return waitIntent, true
	case errors.Is(err, holdout.ErrState):
		return waitSuiteNotElig, true
	}
	return "", false
}

func validSHA(s string) bool {
	return (len(s) == 40 || len(s) == 64) && isLowerHex(s)
}

func validDigest(s string) bool {
	h, ok := strings.CutPrefix(s, "sha256:")
	return ok && len(h) == 64 && isLowerHex(h)
}

func isLowerHex(s string) bool {
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// start is step 5: pick the run ID, find the run if a crash already granted it, and otherwise pick the candidate, issue
// the grant and dispatch the runner.
func (p *pass) start(ctx context.Context, basis string) error {
	r := &p.row
	if p.view.Intent == nil {
		return p.wait(ctx, waitNotReady, nil) // fail closed: nothing below may dereference a missing intent
	}
	// A row adopts a new intent revision only through the reset (INT-9, SEC-10): a view ahead of the row waits for it.
	if r.IntentRevision != "" && r.IntentRevision != p.view.Intent.Revision {
		return p.wait(ctx, waitIntent, nil)
	}
	st, err := p.suiteStatus(ctx)
	if err != nil {
		return err
	}
	if !st.Eligible {
		return p.waitSuite(ctx, st)
	}
	if st.HeadNumber < 1 {
		return errors.New("acceptance: suite status without a head number")
	}
	cred, err := p.credential(ctx)
	if err != nil {
		return err
	}
	seq := r.Seq + 1
	runID := runIDOf(p.node, p.view.Revision, st.HeadNumber, seq, p.contains)
	res, err := p.s.d.Holdouts.RunResult(ctx, cred, runID)
	var run runRow
	var adopted *holdout.RunResult
	switch {
	case errors.Is(err, holdout.ErrNotFound):
		run, err = p.grant(ctx, basis, runID, st)
		if err != nil || run.RunID == "" {
			return err // a wait, or a failure
		}
	case err != nil:
		return fmt.Errorf("read the run: %w", err)
	default:
		// The run exists: a crash came after the grant. Adopt it; never ask for another candidate or grant.
		if len(res.Attempts) == 0 {
			return errors.New("acceptance: a run with no attempts")
		}
		if res.Record.SuiteRevision != st.Head {
			// The run ID hashes the head's number, so a record for another revision means a corrupt store: fail closed.
			return fmt.Errorf("%w: run %s records a suite revision other than the head", ErrCorrupt, runID)
		}
		adopted = &res
		run = p.adopt(basis, &res)
	}
	if err := p.dispatchJob(ctx, &run, adopted); err != nil {
		return err
	}
	from := r.State
	// An INT-9 rerun links to the run it corrects. Only public IDs are kept: the correction's reason is private.
	var note *correctionNote
	var extra map[string]string
	if basis == basisSuiteCorrection && r.Current != nil {
		note = &correctionNote{Run: r.Current.RunID, Number: r.Current.SuiteNumber, Allowed: p.s.cfg.MaxRefunds}
		switch {
		case !r.Current.Charged || slices.Contains(r.Refunded, r.Current.RunID):
			note.Refund, note.Used = refundNotCharged, len(r.Refunded)
		case len(r.Refunded) < p.s.cfg.MaxRefunds:
			// A bounded refund per approved intent revision: past it the round counts, so a fail, correct, fail loop
			// reaches the repair cap and pages the owner (PIP-15, INT-9, P6).
			r.Repairs = max(r.Repairs-1, 0)
			r.Refunded = append(r.Refunded, r.Current.RunID)
			if n := len(r.Refunded) - maxRefunds; n > 0 {
				r.Refunded = slices.Clone(r.Refunded[n:]) // defensive: MaxRefunds is at most maxRefunds
			}
			note.Refund, note.Used = refundRefunded, len(r.Refunded)
		default:
			note.Refund, note.Used = refundAllowanceUsed, len(r.Refunded)
		}
		extra = map[string]string{
			"corrects_run":          note.Run,
			"replaced_revision":     string(r.Current.Record.SuiteRevision),
			"replaced_suite_number": strconv.Itoa(note.Number),
			"refund":                note.Refund,
			"refunds_used":          strconv.Itoa(note.Used),
			"refunds_allowed":       strconv.Itoa(note.Allowed),
		}
	}
	run.Seq, run.SuiteNumber = seq, st.HeadNumber
	r.archive()
	r.Seq = seq
	r.Current = &run
	r.State, r.WaitReason = stateRunning, ""
	r.CandidateWait = nil
	r.AdmissionWait = nil
	r.IntentRevision = p.view.Intent.Revision
	p.record(from, basis, r.Current, extra)
	if err := p.s.postReceipt(ctx, p.repo, p.number, run.RunID, "running", renderRunning(r.Current, false, note)); err != nil {
		return err
	}
	if adopted != nil && adopted.Final {
		return p.finalize(ctx, *adopted)
	}
	p.after = p.afterOf(run.ExpiresAt, adopted)
	return p.syncLabel(ctx)
}

// grant picks the candidate and issues attempt 1. A zero run with a nil error means the feature waits.
func (p *pass) grant(ctx context.Context, basis, runID string, st holdout.SuiteStatus) (runRow, error) {
	if p.view.Intent == nil {
		return runRow{}, p.wait(ctx, waitNotReady, nil)
	}
	if err := p.admit(ctx); err != nil {
		return runRow{}, p.grantNotAdmitted(ctx, err)
	}
	cred, err := p.credential(ctx)
	if err != nil {
		return runRow{}, err
	}
	cand, err := p.s.d.Candidates.Candidate(ctx, CandidateRequest{Repo: p.repo, Contains: slices.Clone(p.contains), SwitchKey: p.view.Key})
	if errors.Is(err, ErrCandidateUnavailable) {
		return runRow{}, p.candidateWait(ctx)
	}
	if err != nil {
		return runRow{}, fmt.Errorf("pick the candidate: %w", err)
	}
	if !validSHA(cand.SHA) || !validDigest(cand.ArtifactDigest) || !validDigest(cand.SwitchConfigDigest) {
		return runRow{}, ErrBadCandidate
	}
	// Bind the config text to its digest, its SHA and the feature key before any grant: the holdout store persists
	// the text and pins the key, so a candidate that names one config and carries another must never be granted
	// (PIP-3, SEC-10).
	cfg, err := ParseSwitchConfig(cand.SwitchConfig)
	if err != nil || SwitchConfigDigest(cand.SwitchConfig) != cand.SwitchConfigDigest || cfg.SHA != cand.SHA || cfg.Feature != p.view.Key {
		return runRow{}, ErrBadCandidate
	}
	p.row.CandidateWait = nil // a candidate was found: the next unavailable answer starts a fresh episode
	haltRev, gerr := p.s.guard(ctx)
	if gerr != nil {
		return runRow{}, gerr
	}
	rr := holdout.RunRecord{
		RunID: runID, Suite: p.suite(), SuiteRevision: st.Head, IntentRevision: p.view.Intent.Revision,
		CandidateSHA: cand.SHA, ArtifactDigest: cand.ArtifactDigest, SwitchConfigDigest: cand.SwitchConfigDigest,
		SwitchKey: p.view.Key, SwitchConfig: cand.SwitchConfig, Assignment: assignmentOf(runID, 1),
	}
	g, err := p.s.d.Holdouts.IssueGrant(ctx, cred, rr)
	if reason, ok := grantWait(err); ok {
		return runRow{}, p.wait(ctx, reason, nil)
	}
	if err != nil {
		return runRow{}, fmt.Errorf("issue the grant: %w", err)
	}
	return runRow{
		RunID: runID, Basis: basis, Record: recordRowOf(rr), PlanRevision: p.view.Revision, Contains: slices.Clone(p.contains),
		Attempt: g.Attempt, Assignment: rr.Assignment, ExpiresAt: g.ExpiresAt.UTC().Format(time.RFC3339Nano),
		Verdict: verdictRunning, GrantHalt: haltRev,
	}, nil
}

// admit asks whether a runner could start now, before a grant is issued. A refusal is returned as the deferred
// RetryError, which counts no attempt: the retry path rolls the pass back and the feature is read again later (P6).
// The grant path turns a non-halt refusal into an episode (see grantNotAdmitted).
//
// A pass holds at most one reservation: a second call in the same pass (a retry that abandons its run and starts a new
// one) reuses it. The pass releases it when it ends (see releaseAdmission).
func (p *pass) admit(ctx context.Context) error {
	if p.release != nil {
		return nil
	}
	release, err := p.s.d.Admission.Admit(ctx)
	if err != nil {
		return &loop.RetryError{After: p.s.cfg.PollEvery, Deferred: true, Err: errors.Join(ErrNotAdmitted, err)}
	}
	p.release = release
	p.row.AdmissionWait = nil
	return nil
}

// releaseAdmission gives the pass's reservation back, if it holds one. It runs when the pass ends on every path.
func (p *pass) releaseAdmission() {
	if p.release != nil {
		p.release()
		p.release = nil
	}
}

// adopt builds the row's run from a run the holdout store already holds.
func (p *pass) adopt(basis string, res *holdout.RunResult) runRow {
	run := runRow{
		RunID: res.Record.RunID, Basis: basis, Record: recordRowOf(res.Record), PlanRevision: p.view.Revision,
		Contains: slices.Clone(p.contains), Verdict: verdictRunning,
	}
	if n := len(res.Attempts); n > 0 {
		a := res.Attempts[n-1]
		run.Attempt, run.Assignment, run.ExpiresAt = a.Number, a.Assignment, a.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return run
}

// dispatchJob hands the current attempt to a runner. An adopted attempt that was opened, recorded or released is not
// sent here (the dispatcher is idempotent anyway). An unopened attempt is also sent again on every later pass, see
// [pass.redispatch].
func (p *pass) dispatchJob(ctx context.Context, run *runRow, adopted *holdout.RunResult) error {
	if adopted != nil {
		a := adopted.Attempts[len(adopted.Attempts)-1]
		if a.Opened || a.Recorded || a.Released != "" || adopted.Final {
			run.Dispatched = true
			return nil
		}
	}
	if _, err := p.s.guard(ctx); err != nil {
		return err
	}
	if err := p.s.d.Dispatcher.Dispatch(ctx, p.jobOf(run)); err != nil {
		return fmt.Errorf("dispatch the runner: %w", err)
	}
	run.Dispatched = true
	return nil
}

func (p *pass) jobOf(run *runRow) Job {
	return Job{
		RunID: run.RunID, Attempt: run.Attempt, Assignment: run.Assignment, Repo: p.repo, Issue: p.number,
		SwitchKey: run.Record.SwitchKey, CandidateSHA: run.Record.CandidateSHA, ArtifactDigest: run.Record.ArtifactDigest,
		SwitchConfigDigest: run.Record.SwitchConfigDigest,
	}
}

// afterOf is when a running run needs a look: an opened attempt when its report deadline passes, and an unopened one
// when its grant expires or at the next poll, whichever is first (see [pass.nextLook]).
func (p *pass) afterOf(expires string, res *holdout.RunResult) time.Time {
	if res != nil && len(res.Attempts) > 0 {
		a := res.Attempts[len(res.Attempts)-1]
		if a.Released != "" {
			// A released attempt is dead: the next pass runs retryOrBlock, which applies its own backoff.
			return p.now()
		}
		if a.Opened && !a.ReportBy.IsZero() {
			return a.ReportBy
		}
	}
	poll := p.now().Add(p.s.cfg.PollEvery)
	if t, err := time.Parse(time.RFC3339Nano, expires); err == nil && t.Before(poll) {
		return t
	}
	return poll
}

// nextLook is when an attempt that is neither dead nor decided needs a look: an opened one at its report deadline, an
// unopened one at the earlier of its grant's expiry and the next poll, because the unopened attempt is sent to the
// runner again on every pass (PIP-15, P6).
func (p *pass) nextLook(att holdout.AttemptResult) time.Time {
	if att.Opened && !att.ReportBy.IsZero() {
		return att.ReportBy
	}
	poll := p.now().Add(p.s.cfg.PollEvery)
	if att.ExpiresAt.Before(poll) {
		return att.ExpiresAt
	}
	return poll
}

// poll is step 6 for a run in flight.
func (p *pass) poll(ctx context.Context) error {
	run := p.row.Current
	cred, err := p.credential(ctx)
	if err != nil {
		return err
	}
	res, err := p.s.d.Holdouts.RunResult(ctx, cred, run.RunID)
	if err != nil {
		return fmt.Errorf("read the run: %w", err)
	}
	if res.Settleable {
		if _, gerr := p.s.guard(ctx); gerr != nil {
			return gerr
		}
		if res, err = p.s.d.Holdouts.SettleRun(ctx, cred, run.RunID); err != nil {
			return fmt.Errorf("settle the run: %w", err)
		}
	}
	return p.advance(ctx, res)
}

// advance applies a run result to a run in flight. A released or lapsed attempt goes to [pass.retryOrBlock]; an unopened
// current attempt is sent to the dispatcher again and looked at again within PollEvery (PIP-15, P6).
func (p *pass) advance(ctx context.Context, res holdout.RunResult) error {
	if res.Final {
		return p.finalize(ctx, res)
	}
	run := p.row.Current
	if len(res.Attempts) == 0 {
		return errors.New("acceptance: a run with no attempts")
	}
	cur := res.Attempts[len(res.Attempts)-1]
	now := p.now()
	// A released attempt will record nothing (the runner or the store ended it early), so it is dead at once instead
	// of at its grant or report deadline (PIP-15, P6).
	dead := cur.Released != "" || !cur.Opened && !now.Before(cur.ExpiresAt) || cur.Opened && !cur.Recorded && !now.Before(cur.ReportBy)
	if dead {
		return p.retryOrBlock(ctx, res)
	}
	if cur.Number != run.Attempt || !cur.Opened && !cur.Recorded && !run.Dispatched {
		// An earlier pass granted this attempt and failed before it recorded the row: finish that retry (PIP-15, P6).
		// The row holds no halt revision for it, so a halt that overlapped it cannot be told: it is charged.
		var extra map[string]string
		if cur.Number != run.Attempt {
			// The store holds a later attempt than the row names, so no attempt is credited: the halt revision the failed
			// pass read was not saved, and a halt cannot be placed before or after the earlier attempt's death. This fails
			// closed and can page the owner up to one attempt early per failed pass.
			// The count is of the attempts before the one this pass adopts, as retryOrBlock counts them.
			before := holdout.RunResult{Attempts: res.Attempts[:len(res.Attempts)-1]}
			var released holdout.ReleaseCause
			if len(res.Attempts) >= 2 {
				released = res.Attempts[len(res.Attempts)-2].Released
			}
			run.GrantHalt = ""
			extra = retryExtra(chargedAttempts(before, run.HaltFenced, p.s.cfg.MaxFencedAttempts), released, false)
		}
		return p.beginAttempt(ctx, run, cur, &res, extra)
	}
	if !cur.Opened && !cur.Recorded {
		// The pool's queue does not survive a fence, the end of Pool.Run or a restart, so an unopened current attempt is
		// sent again on every pass. The dispatcher is idempotent by (RunID, Attempt) (PIP-15, P6).
		if err := p.redispatch(ctx, run); err != nil {
			return err
		}
	}
	run.Attempt, run.Assignment, run.ExpiresAt = cur.Number, cur.Assignment, cur.ExpiresAt.UTC().Format(time.RFC3339Nano)
	p.after = p.nextLook(cur)
	p.row.WaitReason = ""
	return p.syncLabel(ctx)
}

// maxRetryBackoff caps the wait before the next attempt after a charged early release.
const maxRetryBackoff = time.Hour

// chargedAttempts counts the attempts of a run that use up MaxAttempts. Every attempt counts, except that, in attempt
// order, an attempt released fenced or numbered in haltFenced is skipped, until maxFenced attempts were skipped. Past
// that allowance they count too, so a loop of halts cannot hold a run open for ever (PIP-15, P6).
func chargedAttempts(res holdout.RunResult, haltFenced []int, maxFenced int) int {
	charged, skipped := 0, 0
	for i := range res.Attempts {
		a := &res.Attempts[i]
		if (a.Released == holdout.ReleaseFenced || slices.Contains(haltFenced, a.Number)) && skipped < maxFenced {
			skipped++
			continue
		}
		charged++
	}
	return charged
}

// backoffAfter is the wait after the charged-th charged attempt: base, doubled for each earlier charged attempt, at
// most an hour.
func backoffAfter(base time.Duration, charged int) time.Duration {
	d := base
	for i := 1; i < charged && d < maxRetryBackoff; i++ {
		d *= 2
	}
	return min(d, maxRetryBackoff)
}

// retryExtra is the attribute set of a runner-retry audit record.
func retryExtra(charged int, released holdout.ReleaseCause, haltCredited bool) map[string]string {
	extra := map[string]string{"charged": strconv.Itoa(charged)}
	if released != "" {
		extra["released"] = string(released)
	}
	if haltCredited {
		extra["halt_fenced"] = "true"
	}
	return extra
}

// successorPending reports whether the suite's head is a proposed successor of rev.
func (p *pass) successorPending(ctx context.Context, rev holdout.Revision) (holdout.SuiteStatus, bool, error) {
	st, err := p.suiteStatus(ctx)
	if err != nil {
		return st, false, err
	}
	return st, st.Head != rev && st.Status == holdout.StatusProposed && st.Parent == rev, nil
}

// retryDue is when the next attempt is due. A release for unavailability or pins backs off exponentially; while
// that backoff is still running, the second result is its end (and the caller waits), otherwise it is zero.
func (p *pass) retryDue(cur holdout.AttemptResult, charged int) (due, backoff time.Time) {
	due = dueAt(cur)
	if cur.Released == holdout.ReleaseUnavailable || cur.Released == holdout.ReleasePins {
		until := cur.ReleasedAt.Add(backoffAfter(p.s.cfg.RetryBackoff, charged))
		if p.now().Before(until) {
			return due, until
		}
		due = until
	}
	return due, time.Time{}
}

// retryOrBlock: the current attempt is dead (released early, never opened before its grant lapsed, or opened and never
// reported before its deadline). The run gets another attempt until MaxAttempts of them are charged, and then the owner
// is paged. The attempt count is the holdout store's, never the row's: a grant that an earlier pass made and did not
// record is counted (PIP-15). An attempt a halt overlapped (the halt revision moved since it was granted), or that
// was released fenced, is not charged, up to MaxFencedAttempts. An attempt released unavailable or for its pins is
// charged, but the next one waits an exponential backoff from the release, so a short outage does not use up the
// cap in seconds (P6).
func (p *pass) retryOrBlock(ctx context.Context, res holdout.RunResult) error {
	r := &p.row
	run := r.Current
	from := r.State
	cur := res.Attempts[len(res.Attempts)-1]
	last := cur.Number
	rev0, gerr := p.s.guard(ctx)
	if gerr != nil {
		return gerr
	}
	// Halt credit: a halt that came after the grant explains an attempt that never opened or never reported. A row
	// that holds no revision for the attempt (an adopted grant) is never credited: fail closed.
	haltCredited := cur.Released == "" && run.Attempt == last && run.GrantHalt != "" && rev0 != run.GrantHalt
	if haltCredited && !slices.Contains(run.HaltFenced, last) {
		run.HaltFenced = append(run.HaltFenced, last)
	}
	charged := chargedAttempts(res, run.HaltFenced, p.s.cfg.MaxFencedAttempts)
	extra := retryExtra(charged, cur.Released, haltCredited)
	if charged < p.s.cfg.MaxAttempts {
		due, backoff := p.retryDue(cur, charged)
		if !backoff.IsZero() {
			p.after = backoff
			return p.syncLabel(ctx)
		}
		next := last + 1
		// A proposed successor is the head (PIP-15, INT-9), so wait before taking a runner slot.
		if st, pending, err := p.successorPending(ctx, res.Record.SuiteRevision); err != nil {
			return err
		} else if pending {
			return p.waitSuite(ctx, st)
		}
		if err := p.admit(ctx); err != nil {
			return p.notAdmitted(ctx, run, next, due, extra, err)
		}
		cred, err := p.credential(ctx)
		if err != nil {
			return err
		}
		haltRev, gerr := p.s.guard(ctx)
		if gerr != nil {
			return gerr
		}
		rr := res.Record
		rr.Assignment = assignmentOf(run.RunID, next)
		g, err := p.s.d.Holdouts.IssueGrant(ctx, cred, rr)
		if errors.Is(err, holdout.ErrSuccessorPending) {
			// A proposed successor is the suite head: wait for its review (PIP-15, INT-9). Approval supersedes this revision, so a later grant is ErrState and the run is abandoned below; rejection makes it the head again and the run continues.
			return p.wait(ctx, waitSuiteNotElig, nil)
		}
		if errors.Is(err, holdout.ErrState) || errors.Is(err, holdout.ErrNotFound) {
			// The run's pinned suite revision is no longer usable (it is superseded, or gone): no attempt can ever
			// run it, so the run is abandoned and a new one starts on the current head (PIP-3, P6).
			run.Verdict = verdictAbandoned
			p.record(from, "run-abandoned", run, nil)
			return p.startOrWait(ctx, basisSuperseded)
		}
		if reason, ok := grantWait(err); ok {
			return p.wait(ctx, reason, nil)
		}
		if err != nil {
			return fmt.Errorf("issue the grant of the next attempt: %w", err)
		}
		run.GrantHalt = haltRev
		att := holdout.AttemptResult{Number: g.Attempt, Assignment: rr.Assignment, ExpiresAt: g.ExpiresAt}
		return p.beginAttempt(ctx, run, att, nil, extra)
	}
	run.Attempt = last
	pg := Page{Key: "acceptance-page:runner-unavailable:" + run.RunID, Repo: p.repo, Issue: p.number, Feature: p.node, Reason: ReasonRunnerUnavailable, RunRef: run.RunID}
	if err := p.s.d.Pager.Page(ctx, pg); err != nil {
		return fmt.Errorf("page the owner: %w", err)
	}
	r.State, r.WaitReason = stateBlocked, waitRunnerGone
	// The snapshot is deterministic (the attempt's own time), so a retried pass renders the same receipt (PIP-15, P6).
	r.RunnerBlock = &runnerBlock{RunID: run.RunID, Attempt: last, At: dueAt(cur).UTC().Format(time.RFC3339Nano), Repairs: r.Repairs}
	liftsLeft := max(p.s.cfg.MaxRunnerLifts-r.RunnerLifts, 0)
	rev := blockRevision(p.node, p.repo, p.number, *r.RunnerBlock)
	if err := p.s.postReceipt(ctx, p.repo, p.number, run.RunID, "blocked", renderRunnerGone(run, charged, rev, liftsLeft)); err != nil {
		return err
	}
	p.record(from, "runner-unavailable", run, extra)
	if liftsLeft > 0 {
		// Stays in the open set: the poll looks for evidence that a runner records again.
		p.after = p.now().Add(p.s.cfg.RunnerRecheck)
	} else {
		p.remove = true
	}
	return p.syncLabel(ctx)
}

// dueAt is the time a dead attempt died, from which the next attempt is due.
func dueAt(cur holdout.AttemptResult) time.Time {
	switch {
	case cur.Released != "" && !cur.ReleasedAt.IsZero():
		return cur.ReleasedAt
	case cur.Opened && !cur.ReportBy.IsZero():
		return cur.ReportBy
	}
	return cur.ExpiresAt
}

// notAdmitted handles a refused admission of a dead run's next attempt. Within AdmissionWait of the time the attempt
// was due, or while halted, it is the plain deferral. Past it, the retry has been refused for AdmissionWait because the
// pool is wedged (for example by workers held by adapters that ignore ctx) or starved under sustained load (admission is
// not FIFO), so the owner is paged once per waited-on attempt, one receipt is posted and the row is marked
// awaiting-runner. The run is not blocked and no attempt is charged: the retry goes ahead as soon as admission
// succeeds (PIP-15, P6). A halt-caused refusal never pages. The page is idempotent by its key (run and attempt) and by the persisted
// WedgePaged guard.
func (p *pass) notAdmitted(ctx context.Context, run *runRow, next int, due time.Time, extra map[string]string, err error) error {
	if errors.Is(err, loop.ErrHalted) || p.now().Before(due.Add(p.s.cfg.AdmissionWait)) {
		return err
	}
	if run.WedgePaged == next {
		// Already paged for this attempt. Closing and reopening the issue resets the wait reason, not this guard.
		p.row.WaitReason = waitAwaitingRunner
		p.after = p.now().Add(p.s.cfg.PollEvery)
		return p.syncLabel(ctx)
	}
	if _, gerr := p.s.guard(ctx); gerr != nil {
		return gerr
	}
	pg := Page{Key: "acceptance-page:admission-wedged:" + run.RunID + ":" + strconv.Itoa(next), Repo: p.repo, Issue: p.number, Feature: p.node, Reason: ReasonAdmissionWedged, RunRef: run.RunID}
	if perr := p.s.d.Pager.Page(ctx, pg); perr != nil {
		return fmt.Errorf("page the owner: %w", perr)
	}
	if rerr := p.s.postReceipt(ctx, p.repo, p.number, run.RunID, "awaiting-runner-"+strconv.Itoa(next), renderAwaitingRunner(run)); rerr != nil {
		return rerr
	}
	from := p.row.State
	run.WedgePaged = next
	p.row.WaitReason = waitAwaitingRunner
	attrs := maps.Clone(extra)
	if attrs == nil {
		attrs = map[string]string{}
	}
	attrs[attrWaitReason] = waitAwaitingRunner
	p.record(from, basisAdmissionWedged, run, attrs)
	p.s.d.Logger.WarnContext(ctx, "acceptance_admission_wedged", "run_id", run.RunID)
	p.after = p.now().Add(p.s.cfg.PollEvery)
	return p.syncLabel(ctx)
}

// redispatch sends the current, unopened attempt to the runner again. A halted installation, a closed pool or a full
// queue is a skip, not a failure: the next pass tries again at the next poll. It posts no receipt, records no audit
// record and never touches run.Dispatched, so a long halt costs nothing but the dispatcher's own idempotence.
func (p *pass) redispatch(ctx context.Context, run *runRow) error {
	if _, gerr := p.s.guard(ctx); gerr != nil {
		if deferred(gerr) {
			return nil
		}
		return gerr
	}
	err := p.s.d.Dispatcher.Dispatch(ctx, p.jobOf(run))
	if deferred(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("dispatch the runner: %w", err)
	}
	return nil
}

// deferred says err is a deferral that counts no attempt.
func deferred(err error) bool {
	var re *loop.RetryError
	return errors.As(err, &re) && re.Deferred
}

// beginAttempt finishes a retry: the row takes the attempt the holdout store holds, the runner is sent it, and the
// receipt, the audit record and the label follow. A fresh grant calls it with no result; a pass that finds an attempt
// an earlier pass granted and did not record calls it with the result, so an attempt already opened is not sent
// again. extra is public attributes for the audit record. Every effect is idempotent by run and attempt.
func (p *pass) beginAttempt(ctx context.Context, run *runRow, att holdout.AttemptResult, adopted *holdout.RunResult, extra map[string]string) error {
	r := &p.row
	from := r.State
	run.Attempt, run.Assignment, run.ExpiresAt = att.Number, att.Assignment, att.ExpiresAt.UTC().Format(time.RFC3339Nano)
	run.Dispatched = false
	if err := p.dispatchJob(ctx, run, adopted); err != nil {
		return err
	}
	r.State, r.WaitReason = stateRetrying, ""
	p.after = p.nextLook(att)
	if err := p.s.postReceipt(ctx, p.repo, p.number, run.RunID, "retry-"+strconv.Itoa(att.Number), renderRunning(run, true, nil)); err != nil {
		return err
	}
	p.record(from, "runner-retry", run, extra)
	return p.syncLabel(ctx)
}

// finalize records the final result of a run. The verdict is fixed here and never revised from a later read.
func (p *pass) finalize(ctx context.Context, res holdout.RunResult) error {
	if res.Passed {
		return p.passed(ctx, res)
	}
	return p.failed(ctx, res)
}

func (p *pass) passed(ctx context.Context, res holdout.RunResult) error {
	r := &p.row
	run := r.Current
	from := r.State
	run.Verdict = verdictPassed
	r.RunnerLifts = 0 // the feature's own run recorded an outcome: the lift allowance is per incident
	run.Results = run.Results[:0:0]
	for _, id := range res.Scenarios {
		run.Results = append(run.Results, ScenarioResult{ScenarioID: id, Passed: true})
	}
	r.State, r.WaitReason, r.PassedPlanRevision = statePassed, "", run.PlanRevision
	if err := p.s.postReceipt(ctx, p.repo, p.number, run.RunID, "passed", renderPassed(run)); err != nil {
		return err
	}
	if run.PlanRevision != p.view.Revision || run.Record.SwitchKey != p.view.Key || p.hasNewRepair(run) || p.view.Intent != nil && run.Record.IntentRevision != p.view.Intent.Revision {
		var extra map[string]string
		if w := p.withheldReason(); w != "" {
			extra = map[string]string{attrWaitReason: w}
		}
		p.record(from, "passed", run, extra)
		// The pass is for an older plan or intent, or a repair merged while it ran: the feature stays in the open set
		// and the next look runs the plan change or the rerun.
		p.after = p.now()
		return p.syncLabel(ctx)
	}
	stands, err := p.passStands(ctx, run)
	if err != nil {
		return err
	}
	var extra map[string]string
	if stands {
		p.observePass(run)
	} else {
		p.keepPassOpen(run)
		extra = map[string]string{attrWaitReason: r.WaitReason}
	}
	p.record(from, "passed", run, extra)
	return p.syncLabel(ctx)
}

func (p *pass) failed(ctx context.Context, res holdout.RunResult) error {
	r := &p.row
	run := r.Current
	from := r.State
	failed := res.FailedScenarios
	if len(failed) == 0 {
		failed = res.Scenarios // a legacy failure names none: every scenario counts as failed
	}
	run.Verdict = verdictFailed
	r.RunnerLifts = 0 // the feature's own run recorded an outcome: the lift allowance is per incident
	run.Results = run.Results[:0:0]
	for _, id := range res.Scenarios {
		x := ScenarioResult{ScenarioID: id, Passed: !slices.Contains(failed, id)}
		if !x.Passed {
			x.Symptom = res.Symptoms[id]
			if len(res.FailedScenarios) == 0 {
				x.Symptom = holdout.SymptomNotRun
			}
		}
		run.Results = append(run.Results, x)
	}
	r.Pinned = res.Revision
	// The Then text is public only when the view's intent is the one the run was pinned to: on a held row the view may
	// run ahead of the live intent, and its unconfirmed text must not reach a receipt or a repair (INT-9, SEC-10).
	var scenarios []specplan.Scenario
	if p.view.Intent != nil && p.view.Intent.Revision == run.Record.IntentRevision {
		scenarios = p.view.Intent.Scenarios
	}
	fbs := feedbackFor(run.RunID, run.Results, scenarios)
	attrs := map[string]string{"failed": strings.Join(failed, ",")}
	if r.Repairs < p.s.cfg.Repairs {
		if _, err := p.s.guard(ctx); err != nil {
			return err
		}
		req := RepairRequest{
			Key: "acceptance-repair:" + run.RunID, Repo: p.repo, Issue: p.number, Feature: p.node, Round: r.Repairs + 1,
			RunRef: run.RunID, Failures: fbs,
		}
		if err := p.s.d.Repairs.RequestRepair(ctx, req); err != nil {
			return fmt.Errorf("request the repair: %w", err)
		}
		r.Repairs++
		run.Charged = true
		r.State, r.WaitReason = stateRepairing, waitAwaitingRepair
		if err := p.s.postReceipt(ctx, p.repo, p.number, run.RunID, "failed", renderFailed(run, fbs, r.Repairs, p.s.cfg.Repairs)); err != nil {
			return err
		}
		attrs["repairs"] = strconv.Itoa(r.Repairs)
		p.record(from, "failed", run, attrs)
		p.after = p.now().Add(p.s.cfg.PollEvery)
		return p.syncLabel(ctx)
	}
	if _, err := p.s.guard(ctx); err != nil {
		return err
	}
	pg := Page{Key: "acceptance-page:" + run.RunID, Repo: p.repo, Issue: p.number, Feature: p.node, Reason: ReasonRepairCap, RunRef: run.RunID}
	allTimeouts := p.allTimeouts(run)
	if allTimeouts {
		pg.Detail = PageDetailAllTimeouts
	}
	if err := p.s.d.Pager.Page(ctx, pg); err != nil {
		return fmt.Errorf("page the owner: %w", err)
	}
	r.State, r.WaitReason = stateBlocked, waitRepairCap
	if err := p.s.postReceipt(ctx, p.repo, p.number, run.RunID, "blocked", renderBlocked(run, fbs, p.s.cfg.Repairs, allTimeouts)); err != nil {
		return err
	}
	attrs["repairs"] = strconv.Itoa(r.Repairs)
	p.record(from, "blocked", run, attrs)
	// The blocked feature's way out is an approval of the scenarios again, which needs a revision the suite may not be
	// able to take: say so (PIP-15, INT-9).
	// A failed status read must not stop the block, which is already paged and receipted: the feature stays in the
	// open set until a status read succeeds, and the note is posted then, even if the plan is no longer ready.
	st, serr := p.suiteStatus(ctx)
	switch {
	case serr != nil:
		p.s.d.Logger.WarnContext(ctx, "acceptance_suite_cap_note_deferred", "issue", p.number, "class", statusErrClass(serr))
		p.remove = false
		p.after = p.now().Add(p.s.cfg.PollEvery)
	default:
		if st.AtLimit && st.Head == run.Record.SuiteRevision {
			if err := p.noteSuiteCap(ctx, st, capBlocked, false); err != nil {
				return err
			}
		}
		p.remove = true
	}
	return p.syncLabel(ctx)
}

// allTimeouts says every failure that led to the repair cap was a scenario that did not finish in time, which is what a
// stalled test platform looks like from the candidate's side (PIP-15, P6). The prior runs are the failed, charged,
// unrefunded runs of the same intent; their number must equal the repairs charged, or the history is incomplete (it is
// bounded) and the answer is false. Every failed scenario of the prior runs and of run must have the timeout symptom,
// and there must be at least one.
func (p *pass) allTimeouts(run *runRow) bool {
	r := &p.row
	var prior []runRow
	for i := range r.History {
		if h := &r.History[i]; h.Verdict == verdictFailed && h.Charged && !slices.Contains(r.Refunded, h.RunID) && h.Record.IntentRevision == run.Record.IntentRevision {
			prior = append(prior, *h)
		}
	}
	if len(prior) != r.Repairs {
		return false
	}
	failedAny := false
	prior = append(prior, *run)
	for i := range prior {
		for _, x := range prior[i].Results {
			if x.Passed {
				continue
			}
			if x.Symptom != holdout.SymptomTimeout {
				return false
			}
			failedAny = true
		}
	}
	return failedAny
}

// record buffers a state-transition audit record for the feature (AGT-6). The record holds no private bundle bytes, but suite_revision and
// replaced_revision are factory-internal content addresses that no exporter may publish (SEC-11); suite_number is their
// public counterpart.
func (p *pass) record(from, basis string, run *runRow, extra map[string]string) {
	attrs := map[string]string{
		"from": from, attrBasis: basis, attrPlanRevision: p.view.Revision, "repairs": strconv.Itoa(p.row.Repairs),
	}
	if p.view.Intent != nil {
		attrs["intent_revision"] = p.view.Intent.Revision
	}
	if run != nil {
		attrs["run_id"] = run.RunID
		attrs["attempt"] = strconv.Itoa(run.Attempt)
		attrs["candidate"] = run.Record.CandidateSHA
		attrs["artifact"] = run.Record.ArtifactDigest
		attrs["switch_config"] = run.Record.SwitchConfigDigest
		attrs["suite_revision"] = string(run.Record.SuiteRevision)
		attrs["suite_number"] = strconv.Itoa(run.SuiteNumber)
		attrs["intent_revision"] = run.Record.IntentRevision
	}
	for k, v := range extra {
		attrs[k] = v
	}
	if from != p.row.State {
		p.stateChanged = true
	}
	p.audits = append(p.audits, audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: auditActorID},
		TemplateVersion: p.s.cfg.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectIssue, Repo: string(p.repo), ID: p.node},
		Action:          audit.ActionStateTransition,
		Target:          p.row.State,
		Outcome:         "ok",
		Attrs:           attrs,
	})
}

// finish returns the function the loop runs in its transaction: the compare-and-swap of the feature row, the open set,
// and the audit records, in that order.
func (p *pass) finish() func(ctx context.Context, tx store.Txn) error {
	now := p.now()
	return func(ctx context.Context, tx store.Txn) error {
		if p.parked {
			return p.putOpen(ctx, tx, now)
		}
		held, err := getRow(ctx, tx, featureRowID(p.node))
		if err != nil {
			return err
		}
		if held.version() != p.held.version() {
			return fmt.Errorf("%w: the acceptance row moved since it was read", store.ErrConflict)
		}
		if !p.rowUnchanged() {
			p.row.V = payloadVersion
			if gerr := putRow(ctx, tx, featureRowID(p.node), p.repo, p.row, held); gerr != nil {
				return gerr
			}
		}
		if gerr := p.putOpen(ctx, tx, now); gerr != nil {
			return gerr
		}
		if gerr := p.observe(ctx, tx); gerr != nil {
			return gerr
		}
		for i := range p.audits {
			if _, err = tx.Append(ctx, p.audits[i]); err != nil {
				return fmt.Errorf("append acceptance record: %w", err)
			}
		}
		return nil
	}
}

// observe tells the pass observers, after the feature and open-set rows and before the audit records. An error
// rolls the transaction back. One that wraps [ErrObserverDeferred] defers the re-read without counting an attempt:
// the feature stays as it was read, and the next re-read passes it again from the holdout store's final run.
func (p *pass) observe(ctx context.Context, tx store.Txn) error {
	if p.observed == nil {
		return nil
	}
	for _, o := range p.s.d.PassObservers {
		err := o.FeaturePassed(ctx, tx, *p.observed)
		switch {
		case errors.Is(err, ErrObserverDeferred):
			return &loop.RetryError{After: p.s.cfg.PollEvery, Deferred: true, Err: err}
		case err != nil:
			return fmt.Errorf("observe the pass: %w", err)
		}
	}
	return nil
}

// putOpen sets the feature's entry in the repository's open set, or removes it. The set is read again inside the
// transaction: merges add to it concurrently.
func (p *pass) putOpen(ctx context.Context, tx store.Txn, now time.Time) error {
	held, err := getRow(ctx, tx, openRowID(p.repo))
	if err != nil {
		return err
	}
	open, err := decodeOpen(held)
	if err != nil {
		return err
	}
	prev := slices.Clone(open.Entries)
	if p.remove {
		open.remove(p.number)
	} else {
		after := p.after
		if after.IsZero() {
			after = now.Add(p.s.cfg.PollEvery)
		}
		if !open.set(p.number, after) {
			p.s.d.Logger.WarnContext(ctx, "acceptance_open_set_full")
			return nil
		}
	}
	if slices.Equal(prev, open.Entries) {
		return nil
	}
	open.V = payloadVersion
	return putRow(ctx, tx, openRowID(p.repo), p.repo, open, held)
}

// unionInts is the sorted union of sets of numbers.
func unionInts(sets ...[]int) []int {
	u := slices.Concat(sets...)
	slices.Sort(u)
	return slices.Compact(u)
}
