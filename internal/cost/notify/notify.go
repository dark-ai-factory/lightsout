// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package notify posts the cost notices of COST-1 to the issue: a notice when a feature goes over the estimate of
// its plan or a listed team over its monthly budget, and an estimate-versus-actual receipt at a milestone. A notice
// informs the ideator and the code owners. It never pauses work.
//
// A notice is posted at most once per key, through a durable cost-notice row: the body is rendered and stored first,
// then posted exactly as stored, then the row is marked posted together with its audit record. See
// docs/design/cost.md for the protocol and its one residual double post.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

// DefaultLeaseTTL is how long a caller that is posting a notice holds it before another caller may take it over.
const DefaultLeaseTTL = 2 * time.Minute

// ErrNotIssue means the node is a pull request, not an issue.
var ErrNotIssue = errors.New("notify: node is a pull request")

// ErrInProgress means another caller holds the notice and is posting it, so it is neither posted nor failed: the
// caller retries later.
var ErrInProgress = errors.New("notify: notice in progress")

// ErrMoved means the issue is not bound as it lives now (it was transferred and intake has not yet adopted it, or it
// has no intake row), so no notice is posted on it: retry after intake rereads the issue.
var ErrMoved = errors.New("notify: issue not bound as it lives now")

// ErrInvalidMilestone means a milestone is not one of the closed forms.
var ErrInvalidMilestone = errors.New("notify: invalid milestone")

// Milestone names the point of a feature's life a receipt is for.
type Milestone string

// MilestoneMerged is the receipt for a merged change.
func MilestoneMerged(change string) Milestone { return Milestone("merged:" + change) }

// MilestoneAccepted is the receipt for acceptance round n.
func MilestoneAccepted(round int) Milestone { return Milestone("accepted:" + strconv.Itoa(round)) }

var milestonePattern = regexp.MustCompile(`^(merged:[\x21-\x7e]{1,256}|accepted:\d{1,9})$`)

// Config configures a [Notifier]. Everything but LeaseTTL is required.
type Config struct {
	Store    store.Store
	Meter    Totals
	Plans    PlanSource
	Subjects SubjectSource
	Policy   PolicySource
	// Owners builds the vetter of the owners of an active policy, see [OwnersFrom].
	Owners  func(ctx context.Context, a *activation.Active) MentionVetter
	Forge   Forge
	Install InstallSource
	Clock   func() time.Time
	// LeaseTTL is how long a posting caller holds a notice. Zero means [DefaultLeaseTTL].
	LeaseTTL time.Duration
	// Identity is the factory identity on the audit records, and BuildVersion their template version.
	Identity     string
	BuildVersion string
	// FactoryActor is the factory's own account on the forge: only its comments count as our notices.
	FactoryActor forge.Actor
	Logger       *slog.Logger
}

// Notifier posts cost notices. It holds no per-notice state and is safe for concurrent use.
type Notifier struct{ cfg Config }

// New validates the configuration.
func New(cfg Config) (*Notifier, error) {
	switch {
	case cfg.Store == nil:
		return nil, errors.New("notify: nil store")
	case cfg.Meter == nil:
		return nil, errors.New("notify: nil meter")
	case cfg.Plans == nil:
		return nil, errors.New("notify: nil plan source")
	case cfg.Subjects == nil:
		return nil, errors.New("notify: nil subject source")
	case cfg.Policy == nil:
		return nil, errors.New("notify: nil policy source")
	case cfg.Owners == nil:
		return nil, errors.New("notify: nil owners function")
	case cfg.Forge == nil:
		return nil, errors.New("notify: nil forge")
	case cfg.Install == nil:
		return nil, errors.New("notify: nil install source")
	case cfg.Clock == nil:
		return nil, errors.New("notify: nil clock")
	case cfg.Logger == nil:
		return nil, errors.New("notify: nil logger")
	case cfg.Identity == "":
		return nil, errors.New("notify: empty identity")
	case cfg.BuildVersion == "":
		return nil, errors.New("notify: empty build version")
	case cfg.FactoryActor.ID == "":
		return nil, errors.New("notify: the factory actor needs an ID")
	case cfg.LeaseTTL < 0:
		return nil, errors.New("notify: negative lease TTL")
	}
	if cfg.LeaseTTL == 0 {
		cfg.LeaseTTL = DefaultLeaseTTL
	}
	return &Notifier{cfg: cfg}, nil
}

