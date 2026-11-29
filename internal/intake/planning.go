// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Errors of the plan.
var (
	// ErrSwitchTaken means the switch key a plan asks for is taken in the repository: by a flag it already has, in any
	// case, or by another feature's reservation (FLG-1).
	ErrSwitchTaken = errors.New("intake: switch key taken")
	// ErrPlanDenied means the author of a plan is not the spec writer (INT-15).
	ErrPlanDenied = errors.New("intake: plan author denied")
)

// RoleSpecWriter is the role that may submit a plan. The caller supplies the authenticated workload identity (WI-30).
const RoleSpecWriter = "spec-writer"

// maxIdentityBytes bounds the principal and the session of an author or a requester.
const maxIdentityBytes = 128

// PlanAuthor is who wrote a plan. The caller supplies the authenticated workload identity (WI-30); nothing in the
// plan is trusted to say it.
type PlanAuthor struct {
	Role      string
	Principal string
	Session   string
}

// PlanDraft is the spec writer's answer to a [PlanRequest]. It is untrusted (SEC-1). The factory fills the plan's Kind,
// Key, Issue, ScenarioRevision and ScenarioIDs from its rows: a value in the draft that differs is [ErrInvalidDraft].
type PlanDraft struct {
	NodeID     string
	RequestKey string
	Author     PlanAuthor
	// SwitchID is the key of the feature's switch: minted by the first plan of a feature, equal to the feature's key in
	// every later plan, and empty for a task or fix.
	SwitchID string
	Plan     *specplan.Plan
}

func validIdentity(s string, required bool) bool {
	if s == "" {
		return !required
	}
	return validLine(s, maxIdentityBytes)
}

func (d PlanDraft) validate() error {
	if !validKey(d.NodeID) || !validKey(d.RequestKey) {
		return invalidDraft("node ID or request key")
	}
	if d.Plan == nil {
		return invalidDraft("plan")
	}
	if !validIdentity(d.Author.Role, true) || !validIdentity(d.Author.Principal, true) || !validIdentity(d.Author.Session, false) ||
		!validIdentity(d.SwitchID, false) {
		return invalidDraft("author or switch ID")
	}
	if b, err := specplan.EncodePlan(d.Plan); err != nil || len(b) > specplan.MaxDocumentBytes {
		return invalidDraft("plan is over %d bytes", specplan.MaxDocumentBytes)
	}
	return nil
}

func (a PlanAuthor) String() string { return a.Role + ":" + a.Principal }

// SubmitPlan records the spec writer's plan (INT-5, INT-14, INT-15, INT-16, FLG-1, COST-1) and returns its revision.
// Like [Service.Submit] it is a factory state transition: the draft carries no authority. It has to answer the feature's
// current request ([ErrStaleDraft] otherwise), the issue row has to stand (the issue is planning under its approved
// classification and, for a feature, its approved scenarios), and the author has to be the spec writer.
//
// The first plan of a feature mints its switch: the key is validated, checked against the repository's catalog and
// reserved, in the same transaction that records the plan, as a row that is never deleted (FLG-1). A [store.ErrRetry]
// or [store.ErrConflict] rolls the transaction back and is returned: the caller retries with fresh reads.
func (s *Service) SubmitPlan(ctx context.Context, d PlanDraft) (string, error) {
	if err := d.validate(); err != nil {
		return "", err
	}
	if d.Author.Role != RoleSpecWriter {
		return "", ErrPlanDenied
	}
	frow, err := s.readFeatureRow(ctx, d.NodeID)
	if err != nil {
		return "", err
	}
	if frow == nil {
		return "", ErrStaleDraft
	}
	f, err := decodeFeature(*frow)
	if err != nil {
		return "", err
	}
	if !s.planAnswerable(d.NodeID, &f, d.RequestKey) {
		return "", ErrStaleDraft
	}
	var catalog []string
	catalogRead := false
	switchKey := ""
	if f.Kind == TypeFeature && f.Key == "" {
		if err = specplan.ValidateSwitchID(d.SwitchID); err != nil {
			return "", fmt.Errorf("%w: %w", ErrInvalidDraft, err)
		}
		if catalog, err = s.d.Switches.Keys(ctx, forge.RepoID(f.Repo)); err != nil {
			return "", fmt.Errorf("list switch keys: %w", err)
		}
		if specplan.TakenBy(d.SwitchID, catalog) {
			return "", ErrSwitchTaken
		}
		catalogRead, switchKey = true, d.SwitchID
	}
	var rev string
	err = s.featureTx(ctx, forge.RepoID(f.Repo), f.Number, d.NodeID, switchKey, func(ctx context.Context, tx store.Txn, c *featureCtx) ([]audit.Record, error) {
		var rerr error
		rev, rerr = s.recordPlan(ctx, tx, c, d, catalogRead)
		if rerr != nil {
			return nil, rerr
		}
		return c.records, nil
	})
	if err != nil {
		return "", err
	}
	return rev, nil
}

