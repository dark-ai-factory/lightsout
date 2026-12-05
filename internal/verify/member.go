// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Labels, one of which a pull request carries (PIP-1).
const (
	labelAdmitted           = "admitted"
	labelPending            = "pending"
	labelNeedsAuthorization = "needs-authorization"
	labelRetrying           = "retrying"
	labelBlocked            = "blocked"
	labelEjected            = "ejected"
	labelPassed             = "passed"
	labelMerged             = "merged"
)

func noAction(context.Context, store.Txn) error { return nil }

// work is what a pull request's re-read decided and the transaction applies. The forge writes (the check runs, the
// labels, the queue entry) are made before the transaction, and each is safe to repeat: the state the transaction
// writes says what was done, and a crash between the two is found again on the next re-read. The label is a
// convenience and the check run is the record (PIP-2): a label write that fails is logged and the row keeps the old
// label, so the next re-read tries it again, and it never blocks the verdict.
type work struct {
	repo  forge.RepoID
	pr    int
	next  prState
	base  store.Row
	audit []audit.Record
	// wake are the pull requests to wake, in order, before any row is written.
	wake []int
	// wakeRepo wakes the repository pass, which reads the rules again.
	wakeRepo bool
	// intent is set when the transaction authorizes the approvals and records the intent.
	intent *intentWork
	// policyRevision and installRevision are what the intent was decided under, re-checked in the transaction.
	policyRevision  string
	installRevision string
	// nsRecord is the non-switchable record of the intent's candidate, nsCandidate its SHA and nsRow the payload of
	// its row, which the intent transaction writes after the pull request row (PIP-9).
	nsRecord    *nonswitch.Record
	nsCandidate string
	nsRow       json.RawMessage
}

// nonswitchRecordOf is the non-switchable record of a declared change's evaluation, or nil.
func nonswitchRecordOf(c *collected) *nonswitch.Record {
	if c.in.Declared && c.in.Nonswitch != nil && c.in.Nonswitch.Record != nil {
		return c.in.Nonswitch.Record
	}
	return nil
}

// intentWork is what the intent transaction authorizes.
type intentWork struct {
	az       *authz.Authorizer
	requests []authz.Request
	used     []pendingApproval
}

// RereadPullRequest re-reads one pull request and returns the function the loop runs in its transaction. It does the
// admission, the enqueue of a factory pull request, and, for a member of an active merge group, the verdict and the
// two-phase pass (WI-18). It writes a success only through [Verifier.publishSuccess].
//
// Its forge writes are made from the row it read and are safe to repeat while the lease holds. It relies on the loop
// running at most one re-read of a pull request subject at a time (NFR-5), which also makes it the single writer of a
// non-failure verify run on the member's candidate as its verdict. The exception is another pull request's admission,
// which can write on its own head when that head equals a candidate the look's group listing does not yet show (the
// draft path has no shaIsCandidate recheck). The lease fences the store commit, not forge writes, so an overlap can
// supersede a success (republished on the next look) or land a stale success after a newer withdraw or revoke, which
// stands until a later look of the pull request, and nothing schedules one. See docs/design/verify.md.
func (v *Verifier) RereadPullRequest(ctx context.Context, repo forge.RepoID, number int) (func(ctx context.Context, tx store.Txn) error, error) {
	pr, err := v.d.Forge.GetPullRequest(ctx, repo, number)
	if err != nil {
		return nil, fmt.Errorf("get pull request %d: %w", number, err)
	}
	issue, err := v.d.Forge.GetIssue(ctx, repo, number)
	if err != nil {
		return nil, fmt.Errorf("get issue of pull request %d: %w", number, err)
	}
	info, err := v.d.Forge.GetRepo(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("get repo: %w", err)
	}
	if pr.BaseRef != info.DefaultBranch {
		return noAction, nil
	}
	var st prState
	var row store.Row
	var rs repoState
	var haveRepo bool
	err = v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		if st, row, gerr = getPR(ctx, tx, repo, number); gerr != nil {
			return gerr
		}
		var rrow store.Row
		if rs, rrow, gerr = getRepoState(ctx, tx, repo); gerr != nil {
			return gerr
		}
		haveRepo = rrow.Version != 0
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the verify rows: %w", err)
	}
	if pr.State == forge.PRMerged || (pr.State == forge.PRClosed && st.Merged != nil) {
		return v.mergedWork(ctx, repo, &issue, &st, row)
	}
	if pr.State != forge.PROpen {
		return noAction, nil
	}
	proposal, err := v.d.Proposals.IsProposal(ctx, repo, issue.NodeID)
	if err != nil {
		return nil, fmt.Errorf("check for a protected proposal: %w", err)
	}
	if proposal {
		return noAction, nil // activation owns it (CON-6)
	}
	if !haveRepo {
		// The repository pass has not run: nothing can be said about the rules yet.
		return func(ctx context.Context, tx store.Txn) error {
			return loop.WantReread(ctx, tx, loop.VerifySubject(v.cfg.Forge, repo))
		}, nil
	}
	w := &work{repo: repo, pr: number, next: st, base: row}
	w.next.PR, w.next.Node = number, issue.NodeID
	if w.next.Head != pr.HeadSHA {
		w.next.Head, w.next.Admission = pr.HeadSHA, admissionNone
	}
	if err = v.verifyMember(ctx, w, &pr, &issue, &rs); err != nil {
		v.retrying(ctx, repo, &pr, &issue, &rs, err)
		if w.wakeRepo {
			// No admission, intent or enqueue was written; only the repository pass is woken, to record the refusal.
			if werr := v.wakeRepoPass(ctx, repo); werr != nil {
				err = errors.Join(err, werr)
			}
		}
		return nil, err
	}
	if w.wakeRepo {
		// The repository subject is woken in a transaction of its own, before the work's transaction takes any row:
		// the work function never takes a second subject's lock after a row's, and the wake is only a nudge (WI-18).
		if werr := v.wakeRepoPass(ctx, repo); werr != nil {
			return nil, werr
		}
	}
	return v.finish(w), nil
}

// wakeRepoPass wakes the repository subject in a transaction of its own.
func (v *Verifier) wakeRepoPass(ctx context.Context, repo forge.RepoID) error {
	err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		return loop.WantReread(ctx, tx, loop.VerifySubject(v.cfg.Forge, repo))
	})
	if err != nil {
		return fmt.Errorf("wake the repository pass: %w", err)
	}
	return nil
}

// mergedWork labels a merged pull request. The label is its only effect, so a failed write is returned: the loop's
// disposition retries it and the repair scan converges it, and nothing else is lost in the meantime.
func (v *Verifier) mergedWork(ctx context.Context, repo forge.RepoID, issue *forge.Issue, st *prState, row store.Row) (func(ctx context.Context, tx store.Txn) error, error) {
	if row.Version == 0 || st.Merged == nil || st.Label == labelMerged {
		return noAction, nil
	}
	if err := v.setLabel(ctx, repo, issue, labelMerged); err != nil {
		return nil, fmt.Errorf("label merged pull request %d: %w", st.PR, err)
	}
	w := &work{repo: repo, pr: st.PR, next: *st, base: row}
	w.next.Label = labelMerged
	return v.finish(w), nil
}