// notice is one thing to post: its key, and how to render it once.
type notice struct {
	scope        string
	node         string
	team         string
	period       string
	planRevision string
	milestone    string
	target       string
	// render builds the body and audit attributes for the issue the notice is posted on.
	render func(ctx context.Context, issue forge.Issue, subj intake.NoticeSubject, rowID, installForge string) (string, map[string]string, error)
}

func (nt *notice) rowID() string {
	switch nt.scope {
	case scopeTeam:
		return noticeID(nt.scope, nt.team, nt.period, "")
	case scopeReport:
		return noticeID(nt.scope, nt.node, nt.planRevision, nt.milestone)
	}
	return noticeID(nt.scope, nt.node, nt.planRevision, "")
}

// Notify checks the feature of node against the estimate of its plan and, for a non-zero charge, the charge's team
// against its budget for the charge's UTC month, and posts a notice for each that is over. It never changes the
// feature and never pauses work. A feature with no plan yet has no estimate to exceed; a team breach is still
// posted. A zero charge skips the team check. Callers pass each of [cost.Recorded.Charges]: the period is the month
// the record was charged in, not the month it is now, so a breach found at midnight or retried later is still the
// right month's.
//
// A nil result means the notice is posted or was already posted. [ErrInProgress] means another caller holds it, so
// retry later, and [ErrMoved] that the issue is not bound as it lives now. The charge must be valid (a team key and a
// YYYY-MM period) and the feature must have a record charged to that team in that month, or the call is
// [runrecord.ErrInvalid].
func (n *Notifier) Notify(ctx context.Context, node string, c cost.Charge) error {
	if node == "" {
		return fmt.Errorf("%w: empty feature node", runrecord.ErrInvalid)
	}
	var start, end time.Time
	if c != (cost.Charge{}) {
		if c.Team == "" || len(c.Team) > 193 || !printableASCII(c.Team) {
			return fmt.Errorf("%w: team key", runrecord.ErrInvalid)
		}
		var perr error
		start, perr = time.Parse("2006-01", c.Period)
		if !periodPattern.MatchString(c.Period) || perr != nil {
			return fmt.Errorf("%w: period", runrecord.ErrInvalid)
		}
		end = start.AddDate(0, 1, 0)
	}
	return errors.Join(n.notifyFeature(ctx, node), n.notifyTeam(ctx, node, c, start, end))
}

func (n *Notifier) notifyFeature(ctx context.Context, node string) error {
	pv, err := n.cfg.Plans.Plan(ctx, node)
	switch {
	case errors.Is(err, intake.ErrStaleDraft):
		return nil
	case err != nil:
		return fmt.Errorf("read plan: %w", err)
	case !pv.Standing || pv.Plan == nil:
		return nil
	}
	tot, err := n.cfg.Meter.Feature(ctx, node)
	if err != nil {
		return fmt.Errorf("total feature cost: %w", err)
	}
	over := cost.Over(pv.Estimate, tot.All)
	if len(over) == 0 {
		return nil
	}
	est := pv.Estimate
	return n.post(ctx, &notice{
		scope: scopeFeature, node: node, planRevision: pv.Revision, target: "cost-over-budget",
		render: func(ctx context.Context, issue forge.Issue, subj intake.NoticeSubject, rowID, installForge string) (string, map[string]string, error) {
			v := view{scope: scopeFeature, rowID: rowID, est: &est, actual: tot.All, failed: tot.Failed, over: over}
			return n.finish(ctx, issue, subj, installForge, v, pv.Revision)
		},
	}, node)
}