// planAnswerable reports whether the feature row asks for a plan under the key: the key must be the one asked for and
// the one of the current round, so a request filed while the writer answers an older key makes that answer stale (INT-15).
func (s *Service) planAnswerable(node string, f *featureState, key string) bool {
	return f.State == featPlanning && sameKey(key, f.PlanRequested) && key != f.AnsweredKey && sameKey(key, s.planKey(node, f))
}

// fillPlan copies the plan of a draft and fills what the rows say: a value that differs from them is invalid.
func fillPlan(d PlanDraft, f *featureState, key string) (*specplan.Plan, error) {
	p := d.Plan.Clone()
	if p.Kind != "" && string(p.Kind) != f.Kind {
		return nil, invalidDraft("plan kind")
	}
	if p.Issue != 0 && p.Issue != f.Number {
		return nil, invalidDraft("plan issue")
	}
	if p.Key != "" && p.Key != key {
		return nil, invalidDraft("plan key")
	}
	if p.ScenarioRevision != "" && p.ScenarioRevision != f.ScenarioRevision {
		return nil, invalidDraft("plan scenario revision")
	}
	if len(p.ScenarioIDs) != 0 && !slices.Equal(p.ScenarioIDs, f.ScenarioIDs) {
		return nil, invalidDraft("plan scenario IDs")
	}
	p.Kind, p.Key, p.Issue = specplan.Kind(f.Kind), key, f.Number
	p.ScenarioRevision, p.ScenarioIDs = f.ScenarioRevision, slices.Clone(f.ScenarioIDs)
	if err := specplan.Validate(p); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidDraft, err)
	}
	return p, nil
}

// resolveKey is the key a plan has: the feature's, or the one the first plan of a feature mints.
func resolveKey(d PlanDraft, f *featureState) (key string, first bool, err error) {
	switch {
	case f.Kind != TypeFeature:
		if d.SwitchID != "" {
			return "", false, invalidDraft("an unflagged plan has no switch")
		}
		return specplan.IssueKey(f.Number), false, nil
	case f.Key == "":
		return d.SwitchID, true, nil
	case d.SwitchID != f.Key:
		return "", false, invalidDraft("the switch of a feature is fixed")
	}
	return f.Key, false, nil
}