// verifyMember does the work of an open pull request into the default branch.
func (v *Verifier) verifyMember(ctx context.Context, w *work, pr *forge.PullRequest, issue *forge.Issue, rs *repoState) error {
	halted, err := v.d.Halt.HaltedNow(ctx)
	if err != nil {
		return fmt.Errorf("read the halt state: %w", err)
	}
	refused := rs.RulesMode == string(RulesRefused)
	groups, err := v.d.Forge.MergeGroups(ctx, w.repo)
	remembered := false
	if errors.Is(err, forge.ErrIncomplete) && refused {
		// The queue cannot be read and the install is refused: the groups the repository row remembers stand in, so the
		// candidates they hold are failed (SEC-2) instead of left with the passes they have.
		groups, err, remembered = rememberedGroups(w.repo, rs), nil, true
	}
	if err != nil {
		if errors.Is(err, forge.ErrIncomplete) {
			// The queue cannot be read and the row is not refused yet: the repository pass records the refusal and
			// fails the candidates, so it is woken even though this re-read fails and retries (SEC-2).
			w.wakeRepo = true
		}
		return fmt.Errorf("list merge groups: %w", err)
	}
	if remembered {
		// The queue was not readable: the pass this pull request holds on a candidate the row does not remember (a
		// rebuilt one) is not in the stand-in, so every pass it holds is revoked here, in the group or not (SEC-2).
		if rerr := v.revokeOwnCandidates(ctx, w); rerr != nil {
			return rerr
		}
	}
	g, idx, inGroup := findMember(groups, pr.Number)
	if !inGroup {
		// The head's admission is written before the pull request is queued: the rules require the check on the head
		// for the queue to take it (PIP-1, INT-14).
		if aerr := v.admission(ctx, w, pr, issue, rs, nil, groups, halted); aerr != nil {
			return aerr
		}
		if RulesMode(rs.RulesMode).enqueues() && !pr.Draft && !halted {
			return v.maybeEnqueue(ctx, w, pr, issue, rs)
		}
		return nil
	}
	var verdict *Verdict
	if !pr.Draft && !refused {
		if verdict, err = v.verifyInGroup(ctx, w, pr, issue, rs, &g, idx, halted, liveCandidates(groups)); err != nil {
			return err
		}
	} else if refused {
		// Every merge is blocked: the candidate fails too, so the queue cannot merge it, and a pass the factory
		// published or recorded for it is revoked (SEC-2).
		if ferr := v.refuseCandidate(ctx, w, &g, idx, rs); ferr != nil {
			return ferr
		}
	}
	return v.admission(ctx, w, pr, issue, rs, verdict, groups, halted)
}

// revokeOwnCandidates revokes every candidate of the pull request that has an intent or a published pass, because the
// rules are refused and the queue could not be listed. The residual: a pull request the repository pass could not list
// is revoked only by its own next re-read.
func (v *Verifier) revokeOwnCandidates(ctx context.Context, w *work) error {
	for i := range w.next.Candidates {
		cs := &w.next.Candidates[i]
		if cs.State != stateIntent && cs.State != statePublished {
			continue
		}
		q := forge.QueueMember{PR: w.pr, HeadSHA: cs.Head, CandidateSHA: cs.SHA}
		g := forge.MergeGroup{Members: []forge.QueueMember{q}}
		if err := v.revokeCandidate(ctx, w, q, cs, &g, 0, ReasonRulesRefused); err != nil {
			return err
		}
	}
	return nil
}

// refuseCandidate fails the candidate of a member while the rules are refused. A candidate with an intent or a
// published pass is revoked like any pass that no longer holds: the failure supersedes it, the row says revoked and the
// later members are woken, because their passes rested on this one.
func (v *Verifier) refuseCandidate(ctx context.Context, w *work, g *forge.MergeGroup, idx int, rs *repoState) error {
	q := g.Members[idx]
	if cs := w.next.candidate(q.CandidateSHA); cs != nil && (cs.State == stateIntent || cs.State == statePublished) {
		return v.revokeCandidate(ctx, w, q, cs, g, idx, ReasonRulesRefused)
	}
	return v.failCandidate(ctx, w, q, AdmissionOutput("Install rules refused", rs.RulesReasons))
}

// failCandidate makes the factory's latest verify check on a member's candidate a failure, writing one only when the
// latest is not already a failure: a success that landed later is superseded, and a failure that stands is not repeated.
func (v *Verifier) failCandidate(ctx context.Context, w *work, q forge.QueueMember, out forge.CheckOutput) error {
	runs, err := v.d.Forge.ListCheckRuns(ctx, w.repo, q.CandidateSHA)
	if err != nil {
		return fmt.Errorf("list check runs of %s: %w", q.CandidateSHA, err)
	}
	if latest := v.latestFactoryRun(runs); latest != nil && latest.Status == forge.CheckCompleted && latest.Conclusion == forge.ConclusionFailure {
		return nil
	}
	_, err = v.writeCheck(ctx, w.repo, q.CandidateSHA, forge.CheckCompleted, forge.ConclusionFailure, out)
	return err
}

func findMember(groups []forge.MergeGroup, pr int) (forge.MergeGroup, int, bool) {
	for gi := range groups {
		g := &groups[gi]
		if g.State != forge.GroupActive {
			continue
		}
		for i := range g.Members {
			if g.Members[i].PR == pr {
				return *g, i, true
			}
		}
	}
	return forge.MergeGroup{}, 0, false
}

// admission writes the check on the pull request head, and the label, when the state changed. A refused rule set is a
// failure, a draft is in progress, a blocked verdict for this head is mirrored (it needs a new push to clear), and
// anything else is admitted. The success form goes through publishSuccess: it is the same check name, so it is the
// only success the factory writes, and the rules must require the check only on a queue-protected branch, where it is
// judged on the merge group commit.
//
// The admission writes no success while the installation is halted, and it writes nothing but a failure on a SHA that
// is a merge group candidate: a pull request whose head is another member's candidate would otherwise put a success,
// or an in-progress check that supersedes the verdict, on a commit the queue merges (SEC-2, PIP-2).
func (v *Verifier) admission(ctx context.Context, w *work, pr *forge.PullRequest, issue *forge.Issue, rs *repoState, verdict *Verdict, groups []forge.MergeGroup, halted bool) error {
	st := &w.next
	var state string
	var out forge.CheckOutput
	var kind admitKind
	switch {
	case rs.RulesMode == string(RulesRefused):
		state, out, kind = admissionRefused, AdmissionOutput("Install rules refused", rs.RulesReasons), admitFailure
	case pr.Draft:
		state, out, kind = admissionDraft, AdmissionOutput("Draft", []string{"the pull request is a draft"}), admitInProgress
	case verdict != nil && verdict.Disposition == Blocked && verdict.HeadSHA == pr.HeadSHA:
		// A verdict for another head is the group listing lagging behind a push: it is not this head's verdict.
		// The verdict's detail with the admission's title: a run with any other title on a commit is the verifier's
		// word on a merge group candidate, which is what the admission checks for before it writes a success.
		state, out, kind = admissionBlocked+":"+verdict.Digest(), Render(*verdict), admitFailure
		out.Title = AdmissionOutput("Blocked", nil).Title
	case verdict == nil && st.blockedHead(pr.HeadSHA, issue.ContentVersion) != nil:
		c := st.blockedHead(pr.HeadSHA, issue.ContentVersion)
		state, out, kind = admissionBlocked+":"+c.VerdictDigest, AdmissionOutput("Blocked", c.Reasons), admitFailure
	default:
		state, out, kind = admissionAdmitted, AdmissionOutput("Admitted", nil), admitAdmitted
	}
	if rs.RulesMode == string(RulesAdvisory) {
		if !strings.Contains(out.Summary, advisoryNote) {
			out.Summary += advisoryNote
		}
		state += admissionAdvisorySuffix
	}
	if st.Admission != state {
		skip := (kind == admitAdmitted && halted) || (kind != admitFailure && isCandidate(groups, pr.HeadSHA))
		if !skip {
			written, err := v.writeAdmission(ctx, w.repo, pr.HeadSHA, kind, out, rs)
			if err != nil {
				return err
			}
			if written {
				st.Admission = state
			}
		}
	}
	return v.labelFor(ctx, w, issue, verdict, state)
}

// admissionTitles are the titles of the checks the admission writes on a pull request head. Any other title of the
// factory's verify check on a commit is something the verifier wrote for a merge group candidate.
func admissionTitles() []string {
	var out []string
	for _, t := range []string{"Admitted", "Install rules refused", "Draft", "Blocked"} {
		out = append(out, AdmissionOutput(t, nil).Title)
	}
	return out
}

