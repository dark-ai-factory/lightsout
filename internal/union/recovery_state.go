// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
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
	// reasonCulpritWithEarlier: the switch alone, with what it needs, passed (or the candidate refused that
	// configuration): the failure needs earlier features on too.
	reasonCulpritWithEarlier = "culprit-with-earlier"
	// reasonCulpritUnisolated: the candidate refused the configuration with only the culprit and what it needs on, so
	// the search cannot tell whether the failure needs earlier features.
	reasonCulpritUnisolated = "culprit-unisolated"

	// outcomeRecoveredUnproved is a change ejection whose evidence the ancestry did not prove again: the line is
	// unblocked, and nothing is labelled.
	outcomeRecoveredUnproved = "recovered-unproved"

	verdictGood         = "good"
	verdictBad          = "bad"
	verdictInconclusive = "inconclusive"
	// verdictPending is a probe that has not finished.
	verdictPending = "pending"
	// verdictRefused is a solo probe the candidate refused to build: it has no train.
	verdictRefused = "refused"
)

// Roles of a probe. The search probes have none.
const (
	probeSearch  = ""
	probeConfirm = "confirm"
	probeSolo    = "solo"
	// probeConfirmLo is a fresh run of the commit at the final Lo before an inverse, on unflagged rows only.
	probeConfirmLo = "confirm-lo"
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
	// SearchGates are the digests of the gate keys (producer, workflow, check; no revision) of the definitely failing
	// mandatory gates of the leg the search investigates. A probe is bad only on a definite failure of one of these.
	SearchGates []string `json:"search_gates,omitempty"`
	// Proposed says the failed train ran a proposal: Target is then the exact configuration of a replacement.
	Proposed bool `json:"proposed,omitempty"`
	// Bystanders are the nodes of the features of a proposal train that its configurations did not turn on in a failing
	// leg: a stop or the replacement does not count the failed train for them (P6, PIP-5). Sorted, at most
	// [MaxTrainFeatures], in validID form. A row from before they were recorded has none and counts every feature.
	Bystanders []string `json:"bystanders,omitempty"`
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
	// Role is probeSearch (empty), probeConfirm (a fresh run of the configuration at Hi), probeConfirmLo (a fresh run of
	// the commit at Lo) or probeSolo (the culprit switch with only what it needs on).
	Role string `json:"role,omitempty"`
	// Gates are the sorted, distinct gateDigests of the search gates this probe definitely failed, recorded only on a bad
	// probe.
	Gates []string `json:"gates,omitempty"`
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

// badBystanders reports whether the bystanders are not a sorted list of distinct nodes, at most [MaxTrainFeatures].
func (r *recoveryRow) badBystanders() bool {
	return len(r.Bystanders) > MaxTrainFeatures || !slices.IsSorted(r.Bystanders) ||
		len(slices.Compact(slices.Clone(r.Bystanders))) != len(r.Bystanders) ||
		slices.ContainsFunc(r.Bystanders, func(n string) bool { return !validID(n) })
}

func (r *recoveryRow) normalize() {
	slices.Sort(r.Bystanders)
	r.Bystanders = slices.Compact(r.Bystanders)
	if len(r.Bystanders) == 0 {
		r.Bystanders = nil
	}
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
	verdictsOK     = []string{verdictGood, verdictBad, verdictInconclusive, verdictPending, verdictRefused}
	probeRoles     = []string{probeSearch, probeConfirm, probeSolo, probeConfirmLo}
	gateDigestText = regexp.MustCompile(`^[0-9a-f]{64}$`)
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
	case r.badBystanders():
		return bad("bad bystanders")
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
	if what := r.searchInvariant(); what != "" {
		return bad(what)
	}
	for i := range r.Culprits {
		c := &r.Culprits[i]
		if c.Reason != reasonCulprit && c.Reason != reasonDependsOnEjects && ((c.Reason != reasonCulpritWithEarlier && c.Reason != reasonCulpritUnisolated) || r.Kind != recSwitched) {
			return bad("bad culprit")
		}
	}
	if what := r.inverseInvariant(); what != "" {
		return bad(what)
	}
	r.normalize()
	return r, nil
}

// gateDigest is the lowercase hex SHA-256 of the gate's key (producer, workflow, check; never the revision) under a
// length-prefixed encoding, so that no two keys share an encoding by moving a boundary (SEC-11).
func gateDigest(g contract.GateRef) string {
	h := sha256.New()
	for _, f := range []string{g.ProducerID, string(g.WorkflowID), g.CheckID} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		h.Write(n[:])
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// searchGates are the sorted distinct digests of the gates' keys. It is false when more than [maxFailingChecks] remain:
// the list is never truncated, because a probe could then be judged on a subset of what failed.
func searchGates(gates []contract.GateRef) ([]string, bool) {
	out := make([]string, 0, len(gates))
	for _, g := range gates {
		out = append(out, gateDigest(g))
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out, len(out) <= maxFailingChecks
}

// badGatesAtHi are the search gates a confirming probe must overlap: the gates the bad search probe at Hi failed, or,
// when none is recorded (Hi never moved), the failed train's own failing search gates. A legacy bad search probe with no
// gates matches nothing, so the row fails closed.
func badGatesAtHi(r *recoveryRow) []string {
	if i := slices.IndexFunc(r.Probes, func(p probeRow) bool {
		return p.Role == probeSearch && p.Index == r.Hi && p.Verdict == verdictBad
	}); i >= 0 {
		return r.Probes[i].Gates
	}
	return r.SearchGates
}

// searchInvariant checks the search gates and the probes: it returns what is wrong, or "".
func (r *recoveryRow) searchInvariant() string {
	if len(r.SearchGates) > maxFailingChecks || slices.ContainsFunc(r.SearchGates, func(g string) bool { return !gateDigestText.MatchString(g) }) {
		return "bad search gates"
	}
	roles := map[string]int{}
	for i := range r.Probes {
		if what := r.probeInvariant(&r.Probes[i]); what != "" {
			return what
		}
		roles[r.Probes[i].Role]++
	}
	if roles[probeConfirm] > 1 || roles[probeSolo] > 1 || roles[probeConfirmLo] > 1 {
		return "a probe role twice"
	}
	if roles[probeConfirmLo] > 0 && !slices.ContainsFunc(r.Probes, func(p probeRow) bool {
		return p.Role == probeConfirm && p.Index == r.Hi && p.Verdict == verdictBad
	}) {
		return "a passing-bound probe with no bad confirming probe"
	}
	if slices.ContainsFunc(r.Probes, func(p probeRow) bool {
		return (p.Role == probeConfirm || p.Role == probeConfirmLo) && p.Verdict == verdictPending && p.Train != r.Current
	}) {
		return "a pending confirming probe that is not the train running"
	}
	return ""
}

// probeInvariant checks one probe on its own: its fields, gates, bound and role. It returns what is wrong, or "".
func (r *recoveryRow) probeInvariant(p *probeRow) string {
	if !slices.Contains(verdictsOK, p.Verdict) || p.Index < 0 || len(p.Train) > store.MaxKeyBytes || len(p.Manifest) > store.MaxKeyBytes || len(p.Switches) > MaxTrainFeatures {
		return "bad probe"
	}
	if !slices.Contains(probeRoles, p.Role) {
		return "bad probe role"
	}
	if len(p.Gates) > 0 && (p.Verdict != verdictBad || len(p.Gates) > maxFailingChecks || !slices.IsSorted(p.Gates) ||
		len(slices.Compact(slices.Clone(p.Gates))) != len(p.Gates) ||
		slices.ContainsFunc(p.Gates, func(g string) bool { return !gateDigestText.MatchString(g) || !slices.Contains(r.SearchGates, g) })) {
		return "bad probe gates"
	}
	switch p.Role {
	case probeConfirm:
		if p.Index != r.Hi || r.Hi-r.Lo > 1 {
			return "a confirming or solo probe off the final bound"
		}
		if p.Verdict == verdictBad && !slices.ContainsFunc(p.Gates, func(g string) bool { return slices.Contains(badGatesAtHi(r), g) }) {
			return "a bad confirming probe that did not fail the gates of the bad run at Hi"
		}
	case probeSolo:
		if p.Index != r.Hi || r.Hi-r.Lo > 1 {
			return "a confirming or solo probe off the final bound"
		}
		if r.Kind != recSwitched {
			return "a solo probe on an unflagged row"
		}
	case probeConfirmLo:
		if p.Index != r.Lo || r.Hi-r.Lo != 1 {
			return "a passing-bound probe off the final bound"
		}
		if r.Kind != recUnflagged {
			return "a passing-bound probe on a row that is not unflagged"
		}
	}
	switch {
	case p.Verdict == verdictRefused && p.Role != probeSolo:
		return "a refused probe that is not solo"
	case p.Verdict == verdictRefused && (p.Train != "" || p.Manifest != ""):
		return "a refused probe with a train"
	case p.Train == "" && (p.Verdict != verdictRefused || p.Role != probeSolo):
		return "a probe with no train"
	}
	return ""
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
	// Only intendInverse writes these fields, and it runs after a good passing-bound probe at Lo (REC-2, P4).
	if r.Phase == phaseInverse || r.Method == methodInverse || r.Inverse != nil {
		if !slices.ContainsFunc(r.Probes, func(p probeRow) bool {
			return p.Role == probeConfirmLo && p.Index == r.Lo && p.Verdict == verdictGood
		}) {
			return "an inverse with no confirmed passing bound"
		}
	}
	return ""
}
