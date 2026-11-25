// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// payloadVersion is the schema version of the issue row's payload.
const payloadVersion = 1

// Issue states.
const (
	stateAwaiting   = "awaiting-ideator" // no eligible ideator is bound
	stateRefining   = "refining"
	stateProposed   = "proposed"
	stateRefused    = "refused"
	stateClassified = "classified"
	stateSplitting  = "splitting"
	stateSplit      = "split"
	stateWithdrawn  = "withdrawn"

	// The states after a classification of a feature, task or fix (WI-20).
	stateScenarios         = "scenarios"          // the QE scenarios are being written
	stateScenariosProposed = "scenarios-proposed" // the ideator is asked to approve or reject them
	statePlanning          = "planning"           // the scenarios are approved (or there are none): the spec writer plans

	// stateFixRecording is a classified fix waiting for QE's fix record and its scenario (INT-17). There is no
	// ideator approval after it: an authorized record goes straight to planning, and an ambiguous or refused one
	// returns the issue to refining.
	stateFixRecording = "fix-recording"
)

func validState(s string) bool {
	switch s {
	case stateAwaiting, stateRefining, stateProposed, stateRefused, stateClassified, stateSplitting, stateSplit, stateWithdrawn,
		stateScenarios, stateScenariosProposed, statePlanning, stateFixRecording:
		return true
	}
	return false
}

// classifiedPhase reports whether the issue's classification is confirmed and the issue is on its way to a plan: the
// states in which a change of the title or body takes the issue back to refinement and the approved revision is kept.
func classifiedPhase(state string) bool {
	switch state {
	case stateClassified, stateScenarios, stateScenariosProposed, statePlanning, stateFixRecording:
		return true
	}
	return false
}

// Binding bases.
const (
	basisAuthor      = "author"
	basisSplitParent = "split-parent"
)

// Child statuses.
const (
	childReady        = "ready"
	childSent         = "sent"
	childIdentified   = "identified"
	childLinked       = "linked"
	childLinkConflict = "link-conflict"
)

// Draft and proposal kinds.
const (
	kindIdea   = "idea"
	kindSplit  = "split"
	kindQuest  = "questions"
	kindRefuse = "refusal"
)

// attrRevision is the audit attribute that names the revision a record is about.
const attrRevision = "revision"

// Receipt kinds.
const (
	receiptQuestions = "questions"
	receiptProposal  = "proposal"
	receiptRefusal   = "refusal"
	receiptDecision  = "decision"
	receiptConflict  = "conflict"
	receiptScenarios = "scenarios"
	receiptPlan      = "plan"
	receiptEscalate  = "escalation"
	receiptWaiting   = "handoff-waiting"
	receiptSpec      = "spec-committed"
	receiptFixRecord = "fix-record"
	receiptFixReturn = "fix-return"
)

// ident is where an issue lives. The number is immutable within a repository, so a change of either part is a
// transfer.
type ident struct {
	Repo            string `json:"repo"`
	Number          int    `json:"number"`
	TransferredFrom string `json:"transferred_from"`
}

func identOf(i forge.Issue) ident {
	return ident{Repo: string(i.Repo), Number: i.Number, TransferredFrom: string(i.TransferredFrom)}
}

// principal is the person an issue row is bound to (INT-1).
type principal struct {
	Forge string `json:"forge"`
	ID    string `json:"id"`
	Login string `json:"login"` // display only
	Basis string `json:"basis"` // author or split-parent
}

type related struct {
	Number   int    `json:"number"`
	Relation string `json:"relation"` // duplicate or conflict
	IsPR     bool   `json:"is_pr"`
}

type childDraft struct {
	Title   string   `json:"title"`
	Summary string   `json:"summary"`
	Paths   []string `json:"paths"`
}