// shaIsCandidate says whether a head may be the commit of a merge group candidate, from every source the factory has: a
// fresh group listing, the repository row, the job executions a merge group event ran and the checks the verifier
// wrote. Any one of them says so, and an incomplete or failed look of the executions says "maybe": the admission
// writes no success on a commit it cannot show is not a candidate. The listing and the row lag the forge, so a head
// that became a candidate a moment ago may still pass all four; that window is a known limit (SEC-2, PIP-2).
func (v *Verifier) shaIsCandidate(ctx context.Context, repo forge.RepoID, sha string, rs *repoState) (bool, error) {
	groups, err := v.d.Forge.MergeGroups(ctx, repo)
	if err != nil {
		return false, fmt.Errorf("list merge groups: %w", err)
	}
	if isCandidate(groups, sha) {
		return true, nil
	}
	for _, g := range rs.Groups {
		if g.Candidate == sha || slices.ContainsFunc(g.Members, func(m memberState) bool { return m.Candidate == sha }) {
			return true, nil
		}
	}
	execs, err := v.d.Forge.ListJobExecutions(ctx, repo, sha)
	if errors.Is(err, forge.ErrIncomplete) {
		return true, nil // fail closed, and a retry will see the rest
	}
	if err != nil {
		return false, fmt.Errorf("list job executions of %s: %w", sha, err)
	}
	if slices.ContainsFunc(execs, func(e forge.JobExecution) bool { return e.Event == "merge_group" }) {
		return true, nil
	}
	runs, err := v.d.Forge.ListCheckRuns(ctx, repo, sha)
	if err != nil {
		return false, fmt.Errorf("list check runs of %s: %w", sha, err)
	}
	titles := admissionTitles()
	for i := range runs {
		if r := &runs[i]; r.Name == CheckName && r.ProducerAppID == v.cfg.FactoryAppID && !slices.Contains(titles, r.Output.Title) {
			return true, nil
		}
	}
	return false, nil
}

// isCandidate says sha is the candidate of a merge group or of one of its members.
func isCandidate(groups []forge.MergeGroup, sha string) bool {
	for gi := range groups {
		if groups[gi].CandidateSHA == sha {
			return true
		}
		for _, m := range groups[gi].Members {
			if m.CandidateSHA == sha {
				return true
			}
		}
	}
	return false
}

// admitKind is what the admission check says.
type admitKind int

const (
	admitInProgress admitKind = iota
	admitFailure
	admitAdmitted
)

// writeAdmission writes the admission check: in progress, a failure, or (through publishSuccess) the admission. It
// reports whether it wrote. The success form reads the halt state again first: a halt that came since the look began
// leaves the head as it is (SEC-6).
func (v *Verifier) writeAdmission(ctx context.Context, repo forge.RepoID, sha string, kind admitKind, out forge.CheckOutput, rs *repoState) (bool, error) {
	switch kind {
	case admitInProgress:
		_, err := v.writeCheck(ctx, repo, sha, forge.CheckInProgress, forge.ConclusionNone, out)
		return err == nil, err
	case admitFailure:
		_, err := v.writeCheck(ctx, repo, sha, forge.CheckCompleted, forge.ConclusionFailure, out)
		return err == nil, err
	case admitAdmitted:
		halted, err := v.d.Halt.HaltedNow(ctx)
		if err != nil {
			return false, fmt.Errorf("read the halt state: %w", err)
		}
		if halted {
			return false, nil
		}
		// The group listing the look began with can lag: a success on a commit the queue merges is a pass nothing
		// verified, so the admission asks again, and it asks every other source too (SEC-2, PIP-2).
		cand, cerr := v.shaIsCandidate(ctx, repo, sha, rs)
		if cerr != nil || cand {
			return false, cerr
		}
		_, err = v.publishSuccess(ctx, repo, sha, out)
		return err == nil, err
	}
	return false, fmt.Errorf("verify: unknown admission kind %d", kind)
}

// blockedHead returns the newest candidate built from head whose latest verdict was a block, or nil: a blocked candidate,
// or a revoked one whose re-evaluation was a block. A block that rests on the pull request body alone ends when the
// body's content version is not the one it was judged on; any other block needs a push (PIP-1).
func (st *prState) blockedHead(head, contentVersion string) *candidateState {
	for i := len(st.Candidates) - 1; i >= 0; i-- {
		c := &st.Candidates[i]
		if c.Head != head || (c.State != stateBlocked && (c.State != stateRevoked || !c.HeadBlocked)) {
			continue
		}
		if c.BodyBlock && c.BlockedContent != contentVersion {
			continue
		}
		return c
	}
	return nil
}

// labelFor sets the one verify label from the state of the pull request. The label is a convenience and the check
// run is the record (PIP-2), so a failed label write is logged and not returned: the row keeps the old label and the
// next re-read writes the difference.
func (v *Verifier) labelFor(ctx context.Context, w *work, issue *forge.Issue, verdict *Verdict, admission string) error {
	admission = strings.TrimSuffix(admission, admissionAdvisorySuffix)
	label := labelAdmitted
	switch {
	case w.next.Merged != nil:
		label = labelMerged
	case verdict != nil:
		cs := w.next.candidate(verdict.CandidateSHA)
		switch {
		case cs != nil && cs.State == stateEjected:
			label = labelEjected
		case cs != nil && cs.State == statePublished:
			label = labelPassed
		default:
			label = labelOf(verdict.Disposition)
		}
	case strings.HasPrefix(admission, admissionBlocked), admission == admissionRefused:
		label = labelBlocked
	case admission == admissionDraft:
		label = labelPending
	default:
		if c := w.next.latestCandidate(); c != nil && c.State == stateEjected {
			label = labelEjected
		}
	}
	if err := v.setLabel(ctx, w.repo, issue, label); err != nil {
		v.labelNotWritten(ctx, w.pr, label, err)
		return nil
	}
	w.next.Label = label
	return nil
}

// labelNotWritten logs a label write that failed. The error text may derive from the forge's response, so only its
// type is at warn level.
func (v *Verifier) labelNotWritten(ctx context.Context, pr int, label string, err error) {
	v.d.Logger.WarnContext(ctx, "verify_label_not_written", "pr", pr, "label", label, "error_type", fmt.Sprintf("%T", err))
	if v.d.Logger.Enabled(ctx, slog.LevelDebug) {
		v.d.Logger.DebugContext(ctx, "verify_label_failure_detail", "error", yamlsafe.Escape(err.Error(), 2048))
	}
}

func (st *prState) latestCandidate() *candidateState {
	if len(st.Candidates) == 0 {
		return nil
	}
	return &st.Candidates[len(st.Candidates)-1]
}

func labelOf(d Disposition) string {
	switch d {
	case Pass, Pending:
		return labelPending
	case NeedsAuthorization:
		return labelNeedsAuthorization
	case Retrying:
		return labelRetrying
	case Blocked:
		return labelBlocked
	case Ejected:
		return labelEjected
	}
	return labelBlocked
}

// setLabel makes label the one verify label of the pull request, writing only the differences. It adds the wanted
// label first, so a failed add leaves the old label in place and the pull request is never without one, then removes
// every other verify label. It returns the first error.
func (v *Verifier) setLabel(ctx context.Context, repo forge.RepoID, issue *forge.Issue, label string) error {
	want := LabelPrefix + label
	if !slices.Contains(issue.Labels, want) {
		if err := v.d.Forge.AddLabels(ctx, repo, issue.Number, want); err != nil {
			return fmt.Errorf("add label %s: %w", want, err)
		}
	}
	for _, l := range issue.Labels {
		if l == want || !strings.HasPrefix(l, LabelPrefix) {
			continue
		}
		if err := v.d.Forge.RemoveLabel(ctx, repo, issue.Number, l); err != nil && !errors.Is(err, forge.ErrNotFound) {
			return fmt.Errorf("remove label %s: %w", l, err)
		}
	}
	return nil
}