// recordPlan is the body of the transaction of [Service.SubmitPlan], in the write order.
func (s *Service) recordPlan(ctx context.Context, tx store.Txn, c *featureCtx, d PlanDraft, catalogRead bool) (string, error) {
	f := &c.feat
	if !s.planAnswerable(c.node, f, d.RequestKey) {
		return "", ErrStaleDraft
	}
	if err := standing(&c.issue, c.issueRow.ApprovedRevision, f); err != nil {
		return "", err
	}
	key, first, err := resolveKey(d, f)
	if err != nil {
		return "", err
	}
	if first {
		if !catalogRead {
			return "", fmt.Errorf("%w: the feature has no switch yet and the catalog was not read", store.ErrConflict)
		}
		if c.switchRow != nil && !s.ownsSwitch(c.switchRow, c.node) {
			return "", ErrSwitchTaken
		}
	}
	plan, err := fillPlan(d, f, key)
	if err != nil {
		return "", err
	}
	nf := f.clone()
	nf.Seq++
	rev := specplan.PlanRevision(f.Repo, c.node, nf.Seq, plan)
	basis := basisPlan
	if f.Plan != nil {
		nf.Replans++
		basis = basisReplan
	}
	if nf.Histories, err = observePlan(nf.Histories, nf.Bindings, plan); err != nil {
		return "", err
	}
	answered := nf.Requests
	prev := f.PlanRevision
	nf.State, nf.Key, nf.Plan, nf.PlanRevision = featPlanned, key, plan, rev
	nf.AnsweredKey, nf.Requests, nf.Publishing, nf.LastBlocking = d.RequestKey, nil, nil, nil
	ns := c.issue.clone()
	ns.Seq++
	body := renderPlanReceipt(plan, rev, answered)
	if len(body) > maxCommentBytes {
		return "", invalidDraft("the rendered comment is %d bytes, over %d", len(body), maxCommentBytes)
	}
	addReceipt(&ns, newReceipt(c.node, ns.Seq, receiptPlan, body))
	if perr := s.putBoth(ctx, tx, c, &ns, &nf); perr != nil {
		return "", perr
	}
	if first {
		if rerr := s.reserveSwitch(ctx, tx, c, key, f.Repo, f.Number); rerr != nil {
			return "", rerr
		}
	}
	attrs := map[string]string{
		attrRevision: rev, "previous_revision": prev, "seq": strconv.Itoa(nf.Seq), "switch": key,
		"scenario_revision": plan.ScenarioRevision, "complete": strconv.FormatBool(plan.Complete),
		"estimate_tokens": strconv.FormatInt(plan.Estimate.Tokens, 10), "estimate_gpu_seconds": strconv.FormatInt(plan.Estimate.GPUSeconds, 10),
		"estimate_ci_minutes": strconv.FormatInt(plan.Estimate.CIMinutes, 10), "author": d.Author.String(),
		"plan_basis": basis,
	}
	if d.Author.Session != "" {
		attrs["author_session"] = d.Author.Session
	}
	for i := range answered {
		attrs["requested_by."+strconv.Itoa(i)] = answered[i].Role + ":" + answered[i].Principal
		attrs["reason."+strconv.Itoa(i)] = cutUTF8(answered[i].Reason, 1024)
	}
	rec := s.featureRecord(&ns, c.node, f.State, featPlanned, basis, attrs)
	c.records = append(c.records, rec)
	return rev, nil
}

// observePlan observes the declaration of every pull request ID the feature ever had, against the plan: an ID the plan
// no longer has observes none, an unbound one the declaration without a change, a bound one its real declaration. A
// bound pull request can not be removed.
func observePlan(hs []historyEntry, bindings []prBinding, p *specplan.Plan) ([]historyEntry, error) {
	ids := map[string]bool{}
	for _, h := range hs {
		ids[h.PR] = true
	}
	for i := range p.PRs {
		ids[p.PRs[i].ID] = true
	}
	for _, b := range bindings {
		if p.PR(b.PR) == nil {
			return nil, invalidDraft("a pull request that is bound to a change was removed")
		}
	}
	order := make([]string, 0, len(ids))
	for id := range ids {
		order = append(order, id)
	}
	slices.Sort(order)
	var err error
	for _, id := range order {
		var decl *nonswitch.Declaration
		if p.PR(id) != nil {
			i := slices.IndexFunc(bindings, func(b prBinding) bool { return b.PR == id })
			if i >= 0 {
				decl = p.Declaration(id, bindings[i].Change, bindings[i].Number)
			} else {
				decl = p.Declaration(id, "", 0)
			}
		}
		if hs, err = observeHistory(hs, id, decl); err != nil {
			return nil, err
		}
	}
	return hs, nil
}

// ---- switch reservations (FLG-1) ----

// switchRowID is the ID of a switch reservation: "<repo>/<key>".
func switchRowID(repo, key string) string { return repo + "/" + key }

type switchPayload struct {
	V      int    `json:"v"`
	Repo   string `json:"repo"`
	Key    string `json:"key"`
	Node   string `json:"node"`
	Number int    `json:"number"`
}

func (s *Service) ownsSwitch(r *store.Row, node string) bool {
	var p switchPayload
	if err := json.Unmarshal(r.Payload, &p, json.RejectUnknownMembers(true)); err != nil {
		return false
	}
	return r.Kind == store.KindSwitch && p.V == payloadVersion && p.Node == node
}

