// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// stateLabelPrefix starts the labels the factory owns on an issue: exactly one of them, naming the row's state.
const stateLabelPrefix = "lightsout:intake-"

// typeLabelPrefix starts the label fallback of an issue type, for a repository without native issue types.
const typeLabelPrefix = "type:"

// forgeType maps an idea type to the issue type the forge records. A fix is a bug.
func forgeType(t string) forge.IssueType {
	if t == TypeFix {
		return "bug"
	}
	return forge.IssueType(t)
}

// effects does the forge writes the plan's state requires, outside any transaction and idempotently, and records in
// the plan what it did. A pass that finds nothing to change makes no write at all.
//
//   - the receipts the factory owes the issue, in order;
//   - the state label and, once the classification is confirmed, the issue type (INT-3);
//   - the request for refinement, when the state is refining and this input was not asked for yet.
func (s *Service) effects(ctx context.Context, issue forge.Issue, comments []forge.Comment, p *plan) error {
	if err := s.postReceipts(ctx, issue, comments, p); err != nil {
		return err
	}
	if err := s.reconcile(ctx, issue, p); err != nil {
		return err
	}
	st := &p.st
	if st.State == stateScenarios && st.Scenarios != nil && st.Classification != nil {
		key := s.scenarioKey(p.node, st.BindingGen, st.Scenarios.Round, st.Classification.Revision)
		if key != st.Scenarios.Requested {
			err := s.d.Scenarios.RequestScenarios(ctx, ScenarioRequest{
				Key: key, Repo: issue.Repo, Number: issue.Number, NodeID: p.node, Round: st.Scenarios.Round,
				ClassificationRevision: st.Classification.Revision, Previous: rejectionNote(st), Kind: ScenarioKindFeature,
			})
			if err != nil {
				return fmt.Errorf("request scenarios: %w", err)
			}
			st.Scenarios.Requested = key
			p.changed = true
		}
	}
	if st.State == stateFixRecording && st.Fix != nil && st.Classification != nil {
		key := s.fixKey(p.node, st.BindingGen, st.Fix.Round, st.Classification.Revision)
		if key != st.Fix.Requested {
			err := s.d.Scenarios.RequestScenarios(ctx, ScenarioRequest{
				Key: key, Repo: issue.Repo, Number: issue.Number, NodeID: p.node, Round: st.Fix.Round,
				ClassificationRevision: st.Classification.Revision, Kind: ScenarioKindFix, Paths: slices.Clone(st.Classification.Paths),
			})
			if err != nil {
				return fmt.Errorf("request fix record: %w", err)
			}
			st.Fix.Requested = key
			p.changed = true
		}
	}
	if st.State == statePlanning {
		if err := s.planEffects(ctx, issue, p); err != nil {
			return err
		}
	}
	if st.State == stateRefining && st.Ideator != nil {
		key := s.refineKey(p.node, st.BindingGen, st.RefineRound, st.InputDigest)
		if key != st.RefineRequested {
			err := s.d.Refiner.RequestRefinement(ctx, RefineRequest{
				Key: key, Repo: issue.Repo, Number: issue.Number, NodeID: p.node, BindingGen: st.BindingGen, Round: st.RefineRound,
				InputDigest: st.InputDigest, ScenarioRejection: rejectionNote(st), FixReturn: fixReturnNote(st),
			})
			if err != nil {
				return fmt.Errorf("request refinement: %w", err)
			}
			st.RefineRequested = key
			p.changed = true
		}
	}
	return nil
}

// refineKey identifies one refinement request: the issue, the binding generation, the refinement round and the input.
// The round moves whenever the row drops a request, so an input that comes back (a reverted edit, a policy that moved
// and left the input as it was) is asked for again under a new key, while a retry of one request keeps its key. The key
// is an HMAC under the install's refine-key secret over the fields, so nobody who can read the public fields can build
// the key of another issue's request (SEC-1), and its length is fixed whatever the node ID is.
func (s *Service) refineKey(node string, bindingGen, round int, inputDigest string) string {
	h := hmac.New(sha256.New, s.cfg.RefineKeySecret)
	lp(h, domainRefine)
	lp(h, node)
	lp(h, strconv.Itoa(bindingGen))
	lp(h, strconv.Itoa(round))
	lp(h, inputDigest)
	return "intake-refine/" + sum(h)
}