// maybeEnqueue queues a factory pull request of a plan once the plan says it is ready (INT-14). It never queues a human
// pull request, and it asks the forge to queue the exact head it read. A head whose candidate was blocked is not queued
// again: a block stays until a push (PIP-1).
func (v *Verifier) maybeEnqueue(ctx context.Context, w *work, pr *forge.PullRequest, issue *forge.Issue, rs *repoState) error {
	repo, st := w.repo, &w.next
	if st.blockedHead(pr.HeadSHA, issue.ContentVersion) != nil {
		return nil
	}
	view, planPR, ok, err := v.d.Plans.PullRequestPlan(ctx, repo, *pr)
	if err != nil {
		return fmt.Errorf("read the plan: %w", err)
	}
	if !ok || view.Plan == nil {
		return nil
	}
	entries, err := v.d.Forge.QueueEntries(ctx, repo)
	if err != nil {
		return fmt.Errorf("list queue entries: %w", err)
	}
	for _, e := range entries {
		if e.PR == pr.Number && e.State != forge.QueueRemoved && e.State != forge.QueueMerged {
			return nil
		}
	}
	merged := map[string]bool{}
	for _, b := range view.Bindings {
		var done bool
		rerr := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			s, _, gerr := getPR(ctx, tx, repo, b.Number)
			done = gerr == nil && s.Merged != nil
			return gerr
		})
		if rerr != nil {
			return fmt.Errorf("read the row of pull request %d: %w", b.Number, rerr)
		}
		merged[b.PR] = done
	}
	if !slices.Contains(specplan.Ready(view.Plan, merged), planPR) {
		return nil
	}
	// The halt state is read again just before the write: a halt that came while the plan was read stops the enqueue (SEC-6).
	halted, err := v.d.Halt.HaltedNow(ctx)
	if err != nil {
		return fmt.Errorf("read the halt state: %w", err)
	}
	if halted {
		return nil
	}
	// The rules are read again just before the write, like the halt state: the row's mode may be stale, and the enqueue
	// is only sound in a mode that enqueues and is the one the row holds (SEC-2, SEC-10). A move wakes the repository
	// pass, which decides again.
	info, err := v.d.Forge.GetRepo(ctx, repo)
	if err != nil {
		return fmt.Errorf("get repo: %w", err)
	}
	fresh, _, err := v.readRules(ctx, repo, info.DefaultBranch)
	if err != nil {
		return err
	}
	if !fresh.Mode.enqueues() || string(fresh.Mode) != rs.RulesMode || fresh.Digest != rs.RulesDigest {
		w.wakeRepo = true
		// A fresh mode that still enqueues means only the row is stale (the digest moved). The repository pass will
		// refresh it, but nothing else wakes this pull request, so it would wait for an unrelated event.
		if fresh.Mode.enqueues() {
			w.wake = append(w.wake, w.pr)
		}
		return nil
	}
	if _, err = v.d.Forge.Enqueue(ctx, repo, pr.Number, pr.HeadSHA); err != nil && !errors.Is(err, forge.ErrConflict) {
		return fmt.Errorf("enqueue pull request %d: %w", pr.Number, err)
	}
	return nil
}

// retrying publishes in_progress on the candidate of a member whose re-read failed with an error a retry may clear, so
// the merge queue waits and never sees a stale verdict as final, and labels the pull request. It writes only where no
// verdict stands: a candidate with no row entry or one that is evaluated or withdrawn. A published pass, an intent, a
// block, a revocation or an ejection is never overwritten (PIP-1); the next look reconciles any drift. It writes
// nothing when the cause is a permanent forge refusal ([loop.ForgeRefusal]: forbidden, invalid, unsupported): the loop
// dead-letters that and does not retry it, so a Retrying check would stay in progress with nothing to clear it
// (PIP-2). A not-found is retried, so it still writes Retrying.
func (v *Verifier) retrying(ctx context.Context, repo forge.RepoID, pr *forge.PullRequest, issue *forge.Issue, rs *repoState, cause error) {
	if rs.RulesMode == string(RulesRefused) || errors.Is(cause, context.Canceled) {
		return
	}
	if reason, ok := loop.ForgeRefusal(cause); ok && reason != loop.ReasonForgeNotFound {
		return // a not-found is retried by the loop, so it still writes Retrying
	}
	groups, err := v.d.Forge.MergeGroups(ctx, repo)
	if err != nil {
		return
	}
	g, idx, ok := findMember(groups, pr.Number)
	if !ok {
		return
	}
	sha := g.Members[idx].CandidateSHA
	var st prState
	err = v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var gerr error
		st, _, gerr = getPR(ctx, tx, repo, pr.Number)
		return gerr
	})
	if err != nil {
		return
	}
	if cs := st.candidate(sha); cs != nil && cs.State != stateEvaluated && cs.State != stateWithdrawn {
		return
	}
	run, werr := v.writeCheck(ctx, repo, sha, forge.CheckInProgress, forge.ConclusionNone, retryingOutput(rs))
	if werr != nil {
		v.d.Logger.WarnContext(ctx, "retrying_check_not_written")
	} else {
		v.cancelIfLeft(ctx, repo, sha, run, rs)
	}
	if lerr := v.setLabel(ctx, repo, issue, labelRetrying); lerr != nil {
		v.d.Logger.WarnContext(ctx, "retrying_label_not_written")
	}
}

// cancelIfLeft is the writer-side recheck of a Retrying check: the candidate may have left the queue between the
// group read that chose it and the write that created the run, and the repository pass or webhook that records the
// departure may already have run, finding nothing to cancel. The groups are read again, and a candidate that is no
// longer a member of an active group has the run it just wrote cancelled (PIP-2). A read error leaves things as they
// are, because the repository pass and the departed drain task cover it.
func (v *Verifier) cancelIfLeft(ctx context.Context, repo forge.RepoID, sha string, run forge.CheckRun, rs *repoState) {
	groups, err := v.d.Forge.MergeGroups(ctx, repo)
	if err != nil {
		return
	}
	if memberCandidates(groups)[sha] {
		return
	}
	if cerr := v.cancelRun(ctx, repo, run, LeftQueueOutput(rs)); cerr != nil {
		v.d.Logger.WarnContext(ctx, "verify_departed_check_not_settled", "repo", string(repo), "candidate", sha, "error_type", fmt.Sprintf("%T", cerr))
	}
}

// retryingOutput is the Retrying check's output, with the advisory note in an advisory repository. The revoked output
// does not carry it: revoke compares its summary for equality.
func retryingOutput(rs *repoState) forge.CheckOutput {
	out := AdmissionOutput("Retrying", []string{"retrying-transient-error"})
	if rs.RulesMode == string(RulesAdvisory) {
		out.Summary += advisoryNote
	}
	return out
}