// reserveSwitch creates the reservation of a key, after the issue row and the feature row were written. A reservation
// that already belongs to this node (a retry after a failure that followed it) is accepted; another node's is
// [ErrSwitchTaken]. A reservation is never deleted.
func (s *Service) reserveSwitch(ctx context.Context, tx store.Txn, c *featureCtx, key, repo string, number int) error {
	if c.switchRow != nil {
		return nil // owned by this node, checked before anything was written
	}
	payload, err := json.Marshal(switchPayload{V: payloadVersion, Repo: repo, Key: key, Node: c.node, Number: number})
	if err != nil {
		return fmt.Errorf("encode switch row: %w", err)
	}
	row := store.Row{Kind: store.KindSwitch, ID: switchRowID(repo, key), Repo: repo, SchemaVersion: payloadVersion, Payload: payload}
	_, err = tx.Put(ctx, row, 0, "")
	if errors.Is(err, store.ErrConflict) {
		have, gerr := tx.Get(ctx, store.KindSwitch, row.ID)
		if gerr != nil {
			return fmt.Errorf("get switch row: %w", gerr)
		}
		if s.ownsSwitch(&have, c.node) {
			return nil
		}
		return ErrSwitchTaken
	}
	if err != nil {
		return fmt.Errorf("put switch row: %w", err)
	}
	return nil
}

// ---- the plan request ----

// planEffects asks the spec writer for a plan when the feature row waits for one that was not asked for yet, and records
// the key on the feature row. It runs outside the re-read's transaction, so it writes the feature row only (the issue
// row is the re-read's to write) and checks the feature row against the issue row as this re-read decided it.
func (s *Service) planEffects(ctx context.Context, issue forge.Issue, p *plan) error {
	var err error
	for range 3 {
		// Another pass may record the same request first: the row is read again and the request, which is idempotent on
		// its key, is not made twice.
		if err = s.planEffectsOnce(ctx, issue, p); !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
	return err
}

func (s *Service) planEffectsOnce(ctx context.Context, issue forge.Issue, p *plan) error {
	frow, err := s.readFeatureRow(ctx, p.node)
	if err != nil || frow == nil {
		return err
	}
	f, err := decodeFeature(*frow)
	if err != nil {
		return err
	}
	if f.State != featPlanning || !stands(&p.st, p.approved, &f) {
		return nil
	}
	key := s.planKey(p.node, &f)
	if f.PlanRequested == key {
		return nil
	}
	req := PlanRequest{
		Key: key, Repo: issue.Repo, Number: issue.Number, NodeID: p.node, Round: f.Round,
		ClassificationRevision: f.ClassificationRevision, ScenarioRevision: f.ScenarioRevision, ScenarioIDs: slices.Clone(f.ScenarioIDs),
		Kind: f.Kind, SwitchKey: f.Key, PreviousPlanRevision: f.PlanRevision,
	}
	if a := p.st.Scenarios; f.Kind == TypeFeature && a != nil && a.Approved != nil {
		req.Scenarios = slices.Clone(a.Approved.Scenarios)
	}
	if f.Kind == TypeFix {
		// The standing check above made the issue row's record the one the feature row names.
		r := p.st.Fix.Recorded
		req.Fix = &FixPlanInput{Revision: r.Revision, Scenario: cloneScenario(r.Scenario), Record: r.Record.Clone()}
	}
	for i := range f.Requests {
		r := &f.Requests[i]
		req.Requests = append(req.Requests, ReplanNote{Role: r.Role, Principal: r.Principal, Kind: r.Kind, PR: r.PR, GateID: r.GateID, Reason: r.Reason})
	}
	if err = s.d.Specs.RequestPlan(ctx, req); err != nil {
		return fmt.Errorf("request plan: %w", err)
	}
	return s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		cur, gerr := getFeatureRow(ctx, tx, p.node)
		if gerr != nil {
			return gerr
		}
		if cur == nil || cur.Version != frow.Version {
			return fmt.Errorf("%w: the feature row moved since it was read", store.ErrConflict)
		}
		nf := f.clone()
		nf.PlanRequested = key
		return putFeatureRow(ctx, tx, p.node, &nf, cur)
	})
}

// ---- reading ----

