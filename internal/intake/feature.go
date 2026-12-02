// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Feature row states.
const (
	featPlanning   = "planning"
	featPlanned    = "planned"
	featEscalated  = "escalated"
	featSuperseded = "superseded"
	featWithdrawn  = "withdrawn"
)

// maxTrackedPRs bounds the pull request IDs whose declarations are observed over the life of a feature.
const maxTrackedPRs = 128

// Transition bases of the feature row.
const (
	basisPlan          = "plan"
	basisReplan        = "replan"
	basisReplanRequest = "replan-requested"
	basisReplanCap     = "replan-cap"
	basisSuperseded    = "intent-changed"
	basisFeatWithdrawn = "issue-closed"
	basisPRBound       = "pr-bound"
	basisSpecCommitted = "spec-committed"
)

type historyEntry struct {
	PR         string `json:"pr"`
	Generation int    `json:"generation"`
	Digest     string `json:"digest"`
}

type prBinding struct {
	PR     string `json:"pr"`
	Change string `json:"change"`
	Number int    `json:"number"`
}

type committedSpec struct {
	PlanRevision string `json:"plan_revision"`
	SHA          string `json:"sha"`
	Ref          string `json:"ref"`
}

type publishing struct {
	PlanRevision string `json:"plan_revision"`
	Key          string `json:"key"`
}

// replanRequest is a request to plan again, from a coder or a reviewer (INT-15). ID is a digest of every other field.
type replanRequest struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	Principal string `json:"principal"`
	Session   string `json:"session"`
	Kind      string `json:"kind"`
	PR        string `json:"pr"`
	GateID    string `json:"gate_id"`
	Reason    string `json:"reason"`
}

type escalation struct {
	Cap      int    `json:"cap"`
	Revision string `json:"revision"`
}

// featureState is the payload of a feature row (version 1), keyed by the issue's node ID. It is decoded strictly. The
// issue row is authoritative for identity, classification and the scenario approval; this row's copies of them are
// checked against it in every transaction (docs/design/specplan.md).
type featureState struct {
	V                      int             `json:"v"`
	State                  string          `json:"state"`
	Repo                   string          `json:"repo"`
	Number                 int             `json:"number"`
	Kind                   string          `json:"kind"`
	Key                    string          `json:"key"`
	ClassificationRevision string          `json:"classification_revision"`
	ScenarioRevision       string          `json:"scenario_revision"`
	ScenarioIDs            []string        `json:"scenario_ids"`
	Round                  int             `json:"round"`
	PlanRequested          string          `json:"plan_requested"`
	AnsweredKey            string          `json:"answered_key"`
	Seq                    int             `json:"seq"`
	Plan                   *specplan.Plan  `json:"plan,omitzero"`
	PlanRevision           string          `json:"plan_revision"`
	Replans                int             `json:"replans"`
	Requests               []replanRequest `json:"requests"`
	Histories              []historyEntry  `json:"histories"`
	Bindings               []prBinding     `json:"bindings"`
	Committed              *committedSpec  `json:"committed,omitzero"`
	Publishing             *publishing     `json:"publishing,omitzero"`
	LastBlocking           []string        `json:"last_blocking"`
	// LastCapped is the revision limit of the suite when the last waiting receipt said it was stuck at it (PIP-15,
	// INT-9), or 0. Old rows decode as 0.
	LastCapped int         `json:"last_capped,omitzero"`
	Escalation *escalation `json:"escalation,omitzero"`
	// FixRevision is the revision of the fix record the plan of a fix is for (INT-17). It is empty for a feature or
	// a task. The issue row holds the record; this copy is checked against it in every transaction.
	FixRevision string `json:"fix_revision,omitzero"`
}