// verifyInGroup is the verdict and the two-phase pass of a member of an active merge group.
func (v *Verifier) verifyInGroup(ctx context.Context, w *work, pr *forge.PullRequest, issue *forge.Issue, rs *repoState, g *forge.MergeGroup, idx int, halted bool, live map[string]bool) (*Verdict, error) {
	now := v.d.Clock().UTC()
	q := g.Members[idx]
	baseline := g.BaseSHA
	if idx > 0 {
		baseline = g.Members[idx-1].CandidateSHA
	}
	m := v.newMember(w.repo, pr, issue, rs, g, idx, w.next, now)
	st := &w.next
	// The verdict is judged against the approvals pending now and the ones this candidate's intent consumed.
	if cs := st.candidate(q.CandidateSHA); cs != nil && (cs.State == stateIntent || cs.State == statePublished) {
		m.state.Pending = append(slices.Clone(m.state.Pending), cs.Consumed...)
	}
	c, verdict, err := v.collect(ctx, m)
	if err != nil {
		return nil, err
	}
	if st.ContentVersion != issue.ContentVersion {
		st.Generation, st.ContentVersion = c.generation, issue.ContentVersion
	}
	if verdict.TargetsComplete {
		st.prune(revisionsOf(verdict.RequiredApprovals)) // approvals for a target that no longer exists are stale
	}
	// A candidate of this pull request that is not the member's current one was superseded by a rebuild of the group:
	// it can no longer merge, so its pass is retired (its consumed approvals are gone, a known limit).
	for i := range st.Candidates {
		if o := &st.Candidates[i]; o.SHA != q.CandidateSHA && (o.State == stateIntent || o.State == statePublished) {
			o.State = stateEjected
		}
	}
	cs := st.candidate(q.CandidateSHA)
	if cs == nil {
		fresh := candidateState{
			SHA: q.CandidateSHA, Baseline: baseline, GroupBase: g.BaseSHA, Head: q.HeadSHA, State: stateEvaluated,
			FirstSeen: now.Format(time.RFC3339Nano),
		}
		if !st.addCandidate(fresh, live) {
			verdict.Stages = append(verdict.Stages, Stage{ID: StageInputs, Disposition: Blocked, Reasons: []string{ReasonCandidateLimit}})
			verdict.Disposition = Blocked
			// Once per candidate: a look that finds the row still full writes and audits nothing more.
			key := "limit:" + q.CandidateSHA
			if slices.Contains(st.Used, key) {
				return &verdict, nil
			}
			if perr := v.publishVerdict(ctx, w, q, &candidateState{SHA: q.CandidateSHA}, &verdict); perr != nil {
				return nil, perr
			}
			st.markUsed(key)
			return &verdict, nil
		}
		cs = st.candidate(q.CandidateSHA)
	}
	// A revoked or ejected candidate is never evaluated again, whatever restored its cause: only a new candidate SHA,
	// which the queue builds, is evaluated as a new one. The failure on it is kept.
	switch cs.State {
	case statePublished:
		err = v.keepPublished(ctx, w, c, &verdict, q, cs, g, idx, rs, halted)
	case stateIntent:
		err = v.finishIntent(ctx, w, c, &verdict, q, cs, g, idx, rs, halted)
	case stateRevoked, stateEjected:
		err = v.keepTerminal(ctx, w, &verdict, q, cs)
	default:
		err = v.evaluate(ctx, w, c, &verdict, q, cs, g, idx, rs, halted)
	}
	if err != nil {
		return nil, err
	}
	if nerr := v.notifyRuns(ctx, w, q, &verdict); nerr != nil {
		return nil, nerr
	}
	return &verdict, nil
}

// liveCandidates is the candidate SHAs of the active merge groups and their members: the commits the queue can still merge.
func liveCandidates(groups []forge.MergeGroup) map[string]bool {
	live := map[string]bool{}
	for gi := range groups {
		if groups[gi].State != forge.GroupActive {
			continue
		}
		live[groups[gi].CandidateSHA] = true
		for _, m := range groups[gi].Members {
			live[m.CandidateSHA] = true
		}
	}
	return live
}

func revisionsOf(ts []authz.Target) []string {
	out := make([]string, len(ts))
	for i := range ts {
		out[i] = ts[i].Revision
	}
	return out
}

// newMember builds the collection context of a member of a live group.
func (v *Verifier) newMember(repo forge.RepoID, pr *forge.PullRequest, issue *forge.Issue, rs *repoState, g *forge.MergeGroup, idx int, st prState, now time.Time) *member {
	baseline := g.BaseSHA
	if idx > 0 {
		baseline = g.Members[idx-1].CandidateSHA
	}
	m := &member{
		repo: repo, pr: *pr, issue: *issue, group: *g, idx: idx, baseline: baseline, state: st, now: now,
		rules: RulesDecision{Mode: RulesMode(rs.RulesMode), Reasons: rs.RulesReasons, Digest: rs.RulesDigest},
	}
	for _, c := range rs.Checks {
		m.required = append(m.required, forge.RequiredCheck{Context: c.Context, AppID: c.AppID})
	}
	return m
}

// record stores the verdict's identity on the candidate.
func (v *Verifier) record(cs *candidateState, c *collected, verdict *Verdict, g *forge.MergeGroup) {
	cs.Disposition = string(verdict.Disposition)
	cs.VerdictDigest = verdict.Digest()
	cs.GateDigest = c.gateDigest
	cs.TargetsDigest = verdict.TargetsDigest()
	cs.ContentVersion = verdict.ContentVersion
	cs.PolicyRevision = verdict.PolicyRevision
	cs.InstallRevision, cs.RulesDigest = verdict.InstallRevision, verdict.Rules.Digest
	cs.Features = slices.Clone(verdict.Features)
	cs.Reasons = verdict.Reasons()
	cs.GroupBase = g.BaseSHA
	cs.RequiredTargets = nil
	for i := range verdict.RequiredApprovals {
		t := &verdict.RequiredApprovals[i]
		cs.RequiredTargets = append(cs.RequiredTargets, string(t.Operation)+":"+t.Revision)
	}
}

// evaluate handles a candidate with no intent: a verdict that is not a pass is published as in progress or as a
// failure, and one that is a pass records the intent (phase one of the success).
func (v *Verifier) evaluate(ctx context.Context, w *work, c *collected, verdict *Verdict, q forge.QueueMember, cs *candidateState, g *forge.MergeGroup, idx int, rs *repoState, halted bool) error {
	st := &w.next
	if verdict.Disposition == Pass && !halted {
		next, err := v.tryIntent(ctx, w, c, verdict, q, cs, g, idx, rs)
		if err != nil {
			return err
		}
		if next {
			return nil
		}
	}
	if verdict.Disposition == Pass {
		// Pass-ready but not recorded (halted, or the approvals or the rules moved): the queue waits.
		verdict.Disposition = Pending
	}
	st.candidate(q.CandidateSHA).State = stateEvaluated
	st.candidate(q.CandidateSHA).HeadBlocked = verdict.Disposition == Blocked
	if verdict.Disposition == Blocked {
		st.candidate(q.CandidateSHA).State = stateBlocked
	}
	// A candidate that is not a pass holds no record digest: its record row may be overwritten, and only a pass that
	// was ejected (see recordEjected) may still merge and carry its digest (PIP-9).
	st.candidate(q.CandidateSHA).NonswitchRecord = ""
	return v.publishVerdict(ctx, w, q, st.candidate(q.CandidateSHA), verdict)
}

// publishVerdict writes the verdict of a non-pass as a check run on the candidate when it changed, and audits a block
// once per candidate. It never writes a success.
func (v *Verifier) publishVerdict(ctx context.Context, w *work, q forge.QueueMember, cs *candidateState, verdict *Verdict) error {
	digest := verdict.Digest()
	if cs.VerdictDigest == digest && cs.CheckID != "" {
		// The same verdict stands only while the check the factory wrote is still its latest: a later run on the
		// candidate (a success from a publish that raced, a retrying check) is superseded (PIP-2, SEC-2).
		runs, err := v.d.Forge.ListCheckRuns(ctx, w.repo, q.CandidateSHA)
		if err != nil {
			return fmt.Errorf("list check runs of %s: %w", q.CandidateSHA, err)
		}
		if latest := v.latestFactoryRun(runs); latest != nil && latest.ID == cs.CheckID {
			return nil
		}
	}
	status, conclusion := forge.CheckInProgress, forge.ConclusionNone
	if verdict.Disposition == Blocked {
		status, conclusion = forge.CheckCompleted, forge.ConclusionFailure
	}
	run, err := v.writeCheck(ctx, w.repo, q.CandidateSHA, status, conclusion, Render(*verdict))
	if err != nil {
		return err
	}
	cs.CheckID, cs.VerdictDigest, cs.Disposition = run.ID, digest, string(verdict.Disposition)
	cs.Reasons = verdict.Reasons()
	if verdict.Disposition == Blocked {
		cs.noteBlock(verdict)
	}
	if verdict.Disposition == Blocked && !cs.Blocked {
		cs.Blocked = true
		subj := v.changeSubject(w.repo, w.next.Node)
		w.audit = append(w.audit, v.transition(subj, targetBlocked, "blocked", map[string]string{
			"pr": strconv.Itoa(w.pr), attrCandidate: q.CandidateSHA, "reasons": strings.Join(verdict.Reasons(), ","), attrVerdict: digest,
		}))
		if slices.Contains(verdict.Reasons(), ReasonGateTimeout) {
			w.audit = append(w.audit, v.transition(subj, targetGateTimeout, "blocked", map[string]string{"pr": strconv.Itoa(w.pr), attrCandidate: q.CandidateSHA}))
		}
	}
	return nil
}

