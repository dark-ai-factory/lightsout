// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

// stateNone is the "from" of the first record of a row.
const stateNone = "none"

// Verbs of the scenario approval (INT-4).
const (
	VerbApproveScenarios = "approve-scenarios"
	VerbRejectScenarios  = "reject-scenarios"
)

// maxRejectionBytes bounds the reasons recorded with a rejection.
const maxRejectionBytes = 8 << 10

// Reasons for a transition of the scenario states.
const (
	basisScenariosRequested = "scenarios-requested"
	basisScenariosProposed  = "scenarios-proposed"
	basisScenariosTampered  = "scenarios-tampered"
	basisScenariosApproved  = "scenarios-approved"
	basisScenariosRejected  = "scenarios-rejected"
	basisPlanRequested      = "plan-requested"
)

// scenarioProposal is what the ideator is asked to approve.
type scenarioProposal struct {
	Seq       int                 `json:"seq"`
	Revision  string              `json:"revision"`
	Scenarios []specplan.Scenario `json:"scenarios"`
}

// scenarioApproval is the standing approval of scenarios. It holds the approved text, which the spec commits.
type scenarioApproval struct {
	Revision   string              `json:"revision"`
	IDs        []string            `json:"ids"`
	DecisionID string              `json:"decision_id"`
	Scenarios  []specplan.Scenario `json:"scenarios"`
}

// rejectedComment is one comment of the ideator that was recorded as a reason for a rejection.
type rejectedComment struct {
	ID             string `json:"id"`
	ContentVersion string `json:"content_version"`
	SHA256         string `json:"sha256"`
}

// rejection is why the ideator rejected a scenario proposal: the comments they posted between the proposal and the
// command. The text is the ideator's own, untrusted like any other.
type rejection struct {
	Revision       string            `json:"revision"`
	Text           string            `json:"text"`
	Truncated      bool              `json:"truncated"`
	Comments       []rejectedComment `json:"comments"`
	ExcludedEdited int               `json:"excluded_edited"`
	// Ident is where the issue lived when it was rejected: a rejection does not follow an issue that moved.
	Ident ident `json:"ident"`
}

type scenarioState struct {
	// Round counts the times the issue entered state scenarios, so no request key repeats.
	Round         int               `json:"round"`
	Requested     string            `json:"requested"`
	AnsweredKey   string            `json:"answered_key"`
	Proposed      *scenarioProposal `json:"proposed,omitzero"`
	Approved      *scenarioApproval `json:"approved,omitzero"`
	EverApproved  bool              `json:"ever_approved"`
	LastRejection *rejection        `json:"last_rejection,omitzero"`
}

func (c *scenarioState) clone() *scenarioState {
	if c == nil {
		return nil
	}
	n := *c
	if c.Proposed != nil {
		p := *c.Proposed
		p.Scenarios = slices.Clone(p.Scenarios)
		n.Proposed = &p
	}
	if c.Approved != nil {
		a := *c.Approved
		a.IDs = slices.Clone(a.IDs)
		a.Scenarios = slices.Clone(a.Scenarios)
		n.Approved = &a
	}
	if c.LastRejection != nil {
		r := *c.LastRejection
		r.Comments = slices.Clone(r.Comments)
		n.LastRejection = &r
	}
	return &n
}

// featureLink mirrors the feature row on the issue row.
type featureLink struct {
	Round        int    `json:"round"`
	State        string `json:"state"`
	Key          string `json:"key"`
	PlanRevision string `json:"plan_revision"`
}

// RejectionNote is the ideator's reasons for rejecting scenarios, as the next request carries them.
type RejectionNote struct {
	Revision string
	// Text is the ideator's own words, untrusted: the consumer escapes it.
	Text string
}

// ScenarioRequest asks the scenario writer (QE) for scenarios. Key identifies the request, so a writer that sees it
// twice does the work once.
type ScenarioRequest struct {
	Key                    string
	Repo                   forge.RepoID
	Number                 int
	NodeID                 string
	Round                  int
	ClassificationRevision string
	// Previous is the ideator's reasons for the last rejection, when there is one.
	Previous *RejectionNote
	// Kind is ScenarioKindFeature, or ScenarioKindFix when QE is asked for the fix record and the one visible scenario
	// of a fix (INT-17), which it answers with [Service.SubmitFix]. Paths are the paths the classification names,
	// for a fix.
	Kind  string
	Paths []string
}