// notifyTeam checks the team of a charge Notify has already validated; start and end bound its month.
func (n *Notifier) notifyTeam(ctx context.Context, node string, c cost.Charge, start, end time.Time) error {
	if c == (cost.Charge{}) {
		return nil
	}
	team, period := c.Team, c.Period
	cfg, err := n.install(ctx)
	if err != nil {
		return err
	}
	var budget *install.Budget
	for _, tb := range cfg.Budgets().Teams {
		if tb.TeamID == team {
			b := tb.Budget
			budget = &b
		}
	}
	if budget == nil {
		return nil
	}
	tot, err := n.cfg.Meter.Team(ctx, team, start, end)
	if err != nil {
		return fmt.Errorf("total team cost: %w", err)
	}
	over := cost.OverBudget(*budget, tot.All)
	if len(over) == 0 {
		return nil
	}
	charged, err := n.cfg.Meter.Sum(ctx, runrecord.Filter{Feature: node, Team: team, From: start, To: end})
	if err != nil {
		return fmt.Errorf("total feature cost of team: %w", err)
	}
	if charged.Records == 0 {
		return fmt.Errorf("%w: feature has no record charged to team in the period", runrecord.ErrInvalid)
	}
	return n.post(ctx, &notice{
		scope: scopeTeam, node: node, team: team, period: period, target: "cost-over-budget",
		render: func(ctx context.Context, issue forge.Issue, subj intake.NoticeSubject, rowID, installForge string) (string, map[string]string, error) {
			v := view{scope: scopeTeam, rowID: rowID, team: team, period: period, budget: budget, actual: tot.All, failed: tot.Failed, over: over}
			return n.finish(ctx, issue, subj, installForge, v, "")
		},
	}, node)
}

// Report posts the estimate-versus-actual receipt of the feature at milestone, once per (node, plan revision,
// milestone). Without a plan the receipt shows the actual cost and "no estimate". A nil result means the receipt is
// posted or was already posted, and [ErrInProgress] means another caller holds it, so retry later.
func (n *Notifier) Report(ctx context.Context, node string, m Milestone) error {
	if !milestonePattern.MatchString(string(m)) {
		return fmt.Errorf("%w: %q", ErrInvalidMilestone, string(m))
	}
	if node == "" {
		return fmt.Errorf("%w: empty feature node", runrecord.ErrInvalid)
	}
	pv, err := n.cfg.Plans.Plan(ctx, node)
	var est *specplan.Estimate
	rev := ""
	switch {
	case errors.Is(err, intake.ErrStaleDraft):
	case err != nil:
		return fmt.Errorf("read plan: %w", err)
	case pv.Standing && pv.Plan != nil:
		e := pv.Estimate
		est, rev = &e, pv.Revision
	}
	tot, err := n.cfg.Meter.Feature(ctx, node)
	if err != nil {
		return fmt.Errorf("total feature cost: %w", err)
	}
	var over []cost.Dimension
	if est != nil {
		over = cost.Over(*est, tot.All)
	}
	return n.post(ctx, &notice{
		scope: scopeReport, node: node, planRevision: rev, milestone: string(m), target: "cost-report",
		render: func(ctx context.Context, issue forge.Issue, subj intake.NoticeSubject, rowID, installForge string) (string, map[string]string, error) {
			v := view{scope: scopeReport, rowID: rowID, milestone: string(m), est: est, actual: tot.All, failed: tot.Failed, over: over}
			return n.finish(ctx, issue, subj, installForge, v, rev)
		},
	}, node)
}

// finish adds the cc line to v and renders the body and attributes.
func (n *Notifier) finish(ctx context.Context, issue forge.Issue, subj intake.NoticeSubject, installForge string, v view, planRevision string) (string, map[string]string, error) {
	cc, err := n.ccLine(ctx, issue, subj, installForge)
	if err != nil {
		return "", nil, err
	}
	v.cc = cc
	body := render(v)
	if len(body) > maxBodyBytes {
		return "", nil, fmt.Errorf("notify: rendered body is %d bytes, more than %d", len(body), maxBodyBytes)
	}
	return body, attrs(v, planRevision), nil
}