// proposal is what the ideator is asked to confirm. Revision is empty for a proposal that was refused.
type proposal struct {
	Seq      int          `json:"seq"`
	Kind     string       `json:"kind"`
	Revision string       `json:"revision"`
	Summary  string       `json:"summary"`
	Type     string       `json:"type"`
	Paths    []string     `json:"paths"`
	Related  []related    `json:"related"`
	Children []childDraft `json:"children"`
}

type reason struct {
	Code  string   `json:"code"`
	Paths []string `json:"paths"`
	// Total is how many paths the reason is about, of which Paths names at most maxReasonPaths.
	Total  int    `json:"total"`
	Detail string `json:"detail"`
}

type refusal struct {
	Seq     int      `json:"seq"`
	Reasons []reason `json:"reasons"`
}

type classification struct {
	Type       string   `json:"type"`
	Revision   string   `json:"revision"`
	Paths      []string `json:"paths"`
	DecisionID string   `json:"decision_id"`
	// TypeVia is how the forge recorded the type when it was set: typeViaNative or typeViaLabel. It is empty until then.
	TypeVia string `json:"type_via"`
}

// Mechanisms an issue type was recorded with.
const (
	typeViaNative = "native"
	typeViaLabel  = "label"
)

type splitChild struct {
	Index  int       `json:"index"`
	Key    string    `json:"key"`
	Status string    `json:"status"`
	SentAt time.Time `json:"sent_at,omitzero"`
	Number int       `json:"number"`
	NodeID string    `json:"node_id"`
}

type splitState struct {
	Revision string       `json:"revision"`
	Choice   string       `json:"choice"`
	Kept     []int        `json:"kept"`
	Children []splitChild `json:"children"`
}

type parentLink struct {
	NodeID string `json:"node_id"`
	Number int    `json:"number"`
}

// receipt is a comment the factory owes the issue. Body is the whole comment, marker line included. Kind and Seq say
// what it is a receipt of: the open proposal's receipt is found by them.
type receipt struct {
	Marker string `json:"marker"`
	Kind   string `json:"kind"`
	Seq    int    `json:"seq"`
	Body   string `json:"body"`
	Done   bool   `json:"done"`
}

// issueState is the payload of an issue row (version 1). It is decoded strictly.
type issueState struct {
	V               int        `json:"v"`
	State           string     `json:"state"`
	Ident           ident      `json:"ident"`
	Ideator         *principal `json:"ideator,omitzero"`
	BindingGen      int        `json:"binding_gen"`
	Seq             int        `json:"seq"`
	InputDigest     string     `json:"input_digest"`
	TitleBodyDigest string     `json:"title_body_digest"`
	RefineRequested string     `json:"refine_requested"`
	// RefineRound counts the refinement rounds the row dropped a request for (reopening, a transfer, a changed input, a
	// policy that moved), so a request after a round never shares its key with an earlier one.
	RefineRound int `json:"refine_round"`
	// AnsweredKey is the request key of the draft that was last recorded. A second draft for it is stale, even when
	// the first only asked questions and left the request open.
	AnsweredKey      string          `json:"answered_key"`
	PolicyGeneration int             `json:"policy_generation"`
	Proposal         *proposal       `json:"proposal,omitzero"`
	Refusal          *refusal        `json:"refusal,omitzero"`
	Classification   *classification `json:"classification,omitzero"`
	Split            *splitState     `json:"split,omitzero"`
	Parent           *parentLink     `json:"parent,omitzero"`
	// Scenarios is the QE scenario approval of a feature (INT-4). Feature mirrors the feature row of the plan
	// (INT-5); the feature row is authoritative for the plan and this row for everything it was derived from.
	Scenarios *scenarioState `json:"scenarios,omitzero"`
	Feature   *featureLink   `json:"feature,omitzero"`
	// Fix is the QE fix record of a fix (INT-17) and FixReturn why the last fix round came back to refinement. Both
	// are omitted for a feature or a task, so their rows encode as they did before.
	Fix       *fixState  `json:"fix,omitzero"`
	FixReturn *fixReturn `json:"fix_return,omitzero"`
	Receipts  []receipt  `json:"receipts"`
}