// Kinds of a [ScenarioRequest].
const (
	ScenarioKindFeature = "feature"
	ScenarioKindFix     = "fix"
)

// ScenarioWriter starts the writing of scenarios. The writer answers by calling [Service.SubmitScenarios]. It must be
// idempotent on ScenarioRequest.Key.
type ScenarioWriter interface {
	RequestScenarios(ctx context.Context, req ScenarioRequest) error
}

func rejectionNote(st *issueState) *RejectionNote {
	if st.Scenarios == nil || st.Scenarios.LastRejection == nil || st.Scenarios.LastRejection.Ident != st.Ident {
		return nil
	}
	r := st.Scenarios.LastRejection
	return &RejectionNote{Revision: r.Revision, Text: r.Text}
}

// scenarioKey identifies one scenario request, keyed like the refinement key so another issue's request can not be
// answered with it (SEC-1).
func (s *Service) scenarioKey(node string, bindingGen, round int, classRev string) string {
	h := hmac.New(sha256.New, s.cfg.RefineKeySecret)
	lp(h, domainScenarioKey)
	lp(h, node)
	lp(h, strconv.Itoa(bindingGen))
	lp(h, strconv.Itoa(round))
	lp(h, classRev)
	return "intake-scenarios/" + sum(h)
}

// ScenarioDraft is the scenario writer's answer to a [ScenarioRequest]. It is untrusted (SEC-1). It has no layer: QE
// chooses the layer when it binds a scenario to a holdout (INT-21).
type ScenarioDraft struct {
	NodeID     string
	RequestKey string
	Scenarios  []specplan.Scenario
}

type preparedScenarios struct {
	seq      int
	revision string
	rcpt     receipt
}

// SubmitScenarios records the scenario writer's answer and asks the ideator to approve it (INT-4). It returns the
// revision the ideator names. Like [Service.Submit] it is a factory state transition and grants nothing: the draft only
// has to answer the issue's current request.
func (s *Service) SubmitScenarios(ctx context.Context, d ScenarioDraft) (string, error) {
	if !validKey(d.NodeID) || !validKey(d.RequestKey) {
		return "", invalidDraft("node ID or request key")
	}
	if err := specplan.ValidateScenarios(d.Scenarios); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidDraft, err)
	}
	for range 3 {
		rev, retry, err := s.submitScenariosOnce(ctx, d)
		if !retry {
			return rev, err
		}
	}
	return "", fmt.Errorf("submit scenarios: %w", store.ErrConflict)
}

// scenariosAnswerable reports whether the row asks for scenarios under the key.
func scenariosAnswerable(st *issueState, approved, key string) bool {
	return st.State == stateScenarios && st.Scenarios != nil && sameKey(key, st.Scenarios.Requested) && key != st.Scenarios.AnsweredKey &&
		st.Classification != nil && st.Classification.Revision != "" && st.Classification.Revision == approved &&
		st.Classification.Type == TypeFeature
}

func (s *Service) submitScenariosOnce(ctx context.Context, d ScenarioDraft) (rev string, retry bool, err error) {
	cur, found, err := s.readStored(ctx, d.NodeID)
	if err != nil {
		return "", false, fmt.Errorf("read issue row: %w", err)
	}
	if !found || !scenariosAnswerable(&cur.st, cur.approved, d.RequestKey) {
		return "", false, ErrStaleDraft
	}
	seq := cur.st.Seq + 1
	p := preparedScenarios{seq: cur.st.Seq, revision: specplan.ScenarioRevision(s.cfg.Forge, d.NodeID, seq, d.Scenarios)}
	p.rcpt = newReceipt(d.NodeID, seq, receiptScenarios, renderScenarios(d.Scenarios, p.revision))
	if len(p.rcpt.Body) > maxCommentBytes {
		return "", false, invalidDraft("the rendered comment is %d bytes, over %d", len(p.rcpt.Body), maxCommentBytes)
	}
	key := loop.IssueSubject(s.cfg.Forge, forge.RepoID(cur.st.Ident.Repo), cur.st.Ident.Number)
	err = s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		retry = false
		if werr := loop.WantReread(ctx, tx, key); werr != nil {
			return werr
		}
		row, gerr := tx.Get(ctx, store.KindIssue, d.NodeID)
		if gerr != nil {
			if errors.Is(gerr, store.ErrNotFound) {
				return ErrStaleDraft
			}
			return fmt.Errorf("get issue row: %w", gerr)
		}
		st, derr := decodeRow(row)
		if derr != nil {
			return derr
		}
		if !scenariosAnswerable(&st, row.ApprovedRevision, d.RequestKey) || st.Ident != cur.st.Ident {
			return ErrStaleDraft
		}
		if st.Seq != p.seq {
			retry = true
			return nil
		}
		ns := st.clone()
		ns.Seq++
		ns.Scenarios.AnsweredKey = d.RequestKey
		ns.Scenarios.Proposed = &scenarioProposal{Seq: ns.Seq, Revision: p.revision, Scenarios: slices.Clone(d.Scenarios)}
		ns.State = stateScenariosProposed
		addReceipt(&ns, p.rcpt)
		out, rerr := ns.row(d.NodeID, p.revision, row.ApprovedRevision)
		if rerr != nil {
			return rerr
		}
		if _, perr := tx.Put(ctx, out, row.Version, row.CurrentRevision); perr != nil {
			return fmt.Errorf("put issue row: %w", perr)
		}
		if _, aerr := tx.Append(ctx, s.transitionRecord(&ns, d.NodeID, stateScenarios, basisScenariosProposed, p.revision)); aerr != nil {
			return fmt.Errorf("append transition: %w", aerr)
		}
		rev = p.revision
		return nil
	})
	return rev, retry && err == nil, err
}