// tryIntent records the intent when every approval holds, and reports whether it did. The rules read must give the same
// mode, every pending approval is checked again with a per-execution authorizer, and the transaction authorizes them
// all at once (SEC-10): a denial drops the entry and leaves the verdict needs-authorization.
func (v *Verifier) tryIntent(ctx context.Context, w *work, c *collected, verdict *Verdict, q forge.QueueMember, cs *candidateState, g *forge.MergeGroup, idx int, rs *repoState) (bool, error) {
	st := &w.next
	info, err := v.d.Forge.GetRepo(ctx, w.repo)
	if err != nil {
		return false, fmt.Errorf("get repo: %w", err)
	}
	fresh, _, err := v.readRules(ctx, w.repo, info.DefaultBranch)
	if err != nil {
		return false, err
	}
	if string(fresh.Mode) != rs.RulesMode || fresh.Digest != rs.RulesDigest {
		w.wakeRepo = true // the rules moved, in the mode or in any other way: the repository pass decides again
		return false, nil
	}
	// A record the store would refuse must not become an intent: the transaction would fail on every attempt (NFR-4).
	var nsRow json.RawMessage
	rec := nonswitchRecordOf(c)
	if rec != nil {
		row, eerr := storableNonswitchRow(w.pr, q.CandidateSHA, rec)
		if eerr != nil {
			blockNonswitchStage(verdict)
			verdict.Disposition = Blocked
			return false, nil //nolint:nilerr // a record the store would refuse is a blocked verdict, not a failure of the look
		}
		nsRow = row
	}
	var iw *intentWork
	if len(verdict.RequiredApprovals) > 0 {
		iw, err = v.prepareIntent(ctx, w.repo, c, verdict, st)
		if errors.Is(err, errIncompleteApprovals) {
			// Some decision no longer holds: the verdict is needs-authorization with what remains pending.
			c.in.Matched = matchedApprovals(st.Pending, verdict.RequiredApprovals)
			*verdict = Decide(c.in)
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	now := v.d.Clock().UTC()
	v.record(cs, c, verdict, g)
	cs.State = stateIntent
	cs.Consumed = nil
	cs.NonswitchRecord = ""
	attrs := map[string]string{
		"pr": strconv.Itoa(w.pr), attrHead: q.HeadSHA, attrCandidate: q.CandidateSHA, attrVerdict: verdict.Digest(),
		"gate": c.gateDigest, "targets": verdict.TargetsDigest(), "content_version": verdict.ContentVersion,
		"policy_revision": verdict.PolicyRevision, "at": now.Format(time.RFC3339Nano),
	}
	if rec != nil {
		cs.NonswitchRecord = rec.Digest()
		w.nsRecord, w.nsCandidate, w.nsRow = rec, q.CandidateSHA, nsRow
		attrs["nonswitch_record"] = cs.NonswitchRecord
	}
	if iw != nil {
		for _, u := range iw.used {
			cs.Consumed = append(cs.Consumed, u)
			st.markUsed(u.Comment)
		}
		st.Pending = slices.DeleteFunc(st.Pending, func(p pendingApproval) bool {
			return slices.ContainsFunc(iw.used, func(u pendingApproval) bool { return u.Comment == p.Comment })
		})
	}
	w.intent = iw
	w.policyRevision, w.installRevision = verdict.PolicyRevision, verdict.InstallRevision
	w.wake = append(w.wake, w.pr) // the intent is published by the next look
	if idx+1 < len(g.Members) {
		w.wake = append(w.wake, g.Members[idx+1].PR)
	}
	w.audit = append(w.audit, v.transition(v.changeSubject(w.repo, st.Node), targetIntent, "intent", attrs))
	return true, nil
}

// freshDigest is the digest of the non-switchable record the evaluation makes now, or "".
func freshDigest(c *collected) string {
	if rec := nonswitchRecordOf(c); rec != nil {
		return rec.Digest()
	}
	return ""
}

// reasonRulesChanged is why a pass is withdrawn or revoked when the branch rules are not what it was decided under.
const reasonRulesChanged = "rules-changed"

// revalidate decides whether a recorded intent or a published pass still holds: the same group, head and candidate; not
// halted; the same policy revision (read now from the store) and install; the verdict a pass again; the same gate
// obligations, content version and approval targets; and every consumed approval still authorized now. It returns the
// reason it does not hold, or "".
func (v *Verifier) revalidate(ctx context.Context, w *work, c *collected, verdict *Verdict, q forge.QueueMember, cs *candidateState, g *forge.MergeGroup, halted bool) (string, error) {
	switch {
	case halted:
		return "halted", nil
	case cs.GroupBase != g.BaseSHA || cs.Head != q.HeadSHA:
		return "group-changed", nil
	case verdict.Disposition != Pass:
		return "verdict-not-pass", nil
	case c.gateDigest != cs.GateDigest:
		return "gate-changed", nil
	case verdict.ContentVersion != cs.ContentVersion:
		return "content-changed", nil
	case verdict.TargetsDigest() != cs.TargetsDigest:
		return "targets-changed", nil
	case verdict.PolicyRevision != cs.PolicyRevision:
		return "policy-changed", nil
	case verdict.InstallRevision != cs.InstallRevision:
		return "install-changed", nil
	case freshDigest(c) != cs.NonswitchRecord:
		return ReasonNonswitchChanged, nil
	case verdict.Rules.Digest != cs.RulesDigest:
		return reasonRulesChanged, nil
	}
	var current string
	err := v.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		row, gerr := tx.Get(ctx, store.KindRepo, string(w.repo))
		if errors.Is(gerr, store.ErrNotFound) {
			return nil
		}
		current = row.CurrentRevision
		return gerr
	})
	if err != nil {
		return "", fmt.Errorf("read the active policy row: %w", err)
	}
	if current != cs.PolicyRevision {
		return "policy-changed", nil
	}
	if len(cs.Consumed) > 0 {
		ok, dropped, cerr := v.checkApprovals(ctx, w.repo, w.pr, c, verdict.RequiredApprovals, cs.Consumed)
		if cerr != nil {
			return "", cerr
		}
		if len(dropped) > 0 || len(ok) != len(cs.Consumed) {
			return "approval-no-longer-holds", nil
		}
	}
	return "", nil
}

// rulesMoved reads the rules again, through the audited read, and says whether they differ from what the intent was
// decided under: another mode than the repository row's, or another digest than the candidate's. Either way the
// repository pass decides again (SEC-2, PIP-2).
func (v *Verifier) rulesMoved(ctx context.Context, w *work, rs *repoState, cs *candidateState) (bool, error) {
	info, err := v.d.Forge.GetRepo(ctx, w.repo)
	if err != nil {
		return false, fmt.Errorf("get repo: %w", err)
	}
	fresh, _, err := v.readRules(ctx, w.repo, info.DefaultBranch)
	if err != nil {
		return false, err
	}
	if string(fresh.Mode) != rs.RulesMode || fresh.Digest != cs.RulesDigest {
		w.wakeRepo = true // the repository pass reads them and records the new mode
		return true, nil
	}
	return false, nil
}