// postReceipts posts every receipt that is not yet in the issue's comments. A receipt is posted when no comment of
// the factory starts with its marker line and equals its body exactly, unedited. A comment that carries the marker
// but differs (edited by someone else, or altered) is logged and the receipt is posted again. A failed post keeps the
// receipt pending and is recorded in the plan (plan.postErr): the pass still commits what it decided, then the item
// waits for the forge, and the next pass lists the comments again and finds the receipt if the forge took it after all.
func (s *Service) postReceipts(ctx context.Context, issue forge.Issue, comments []forge.Comment, p *plan) error {
	for i := range p.st.Receipts {
		r := &p.st.Receipts[i]
		if r.Done {
			continue
		}
		exact, marked := false, false
		for k := range comments {
			c := &comments[k]
			if c.Author.ID != s.cfg.FactoryActor.ID || !strings.HasPrefix(c.Body, markerLine(r.Marker)) {
				continue
			}
			marked = true
			if c.Body == r.Body && c.Edit == forge.EditOriginal {
				exact = true
			}
		}
		if !exact {
			if marked {
				s.d.Logger.WarnContext(ctx, "intake_receipt_mismatch")
			}
			if _, err := s.d.Forge.CreateComment(ctx, issue.Repo, issue.Number, r.Body); err != nil {
				s.d.Logger.WarnContext(ctx, "intake_receipt_post_failed", "error_type", fmt.Sprintf("%T", err))
				p.postErr = err
				return nil
			}
		}
		r.Done = true
		p.changed = true
	}
	return nil
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func hasLabelFold(labels []string, want string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, want) {
			return true
		}
	}
	return false
}

// reconcile brings the issue's labels and type in line with the row, writing only the differences. The factory owns
// the labels "lightsout:intake-*" (exactly the one of the row's state) and, once classified, the type, and the
// "type:feature", "type:task" and "type:bug" labels that would contradict it. It never touches any other label.
// Labels are compared case-insensitively, as the forge treats them.
func (s *Service) reconcile(ctx context.Context, issue forge.Issue, p *plan) error {
	st := &p.st
	want := stateLabelPrefix + st.State
	have := hasLabelFold(issue.Labels, want)
	if !have {
		if err := s.d.Forge.AddLabels(ctx, issue.Repo, issue.Number, want); err != nil {
			return fmt.Errorf("add state label: %w", err)
		}
	}
	for _, l := range issue.Labels {
		if hasPrefixFold(l, stateLabelPrefix) && !strings.EqualFold(l, want) {
			if err := s.d.Forge.RemoveLabel(ctx, issue.Repo, issue.Number, l); err != nil {
				return fmt.Errorf("remove state label: %w", err)
			}
		}
	}
	if !classifiedPhase(st.State) || st.Classification == nil {
		return nil // no type before the ideator confirms (INT-3)
	}
	return s.reconcileType(ctx, issue, forgeType(st.Classification.Type), p)
}

// reconcileType makes the issue's type t. The mechanism the forge used (native or label) is recorded in the row the
// first time SetIssueType says it, and from then on the type counts as set when the issue shows it through that
// mechanism: the native type equals t, or the type is empty and the label "type:<t>" is there. A pass that finds it
// set makes no write for it and does not read the issue again. Until a mechanism is recorded, SetIssueType is called
// (so a stray label on a repository with native types is removed). The mechanism decides which of the "type:feature",
// "type:task" and "type:bug" labels stay: with a label fallback only "type:<t>", with a native type none.
func (s *Service) reconcileType(ctx context.Context, issue forge.Issue, t forge.IssueType, p *plan) error {
	cl := p.st.Classification
	labels := issue.Labels
	var mech forge.TypeMechanism
	switch {
	case cl.TypeVia == typeViaNative && strings.EqualFold(string(issue.Type), string(t)):
		mech = forge.TypeNative
	case cl.TypeVia == typeViaLabel && issue.Type == "" && hasLabelFold(labels, typeLabelPrefix+string(t)):
		mech = forge.TypeLabel
	case cl.TypeVia == "" && strings.EqualFold(string(issue.Type), string(t)):
		mech = forge.TypeNative // an issue that has the type has it natively
	default:
		var err error
		if mech, labels, err = s.setType(ctx, issue, t); err != nil {
			return err
		}
		switch mech {
		case forge.TypeNative:
			cl.TypeVia, p.changed = typeViaNative, true
		case forge.TypeLabel:
			cl.TypeVia, p.changed = typeViaLabel, true
		case forge.TypeMechanismUnknown:
		}
	}
	if mech != forge.TypeNative && mech != forge.TypeLabel {
		return nil // the forge did not say how the type was recorded: no label is removed on a guess
	}
	for _, l := range labels {
		if !hasPrefixFold(l, typeLabelPrefix) {
			continue
		}
		kind := strings.ToLower(l[len(typeLabelPrefix):])
		if kind != "feature" && kind != "task" && kind != "bug" {
			continue // type:security and every other label are not ours
		}
		if mech == forge.TypeLabel && kind == string(t) {
			continue
		}
		if err := s.d.Forge.RemoveLabel(ctx, issue.Repo, issue.Number, l); err != nil {
			return fmt.Errorf("remove type label: %w", err)
		}
	}
	return nil
}

// setType sets the issue's type and returns how the forge recorded it and the issue's labels afterwards.
func (s *Service) setType(ctx context.Context, issue forge.Issue, t forge.IssueType) (forge.TypeMechanism, []string, error) {
	mech, err := s.d.Forge.SetIssueType(ctx, issue.Repo, issue.Number, t)
	if err != nil {
		return mech, nil, fmt.Errorf("set issue type: %w", err)
	}
	fresh, err := s.d.Forge.GetIssue(ctx, issue.Repo, issue.Number)
	if err != nil {
		return mech, nil, fmt.Errorf("get issue: %w", err)
	}
	return mech, fresh.Labels, nil
}