// PlanView is a copy of the plan of a feature and what hangs on it.
type PlanView struct {
	// Node is the issue node ID of the feature.
	Node string
	// Repo is the forge repository of the feature.
	Repo forge.RepoID
	// Number is the issue number of the feature, in Repo.
	Number   int
	State    string
	Key      string
	Kind     string
	Revision string
	Plan     *specplan.Plan
	Replans  int
	// Histories are the declaration histories of every pull request ID the feature ever had.
	Histories map[string]nonswitch.History
	Bindings  []Binding
	Committed *CommittedSpec
	Estimate  specplan.Estimate
	// Standing says the issue row still stands behind the feature row (the authority rule). For a fix it requires that
	// the record the feature row names is the one the issue row holds.
	Standing bool
	// Fix is the recorded fix of a fix (INT-17): the record QE made and its scenario, read from the issue row and set
	// only when it is the one the feature row names. WI-18 re-derives the authorization from it at merge, against the
	// contract then in force, and never from anything cached.
	Fix *FixView
	// Intent is the approved scenarios of a feature (PIP-15): the revision and the public scenarios the acceptance
	// holdout suite is bound to. It is set only for a feature that stands, and holds public data only.
	Intent *ApprovedIntent
}

// ApprovedIntent is a copy of the approved scenario revision of a feature.
type ApprovedIntent struct {
	Revision  string
	Scenarios []specplan.Scenario
}

// FixView is a copy of the recorded fix of a fix.
type FixView struct {
	Revision         string
	Scenario         specplan.Scenario
	Record           fix.Record
	PolicyGeneration int
}

// Binding binds a pull request of the plan to the change that carries it.
type Binding struct {
	PR     string
	Change string
	Number int
}

// CommittedSpec is where the spec of a plan revision was committed.
type CommittedSpec struct {
	PlanRevision string
	SHA          string
	Ref          string
}

// HandedOff says the spec of the current plan revision was committed (INT-5): the committed record names the revision
// the plan is at now, so a stale commit never counts.
func (v PlanView) HandedOff() bool {
	return v.Committed != nil && v.Committed.PlanRevision == v.Revision
}

// CodingReady says a coder may start work on a pull request of the plan (INT-5, INT-14): the plan stands, is planned
// (a pending replan puts the feature back to planning), and the spec of the current plan revision was committed.
func (v PlanView) CodingReady() bool {
	return v.Standing && v.State == featPlanned && v.Plan != nil && v.HandedOff()
}

// AcceptanceReady says the acceptance of the feature may start: the plan stands, is planned (a pending replan puts
// the feature back to planning), is complete, and every pull request merged (INT-16).
func (v PlanView) AcceptanceReady(merged map[string]bool) bool {
	return v.Standing && v.State == featPlanned && v.Plan != nil && specplan.ReadyForAcceptance(v.Plan, merged)
}

// Plan returns a deep copy of the plan of the feature of an issue node.
func (s *Service) Plan(ctx context.Context, featureNode string) (PlanView, error) {
	var out PlanView
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		out = PlanView{}
		frow, err := getFeatureRow(ctx, tx, featureNode)
		if err != nil {
			return err
		}
		if frow == nil {
			return ErrStaleDraft
		}
		f, err := decodeFeature(*frow)
		if err != nil {
			return err
		}
		irow, err := tx.Get(ctx, store.KindIssue, featureNode)
		if err != nil {
			return fmt.Errorf("get issue row: %w", err)
		}
		st, err := decodeRow(irow)
		if err != nil {
			return err
		}
		out = PlanView{
			Node: featureNode, Repo: forge.RepoID(f.Repo), Number: f.Number, State: f.State, Key: f.Key, Kind: f.Kind, Revision: f.PlanRevision, Replans: f.Replans, Histories: map[string]nonswitch.History{},
			Standing: standing(&st, irow.ApprovedRevision, &f) == nil,
		}
		if f.Plan != nil {
			out.Plan = f.Plan.Clone()
			out.Estimate = f.Plan.Estimate
		}
		if r := st.Fix; f.Kind == TypeFix && r != nil && r.Recorded != nil && r.Recorded.Revision != "" && r.Recorded.Revision == f.FixRevision {
			out.Fix = &FixView{
				Revision: r.Recorded.Revision, Scenario: cloneScenario(r.Recorded.Scenario), Record: r.Recorded.Record.Clone(),
				PolicyGeneration: r.Recorded.PolicyGeneration,
			}
		}
		for _, h := range f.Histories {
			out.Histories[h.PR] = nonswitch.History{Generation: h.Generation, Digest: h.Digest}
		}
		for _, b := range f.Bindings {
			out.Bindings = append(out.Bindings, Binding(b))
		}
		if f.Committed != nil {
			out.Committed = &CommittedSpec{PlanRevision: f.Committed.PlanRevision, SHA: f.Committed.SHA, Ref: f.Committed.Ref}
		}
		if a := st.Scenarios; out.Standing && f.Kind == TypeFeature && a != nil && a.Approved != nil {
			sc := make([]specplan.Scenario, len(a.Approved.Scenarios))
			for i, x := range a.Approved.Scenarios {
				sc[i] = cloneScenario(x)
			}
			out.Intent = &ApprovedIntent{Revision: a.Approved.Revision, Scenarios: sc}
		}
		return nil
	})
	return out, err
}

