// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/shape"
	"github.com/elliott-davis/lightsout/internal/switches"
)

// Names the factory owns on the forge.
const (
	// CheckName is the factory's check run. It is the one required check that publishes the verdict (PIP-1, PIP-2).
	CheckName = "lightsout/verify"
	// LabelPrefix starts the one label that shows a pull request's disposition.
	LabelPrefix = "lightsout:verify-"
	// DefaultTrailer is the provenance trailer every agent commit carries (NFR-6). It is the contract's
	// DefaultProvenanceTrailer.
	DefaultTrailer = "Assisted-by"
)

// Disposition is the outcome of a stage or of the whole verdict. Precedence, strongest first: blocked, retrying,
// pending, needs-authorization, pass. Ejected is not decided here: it records that the merge queue dropped a member.
type Disposition string

// Dispositions.
const (
	Pass               Disposition = "pass"
	NeedsAuthorization Disposition = "needs-authorization"
	Pending            Disposition = "pending"
	Retrying           Disposition = "retrying"
	Blocked            Disposition = "blocked"
	Ejected            Disposition = "ejected"
)

func (d Disposition) rank() int {
	switch d {
	case Pass:
		return 0
	case NeedsAuthorization:
		return 1
	case Pending:
		return 2
	case Retrying:
		return 3
	case Blocked, Ejected:
		return 4
	}
	return 4 // an unknown disposition is as bad as blocked
}

// worse returns the stronger of two dispositions.
func worse(a, b Disposition) Disposition {
	if b.rank() > a.rank() {
		return b
	}
	return a
}

// Origin says who made a pull request.
type Origin string

// Origins.
const (
	// OriginFactory is a pull request of a recorded plan, on a factory branch, bound by number (INT-14).
	OriginFactory Origin = "factory"
	// OriginHuman is any other pull request. The factory verifies it but never queues it.
	OriginHuman Origin = "human"
	// OriginProposal is a protected contract proposal (CON-6), which activation owns.
	OriginProposal Origin = "proposal"
)

// Route is how a change may merge.
type Route string

// Routes.
const (
	// RouteDark is the default: the change sits behind a default-off switch and merges on evidence alone.
	RouteDark Route = "dark"
	// RouteLightsOn needs an owner's approval of the exact head (CON-8).
	RouteLightsOn Route = "lights-on"
)

// Stage IDs, in the order they are decided.
const (
	StageRules          = "rules"
	StagePolicy         = "policy"
	StageProvenance     = "provenance"
	StageIdentity       = "identity"
	StageSpecPaths      = "spec-paths"
	StageInputs         = "inputs"
	StageGate           = "gate"
	StageShape          = "shape"
	StageSwitches       = "switches"
	StageSwitchIntro    = "switch-introduction"
	StageOracle         = "oracle"
	StageNonswitch      = "nonswitch"
	StageFix            = "fix"
	StageDeclaration    = "declaration"
	StageCandidate      = "candidate"
	StageReview         = "review"
	StageEarlierMembers = "earlier-members"
	StageRequiredChecks = "required-checks"
	StageApprovals      = "approvals"
)

// Stage is the outcome of one step of the verdict. Reasons are fixed words, never repository text.
type Stage struct {
	ID          string
	Disposition Disposition
	Reasons     []string
}

// Verdict is the decision for one member of a merge group. It binds to the exact identity it was decided for, and
// the success the factory publishes is only ever for a verdict whose Disposition is Pass (SEC-2).
type Verdict struct {
	Forge        string
	Repo         forge.RepoID
	PR           int
	Change       string
	HeadSHA      string
	BaselineSHA  string
	CandidateSHA string
	GroupBaseSHA string

	Origin       Origin
	Route        Route
	Kind         string
	Feature      string
	PlanPR       string
	PlanRevision string

	PolicyRevision  string
	InstallRevision string
	ContentVersion  string
	Rules           RulesDecision

	// The decisions of the libraries the verdict rests on. Each is nil when its stage did not run.
	Gate      *gate.Decision
	Shape     *shape.Decision
	Switches  *switches.Comparison
	Oracle    *oracle.Decision
	Nonswitch *nonswitch.Decision
	Review    *review.Decision

	Stages []Stage
	// RequiredApprovals are the targets an owner must approve before the verdict can pass, sorted and unique by
	// [TargetKey]. Nothing here authorizes them: authorization happens at the intent, in one transaction (SEC-10).
	RequiredApprovals []authz.Target
	// Features are the distinct feature nodes of the members of the candidate's chain up to this one (#120).
	Features    []string
	Disposition Disposition
	// TargetsComplete says every stage that produces approval targets ran and answered, so RequiredApprovals is the
	// whole set: only then may pending approvals for other revisions be pruned as stale.
	TargetsComplete bool
}