// withdraw takes back an intent that was never published: the candidate is withdrawn and its verdict published. A
// blocked verdict stays a block of the head, whichever path brought it here (PIP-1).
func (v *Verifier) withdraw(ctx context.Context, w *work, verdict *Verdict, q forge.QueueMember, cs *candidateState, reason string) error {
	cs.State = stateWithdrawn
	cs.NonswitchRecord = ""
	w.audit = append(w.audit, v.transition(v.changeSubject(w.repo, w.next.Node), targetWithdrawn, reason, map[string]string{"pr": strconv.Itoa(w.pr), attrCandidate: q.CandidateSHA}))
	cs.VerdictDigest, cs.CheckID = "", ""
	if verdict.Disposition == Pass {
		verdict.Disposition = Pending
	}
	w.wake = append(w.wake, w.pr)
	if err := v.publishVerdict(ctx, w, q, cs, verdict); err != nil {
		return err
	}
	if verdict.Disposition == Blocked {
		cs.State = stateBlocked
	}
	return nil
}

// finishIntent is phase two: publish the success when everything still holds, otherwise withdraw the intent. The rules
// are read again just before the write: a change since the repository pass withdraws the intent, or revokes a success
// that a crashed publish left on the forge.
func (v *Verifier) finishIntent(ctx context.Context, w *work, c *collected, verdict *Verdict, q forge.QueueMember, cs *candidateState, g *forge.MergeGroup, idx int, rs *repoState, halted bool) error {
	if halted {
		return nil // RevokeHalted tightens it; nothing is published while halted (SEC-6)
	}
	reason, err := v.revalidate(ctx, w, c, verdict, q, cs, g, halted)
	if err != nil {
		return err
	}
	subj := v.changeSubject(w.repo, w.next.Node)
	if reason != "" {
		return v.withdraw(ctx, w, verdict, q, cs, reason)
	}
	moved, err := v.rulesMoved(ctx, w, rs, cs)
	if err != nil {
		return err
	}
	runs, err := v.d.Forge.ListCheckRuns(ctx, w.repo, q.CandidateSHA)
	if err != nil {
		return fmt.Errorf("list check runs of %s: %w", q.CandidateSHA, err)
	}
	run := v.publishedRun(runs)
	if moved {
		if run == nil {
			return v.withdraw(ctx, w, verdict, q, cs, reasonRulesChanged)
		}
		return v.revokeCandidate(ctx, w, q, cs, g, idx, reasonRulesChanged)
	}
	if run != nil {
		cs.CheckID = run.ID // a publish that crashed before its transaction: nothing to write again
	} else {
		// The halt state is read again just before the write: a halt that came while the inputs were collected leaves
		// the intent as it is, for RevokeHalted and a resume (SEC-6).
		if halted, herr := v.haltedNow(ctx); herr != nil || halted {
			return herr
		}
		pub, perr := v.publishSuccess(ctx, w.repo, q.CandidateSHA, Render(*verdict))
		if perr != nil {
			return perr
		}
		cs.CheckID = pub.ID
	}
	w.policyRevision, w.installRevision = cs.PolicyRevision, cs.InstallRevision
	cs.State = statePublished
	cs.Disposition = string(Pass)
	w.audit = append(w.audit, v.transition(subj, targetPublished, "published", map[string]string{
		"pr": strconv.Itoa(w.pr), attrHead: q.HeadSHA, attrCandidate: q.CandidateSHA, attrVerdict: verdict.Digest(),
	}))
	for i, mem := range g.Members {
		if mem.PR == w.pr && i+1 < len(g.Members) {
			w.wake = append(w.wake, g.Members[i+1].PR)
		}
	}
	return nil
}

// keepPublished re-runs the publish checks of a pass that stands but has not merged. If any fails, a failure
// supersedes it on the same candidate and the pass is revoked, and every later member of the group is woken: its pass
// rested on this one being published (SEC-2). If all hold but the factory's latest run on the candidate is not its
// published success (something wrote after it), the success is published again.
func (v *Verifier) keepPublished(ctx context.Context, w *work, c *collected, verdict *Verdict, q forge.QueueMember, cs *candidateState, g *forge.MergeGroup, idx int, rs *repoState, halted bool) error {
	reason, err := v.revalidate(ctx, w, c, verdict, q, cs, g, halted)
	if err != nil {
		return err
	}
	if reason == "" {
		moved, merr := v.rulesMoved(ctx, w, rs, cs)
		if merr != nil {
			return merr
		}
		if moved {
			reason = reasonRulesChanged
		}
	}
	if reason == "" {
		runs, lerr := v.d.Forge.ListCheckRuns(ctx, w.repo, q.CandidateSHA)
		if lerr != nil {
			return fmt.Errorf("list check runs of %s: %w", q.CandidateSHA, lerr)
		}
		if v.publishedRun(runs) != nil {
			return nil
		}
		if halted, herr := v.haltedNow(ctx); herr != nil || halted {
			return herr // a halt since the look began: nothing is published (SEC-6)
		}
		run, perr := v.publishSuccess(ctx, w.repo, q.CandidateSHA, Render(*verdict))
		if perr != nil {
			return perr
		}
		cs.CheckID = run.ID
		w.policyRevision, w.installRevision = cs.PolicyRevision, cs.InstallRevision
		return nil
	}
	blockedNow := verdict.Disposition == Blocked
	if rerr := v.revokeCandidate(ctx, w, q, cs, g, idx, reason); rerr != nil {
		return rerr
	}
	if blockedNow {
		// The re-evaluation was a block: the head stays blocked until a push, as for any block (PIP-1).
		cs.markHeadBlocked(verdict)
	}
	verdict.Disposition = Blocked
	return nil
}

// revokeCandidate supersedes a candidate's intent or published pass with a failure on the same candidate SHA, unless the
// factory's latest run on it is a failure already, records it revoked and appends verify-pass-revoked. Every later member
// of the group is woken: its pass rested on this one being published (SEC-2).
func (v *Verifier) revokeCandidate(ctx context.Context, w *work, q forge.QueueMember, cs *candidateState, g *forge.MergeGroup, idx int, reason string) error {
	runs, err := v.d.Forge.ListCheckRuns(ctx, w.repo, q.CandidateSHA)
	if err != nil {
		return fmt.Errorf("list check runs of %s: %w", q.CandidateSHA, err)
	}
	if latest := v.latestFactoryRun(runs); latest != nil && latest.Status == forge.CheckCompleted && latest.Conclusion == forge.ConclusionFailure {
		cs.CheckID = latest.ID
	} else {
		run, werr := v.writeCheck(ctx, w.repo, q.CandidateSHA, forge.CheckCompleted, forge.ConclusionFailure, RevokedOutput(reason))
		if werr != nil {
			return werr
		}
		cs.CheckID = run.ID
	}
	cs.State = stateRevoked
	cs.NonswitchRecord = ""
	cs.VerdictDigest, cs.Disposition = "", string(Blocked)
	w.audit = append(w.audit, v.transition(v.changeSubject(w.repo, w.next.Node), targetRevoked, reason, map[string]string{
		"pr": strconv.Itoa(w.pr), attrHead: q.HeadSHA, attrCandidate: q.CandidateSHA,
	}))
	for _, later := range g.Members[idx+1:] {
		w.wake = append(w.wake, later.PR)
	}
	return nil
}

