// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/shape"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Errors of a request to replan.
var (
	// ErrReplanDenied means the requester's role may not ask for a replan, or the request is not one that can be made.
	ErrReplanDenied = errors.New("intake: replan request denied")
	// ErrTooManyRequests means 16 requests to replan are pending already.
	ErrTooManyRequests = errors.New("intake: too many pending replan requests")
)

// Roles that may ask for a replan, and the kinds of request.
const (
	RoleCoder            = "coder"
	RolePRReviewer       = "pr-reviewer"
	RoleSecurityReviewer = "security-reviewer"

	ReplanSplit   = "split"
	ReplanAddWork = "add-work"
)

const (
	maxPendingRequests = 16
	maxReasonBytes     = 1024
)

// Requester is who asks for a replan. The caller supplies the authenticated workload identity (WI-30): a request
// carries no authority of its own, and the role is checked here against the closed list of roles that may ask.
type Requester struct {
	Role      string
	Principal string
	Session   string
}

// ReplanRequest is a coder's or a reviewer's request to plan again (INT-15, INT-20).
type ReplanRequest struct {
	FeatureNode string
	Requester   Requester
	// Kind is split or add-work. A split names the pull request to split, which has to be in the current plan, and the
	// size gate (shape.GateReviewBudget) that said it is too big (INT-20).
	Kind   string
	PR     string
	GateID string
	Reason string
}