// TargetKey identifies a target for matching an approval to it.
func TargetKey(t authz.Target) string {
	var b strings.Builder
	for _, s := range []string{string(t.Operation), string(t.Scope.Kind), t.Scope.ID, string(t.Subject.Kind), t.Subject.Repo, t.Subject.ID, t.Revision, t.Choice} {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
	for _, p := range t.Paths {
		b.WriteString(strconv.Itoa(len(p)))
		b.WriteByte(':')
		b.WriteString(p)
	}
	return b.String()
}

// sortTargets sorts targets by key and removes duplicates.
func sortTargets(in []authz.Target) []authz.Target {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b authz.Target) int { return strings.Compare(TargetKey(a), TargetKey(b)) })
	return slices.CompactFunc(out, func(a, b authz.Target) bool { return TargetKey(a) == TargetKey(b) })
}

// digestWriter writes domain-separated, length-prefixed fields.
type digestWriter struct{ b []byte }

func newDigest(domain string) *digestWriter {
	w := &digestWriter{}
	w.str(domain)
	return w
}

func (w *digestWriter) str(s string) *digestWriter {
	w.b = binary.BigEndian.AppendUint64(w.b, uint64(len(s)))
	w.b = append(w.b, s...)
	return w
}

func (w *digestWriter) list(ss []string) {
	w.b = binary.BigEndian.AppendUint64(w.b, uint64(len(ss)))
	for _, s := range ss {
		w.str(s)
	}
}

func (w *digestWriter) sum() string {
	h := sha256.Sum256(w.b)
	return hex.EncodeToString(h[:])
}

// TargetsDigest is the digest of the required approvals. A pass is published only for the targets it was recorded
// for.
func (v Verdict) TargetsDigest() string {
	w := newDigest("lightsout/verify-targets/v1")
	for i := range v.RequiredApprovals {
		w.str(TargetKey(v.RequiredApprovals[i]))
	}
	return w.sum()
}

// Digest is a domain-separated, length-prefixed digest of everything the verdict was decided for and decided. Two
// verdicts with the same digest are the same decision.
func (v Verdict) Digest() string {
	w := newDigest("lightsout/verify-verdict/v1")
	w.str(v.Forge).str(string(v.Repo)).str(strconv.Itoa(v.PR)).str(v.Change)
	w.str(v.HeadSHA).str(v.BaselineSHA).str(v.CandidateSHA).str(v.GroupBaseSHA)
	w.str(string(v.Origin)).str(string(v.Route)).str(v.Kind).str(v.Feature).str(v.PlanPR).str(v.PlanRevision)
	w.str(v.PolicyRevision).str(v.InstallRevision).str(v.ContentVersion)
	w.str(string(v.Rules.Mode)).str(v.Rules.Digest)
	w.str(string(v.Disposition))
	for _, s := range v.Stages {
		w.str(s.ID).str(string(s.Disposition))
		w.list(s.Reasons)
	}
	w.str(v.TargetsDigest())
	w.list(v.Features)
	return w.sum()
}

// Reasons returns every reason of every stage that did not pass, in stage order.
func (v Verdict) Reasons() []string {
	var out []string
	for _, s := range v.Stages {
		if s.Disposition != Pass {
			out = append(out, s.Reasons...)
		}
	}
	return out
}