// renderScenarios is the receipt that asks the ideator to approve or reject the scenarios. Every title and line of
// the scenarios is escaped and shown whole, never cut; an oversized rendering is rejected by the caller's
// maxCommentBytes check.
func renderScenarios(sc []specplan.Scenario, revision string) string {
	var b strings.Builder
	b.WriteString("**Lightsout scenario proposal**\n\n")
	b.WriteString("These are the scenarios the feature will be checked against. Read them as the ideator.\n")
	for _, s := range sc {
		fmt.Fprintf(&b, "\n**%s: %s**\n\n", markdown.Code(s.ID, 64), markdown.EscapeWhole(s.Title))
		for _, part := range []struct {
			word  string
			lines []string
		}{{"Given", s.Given}, {"When", s.When}, {"Then", s.Then}} {
			for i, l := range part.lines {
				word := part.word
				if i > 0 {
					word = "And"
				}
				fmt.Fprintf(&b, "- **%s** %s\n", word, markdown.EscapeWhole(l))
			}
		}
	}
	b.WriteString("\nTo approve, post exactly this command as a comment of its own:\n\n")
	b.WriteString(fence("/lightsout " + VerbApproveScenarios + " " + revision))
	b.WriteString("\nTo reject, first post your reasons as comments of their own, then post exactly this command as a " +
		"comment of its own. Comments you post after this one and before the command are given to the scenario writer:\n\n")
	b.WriteString(fence("/lightsout " + VerbRejectScenarios + " " + revision))
	b.WriteString("\nEditing the issue changes the input and withdraws this proposal.\n")
	return b.String()
}

// receiptOf returns the receipt of kind and seq, or nil.
func receiptOf(st *issueState, kind string, seq int) *receipt {
	for i := range st.Receipts {
		if r := &st.Receipts[i]; r.Kind == kind && r.Seq == seq {
			return r
		}
	}
	return nil
}

// receiptIndex returns the index in comments of the factory's own, unedited comment with exactly the receipt's body,
// or -1.
func (s *Service) receiptIndex(r *receipt, comments []forge.Comment) int {
	for k := range comments {
		c := &comments[k]
		if c.Author.ID == s.cfg.FactoryActor.ID && c.Body == r.Body && c.Edit == forge.EditOriginal {
			return k
		}
	}
	return -1
}

// scenariosIntact is [Service.proposalIntact] for the scenario proposal's receipt.
func (s *Service) scenariosIntact(st *issueState, comments []forge.Comment) (intact, tampered bool) {
	if st.Scenarios == nil || st.Scenarios.Proposed == nil {
		return false, true
	}
	r := receiptOf(st, receiptScenarios, st.Scenarios.Proposed.Seq)
	if r == nil {
		return false, true
	}
	if s.receiptIndex(r, comments) >= 0 {
		return true, false
	}
	return false, r.Done
}

// startScenarios moves a classified feature to the scenario writing state.
func startScenarios(p *plan) {
	st := &p.st
	if st.Scenarios == nil {
		st.Scenarios = &scenarioState{}
	}
	st.Scenarios.Round++
	st.Scenarios.Requested, st.Scenarios.AnsweredKey, st.Scenarios.Proposed = "", "", nil
	p.move(stateScenarios, basisScenariosRequested)
}