func printableASCII(s string) bool {
	for i := range len(s) {
		if s[i] < '!' || s[i] > '~' {
			return false
		}
	}
	return true
}

// install reads the current install config, which must exist.
func (n *Notifier) install(ctx context.Context) (*install.Config, error) {
	cfg, err := n.cfg.Install.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read install config: %w", err)
	}
	if cfg == nil {
		return nil, errors.New("read install config: nil config")
	}
	return cfg, nil
}

// issueOf reads the issue of a node, which must be an issue and not a pull request.
func (n *Notifier) issueOf(ctx context.Context, node string) (forge.Issue, error) {
	issue, err := n.cfg.Forge.GetIssueByNodeID(ctx, node)
	if err != nil {
		return forge.Issue{}, fmt.Errorf("get issue: %w", err)
	}
	if issue.IsPullRequest {
		return forge.Issue{}, ErrNotIssue
	}
	return issue, nil
}

// post runs the protocol for one notice, called by the issue node of the caller:
//
//  1. Read the row. With none, check the caller's issue is bound as it lives now ([ErrMoved] otherwise, with nothing
//     written), render the body and create it pending with a lease. A posted row is done, a pending row with a live
//     lease belongs to another caller, and a pending row past its lease is taken over by a compare-and-swap that
//     extends the lease.
//  2. Post the STORED body on its issue. A created row posts at once: only one caller can create a row, so no earlier
//     post exists and the comment list is not read, which keeps a long or incomplete thread from blocking the first
//     notice. A taken-over row lists the comments of its issue first and posts unless the factory's own, unedited
//     comment with exactly that body is already there; a list that is [forge.ErrIncomplete] is logged and the notice
//     posted anyway, since a late duplicate informational comment is better than none.
//  3. In one transaction, compare-and-swap the row to posted and append the audit record.
//
// A stored body is posted only on the issue it was rendered for, and only while intake has that issue bound as it
// lives now (see takeOver).
func (n *Notifier) post(ctx context.Context, nt *notice, callerNode string) error {
	id := nt.rowID()
	inst, err := n.install(ctx)
	if err != nil {
		return err
	}
	installForge := inst.Installation().Forge
	cur, version, found, err := n.readRow(ctx, id)
	if err != nil {
		return err
	}
	if found {
		if cur.State == statePosted {
			return nil
		}
		if n.cfg.Clock().UTC().Before(cur.LeaseUntil) {
			return ErrInProgress
		}
	}
	caller, err := n.issueOf(ctx, callerNode)
	if err != nil {
		return err
	}
	var p payload
	target := caller
	created := !found
	if created {
		subj, serr := n.currentSubject(ctx, caller)
		if serr != nil {
			return serr
		}
		body, at, rerr := nt.render(ctx, caller, subj, id, installForge)
		if rerr != nil {
			return rerr
		}
		// Read the clock after the slow reads above, so the lease is measured from the write and not from before them.
		now := n.cfg.Clock().UTC()
		p = payload{
			Scope: nt.scope, Node: callerNode, Repo: string(caller.Repo), Number: caller.Number, Team: nt.team, Period: nt.period,
			PlanRevision: nt.planRevision, Milestone: nt.milestone, State: statePending, Body: body,
			LeaseUntil: now.Add(n.cfg.LeaseTTL), Attrs: at,
		}
		if version, err = n.putRow(ctx, id, caller, &p, 0); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return ErrInProgress
			}
			return err
		}
	} else if p, target, version, err = n.takeOver(ctx, nt, id, cur, version, caller, installForge); err != nil {
		return err
	}
	commentID, postErr := n.ensurePosted(ctx, id, target, &p, created)
	if postErr != nil {
		return errors.Join(postErr, n.release(ctx, id, target, &p, version))
	}
	return n.markPosted(ctx, nt, id, target, &p, version, commentID)
}