// stored is a decoded row: the state, and the row columns that are not in the payload.
type stored struct {
	st       issueState
	version  store.Version
	current  string // Row.CurrentRevision
	approved string // Row.ApprovedRevision
}

// ErrBadRow means an issue row's payload is not one this version understands.
var ErrBadRow = errors.New("intake: unreadable issue row")

func decodeRow(r store.Row) (issueState, error) {
	var st issueState
	if r.Kind != store.KindIssue || r.SchemaVersion != payloadVersion {
		return st, fmt.Errorf("%w: kind or schema version", ErrBadRow)
	}
	if err := json.Unmarshal(r.Payload, &st, json.RejectUnknownMembers(true)); err != nil {
		return st, fmt.Errorf("%w: %w", ErrBadRow, err)
	}
	if st.V != payloadVersion || !validState(st.State) {
		return st, fmt.Errorf("%w: version or state", ErrBadRow)
	}
	return st, nil
}

// row renders the state as the store row. current is the open proposal's revision, kept only in state proposed.
func (st *issueState) row(node, current, approved string) (store.Row, error) {
	payload, err := json.Marshal(st)
	if err != nil {
		return store.Row{}, fmt.Errorf("encode issue state: %w", err)
	}
	if st.State != stateProposed && st.State != stateScenariosProposed {
		current = ""
	}
	return store.Row{
		Kind: store.KindIssue, ID: node, Repo: st.Ident.Repo, CurrentRevision: current, ApprovedRevision: approved,
		SchemaVersion: payloadVersion, Payload: payload,
	}, nil
}

// clone returns a deep copy, so a plan can change the state without touching what it was read from.
func (st *issueState) clone() issueState {
	c := *st
	if st.Ideator != nil {
		p := *st.Ideator
		c.Ideator = &p
	}
	if st.Proposal != nil {
		p := *st.Proposal
		p.Paths = append([]string(nil), p.Paths...)
		p.Related = append([]related(nil), p.Related...)
		p.Children = append([]childDraft(nil), p.Children...)
		c.Proposal = &p
	}
	if st.Refusal != nil {
		r := *st.Refusal
		r.Reasons = append([]reason(nil), r.Reasons...)
		c.Refusal = &r
	}
	if st.Classification != nil {
		k := *st.Classification
		c.Classification = &k
	}
	if st.Split != nil {
		sp := *st.Split
		sp.Kept = append([]int(nil), sp.Kept...)
		sp.Children = append([]splitChild(nil), sp.Children...)
		c.Split = &sp
	}
	if st.Parent != nil {
		p := *st.Parent
		c.Parent = &p
	}
	c.Scenarios = st.Scenarios.clone()
	c.Fix = st.Fix.clone()
	if st.FixReturn != nil {
		r := *st.FixReturn
		c.FixReturn = &r
	}
	if st.Feature != nil {
		f := *st.Feature
		c.Feature = &f
	}
	c.Receipts = append([]receipt(nil), st.Receipts...)
	return c
}

// transitionRecord is the audit record of a state change (or of a refinement round that leaves the state as it
// was): the factory acts, on the issue, and the attributes say from where, why, at which revision and for whom.
func (s *Service) transitionRecord(st *issueState, node, from, basis, revision string) audit.Record {
	ideator := ""
	if st.Ideator != nil {
		ideator = st.Ideator.Forge + ":" + st.Ideator.ID
	}
	return audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: "lightsout-intake"},
		TemplateVersion: s.cfg.BuildVersion,
		Subject:         subjectOf(st.Ident.Repo, node),
		Action:          audit.ActionStateTransition,
		Target:          st.State,
		Outcome:         "ok",
		Attrs: map[string]string{
			"from": from, "basis": basis, attrRevision: revision, "ideator": ideator,
			"binding_gen": strconv.Itoa(st.BindingGen),
		},
	}
}