// dropScenarioRound forgets an open scenario round and the approval: the input moved, so what was approved is not
// what the ideator saw. EverApproved stays, which keeps the holdout suite pending until a new approval.
func dropScenarioRound(st *issueState) {
	if st.Scenarios == nil {
		return
	}
	st.Scenarios.Requested, st.Scenarios.AnsweredKey, st.Scenarios.Proposed, st.Scenarios.Approved = "", "", nil, nil
	dropUndone(st, receiptScenarios)
}

// ---- the commands ----

// scenarioSeen is what the forge said about a scenario command before its transaction.
type scenarioSeen struct {
	titleBody string
	// rev is the revision of the proposal that was read: the transaction checks the row still holds it.
	rev    string
	intact bool
	reject *rejection
}

// collectRejection reads the reasons for a rejection from the comments listed: the bound ideator's own unedited
// comments that are not commands, strictly after the proposal's receipt and strictly before the command, in list
// order and in time. What is joined stays within [maxRejectionBytes], keeping whole comments; if the first alone is
// longer it is cut at a character boundary and the rejection says so.
func (s *Service) collectRejection(st *issueState, cmd forge.Comment, comments []forge.Comment) *rejection {
	rej := &rejection{Ident: st.Ident}
	if st.Scenarios == nil || st.Scenarios.Proposed == nil || st.Ideator == nil {
		return rej
	}
	rej.Revision = st.Scenarios.Proposed.Revision
	r := receiptOf(st, receiptScenarios, st.Scenarios.Proposed.Seq)
	if r == nil {
		return rej
	}
	from := s.receiptIndex(r, comments)
	to := -1
	for k := range comments {
		if comments[k].ID == cmd.ID {
			to = k
		}
	}
	if from < 0 || to < 0 || to <= from {
		return rej
	}
	receipt, command := comments[from], comments[to]
	var texts []string
	used := 0
	full := false
	for k := from + 1; k < to && !full; k++ {
		c := &comments[k]
		if c.Author.Forge != st.Ideator.Forge || c.Author.ID != st.Ideator.ID || c.ViaApp != "" {
			continue
		}
		if _, code := s.grammar.Parse(c.Body); code != loop.ReplyNoCommand {
			continue
		}
		if !c.Created.After(receipt.Created) || !c.Created.Before(command.Created) {
			continue
		}
		if c.Edit != forge.EditOriginal {
			rej.ExcludedEdited++
			continue
		}
		text := c.Body
		need := len(text)
		if len(texts) > 0 {
			need += 2
		}
		if used+need > maxRejectionBytes {
			if len(texts) == 0 {
				text = cutUTF8(text, maxRejectionBytes)
				rej.Truncated = true
			} else {
				full = true
				continue
			}
		}
		sumb := sha256.Sum256([]byte(c.Body))
		rej.Comments = append(rej.Comments, rejectedComment{ID: c.ID, ContentVersion: c.ContentVersion, SHA256: hex.EncodeToString(sumb[:])})
		texts = append(texts, text)
		used += len(text)
		if len(texts) > 1 {
			used += 2
		}
	}
	rej.Text = strings.Join(texts, "\n\n")
	return rej
}

// cutUTF8 cuts s to at most limit bytes at a character boundary.
func cutUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// scenarioCurrent reports whether a scenario command is checked against the open proposal: it still describes
// everything that was read, the forge gave the issue's content version, and the receipt is as the factory wrote it.
func scenarioCurrent(ct *commandTarget, row store.Row, f seen) bool {
	st := &ct.st
	return st.State == stateScenariosProposed && st.Scenarios != nil && st.Scenarios.Proposed != nil && row.CurrentRevision != "" &&
		row.CurrentRevision == st.Scenarios.Proposed.Revision && row.CurrentRevision == f.sc.rev && st.TitleBodyDigest == f.sc.titleBody && st.Ident == f.id && f.open &&
		sameIdeator(st.Ideator, f.ideator) && f.sc.intact && f.issueVersion &&
		st.Classification != nil && st.Classification.Type == TypeFeature && st.Classification.Revision == row.ApprovedRevision
}