// currentSubject reads the notice subject of issue and requires intake to have it bound as it lives now: no intake row
// or a row of another repository or number is [ErrMoved] (SEC-10).
func (n *Notifier) currentSubject(ctx context.Context, issue forge.Issue) (intake.NoticeSubject, error) {
	subj, err := n.cfg.Subjects.NoticeSubject(ctx, issue)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return intake.NoticeSubject{}, ErrMoved
	case err != nil:
		return intake.NoticeSubject{}, fmt.Errorf("read notice subject: %w", err)
	case !subj.Current:
		return intake.NoticeSubject{}, ErrMoved
	}
	return subj, nil
}

// takeOver takes a pending row whose lease ran out: it extends the lease by compare-and-swap. The stored body is
// posted only if the stored issue still lives at the (repo, number) the body was rendered for and intake has it bound
// as it lives now. Otherwise:
//
//   - a team notice moves to the caller's issue with a body rendered for it, which needs the caller's issue to be
//     current ([ErrMoved] otherwise); this covers a stored issue that is gone, a pull request, moved or not current;
//   - a feature or report notice whose issue moved is rendered again for the live issue (the caller's, the same node)
//     if that is current, and is [ErrMoved] if it is not, so the old body, with its mentions, never reaches the new
//     repository. Residual: if an earlier post was carried over by the transfer, the re-rendered notice is a second
//     comment on the issue.
//
// It returns the row, the issue to post on and the new version.
func (n *Notifier) takeOver(ctx context.Context, nt *notice, id string, cur payload, version store.Version, caller forge.Issue, installForge string) (p payload, target forge.Issue, _ store.Version, _ error) {
	p = cur
	stored, serr := n.issueOf(ctx, cur.Node)
	gone := errors.Is(serr, forge.ErrNotFound) || errors.Is(serr, ErrNotIssue)
	if serr != nil && (!gone || nt.scope != scopeTeam) {
		return p, target, 0, serr
	}
	storedOK := false
	if serr == nil && string(stored.Repo) == cur.Repo && stored.Number == cur.Number {
		subj, err := n.cfg.Subjects.NoticeSubject(ctx, stored)
		switch {
		case err == nil:
			storedOK = subj.Current
		case !errors.Is(err, store.ErrNotFound):
			return p, target, 0, fmt.Errorf("read notice subject: %w", err)
		}
	}
	if storedOK {
		target = stored
	} else {
		subj, err := n.currentSubject(ctx, caller)
		if err != nil {
			return p, target, 0, err
		}
		body, at, rerr := nt.render(ctx, caller, subj, id, installForge)
		if rerr != nil {
			return p, target, 0, rerr
		}
		target = caller
		p.Node, p.Repo, p.Number, p.Body, p.Attrs = caller.NodeID, string(caller.Repo), caller.Number, body, at
	}
	p.LeaseUntil = n.cfg.Clock().UTC().Add(n.cfg.LeaseTTL)
	v, err := n.putRow(ctx, id, target, &p, version)
	if errors.Is(err, store.ErrConflict) {
		return p, target, 0, ErrInProgress
	}
	return p, target, v, err
}

// release gives up the lease after a failed post by setting it to now, so the next call takes the row over at once. It is
// best effort: if it fails too, the lease simply runs out.
func (n *Notifier) release(ctx context.Context, id string, issue forge.Issue, p *payload, version store.Version) error {
	p.LeaseUntil = n.cfg.Clock().UTC()
	if _, err := n.putRow(ctx, id, issue, p, version); err != nil {
		return fmt.Errorf("release notice lease: %w", err)
	}
	return nil
}

// readRow reads the row of id.
func (n *Notifier) readRow(ctx context.Context, id string) (p payload, v store.Version, found bool, err error) {
	err = n.cfg.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		row, gerr := tx.Get(ctx, store.KindCostNotice, id)
		if errors.Is(gerr, store.ErrNotFound) {
			found = false
			return nil
		}
		if gerr != nil {
			return fmt.Errorf("get cost-notice row: %w", gerr)
		}
		var derr error
		if p, derr = decodeRow(row); derr != nil {
			return derr
		}
		v, found = row.Version, true
		return nil
	})
	return p, v, found, err
}

