// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Limits of the recovery row, which keep it under [store.MaxPayloadBytes]. A test fills every list to its limit.
const (
	// MaxSuspects is the most changes an unflagged recovery bisects. More stops it (too-many-changes).
	MaxSuspects = 128
	// maxFailingChecks is the most check IDs the row keeps of the failed train.
	maxFailingChecks = 64
	// maxTargetValues and maxRecoveryDeps bound the switched recovery's configuration.
	maxTargetValues = 256
	maxRecoveryDeps = 64
	// maxCheckText is the longest check ID the row keeps.
	maxCheckText = 128
	// MaxInverseAttempts is the most attempts of an inverse change the row remembers. [Config.InverseRetries] is at most
	// one less.
	MaxInverseAttempts = 8
	// MaxInverseRetries is the most [Config.InverseRetries] may be.
	MaxInverseRetries = MaxInverseAttempts - 1
)

// Kinds of recovery, phases and methods.
const (
	recSwitched  = "switched"
	recUnflagged = "unflagged"

	phaseProbing   = "probing"
	phaseInverse   = "inverse"
	phaseReplacing = "replacing"
	phaseRecovered = "recovered"
	phaseStopped   = "stopped"

	methodSwitchOff      = "switch-off"
	methodSourceRevision = "source-revision"
	methodInverse        = "inverse"

	// Why a feature or change is a culprit.
	reasonCulprit         = "culprit"
	reasonDependsOnEjects = "depends-on-ejected"

	verdictGood         = "good"
	verdictBad          = "bad"
	verdictInconclusive = "inconclusive"
	// verdictPending is a probe that has not finished.
	verdictPending = "pending"
)

// recoveryRow is the payload of "rec:<repohex>:<seq>": the recovery of the failed train with that sequence number.
// Every list is bounded, and the row is decoded strictly and checked against those bounds.
type recoveryRow struct {
	V         int    `json:"v"`
	ID        string `json:"id"`
	Failed    string `json:"failed"`
	FailedSeq int    `json:"failed_seq"`
	// Kind is switched (REC-1) or unflagged (REC-2).
	Kind  string `json:"kind"`
	Phase string `json:"phase"`
	// Candidate and Policy are what the failed train pinned: probes and the replacement run on the same policy.
	Candidate candidateRow   `json:"candidate"`
	Policy    policyRow      `json:"policy"`
	Features  []trainFeature `json:"features"`
	// Contains and ExpandMerges are what the failed train's candidate had to contain.
	Contains      []string `json:"contains"`
	ExpandMerges  []string `json:"expand_merges"`
	FailingChecks []string `json:"failing_checks"`
	// Proposed says the failed train ran a proposal: Target is then the exact configuration of a replacement.
	Proposed bool `json:"proposed,omitempty"`
	// Target are the explicit switch values T of the configuration that failed and that probes derive from: the exact
	// configuration's, or the all-on leg's when only that failed. Only values the manifest fixes are kept: a value that
	// stays as the flag defines it (it may have targeting) is never copied as an override. Resolved is the variant each
	// feature's switch had in that configuration, whatever its mode, for ordering and for the on-set. Dependencies are the
	// failed train's.
	Target       map[string]string `json:"target"`
	Resolved     map[string]string `json:"resolved,omitempty"`
	Dependencies []depRow          `json:"dependencies"`
	// ReplaceBase are the failed exact manifest's own explicit values: a switched replacement is built from them with the
	// culprits and their dependents off, so a switch that was off in the exact stays off. SeparateBase says it is not Target: the
	// exact configuration is not the one probes derive from.
	ReplaceBase  map[string]string `json:"replace_base,omitempty"`
	SeparateBase bool              `json:"separate_base,omitempty"`
	// Order are the nodes of the features that were on in Target, dependencies first. Lo and Hi are the bounds of the
	// search: the probe with the first Lo of them on was good (or unknown for 0), the one with the first Hi on bad. For
	// an unflagged recovery they index Changes.
	Order []string `json:"order"`
	Lo    int      `json:"lo"`
	Hi    int      `json:"hi"`
	// Base, Changes and BaseProbed are the unflagged recovery's: the last eligible train, the commits since it, and
	// whether the base was probed.
	Base       *eligible   `json:"base,omitempty"`
	Changes    []changeRow `json:"changes"`
	BaseProbed bool        `json:"base_probed,omitempty"`
	Probes     []probeRow  `json:"probes"`
	// Current is the probe or replacement train running now.
	Current      string       `json:"current,omitempty"`
	Culprits     []culpritRow `json:"culprits"`
	Method       string       `json:"method,omitempty"`
	Inverse      *inverseRow  `json:"inverse,omitempty"`
	Replacement  string       `json:"replacement,omitempty"`
	WaitingSince time.Time    `json:"waiting_since"`
	Outcome      string       `json:"outcome,omitempty"`
	// InverseHistory is one entry per inverse attempt, bounded by [MaxInverseAttempts], for the page and the receipt.
	InverseHistory []inverseAttempt `json:"inverse_history,omitempty"`
	// PortFailingSince is when the port the recovery waits on first failed or answered malformed, in a run of failures:
	// zero after any good answer. The line stops when it lasts the timeout (REC-4).
	PortFailingSince time.Time `json:"port_failing_since,omitempty"`
	// PortFailing is the port that run belongs to: another port failing starts a run of its own, and only a good answer of
	// that port ends it.
	PortFailing string `json:"port_failing,omitempty"`
	// Announced says the receipts and labels of the ejection were posted. The schedule's Owed names the recoveries
	// whose were not.
	Announced bool `json:"announced,omitempty"`
	// Attempts counts the trains started and inverse changes asked for.
	Attempts int `json:"attempts,omitempty"`
}