func (f *featureState) clone() featureState {
	c := *f
	c.ScenarioIDs = slices.Clone(f.ScenarioIDs)
	if f.Plan != nil {
		c.Plan = f.Plan.Clone()
	}
	c.Requests = slices.Clone(f.Requests)
	c.Histories = slices.Clone(f.Histories)
	c.Bindings = slices.Clone(f.Bindings)
	if f.Committed != nil {
		x := *f.Committed
		c.Committed = &x
	}
	if f.Publishing != nil {
		x := *f.Publishing
		c.Publishing = &x
	}
	c.LastBlocking = slices.Clone(f.LastBlocking)
	if f.Escalation != nil {
		x := *f.Escalation
		c.Escalation = &x
	}
	return c
}

func validFeatureState(s string) bool {
	switch s {
	case featPlanning, featPlanned, featEscalated, featSuperseded, featWithdrawn:
		return true
	}
	return false
}

// decodeFeature decodes a feature row strictly.
func decodeFeature(r store.Row) (featureState, error) {
	var f featureState
	if r.Kind != store.KindFeature || r.SchemaVersion != payloadVersion {
		return f, fmt.Errorf("%w: feature row kind or schema version", ErrBadRow)
	}
	if err := json.Unmarshal(r.Payload, &f, json.RejectUnknownMembers(true)); err != nil {
		return f, fmt.Errorf("%w: feature row: %w", ErrBadRow, err)
	}
	if f.V != payloadVersion || !validFeatureState(f.State) {
		return f, fmt.Errorf("%w: feature row version or state", ErrBadRow)
	}
	return f, nil
}

// row renders the state as the feature row. The current revision is the plan's, kept only while the feature is planned,
// so a hand-off that claims the plan compares it.
func (f *featureState) row(node string) (store.Row, error) {
	payload, err := json.Marshal(f)
	if err != nil {
		return store.Row{}, fmt.Errorf("encode feature state: %w", err)
	}
	current := ""
	if f.State == featPlanned {
		current = f.PlanRevision
	}
	return store.Row{
		Kind: store.KindFeature, ID: node, Repo: f.Repo, CurrentRevision: current, SchemaVersion: payloadVersion, Payload: payload,
	}, nil
}

// getFeatureRow reads the feature row of a node, or nil when there is none.
func getFeatureRow(ctx context.Context, tx store.Txn, node string) (*store.Row, error) {
	r, err := tx.Get(ctx, store.KindFeature, node)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil //nolint:nilnil // a feature row that was never created
	}
	if err != nil {
		return nil, fmt.Errorf("get feature row: %w", err)
	}
	return &r, nil
}

// putFeatureRow writes the feature row: a create when there was none, otherwise a compare-and-swap on the version and
// the current revision that were read.
func putFeatureRow(ctx context.Context, tx store.Txn, node string, f *featureState, prev *store.Row) error {
	out, err := f.row(node)
	if err != nil {
		return err
	}
	if prev == nil {
		_, err = tx.Put(ctx, out, 0, "")
	} else {
		_, err = tx.Put(ctx, out, prev.Version, prev.CurrentRevision)
	}
	if err != nil {
		return fmt.Errorf("put feature row: %w", err)
	}
	return nil
}