// BindPullRequest binds a pull request of the plan to the change that carries it (WI-31), and observes the real
// declaration of the pull request in its history. Each plan pull request has one binding and each change is one pull
// request. The caller supplies the change and number from its own authenticated source; the binding is checked against
// the issue row, and only for a feature that stands.
//
// planRevision is the plan revision the coder started from. The binding is refused with [ErrStaleDraft] unless the
// feature is planned (not planning), its current plan revision is planRevision and the spec of that revision is
// committed (INT-5, SEC-10), so a replan between the start and the binding can never attach the old work to the new
// plan.
func (s *Service) BindPullRequest(ctx context.Context, featureNode, planRevision, prID, change string, number int) error {
	if !validKey(featureNode) || !validLine(planRevision, 64) || !validLine(prID, 64) || !validLine(change, 256) || number < 1 {
		return invalidDraft("binding")
	}
	frow, err := s.readFeatureRow(ctx, featureNode)
	if err != nil {
		return err
	}
	if frow == nil {
		return ErrStaleDraft
	}
	f, err := decodeFeature(*frow)
	if err != nil {
		return err
	}
	return s.featureTx(ctx, forge.RepoID(f.Repo), f.Number, featureNode, "", func(ctx context.Context, tx store.Txn, c *featureCtx) ([]audit.Record, error) {
		cf := &c.feat
		if cf.State != featPlanned || cf.Plan == nil || planRevision != cf.PlanRevision ||
			cf.Committed == nil || cf.Committed.PlanRevision != cf.PlanRevision {
			return nil, ErrStaleDraft
		}
		if serr := standing(&c.issue, c.issueRow.ApprovedRevision, cf); serr != nil {
			return nil, serr
		}
		if cf.Plan.PR(prID) == nil {
			return nil, invalidDraft("not a pull request of the plan")
		}
		for _, b := range cf.Bindings {
			if b.PR == prID && b.Change == change && b.Number == number {
				return nil, nil // a repeat
			}
			if b.PR == prID || b.Change == change {
				return nil, invalidDraft("a pull request has one change and a change is one pull request")
			}
		}
		nf := cf.clone()
		decl := cf.Plan.Declaration(prID, change, number)
		if nf.Histories, err = observeHistory(nf.Histories, prID, decl); err != nil {
			return nil, err
		}
		nf.Bindings = append(nf.Bindings, prBinding{PR: prID, Change: change, Number: number})
		slices.SortFunc(nf.Bindings, func(a, b prBinding) int { return cmpStr(a.PR, b.PR) })
		ns := c.issue.clone()
		if perr := s.putBoth(ctx, tx, c, &ns, &nf); perr != nil {
			return nil, perr
		}
		attrs := map[string]string{"pr": prID, "change": change, "number": strconv.Itoa(number), attrRevision: cf.PlanRevision}
		return []audit.Record{s.featureRecord(&ns, c.node, cf.State, cf.State, basisPRBound, attrs)}, nil
	})
}