type changeRow struct {
	Number  int    `json:"number"`
	Node    string `json:"node"`
	SHA     string `json:"sha"`
	Flagged bool   `json:"flagged,omitempty"`
}

type probeRow struct {
	Train    string   `json:"train"`
	Index    int      `json:"index"`
	Verdict  string   `json:"verdict"`
	Manifest string   `json:"manifest"`
	Switches []string `json:"switches"`
}

type culpritRow struct {
	Node      string     `json:"node,omitempty"`
	Number    int        `json:"number,omitempty"`
	SwitchKey string     `json:"switch_key,omitempty"`
	Reason    string     `json:"reason"`
	Change    *changeRow `json:"change,omitempty"`
}

// inverseAttempt is what the recovery remembers of one attempt of the inverse change.
type inverseAttempt struct {
	Attempt int    `json:"attempt"`
	PR      int    `json:"pr,omitempty"`
	State   string `json:"state"`
}

type inverseRow struct {
	Attempt   int       `json:"attempt"`
	State     string    `json:"state"`
	PR        int       `json:"pr,omitempty"`
	Head      string    `json:"head,omitempty"`
	MergeSHA  string    `json:"merge_sha,omitempty"`
	VerifyRun string    `json:"verify_run,omitempty"`
	Since     time.Time `json:"since"`
	// Unsubmitted says the attempt is decided and recorded but the port was not asked yet: the next re-read submits it
	// with the same key (two phases, like the announcements), so a lost answer never loses the decision.
	Unsubmitted bool `json:"unsubmitted,omitempty"`
}

func (r *recoveryRow) normalize() {
	r.Features = nonNilOf(r.Features)
	r.Contains = nonNilOf(r.Contains)
	r.ExpandMerges = nonNilOf(r.ExpandMerges)
	r.FailingChecks = nonNilOf(r.FailingChecks)
	r.Dependencies = nonNilOf(r.Dependencies)
	r.Order = nonNilOf(r.Order)
	r.Changes = nonNilOf(r.Changes)
	r.Probes = nonNilOf(r.Probes)
	r.Culprits = nonNilOf(r.Culprits)
	if r.Target == nil {
		r.Target = map[string]string{}
	}
	if r.Resolved == nil {
		r.Resolved = map[string]string{}
	}
	if r.SeparateBase && r.ReplaceBase == nil {
		r.ReplaceBase = map[string]string{}
	}
	for i := range r.Probes {
		r.Probes[i].Switches = nonNilOf(r.Probes[i].Switches)
	}
}

var (
	recoveryPhases = []string{phaseProbing, phaseInverse, phaseReplacing, phaseRecovered, phaseStopped}
	inverseStates  = []string{string(InversePending), string(InverseConflict), string(InverseVerifyFailed), string(InverseClosed), string(InverseMerged)}
	verdictsOK     = []string{verdictGood, verdictBad, verdictInconclusive, verdictPending}
	outcomeText    = regexp.MustCompile(`^[a-z0-9-]{0,64}$`)
)