// grantedScenarios is the state a scenario command leads to: planning for an approval, refinement for a rejection.
func (s *Service) grantedScenarios(ct commandTarget, grant authz.Grant, f seen) (issueState, string) {
	ns := ct.st.clone()
	sc := ns.Scenarios
	prop := sc.Proposed
	if ct.target.Operation == authz.OpApproveScenarios {
		ids := make([]string, len(prop.Scenarios))
		for i, x := range prop.Scenarios {
			ids[i] = x.ID
		}
		sc.Approved = &scenarioApproval{Revision: grant.Target.Revision, IDs: ids, DecisionID: grant.DecisionID, Scenarios: slices.Clone(prop.Scenarios)}
		sc.EverApproved, sc.LastRejection, sc.Proposed = true, nil, nil
		ns.State = statePlanning
		return ns, basisScenariosApproved
	}
	rej := f.sc.reject
	if rej == nil {
		rej = &rejection{Ident: ns.Ident}
	}
	rej.Revision = grant.Target.Revision
	sc.LastRejection = rej
	sc.Approved, sc.Proposed = nil, nil
	sc.Requested = ""
	clearOpen(&ns)
	ns.State = stateRefining
	return ns, basisScenariosRejected
}

// renderScenarioDecision is the receipt of an approval or a rejection of scenarios.
func renderScenarioDecision(p authz.Principal, op authz.Operation, revision string, rej *rejection) string {
	var b strings.Builder
	b.WriteString("**Lightsout recorded a decision.**\n\n")
	fmt.Fprintf(&b, "- Decided by: %s (%s)\n", markdown.Escape(p.Login, escLogin), markdown.Code(p.Forge+":"+p.ID, escLogin))
	fmt.Fprintf(&b, "- Operation: %s\n", markdown.Code(string(op), 64))
	fmt.Fprintf(&b, "- Revision: %s\n", markdown.Code(revision, 64))
	if op == authz.OpRejectScenarios && rej != nil {
		fmt.Fprintf(&b, "- Reasons recorded: %d comments", len(rej.Comments))
		if rej.ExcludedEdited > 0 {
			fmt.Fprintf(&b, " (%d edited comments were not used)", rej.ExcludedEdited)
		}
		if rej.Truncated {
			b.WriteString(" (the first was cut)")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// decideScenarios is the rest of the transaction of an approval or a rejection of scenarios, after the grant. The
// rejection and its reasons, the audit records and (for an approval) the feature row are written in this one
// transaction: the issue row, then the feature row, then the audit records (the issue transition, then the feature row's).
func (s *Service) decideScenarios(ctx context.Context, tx store.Txn, cmd loop.IssueCommand, ct commandTarget, grant authz.Grant, f seen, row store.Row, frow *store.Row) error {
	node := cmd.Issue.NodeID
	ns, basis := s.grantedScenarios(ct, grant, f)
	approved := ""
	var feat *featureState
	featFrom := ""
	if ct.target.Operation == authz.OpApproveScenarios {
		approved = row.ApprovedRevision
		var prev *featureState
		if frow != nil {
			p, err := decodeFeature(*frow)
			if err != nil {
				return err
			}
			prev = &p
		}
		featFrom = stateNone
		if prev != nil {
			featFrom = prev.State
		}
		nf := resetFeature(prev, &ns)
		feat = &nf
		ns.Feature = &featureLink{Round: nf.Round, State: nf.State, Key: nf.Key}
	}
	addReceipt(&ns, newReceipt(node, ns.Seq, receiptDecision, renderScenarioDecision(cmd.Decision.Principal, ct.target.Operation, grant.Target.Revision, ns.Scenarios.LastRejection)))
	out, err := ns.row(node, "", approved)
	if err != nil {
		return err
	}
	if _, err = tx.Put(ctx, out, row.Version, row.CurrentRevision); err != nil {
		return fmt.Errorf("put issue row: %w", err)
	}
	if feat != nil {
		if ferr := putFeatureRow(ctx, tx, node, feat, frow); ferr != nil {
			return ferr
		}
	}
	if _, err = tx.Append(ctx, s.transitionRecord(&ns, node, stateScenariosProposed, basis, grant.Target.Revision)); err != nil {
		return fmt.Errorf("append transition: %w", err)
	}
	if feat != nil {
		if _, err = tx.Append(ctx, s.featureRecord(&ns, node, featFrom, featPlanning, basisScenariosApproved, nil)); err != nil {
			return fmt.Errorf("append feature transition: %w", err)
		}
	}
	return nil
}