// resetFeature returns the feature state for an issue whose classification (and, for a feature, scenarios) were just
// approved. With no earlier row it is new: round 1, sequence 0. Otherwise the sequence number and the declaration
// histories are kept and never reset, so no revision or generation repeats, the round grows, and everything that
// belonged to the earlier plan is dropped. Switch reservations of an earlier plan are never touched.
//
// The key follows the kind: a task or fix is keyed by its issue; a feature keeps its minted key only when its place
// (repository and number: an issue that was transferred away and back has a new number) and kind are the same, and
// otherwise gets a fresh mint. Bindings of pull requests are never carried across a reset: the new plan is free to
// drop or rename them, and the writer is not told about old ones (INT-14).
func resetFeature(prev *featureState, st *issueState) featureState {
	cl := st.Classification
	f := featureState{
		V: payloadVersion, State: featPlanning, Repo: st.Ident.Repo, Number: st.Ident.Number, Kind: cl.Type,
		ClassificationRevision: cl.Revision, Round: 1,
	}
	if cl.Type == TypeFeature && st.Scenarios != nil && st.Scenarios.Approved != nil {
		f.ScenarioRevision = st.Scenarios.Approved.Revision
		f.ScenarioIDs = slices.Clone(st.Scenarios.Approved.IDs)
	}
	if cl.Type != TypeFeature {
		f.Key = specplan.IssueKey(st.Ident.Number)
	}
	if cl.Type == TypeFix && st.Fix != nil && st.Fix.Recorded != nil {
		f.FixRevision = st.Fix.Recorded.Revision
	}
	if prev == nil {
		return f
	}
	f.Seq = prev.Seq
	f.Histories = slices.Clone(prev.Histories)
	f.Round = prev.Round + 1
	if prev.Repo == f.Repo && prev.Number == f.Number && prev.Kind == f.Kind {
		if f.Kind == TypeFeature {
			f.Key = prev.Key
		}
	}
	return f
}

// planKey identifies one request for a plan: the feature row's round and the approvals it was derived from.
func (s *Service) planKey(node string, f *featureState) string {
	h := hmac.New(sha256.New, s.cfg.RefineKeySecret)
	lp(h, domainPlanKey)
	lp(h, node)
	lp(h, strconv.Itoa(f.Round))
	lp(h, f.ClassificationRevision)
	lp(h, f.ScenarioRevision)
	return "intake-plan/" + sum(h)
}

// stands reports whether [standing] holds.
func stands(st *issueState, approved string, f *featureState) bool {
	return standing(st, approved, f) == nil
}

// standing checks the feature row's copies against the issue row's current standing values: the issue row is
// authoritative. Any mismatch is [ErrStaleDraft], and nothing acts on the feature row's copies alone.
func standing(st *issueState, approved string, f *featureState) error {
	cl := st.Classification
	if st.State != statePlanning || cl == nil || cl.Revision == "" || cl.Revision != approved {
		return ErrStaleDraft
	}
	if f.Repo != st.Ident.Repo || f.Number != st.Ident.Number || f.Kind != cl.Type || f.ClassificationRevision != cl.Revision {
		return ErrStaleDraft
	}
	if f.Kind == TypeFix {
		// The record the plan is for is the one the issue row holds now (INT-17).
		r := st.Fix
		if r == nil || r.Recorded == nil || r.Recorded.Revision == "" || r.Recorded.Revision != f.FixRevision {
			return ErrStaleDraft
		}
	} else if f.FixRevision != "" {
		return ErrStaleDraft
	}
	if f.Kind == TypeFeature {
		a := st.Scenarios
		if a == nil || a.Approved == nil || a.Approved.Revision == "" || a.Approved.Revision != f.ScenarioRevision ||
			!slices.Equal(a.Approved.IDs, f.ScenarioIDs) {
			return ErrStaleDraft
		}
		return nil
	}
	if f.ScenarioRevision != "" || len(f.ScenarioIDs) != 0 {
		return ErrStaleDraft
	}
	return nil
}

// featureCtx is what a [Service.featureTx] function reads: the rows and decoded states of the issue and its feature.
type featureCtx struct {
	node      string
	issueRow  store.Row
	issue     issueState
	featRow   *store.Row
	feat      featureState
	switchRow *store.Row
	// records are the audit records the transaction appends last.
	records []audit.Record
}

