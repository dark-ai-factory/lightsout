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

// Result is one recorded outcome of a gate for one manifest and attempt.
type Result struct {
	Manifest string
	Gate     contract.GateRef
	Attempt  int
	Passed   bool
	Evidence string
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
	Reasons        []string
}

var manifestRef = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func malformed(r Result) bool {
	return !manifestRef.MatchString(r.Manifest) || !validGate(r.Gate) ||
		r.Attempt < 1 || !cleanText(r.Evidence)
}

// Qualify decides whether the mandatory Union gates passed for exactly this manifest. It covers the exact
// proposed configuration only: the PIP-5 matrix of other configurations and the bound on retries (P6) are a later
// item.
//
// The rules, in order:
//   - A zero manifest, a nil or conflicting policy, or a policy whose revisions or Union obligations differ from
//     the manifest's pin is an error, not a verdict.
//   - A malformed result is an error, so a forged or truncated record fails loudly.
//   - A result for another manifest is counted as Stale and ignored.
//   - Without a mandatory Union gate the manifest is blocked.
//   - For each mandatory gate only results for exactly that GateRef (revision and producer included) count, and
//     only the newest attempt is judged. A failure at that attempt beats a pass at the same attempt.
//   - Any failing gate blocks. Otherwise any gate with no pass is pending. Otherwise the manifest is qualified.
//
// Advisory gates never block.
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
	if slices.ContainsFunc(results, malformed) {
		return fail(VerdictError, ReasonMalformedResult)
	}

	var counted []Result
	for _, r := range results {
		if r.Manifest != m.id {
			q.Stale++
			continue
		}
		counted = append(counted, r)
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
	for _, r := range counted {
		if !declared(r.Gate) && slices.ContainsFunc(mandatory, func(g contract.GateRef) bool { return g.CheckID == r.Gate.CheckID }) {
			q.Foreign++
		}
	}
	for _, g := range mandatory {
		newest, failed, passed := 0, false, false
		for _, r := range counted {
			if r.Gate != g {
				continue
			}
			switch {
			case r.Attempt > newest:
				newest, failed, passed = r.Attempt, !r.Passed, r.Passed
			case r.Attempt == newest:
				failed, passed = failed || !r.Passed, passed || r.Passed
			}
		}
		switch {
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
