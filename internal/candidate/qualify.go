// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"regexp"
	"slices"

	"github.com/elliott-davis/lightsout/internal/contract"
)

// Verdict is the outcome of [Qualify].
type Verdict string

// Verdicts.
const (
	VerdictQualified Verdict = "qualified"
	VerdictBlocked   Verdict = "blocked"
	VerdictPending   Verdict = "pending"
	VerdictError     Verdict = "error"
)

// Reasons a [Qualification] gives. They are static strings.
const (
	ReasonInvalidManifest    = "invalid-manifest"
	ReasonPolicyMismatch     = "policy-mismatch"
	ReasonPolicyConflict     = "policy-conflict"
	ReasonMalformedResult    = "malformed-result"
	ReasonNoUnionGates       = "no-union-gates"
	ReasonFailingExactConfig = "failing-exact-configuration"
)

// Conclusion is how one attempt of a gate ended (PIP-2, PIP-14). Only [ConclusionSuccess] passes: a neutral, skipped
// or cancelled run is no evidence, and the factory records timed-out, stale and mismatch itself.
type Conclusion string

// Conclusions.
const (
	ConclusionSuccess   Conclusion = "success"
	ConclusionFailure   Conclusion = "failure"
	ConclusionNeutral   Conclusion = "neutral"
	ConclusionSkipped   Conclusion = "skipped"
	ConclusionCancelled Conclusion = "cancelled"
	// ConclusionTimedOut is recorded by the factory when a job outlives its timeout.
	ConclusionTimedOut Conclusion = "timed-out"
	// ConclusionStale is recorded by the factory for a result of another manifest.
	ConclusionStale Conclusion = "stale"
	// ConclusionMismatch is recorded by the factory when an execution names another source, artifact, configuration
	// or gate than its job.
	ConclusionMismatch Conclusion = "mismatch"
)

// Valid reports whether c is a known conclusion.
func (c Conclusion) Valid() bool {
	switch c {
	case ConclusionSuccess, ConclusionFailure, ConclusionNeutral, ConclusionSkipped, ConclusionCancelled,
		ConclusionTimedOut, ConclusionStale, ConclusionMismatch:
		return true
	}
	return false
}

// Retryable reports whether the conclusion says the infrastructure failed, not the candidate (P6): the attempt may
// be run again, up to the retry cap. A failure, neutral or skipped conclusion is final.
func (c Conclusion) Retryable() bool {
	switch c {
	case ConclusionCancelled, ConclusionTimedOut, ConclusionStale, ConclusionMismatch:
		return true
	case ConclusionSuccess, ConclusionFailure, ConclusionNeutral, ConclusionSkipped:
		return false
	}
	return false
}

// Result is one recorded outcome of a gate for one manifest and attempt. Source, Artifact and Configuration are what
// the execution actually ran: a result counts only when they equal the manifest's, so a run against another commit,
// another artifact or another leg of the matrix never qualifies (PIP-5, PIP-14, CON-4).
type Result struct {
	Manifest      string
	Gate          contract.GateRef
	Attempt       int
	Conclusion    Conclusion
	Source        string
	Artifact      string
	Configuration string
	Evidence      string
}

// Qualification is what [Qualify] decides for one manifest.
type Qualification struct {
	Verdict  Verdict
	Manifest string
	// Failing are the mandatory gates whose newest attempt failed. Missing are those with no counted pass.
	Failing, Missing []contract.GateRef
	// Stale counts results for another manifest, which are ignored. Foreign counts results for an undeclared
	// gate with the same check ID as a mandatory gate (another producer, workflow or revision), which never satisfy it.
	Stale, Foreign int
	// Mismatched counts results for this manifest whose source, artifact or configuration differ from it. They are
	// ignored.
	Mismatched int
	Reasons    []string
}

var manifestRef = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// malformed reports whether r, a result for this manifest, cannot be a real record.
func malformed(r *Result) bool {
	return !validGate(r.Gate) || r.Attempt < 1 || !r.Conclusion.Valid() || !commitSHA.MatchString(r.Source) ||
		!sha256Ref.MatchString(r.Artifact) || !sha256Ref.MatchString(r.Configuration) || !cleanText(r.Evidence)
}