// putRow writes the row. expect 0 creates it. Row.Repo is the issue's repo, or the team key for a team notice.
func (n *Notifier) putRow(ctx context.Context, id string, issue forge.Issue, p *payload, expect store.Version) (store.Version, error) {
	repo := string(issue.Repo)
	if p.Scope == scopeTeam {
		repo = p.Team
	}
	row, err := p.storeRow(id, repo)
	if err != nil {
		return 0, err
	}
	var v store.Version
	err = n.cfg.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var perr error
		v, perr = tx.Put(ctx, row, expect, "")
		return perr
	})
	if err != nil {
		return 0, fmt.Errorf("write cost-notice row: %w", err)
	}
	return v, nil
}

// ensurePosted makes the stored body one comment of the issue and returns its ID. A created row has no earlier post, so
// it posts without listing. A failed post is returned and leaves the row pending, so a later call posts it.
func (n *Notifier) ensurePosted(ctx context.Context, id string, issue forge.Issue, p *payload, created bool) (string, error) {
	if !created {
		comments, err := n.cfg.Forge.ListComments(ctx, issue.Repo, issue.Number)
		switch {
		case errors.Is(err, forge.ErrIncomplete):
			// An incomplete thread cannot prove the notice is absent, and must not stop it: post anyway.
			n.cfg.Logger.WarnContext(ctx, "cost_notice_dedup_incomplete")
		case err != nil:
			return "", fmt.Errorf("list comments: %w", err)
		default:
			marker := markerLine(id)
			marked := false
			for i := range comments {
				c := &comments[i]
				if c.Author.ID != n.cfg.FactoryActor.ID || !hasPrefix(c.Body, marker) {
					continue
				}
				marked = true
				if c.Edit == forge.EditOriginal && c.Body == p.Body {
					return c.ID, nil
				}
			}
			if marked {
				n.cfg.Logger.WarnContext(ctx, "cost_notice_mismatch")
			}
		}
	}
	c, err := n.cfg.Forge.CreateComment(ctx, issue.Repo, issue.Number, p.Body)
	if err != nil {
		return "", fmt.Errorf("create comment: %w", err)
	}
	return c.ID, nil
}

// markPosted records the post and its audit entry in one transaction.
func (n *Notifier) markPosted(ctx context.Context, nt *notice, id string, issue forge.Issue, p *payload, version store.Version, commentID string) error {
	valid := validCommentID(commentID)
	if !valid {
		n.cfg.Logger.WarnContext(ctx, "cost_notice_comment_id_invalid")
	}
	p.State = statePosted
	p.CommentID = ""
	if valid {
		p.CommentID = commentID
	}
	repo := string(issue.Repo)
	if p.Scope == scopeTeam {
		repo = p.Team
	}
	row, err := p.storeRow(id, repo)
	if err != nil {
		return err
	}
	at := map[string]string{}
	for k, v := range p.Attrs {
		at[k] = v
	}
	if valid {
		at["comment_id"] = commentID
	}
	rec := audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: n.cfg.Identity},
		TemplateVersion: n.cfg.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectIssue, Repo: string(issue.Repo), ID: issue.NodeID},
		Action:          audit.ActionStateTransition,
		Target:          nt.target,
		Outcome:         "ok",
		Attrs:           at,
	}
	err = n.cfg.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		if _, perr := tx.Put(ctx, row, version, ""); perr != nil {
			return fmt.Errorf("mark cost-notice row posted: %w", perr)
		}
		if _, aerr := tx.Append(ctx, rec); aerr != nil {
			return fmt.Errorf("append cost audit record: %w", aerr)
		}
		return nil
	})
	return err
}

func validCommentID(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	return printableASCII(s)
}

func hasPrefix(s, prefix string) bool { return len(s) >= len(prefix) && s[:len(prefix)] == prefix }