// renderPlanReceipt is the comment that shows the plan the factory recorded. Everything in it is escaped and shown whole.
func renderPlanReceipt(p *specplan.Plan, revision string, answered []replanRequest) string {
	var b strings.Builder
	b.WriteString("**Lightsout recorded a plan.**\n\n")
	fmt.Fprintf(&b, "- Key: %s\n", markdown.Code(p.Key, 64))
	fmt.Fprintf(&b, "- Plan revision: %s\n", markdown.Code(revision, 64))
	if p.ScenarioRevision != "" {
		fmt.Fprintf(&b, "- Scenario revision: %s\n", markdown.Code(p.ScenarioRevision, 64))
	}
	fmt.Fprintf(&b, "- Complete: %t\n", p.Complete)
	fmt.Fprintf(&b, "- Estimate: %d tokens, %d GPU seconds, %d CI minutes\n", p.Estimate.Tokens, p.Estimate.GPUSeconds, p.Estimate.CIMinutes)
	b.WriteString("- Pull requests:\n")
	for i := range p.PRs {
		fmt.Fprintf(&b, "  - %s: %s\n", markdown.Code(p.PRs[i].ID, 64), markdown.EscapeWhole(p.PRs[i].Title))
	}
	if len(answered) > 0 {
		b.WriteString("- Replanned because:\n")
		for i := range answered {
			r := &answered[i]
			fmt.Fprintf(&b, "  - %s (%s): %s\n", markdown.Code(r.Role, 64), markdown.Escape(r.Kind, 32), markdown.Escape(cutUTF8(r.Reason, 1024), 1200))
		}
	}
	return b.String()
}

// PullRequestPlan reports whether pr is a factory pull request, and if so the plan of its feature and its plan PR ID
// (WI-18). It is one only when all of these hold, read at call time from the stores and never from the pull request's
// text: the head is in the same repository; the head ref is exactly [specplan.BranchName] of a key and a plan PR ID;
// the switch row of the key names a feature node that stands and has a plan; the plan has that PR; and the
// feature's bindings hold {PR: id, Number: pr.Number}. A fork, a number that was never bound and a binding that was
// replaced are each not a factory pull request. The caller decides what a human pull request is allowed.
func (s *Service) PullRequestPlan(ctx context.Context, repo forge.RepoID, pr forge.PullRequest) (PlanView, string, bool, error) {
	key, id, ok := parseFactoryBranch(pr.HeadRef)
	if !ok || pr.HeadRepo != repo || pr.Repo != repo || pr.Number < 1 {
		return PlanView{}, "", false, nil
	}
	var node string
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		node = ""
		row, gerr := tx.Get(ctx, store.KindSwitch, switchRowID(string(repo), key))
		if errors.Is(gerr, store.ErrNotFound) {
			return nil
		}
		if gerr != nil {
			return fmt.Errorf("get switch row: %w", gerr)
		}
		if p, ok := decodeSwitch(row.Payload); ok && p.V == payloadVersion && p.Key == key && p.Repo == string(repo) {
			node = p.Node
		}
		return nil
	})
	if err != nil {
		return PlanView{}, "", false, err
	}
	if node == "" {
		return PlanView{}, "", false, nil
	}
	v, err := s.Plan(ctx, node)
	if errors.Is(err, ErrStaleDraft) {
		return PlanView{}, "", false, nil
	}
	if err != nil {
		return PlanView{}, "", false, err
	}
	if !v.Standing || v.Plan == nil || v.Key != key || v.Plan.PR(id) == nil {
		return PlanView{}, "", false, nil
	}
	if !slices.ContainsFunc(v.Bindings, func(b Binding) bool { return b.PR == id && b.Number == pr.Number }) {
		return PlanView{}, "", false, nil
	}
	return v, id, true, nil
}

// decodeSwitch decodes a switch row's payload strictly. ok is false for a payload that is not one.
func decodeSwitch(raw []byte) (p switchPayload, ok bool) {
	if err := json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)); err != nil {
		return switchPayload{}, false
	}
	return p, true
}

// parseFactoryBranch splits "lightsout/<key>/pr/<id>" and accepts it only if [specplan.BranchName] gives the same
// ref back, so no other spelling of the ref is a factory branch.
func parseFactoryBranch(ref string) (key, id string, ok bool) {
	rest, found := strings.CutPrefix(ref, "lightsout/")
	if !found {
		return "", "", false
	}
	key, id, found = strings.Cut(rest, "/pr/")
	if !found || key == "" || id == "" || specplan.BranchName(key, id) != ref {
		return "", "", false
	}
	return key, id, true
}