// featureTx runs fn in a transaction in the write order of docs/design/specplan.md: the issue subject's re-read is
// requested first, then the issue row, the feature row and the switch row (when the key is given) are read, then fn
// decides and writes (the issue row, the feature row, the switch row), and the audit records come last. fn returns the
// records to append. A [store.ErrRetry] or [store.ErrConflict] rolls back and is returned: the caller retries with fresh
// reads.
func (s *Service) featureTx(ctx context.Context, repo forge.RepoID, number int, node, switchKey string,
	fn func(ctx context.Context, tx store.Txn, c *featureCtx) ([]audit.Record, error),
) error {
	return s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		if err := loop.WantReread(ctx, tx, loop.IssueSubject(s.cfg.Forge, repo, number)); err != nil {
			return err
		}
		c := &featureCtx{node: node}
		row, err := tx.Get(ctx, store.KindIssue, node)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return ErrStaleDraft
			}
			return fmt.Errorf("get issue row: %w", err)
		}
		if c.issue, err = decodeRow(row); err != nil {
			return err
		}
		c.issueRow = row
		if c.featRow, err = getFeatureRow(ctx, tx, node); err != nil {
			return err
		}
		if c.featRow == nil {
			return ErrStaleDraft
		}
		if c.feat, err = decodeFeature(*c.featRow); err != nil {
			return err
		}
		if switchKey != "" {
			r, serr := tx.Get(ctx, store.KindSwitch, switchRowID(c.feat.Repo, switchKey))
			switch {
			case errors.Is(serr, store.ErrNotFound):
			case serr != nil:
				return fmt.Errorf("get switch row: %w", serr)
			default:
				c.switchRow = &r
			}
		}
		recs, err := fn(ctx, tx, c)
		if err != nil {
			return err
		}
		for k := range recs {
			if _, err = tx.Append(ctx, recs[k]); err != nil {
				return fmt.Errorf("append transition: %w", err)
			}
		}
		return nil
	})
}

// putBoth writes the issue row and then the feature row, with a compare-and-swap on what was read. The issue row is
// written even when only the feature row changed, so a concurrent re-read of the issue that read the old row loses.
func (s *Service) putBoth(ctx context.Context, tx store.Txn, c *featureCtx, ns *issueState, nf *featureState) error {
	ns.Feature = &featureLink{Round: nf.Round, State: nf.State, Key: nf.Key, PlanRevision: nf.PlanRevision}
	out, err := ns.row(c.node, c.issueRow.CurrentRevision, c.issueRow.ApprovedRevision)
	if err != nil {
		return err
	}
	if _, err = tx.Put(ctx, out, c.issueRow.Version, c.issueRow.CurrentRevision); err != nil {
		return fmt.Errorf("put issue row: %w", err)
	}
	return putFeatureRow(ctx, tx, c.node, nf, c.featRow)
}

// featureRecord is the audit record of a change of the feature row.
func (s *Service) featureRecord(st *issueState, node, from, to, basis string, extra map[string]string) audit.Record {
	r := s.transitionRecord(st, node, from, basis, "")
	r.Target = to
	r.Attrs["row"] = string(store.KindFeature)
	for k, v := range extra {
		r.Attrs[k] = v
	}
	return r
}

// histories helpers.

// observe records what the plan shows for a pull request in the histories and returns the updated list, sorted by
// pull request ID.
func observeHistory(hs []historyEntry, pr string, d *nonswitch.Declaration) ([]historyEntry, error) {
	i := slices.IndexFunc(hs, func(e historyEntry) bool { return e.PR == pr })
	var h nonswitch.History
	if i >= 0 {
		h = nonswitch.History{Generation: hs[i].Generation, Digest: hs[i].Digest}
	} else if len(hs) >= maxTrackedPRs {
		return nil, invalidDraft("more than %d pull request IDs over the life of the feature", maxTrackedPRs)
	}
	n, err := h.Observe(d)
	if err != nil {
		return nil, fmt.Errorf("observe declaration: %w", err)
	}
	out := slices.Clone(hs)
	e := historyEntry{PR: pr, Generation: n.Generation, Digest: n.Digest}
	if i >= 0 {
		out[i] = e
		return out, nil
	}
	out = append(out, e)
	slices.SortFunc(out, func(a, b historyEntry) int { return cmpStr(a.PR, b.PR) })
	return out, nil
}

func cmpStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