// decodeRecovery decodes a recovery row strictly and checks every limit. A row that fails is [ErrCorrupt].
func (s *Service) decodeRecovery(h heldRow, repo forge.RepoID, seq int) (recoveryRow, error) {
	bad := func(what string) (recoveryRow, error) {
		return recoveryRow{}, fmt.Errorf("%w: row %s: %s", ErrCorrupt, h.row.ID, what)
	}
	var r recoveryRow
	if err := decodeStrict(h.row.Payload, &r); err != nil {
		return bad(err.Error())
	}
	if r.V != payloadVersion || r.FailedSeq != seq || r.ID != recoveryID(repo, seq) || r.Failed != trainName(repo, seq) {
		return bad("names another recovery")
	}
	switch {
	case r.Kind != recSwitched && r.Kind != recUnflagged, !slices.Contains(recoveryPhases, r.Phase):
		return bad("unknown kind or phase")
	case len(r.Features) > MaxTrainFeatures || len(r.Contains) > MaxTrainFeatures+DefaultMaxExpand || len(r.ExpandMerges) > DefaultMaxExpand ||
		len(r.FailingChecks) > maxFailingChecks || len(r.Target) > maxTargetValues || len(r.Dependencies) > maxRecoveryDeps ||
		len(r.Order) > MaxTrainFeatures || len(r.Changes) > MaxSuspects || len(r.Probes) > MaxProbesLimit || len(r.Culprits) > MaxTrainFeatures ||
		len(r.Resolved) > maxTargetValues || len(r.ReplaceBase) > maxTargetValues || len(r.InverseHistory) > MaxInverseAttempts:
		return bad("over a limit")
	case r.Lo < 0 || r.Hi < r.Lo || r.Attempts < 0 || r.Attempts > 1<<20:
		return bad("bad search bounds")
	case r.Method != "" && r.Method != methodSwitchOff && r.Method != methodSourceRevision && r.Method != methodInverse,
		!outcomeText.MatchString(r.Outcome):
		return bad("bad method or outcome")
	case len(r.Current) > store.MaxKeyBytes || len(r.Replacement) > store.MaxKeyBytes:
		return bad("bad train reference")
	}
	if what := r.kindInvariant(); what != "" {
		return bad(what)
	}
	for i := range r.InverseHistory {
		if h := &r.InverseHistory[i]; h.Attempt < 1 || h.PR < 0 || !slices.Contains(inverseStates, h.State) {
			return bad("bad inverse history")
		}
	}
	for i := range r.Probes {
		p := &r.Probes[i]
		if !slices.Contains(verdictsOK, p.Verdict) || p.Index < 0 || len(p.Train) > store.MaxKeyBytes || len(p.Manifest) > store.MaxKeyBytes || len(p.Switches) > MaxTrainFeatures {
			return bad("bad probe")
		}
	}
	for i := range r.Culprits {
		if c := &r.Culprits[i]; c.Reason != reasonCulprit && c.Reason != reasonDependsOnEjects {
			return bad("bad culprit")
		}
	}
	if what := r.inverseInvariant(); what != "" {
		return bad(what)
	}
	r.normalize()
	return r, nil
}

// inverseInvariant bounds what the inverse port and the failing ports left in the row: the port's text is untrusted
// (SEC-1), so a head or merge is a commit and a verify run an ID, or the row is damaged. It returns what is wrong, or "".
func (r *recoveryRow) inverseInvariant() string {
	if r.PortFailing != "" && !slices.Contains(recoveryPorts, r.PortFailing) {
		return "unknown failing port"
	}
	inv := r.Inverse
	switch {
	case inv == nil:
		return ""
	case !slices.Contains(inverseStates, inv.State) || inv.Attempt < 1 || inv.Attempt > MaxInverseAttempts || inv.PR < 0:
		return "bad inverse"
	case (inv.Head != "" && !commitSHA.MatchString(inv.Head)) || (inv.MergeSHA != "" && !commitSHA.MatchString(inv.MergeSHA)),
		inv.VerifyRun != "" && !validID(inv.VerifyRun):
		return "bad inverse evidence"
	}
	return ""
}

// kindInvariant checks what each kind of recovery relies on, so that no code of the recovery indexes past a list or
// follows a pointer a damaged row left nil. It returns what is wrong, or "".
func (r *recoveryRow) kindInvariant() string {
	switch r.Kind {
	case recUnflagged:
		if r.Hi > len(r.Changes) {
			return "search bound past the changes"
		}
	case recSwitched:
		if r.Hi > len(r.Order) {
			return "search bound past the order"
		}
		for _, node := range r.Order {
			if !slices.ContainsFunc(r.Features, func(f trainFeature) bool { return f.Node == node }) {
				return "an ordered node that is no feature"
			}
		}
	}
	needsChange := r.Phase == phaseInverse || r.Method == methodInverse || r.Method == methodSourceRevision
	switch {
	case needsChange && (r.Kind != recUnflagged || len(r.Culprits) < 1 || r.Culprits[0].Change == nil):
		return "an inverse or source-revision recovery with no change"
	case r.Method == methodSwitchOff && r.Kind != recSwitched:
		return "a switch-off recovery that is not switched"
	case r.Inverse != nil && r.Inverse.Unsubmitted && r.Phase != phaseInverse:
		return "an inverse not yet submitted outside the inverse phase"
	}
	return ""
}