// keepTerminal handles a candidate that was revoked or ejected: it is not evaluated again, its verdict is blocked, and
// the factory's latest check on it stays a failure, so a success that lands on it later is superseded.
func (v *Verifier) keepTerminal(ctx context.Context, w *work, verdict *Verdict, q forge.QueueMember, cs *candidateState) error {
	reason := ReasonCandidateRevoked
	if cs.State == stateEjected {
		reason = ReasonCandidateEjected
	}
	verdict.Stages = append(verdict.Stages, Stage{ID: StageCandidate, Disposition: Blocked, Reasons: []string{reason}})
	verdict.Disposition = Blocked
	runs, err := v.d.Forge.ListCheckRuns(ctx, w.repo, q.CandidateSHA)
	if err != nil {
		return fmt.Errorf("list check runs of %s: %w", q.CandidateSHA, err)
	}
	if latest := v.latestFactoryRun(runs); latest != nil && latest.Status == forge.CheckCompleted && latest.Conclusion == forge.ConclusionFailure {
		return nil
	}
	run, err := v.writeCheck(ctx, w.repo, q.CandidateSHA, forge.CheckCompleted, forge.ConclusionFailure, RevokedOutput(reason))
	if err != nil {
		return err
	}
	cs.CheckID = run.ID
	return nil
}

// notifyRuns tells the run observers when the candidate's gate is no longer pending and its evidence is complete (#115).
func (v *Verifier) notifyRuns(ctx context.Context, w *work, q forge.QueueMember, verdict *Verdict) error {
	cs := w.next.candidate(q.CandidateSHA)
	if cs == nil || cs.RunsDone || verdict.Gate == nil || verdict.Gate.Disposition == gate.Pending || verdict.Gate.Disposition == gate.Error || len(v.d.RunObservers) == 0 {
		return nil
	}
	type run struct{ id, attempt string }
	var runs []run
	for i := range verdict.Gate.Obligations {
		o := &verdict.Gate.Obligations[i]
		if o.RunID != "" && !slices.Contains(runs, run{o.RunID, o.RunAttempt}) {
			runs = append(runs, run{o.RunID, o.RunAttempt})
		}
	}
	for _, r := range runs {
		for _, o := range v.d.RunObservers {
			err := o.RunCompleted(ctx, RunCompletion{Repo: w.repo, PR: w.pr, HeadSHA: q.HeadSHA, CandidateSHA: q.CandidateSHA, RunID: r.id, RunAttempt: r.attempt})
			if err != nil {
				return fmt.Errorf("tell a run observer: %w", err)
			}
		}
	}
	cs.RunsDone = true
	return nil
}

// finish returns the transaction of the work.
func (v *Verifier) finish(w *work) func(ctx context.Context, tx store.Txn) error {
	return func(ctx context.Context, tx store.Txn) error { return v.applyWork(ctx, tx, w) }
}

// rowUnchanged says the row the look read already holds what it decided, and nothing is authorized: writing it again
// would only move the version, and every approval that planned against the old version would conflict (CON-8). The
// version check above has already passed.
func (v *Verifier) rowUnchanged(w *work) (bool, error) {
	if w.intent != nil || w.base.Version == 0 {
		return false, nil
	}
	prev, _, err := decodePR(w.base)
	if err != nil {
		return false, err
	}
	next := w.next
	next.V = payloadVersion
	a, err := json.Marshal(&prev)
	if err != nil {
		return false, fmt.Errorf("encode verify row: %w", err)
	}
	b, err := json.Marshal(&next)
	if err != nil {
		return false, fmt.Errorf("encode verify row: %w", err)
	}
	return bytes.Equal(a, b) && w.base.CurrentRevision == validHead(next.Head), nil
}

// applyWork writes what the re-read decided. Subjects are woken first, so every transaction takes the subject's lock
// before any row's. An intent is authorized here, in the transaction that records it, after the active policy row is
// read for share: a policy activation that commits first moves its revision, and this transaction then fails and is
// redone (SEC-10, CON-2).
func (v *Verifier) applyWork(ctx context.Context, tx store.Txn, w *work) error {
	seen := map[int]bool{}
	for _, pr := range w.wake {
		if seen[pr] {
			continue
		}
		seen[pr] = true
		if err := loop.WantReread(ctx, tx, PRSubject(v.cfg.Forge, w.repo, pr)); err != nil {
			return fmt.Errorf("wake pull request %d: %w", pr, err)
		}
	}
	if w.intent != nil || w.policyRevision != "" {
		row, err := tx.GetForShare(ctx, store.KindRepo, string(w.repo))
		if err != nil {
			return fmt.Errorf("read the active policy row: %w", err)
		}
		if row.CurrentRevision != w.policyRevision {
			return fmt.Errorf("%w: the active policy moved since the verdict", store.ErrConflict)
		}
		rev, err := v.d.Install.InstallRevision(ctx, w.repo)
		if err != nil {
			return fmt.Errorf("read the install revision: %w", err)
		}
		if rev != w.installRevision {
			return fmt.Errorf("%w: the install revision moved since the verdict", store.ErrConflict)
		}
	}
	cur, err := tx.Get(ctx, store.KindVerify, prRowID(w.repo, w.pr))
	switch {
	case errors.Is(err, store.ErrNotFound):
		if w.base.Version != 0 {
			return fmt.Errorf("%w: the verify row vanished", store.ErrConflict)
		}
	case err != nil:
		return fmt.Errorf("get verify row: %w", err)
	case cur.Version != w.base.Version:
		return fmt.Errorf("%w: the verify row moved since it was read", store.ErrConflict)
	}
	if w.intent != nil && len(w.intent.requests) > 0 {
		// One request per target, authorized in this transaction: a rollback consumes nothing (SEC-10).
		if _, err = w.intent.az.AuthorizeAll(ctx, tx, w.intent.requests); err != nil {
			return fmt.Errorf("authorize the approvals: %w", err)
		}
	}
	if unchanged, uerr := v.rowUnchanged(w); uerr != nil {
		return uerr
	} else if !unchanged {
		if perr := putPR(ctx, tx, w.repo, &w.next, w.base); perr != nil {
			return perr
		}
	}
	return appendWork(ctx, tx, w)
}

// appendWork writes the record row of an intent, after the pull request row, and then the audit records, last.
func appendWork(ctx context.Context, tx store.Txn, w *work) error {
	if w.nsRecord != nil {
		if err := putNonswitchRecord(ctx, tx, w.repo, w.pr, w.nsCandidate, w.nsRow); err != nil {
			return err
		}
	}
	for i := range w.audit {
		if _, err := tx.Append(ctx, w.audit[i]); err != nil {
			return fmt.Errorf("append %s record: %w", w.audit[i].Target, err)
		}
	}
	return nil
}

// rememberedGroups is the active groups the repository row remembers, as the forge would list them.
func rememberedGroups(repo forge.RepoID, rs *repoState) []forge.MergeGroup {
	out := make([]forge.MergeGroup, 0, len(rs.Groups))
	for _, g := range rs.Groups {
		mg := forge.MergeGroup{Repo: repo, CandidateSHA: g.Candidate, BaseSHA: g.Base, State: forge.GroupActive}
		for _, m := range g.Members {
			mg.Members = append(mg.Members, forge.QueueMember{PR: m.PR, HeadSHA: m.Head, CandidateSHA: m.Candidate})
		}
		out = append(out, mg)
	}
	return out
}

// blockNonswitchStage turns the nonswitch stage Decide added into the unstorable-record block, so the check lists
// nonswitch once. It appends the stage only when the verdict has none.
func blockNonswitchStage(verdict *Verdict) {
	for i := range verdict.Stages {
		if verdict.Stages[i].ID == StageNonswitch {
			verdict.Stages[i].Disposition = Blocked
			verdict.Stages[i].Reasons = []string{ReasonNonswitchRecordUnstorable}
			return
		}
	}
	verdict.Stages = append(verdict.Stages, Stage{ID: StageNonswitch, Disposition: Blocked, Reasons: []string{ReasonNonswitchRecordUnstorable}})
}