// Qualify decides whether the mandatory Union gates passed for exactly this manifest. It judges one configuration;
// [QualifyMatrix] combines the legs of the PIP-5 matrix.
//
// The rules, in order:
//   - A zero manifest, a nil or conflicting policy, or a policy whose revisions or Union obligations differ from
//     the manifest's pin is an error, not a verdict.
//   - A result whose manifest reference is well formed and names another manifest is Stale and skipped, whatever
//     else is wrong with it.
//   - Any other malformed result (a bad manifest reference, gate, attempt, conclusion, source, artifact,
//     configuration or evidence) is an error, so a forged or truncated record fails loudly.
//   - For each gate the distinct attempts must be exactly 1 to the highest. A gap is malformed, so a deleted
//     failure cannot hide.
//   - A result whose source, artifact or configuration differs from the manifest's is counted in Mismatched and
//     ignored.
//   - Without a mandatory Union gate the manifest is blocked.
//   - For each mandatory gate only results for exactly that GateRef (revision and producer included) count, and
//     only the newest attempt is judged. Only success passes: any other conclusion at that attempt fails the gate,
//     and a failure beats a pass at the same attempt.
//   - Any failing gate blocks. Otherwise any gate with no pass is pending. Otherwise the manifest is qualified.
//
// Advisory gates never block. The bound on retries (P6) is the caller's: Qualify judges what was recorded.
func Qualify(m Manifest, eff *contract.Effective, results []Result) Qualification {
	q := Qualification{Manifest: m.id}
	fail := func(v Verdict, reason string) Qualification {
		q.Verdict, q.Reasons = v, []string{reason}
		return q
	}
	switch {
	case m.id == "":
		return fail(VerdictError, ReasonInvalidManifest)
	case eff == nil:
		return fail(VerdictError, ReasonPolicyMismatch)
	case len(eff.Conflicts) > 0:
		return fail(VerdictError, ReasonPolicyConflict)
	case eff.Revision != m.policy.Revision || eff.InstallRevision != m.policy.InstallRevision ||
		!slices.Equal(pinObligations(eff), m.policy.UnionGates):
		return fail(VerdictError, ReasonPolicyMismatch)
	}

	mine, stale, ok := ownResults(m.id, results)
	if !ok || !contiguousAttempts(mine) {
		return fail(VerdictError, ReasonMalformedResult)
	}
	q.Stale = stale
	cfg := m.Configuration()
	var counted []Result
	for i := range mine {
		if r := &mine[i]; r.Source != m.source || r.Artifact != m.artifact || r.Configuration != cfg {
			q.Mismatched++
			continue
		}
		counted = append(counted, mine[i])
	}
	var mandatory []contract.GateRef
	for _, o := range m.policy.UnionGates {
		if o.Mandatory {
			mandatory = append(mandatory, o.Gate)
		}
	}
	if len(mandatory) == 0 {
		return fail(VerdictBlocked, ReasonNoUnionGates)
	}
	declared := func(g contract.GateRef) bool {
		return slices.ContainsFunc(m.policy.UnionGates, func(o Obligation) bool { return o.Gate == g })
	}
	for i := range counted {
		if g := counted[i].Gate; !declared(g) && slices.ContainsFunc(mandatory, func(m contract.GateRef) bool { return m.CheckID == g.CheckID }) {
			q.Foreign++
		}
	}
	for _, g := range mandatory {
		switch failed, passed := judgeGate(counted, g); {
		case failed:
			q.Failing = append(q.Failing, g)
		case !passed:
			q.Missing = append(q.Missing, g)
		}
	}
	slices.SortFunc(q.Failing, compareGate)
	slices.SortFunc(q.Missing, compareGate)
	switch {
	case len(q.Failing) > 0:
		q.Verdict, q.Reasons = VerdictBlocked, []string{ReasonFailingExactConfig}
	case len(q.Missing) > 0:
		q.Verdict = VerdictPending
	default:
		q.Verdict = VerdictQualified
	}
	return q
}

// ownResults splits the results into this manifest's and the stale ones of another. ok is false if any is malformed.
func ownResults(id string, results []Result) (mine []Result, stale int, ok bool) {
	for i := range results {
		r := &results[i]
		switch {
		case manifestRef.MatchString(r.Manifest) && r.Manifest != id:
			stale++
		case r.Manifest != id || malformed(r):
			return nil, 0, false
		default:
			mine = append(mine, *r)
		}
	}
	return mine, stale, true
}

// judgeGate is whether the newest attempt of the gate failed, and whether it passed. Only success passes, any other
// conclusion at the newest attempt fails the gate, and a failure beats a pass in the same attempt.
func judgeGate(counted []Result, g contract.GateRef) (failed, passed bool) {
	newest := 0
	for i := range counted {
		r := &counted[i]
		if r.Gate != g {
			continue
		}
		ok := r.Conclusion == ConclusionSuccess
		switch {
		case r.Attempt > newest:
			newest, failed, passed = r.Attempt, !ok, ok
		case r.Attempt == newest:
			failed, passed = failed || !ok, passed || ok
		}
	}
	return failed, passed
}

// contiguousAttempts reports whether, for every gate, the distinct attempts are exactly 1 to the highest.
func contiguousAttempts(rs []Result) bool {
	attempts := map[contract.GateRef]map[int]bool{}
	for i := range rs {
		r := &rs[i]
		if attempts[r.Gate] == nil {
			attempts[r.Gate] = map[int]bool{}
		}
		attempts[r.Gate][r.Attempt] = true
	}
	for _, set := range attempts {
		top := 0
		for a := range set {
			top = max(top, a)
		}
		if len(set) != top {
			return false
		}
		for a := 1; a <= top; a++ {
			if !set[a] {
				return false
			}
		}
	}
	return true
}