func validReason(s string) bool {
	if s == "" || len(s) > maxReasonBytes || !utf8.ValidString(s) || strings.TrimSpace(s) == "" {
		return false
	}
	for _, r := range s {
		if r == '\n' {
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == 0x2028 || r == 0x2029 {
			return false
		}
	}
	return true
}

func (r ReplanRequest) id(planRevision string) string {
	h := sha256.New()
	lp(h, domainReplan)
	lp(h, r.FeatureNode)
	lp(h, planRevision)
	lp(h, r.Requester.Role)
	lp(h, r.Requester.Principal)
	lp(h, r.Requester.Session)
	lp(h, r.Kind)
	lp(h, r.PR)
	lp(h, r.GateID)
	lp(h, r.Reason)
	return sum(h)
}

// validate checks what a request says about itself, before any row is read.
func (r ReplanRequest) validate() error {
	switch r.Requester.Role {
	case RoleCoder, RolePRReviewer, RoleSecurityReviewer:
	default:
		return ErrReplanDenied
	}
	if !validKey(r.FeatureNode) || !validIdentity(r.Requester.Principal, true) || !validIdentity(r.Requester.Session, false) || !validReason(r.Reason) {
		return fmt.Errorf("%w: malformed request", ErrReplanDenied)
	}
	switch r.Kind {
	case ReplanSplit:
		if r.GateID != shape.GateReviewBudget {
			return fmt.Errorf("%w: a split cites the size gate", ErrReplanDenied)
		}
	case ReplanAddWork:
		if r.GateID != "" {
			return fmt.Errorf("%w: add-work names no gate", ErrReplanDenied)
		}
	default:
		return fmt.Errorf("%w: unknown kind", ErrReplanDenied)
	}
	if r.PR != "" && !validLine(r.PR, 64) || r.Kind == ReplanSplit && r.PR == "" {
		return fmt.Errorf("%w: malformed pull request", ErrReplanDenied)
	}
	return nil
}

// RequestReplan records a request to plan again, or escalates when the plan was replanned as often as the install allows
// (INT-15). It returns [ErrReplanDenied] for a role that may not ask or a request that is not well formed,
// [ErrStaleDraft] when the feature is not planned or planning (or the issue row does not stand behind it), and
// [ErrTooManyRequests] at 16 pending requests. A request that was recorded already is a no-op.
func (s *Service) RequestReplan(ctx context.Context, req ReplanRequest) error {
	if err := req.validate(); err != nil {
		return err
	}
	frow, err := s.readFeatureRow(ctx, req.FeatureNode)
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
	return s.featureTx(ctx, forge.RepoID(f.Repo), f.Number, req.FeatureNode, "", func(ctx context.Context, tx store.Txn, c *featureCtx) ([]audit.Record, error) {
		return s.applyReplan(ctx, tx, c, req)
	})
}

// applyReplan is the body of the transaction of [Service.RequestReplan], in the write order.
func (s *Service) applyReplan(ctx context.Context, tx store.Txn, c *featureCtx, req ReplanRequest) ([]audit.Record, error) {
	cf := &c.feat
	if cf.State != featPlanned && cf.State != featPlanning {
		return nil, ErrStaleDraft
	}
	if err := standing(&c.issue, c.issueRow.ApprovedRevision, cf); err != nil {
		return nil, err
	}
	if cf.Plan == nil {
		return nil, fmt.Errorf("%w: there is no plan to replan", ErrStaleDraft)
	}
	if req.PR != "" && cf.Plan.PR(req.PR) == nil {
		return nil, fmt.Errorf("%w: not a pull request of the current plan", ErrReplanDenied)
	}
	rr := replanRequest{
		ID: req.id(cf.PlanRevision), Role: req.Requester.Role, Principal: req.Requester.Principal, Session: req.Requester.Session,
		Kind: req.Kind, PR: req.PR, GateID: req.GateID, Reason: req.Reason,
	}
	if slices.ContainsFunc(cf.Requests, func(x replanRequest) bool { return x.ID == rr.ID }) {
		return nil, nil // a repeat is not counted twice
	}
	attrs := map[string]string{
		"request_id": rr.ID, "requested_by": rr.Role + ":" + rr.Principal, "request_kind": rr.Kind, "request_pr": rr.PR,
		"request_gate": rr.GateID, "reason": cutUTF8(rr.Reason, 1024), attrRevision: cf.PlanRevision, "replans": strconv.Itoa(cf.Replans),
	}
	if rr.Session != "" {
		attrs["requested_session"] = rr.Session
	}
	nf := cf.clone()
	ns := c.issue.clone()
	if cf.Replans >= s.cfg.Replans {
		nf.State = featEscalated
		nf.Escalation = &escalation{Cap: s.cfg.Replans, Revision: cf.PlanRevision}
		ns.Seq++
		addReceipt(&ns, newReceipt(c.node, ns.Seq, receiptEscalate, renderEscalation(s.cfg.Replans, &rr)))
		if err := s.putBoth(ctx, tx, c, &ns, &nf); err != nil {
			return nil, err
		}
		return []audit.Record{s.featureRecord(&ns, c.node, cf.State, featEscalated, basisReplanCap, attrs)}, nil
	}
	if len(cf.Requests) >= maxPendingRequests {
		return nil, ErrTooManyRequests
	}
	nf.Requests = append(nf.Requests, rr)
	nf.Round++
	nf.PlanRequested = "" // the key the writer answers is stale now, and the next request asks for the new round
	nf.State = featPlanning
	if err := s.putBoth(ctx, tx, c, &ns, &nf); err != nil {
		return nil, err
	}
	return []audit.Record{s.featureRecord(&ns, c.node, cf.State, featPlanning, basisReplanRequest, attrs)}, nil
}

// renderEscalation is the comment that says the feature was escalated at the replan cap.
func renderEscalation(limit int, r *replanRequest) string {
	var b strings.Builder
	b.WriteString("**Lightsout escalated this plan.**\n\n")
	fmt.Fprintf(&b, "The plan was replanned %d times, which is the most the install allows. It is escalated to the contract owners of "+
		"its paths, and no further plan is requested until they decide.\n\n", limit)
	fmt.Fprintf(&b, "- Last request by: %s\n", markdown.Code(r.Role, 64))
	fmt.Fprintf(&b, "- Reason: %s\n", markdown.Escape(cutUTF8(r.Reason, 1024), 1200))
	return b.String()
}
