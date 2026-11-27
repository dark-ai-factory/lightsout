// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Errors of [Service.Propose].
var (
	// ErrInvalidProposal means a proposal request is malformed. Nothing was queued.
	ErrInvalidProposal = errors.New("union: invalid proposal")
	// ErrProposalsFull means the queue holds [Config.MaxProposals] proposals.
	ErrProposalsFull = errors.New("union: the proposal queue is full")
	// ErrProposalConflict means a proposal with the same Ref is queued with other content.
	ErrProposalConflict = errors.New("union: a proposal with this ref is queued with other content")
)

var refPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// FeatureRef names a feature: its issue's node ID and number.
type FeatureRef struct {
	Node   string
	Number int
}

// ProposalRequest asks the next train to test a configuration (PIP-5): the exact switch values of a release, which
// may be a mix no train has tested.
type ProposalRequest struct {
	// Ref names the proposal. Queueing is idempotent by Ref.
	Ref string
	// Members are the features the proposal is for: 1 to [MaxProposalMembers], distinct. Each must have passed
	// Acceptance when the train starts.
	Members []FeatureRef
	// Values maps switch key to variant. It must not be nil. An empty map is the release-defaults configuration,
	// not all-on.
	Values       map[string]string
	Dependencies []candidate.Dependency
}

// jsonPlain reports whether the byte is printable ASCII that JSON encoding does not escape: no control character, and
// none of < > & " \. A row holds text in this charset at one byte a character, which is what the byte budget of the
// schedule row counts on.
func jsonPlain(c byte) bool {
	if c < 0x20 || c > 0x7e {
		return false
	}
	switch c {
	case '<', '>', '&', '"', '\\':
		return false
	}
	return true
}

// validText reports whether s is a switch key, variant or dependency field a proposal may hold: 1 to
// [MaxProposalText] bytes of the JSON-plain charset.
func validText(s string) bool {
	if s == "" || len(s) > MaxProposalText {
		return false
	}
	for i := range len(s) {
		if !jsonPlain(s[i]) {
			return false
		}
	}
	return true
}

func (r ProposalRequest) check() error {
	bad := func(why string) error { return fmt.Errorf("%w: %s", ErrInvalidProposal, why) }
	switch {
	case !refPattern.MatchString(r.Ref):
		return bad("the ref must be 1 to 64 characters of letters, digits and ._:-")
	case len(r.Members) < 1 || len(r.Members) > MaxProposalMembers:
		return bad("a proposal has 1 to 16 members")
	case r.Values == nil:
		return bad("values are required, even if empty")
	case len(r.Values) > MaxProposalValues:
		return bad("too many values")
	case len(r.Dependencies) > MaxProposalDeps:
		return bad("too many dependencies")
	}
	nodes, numbers := map[string]bool{}, map[int]bool{}
	for _, m := range r.Members {
		if !validID(m.Node) || m.Number < 1 || nodes[m.Node] || numbers[m.Number] {
			return bad("members must be distinct features with a node ID and an issue number")
		}
		nodes[m.Node], numbers[m.Number] = true, true
	}
	for k, v := range r.Values {
		if !validText(k) || !validText(v) {
			return bad("a switch key or variant is empty, too long or has a character outside printable ASCII without < > & \" and \\")
		}
	}
	for _, d := range r.Dependencies {
		if !validText(d.Switch) || !validText(d.When) || !validText(d.Requires) || !validText(d.Is) {
			return bad("a dependency field is empty, too long or has a character outside printable ASCII without < > & \" and \\")
		}
	}
	return nil
}

// Propose queues a proposal for the next train. It writes the schedule row in its own transaction and does no
// external I/O. Queueing is idempotent by Ref: the same request again is a no-op, another request with the same Ref
// is [ErrProposalConflict]. The queue is FIFO and bounded ([ErrProposalsFull]). The queueing is audited.
func (s *Service) Propose(ctx context.Context, repo forge.RepoID, req ProposalRequest) error {
	if repo == "" {
		return fmt.Errorf("%w: no repository", ErrInvalidProposal)
	}
	if err := req.check(); err != nil {
		return err
	}
	want := proposalEntry{
		Ref: req.Ref, Members: make([]memberRef, 0, len(req.Members)), Values: maps.Clone(req.Values),
		Dependencies: make([]depRow, 0, len(req.Dependencies)),
	}
	for _, m := range req.Members {
		want.Members = append(want.Members, memberRef(m))
	}
	for _, d := range req.Dependencies {
		want.Dependencies = append(want.Dependencies, depRow(d))
	}
	return s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		held, err := getRow(ctx, tx, scheduleRowID(repo))
		if err != nil {
			return err
		}
		sched, err := s.decodeSchedule(held, repo)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(sched.Proposals, func(p proposalEntry) bool { return p.Ref == req.Ref }); i >= 0 {
			if sameProposal(sched.Proposals[i], want) {
				return nil
			}
			return ErrProposalConflict
		}
		if len(sched.Proposals) >= s.cfg.MaxProposals {
			return ErrProposalsFull
		}
		want.QueuedAt = s.now()
		sched.Proposals = append(sched.Proposals, want)
		if perr := putRow(ctx, tx, scheduleRowID(repo), repo, sched, held); perr != nil {
			return perr
		}
		rec := audit.Record{
			Actor:           s.actor(),
			TemplateVersion: s.cfg.BuildVersion,
			Subject:         audit.Subject{Kind: audit.SubjectTrain, Repo: string(repo), ID: "proposal:" + req.Ref},
			Action:          audit.ActionStateTransition,
			Target:          "proposal-queued",
			Outcome:         "ok",
			Attrs: map[string]string{
				"proposal": req.Ref, "members": strconv.Itoa(len(want.Members)), "values": strconv.Itoa(len(want.Values)),
				"dependencies": strconv.Itoa(len(want.Dependencies)),
			},
		}
		if _, err = tx.Append(ctx, rec); err != nil {
			return fmt.Errorf("append union record: %w", err)
		}
		return nil
	})
}

func sameProposal(a, b proposalEntry) bool {
	return a.Ref == b.Ref && slices.Equal(a.Members, b.Members) && maps.Equal(a.Values, b.Values) &&
		slices.Equal(a.Dependencies, b.Dependencies)
}
