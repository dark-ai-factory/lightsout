// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"maps"
	"slices"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
)

// prepareSwitched fills the recovery of a train whose exact or all-on configuration definitely failed (REC-1): the
// failing configuration T that probes derive from (the exact one, or all-on when only that failed), the exact
// configuration's own values for the replacement to be built from, the dependencies, and the features that were on in T in
// an order that keeps every dependency whole. It returns the reason to stop the line, or "".
func (r *reread) prepareSwitched(lt *loadedTrain, df map[string][]contract.GateRef, rec *recoveryRow) string {
	exactM := lt.matrix.Exact()
	src := exactM
	if len(df[exactM.ID()]) == 0 {
		m, ok := lt.matrix.Leg(candidate.LegAllOn)
		if !ok {
			return reasonTargetTooLarge
		}
		src = m
	}
	target, ok := explicitValues(src)
	if !ok {
		return reasonTargetTooLarge
	}
	resolved, ok := resolvedValues(src, rec.Features)
	if !ok {
		return reasonTargetTooLarge
	}
	rec.Target, rec.Resolved = target, resolved
	if src.ID() != exactM.ID() {
		// Only the all-on leg failed: probes follow it, but the replacement keeps what the exact configuration set, so a
		// switch that was off there stays off.
		base, bok := explicitValues(exactM)
		if !bok {
			return reasonTargetTooLarge
		}
		rec.SeparateBase, rec.ReplaceBase = true, base
	}
	for _, d := range exactM.Dependencies() {
		if !validText(d.Switch) || !validText(d.When) || !validText(d.Requires) || !validText(d.Is) {
			return reasonTargetTooLarge
		}
		rec.Dependencies = append(rec.Dependencies, depRow(d))
	}
	if len(rec.Dependencies) > maxRecoveryDeps {
		return reasonTargetTooLarge
	}
	for i := range rec.Features {
		if !validText(rec.Features[i].SwitchKey) {
			return reasonTargetTooLarge
		}
	}
	all := map[string]string{}
	for _, fv := range src.Flags() {
		all[fv.Key] = fv.Variant
	}
	var on []trainFeature
	for _, f := range rec.Features {
		if f.OnVariant != "" && resolved[f.SwitchKey] == f.OnVariant {
			on = append(on, f)
		}
	}
	ordered, ok := orderFeatures(on, candidateDeps(rec.Dependencies), all)
	if !ok {
		return reasonDependencyCycle
	}
	for _, f := range ordered {
		rec.Order = append(rec.Order, f.Node)
	}
	rec.Lo, rec.Hi = 0, len(ordered)
	if len(ordered) == 0 {
		// No switch of the train was on: nothing to take away.
		return reasonInconclusiveSwitchesOff
	}
	return ""
}

// explicitValues are the values a manifest fixes: the ones its proposal, or the closure of the all-on leg, set. A value
// that stays as the flag defines it is not copied: it may have targeting, and a copy would serve it unconditionally.
// It is false past the limits the recovery row keeps.
func explicitValues(m candidate.Manifest) (map[string]string, bool) {
	out := map[string]string{}
	for _, fv := range m.Flags() {
		if fv.Mode != candidate.ModeFixed {
			continue
		}
		if !validText(fv.Key) || !validText(fv.Variant) || len(out) >= maxTargetValues {
			return nil, false
		}
		out[fv.Key] = fv.Variant
	}
	return out, true
}

// resolvedValues are the variants the manifest serves for the switches of the features, whatever the mode: ordering and
// the on-set need them, a copy into a proposal does not.
func resolvedValues(m candidate.Manifest, feats []trainFeature) (map[string]string, bool) {
	out := map[string]string{}
	for _, fv := range m.Flags() {
		if fv.Variant == "" || !slices.ContainsFunc(feats, func(f trainFeature) bool { return f.SwitchKey == fv.Key }) {
			continue
		}
		if !validText(fv.Key) || !validText(fv.Variant) || len(out) >= maxTargetValues {
			return nil, false
		}
		out[fv.Key] = fv.Variant
	}
	return out, true
}

func candidateDeps(rows []depRow) []candidate.Dependency {
	out := make([]candidate.Dependency, 0, len(rows))
	for _, d := range rows {
		out = append(out, candidate.Dependency(d))
	}
	return out
}

// orderFeatures sorts the features so that a feature a firing dependency requires comes before the feature that
// requires it: a probe turns on a prefix, so a prefix never has a feature on without what it needs. Ties go by node.
// It is false when the dependencies are a cycle. A dependency fires when its switch has the value it waits for in vals.
func orderFeatures(feats []trainFeature, deps []candidate.Dependency, vals map[string]string) ([]trainFeature, bool) {
	n := len(feats)
	before := make([][]int, n) // before[i]: the features that must come after i
	indeg := make([]int, n)
	for _, d := range deps {
		if d.Switch == d.Requires || vals[d.Switch] != d.When {
			continue
		}
		for ri := range feats {
			if feats[ri].SwitchKey != d.Requires {
				continue
			}
			for si := range feats {
				if feats[si].SwitchKey == d.Switch && si != ri && !slices.Contains(before[ri], si) {
					before[ri] = append(before[ri], si)
					indeg[si]++
				}
			}
		}
	}
	out := make([]trainFeature, 0, n)
	done := make([]bool, n)
	for len(out) < n {
		pick := -1
		for i := range feats {
			if !done[i] && indeg[i] == 0 && (pick < 0 || feats[i].Node < feats[pick].Node) {
				pick = i
			}
		}
		if pick < 0 {
			return nil, false
		}
		done[pick] = true
		out = append(out, feats[pick])
		for _, si := range before[pick] {
			indeg[si]--
		}
	}
	return out, true
}

// orderedFeatures are the features of the search, in the order the recovery fixed.
func orderedFeatures(rec *recoveryRow) []trainFeature {
	out := make([]trainFeature, 0, len(rec.Order))
	for _, node := range rec.Order {
		if i := slices.IndexFunc(rec.Features, func(f trainFeature) bool { return f.Node == node }); i >= 0 {
			out = append(out, rec.Features[i])
		}
	}
	return out
}

// replaceBase are the values a replacement is built from: the failed exact configuration's own.
func (r *recoveryRow) replaceBase() map[string]string {
	if r.SeparateBase {
		return r.ReplaceBase
	}
	return r.Target
}

// switchedValues are the exact values of a probe or replacement: base with every feature of off set to its off variant. A
// prerequisite the base set only because a feature that is now off needed it goes back to its default, or the candidate
// would reject it as an unaccepted switch left on. resolved are the variants of the switches the base leaves as defined,
// where it has them. A feature with no off variant cannot be disabled.
func switchedValues(rec *recoveryRow, base, resolved map[string]string, off []trainFeature) (map[string]string, string) {
	vals := maps.Clone(base)
	if vals == nil {
		// An empty base decodes as nil (the row omits it).
		vals = map[string]string{}
	}
	for _, f := range off {
		if f.OffVariant == "" {
			return nil, reasonCulpritNotDisabled
		}
		vals[f.SwitchKey] = f.OffVariant
	}
	deps := candidateDeps(rec.Dependencies)
	isFeature := func(k string) bool {
		return slices.ContainsFunc(rec.Features, func(f trainFeature) bool { return f.SwitchKey == k })
	}
	value := func(values map[string]string, k string) string {
		if v, ok := values[k]; ok {
			return v
		}
		return resolved[k]
	}
	needed := func(values map[string]string, k string) bool {
		return slices.ContainsFunc(deps, func(d candidate.Dependency) bool {
			return d.Requires == k && d.Is == values[k] && d.Switch != k && value(values, d.Switch) == d.When
		})
	}
	for changed := true; changed; {
		changed = false
		for _, k := range slices.Sorted(maps.Keys(vals)) {
			if !isFeature(k) && needed(base, k) && !needed(vals, k) {
				delete(vals, k)
				changed = true
			}
		}
	}
	return vals, ""
}

// recoverSwitched moves a switched recovery one step (REC-1): the probe with no switch on, then the binary search over
// the prefixes of the ordered features, then the replacement without the culprit.
func (r *reread) recoverSwitched(ctx context.Context, rec *recoveryRow) error {
	if rec.Current != "" || rec.Phase != phaseProbing {
		return r.stopLine(ctx, rec, reasonRecoveryTrainAborted)
	}
	switch {
	case len(rec.Probes) == 0:
		return r.switchedProbe(ctx, rec, 0)
	case rec.Hi-rec.Lo > 1:
		if len(rec.Probes) >= r.s.cfg.MaxProbes {
			return r.stopLine(ctx, rec, reasonProbeCap)
		}
		return r.switchedProbe(ctx, rec, (rec.Lo+rec.Hi)/2)
	}
	return r.switchedReplacement(ctx, rec)
}

// switchedProbe starts the probe with the first i features on and the rest at their off variants.
func (r *reread) switchedProbe(ctx context.Context, rec *recoveryRow, i int) error {
	ordered := orderedFeatures(rec)
	vals, reason := switchedValues(rec, rec.Target, rec.Resolved, ordered[i:])
	if reason != "" {
		return r.stopLine(ctx, rec, reason)
	}
	var on []string
	for _, f := range ordered[:i] {
		on = append(on, f.SwitchKey)
	}
	slices.Sort(on)
	_, err := r.beginRecoveryTrain(ctx, rec, recTrainSpec{
		kind: kindProbe, feats: rec.Features, cand: Candidate{SHA: rec.Candidate.SHA, ArtifactDigest: rec.Candidate.Artifact},
		exact: &candidate.Proposal{Values: vals}, deps: candidateDeps(rec.Dependencies), contains: rec.Contains,
		built: func(t *trainRow, mx candidate.Matrix) string {
			rec.Probes = append(rec.Probes, probeRow{
				Train: t.ID, Index: i, Verdict: verdictPending, Manifest: mx.Exact().ID(), Switches: slices.Compact(on),
			})
			return ""
		},
	})
	return err
}

// switchedReplacement starts the replacement train without the culprit and the features that need it (REC-1): the failed
// exact configuration's own values and dependencies with every culprit switch set off, on the same source and artifact.
// A switch that was off in the exact configuration stays off, whatever configuration the probes followed.
func (r *reread) switchedReplacement(ctx context.Context, rec *recoveryRow) error {
	ordered := orderedFeatures(rec)
	if rec.Hi < 1 || rec.Hi > len(ordered) {
		return r.stopLine(ctx, rec, reasonProbeInconclusive)
	}
	deps := candidateDeps(rec.Dependencies)
	culprits := map[string]string{ordered[rec.Hi-1].Node: reasonCulprit}
	closeDependents(ordered, deps, culprits)
	for range len(ordered) + 1 {
		feats, off := splitCulprits(rec, ordered, culprits)
		vals, reason := replacementValues(rec, off)
		if reason != "" {
			return r.stopLine(ctx, rec, reason)
		}
		out, err := r.beginRecoveryTrain(ctx, rec, recTrainSpec{
			kind: kindReplacement, feats: feats, ejects: nodesOf(off), cand: Candidate{SHA: rec.Candidate.SHA, ArtifactDigest: rec.Candidate.Artifact},
			exact: &candidate.Proposal{Values: vals}, deps: deps, contains: rec.Contains,
			built: func(_ *trainRow, mx candidate.Matrix) string { return checkReplacement(rec, mx, off) },
		})
		if err != nil {
			return err
		}
		switch out.res {
		case startOK:
			rec.Culprits = rec.Culprits[:0]
			for _, f := range off {
				rec.Culprits = append(rec.Culprits, culpritRow{Node: f.Node, Number: f.Number, SwitchKey: f.SwitchKey, Reason: culprits[f.Node]})
			}
			rec.Method, rec.Replacement, rec.Phase = methodSwitchOff, rec.Current, phaseReplacing
			return nil
		case startRefused:
			if !growCulprits(ordered, deps, culprits, out.mre) {
				stop := reasonReplacementFailed
				if out.reason != "" {
					stop = out.reason
				}
				return r.stopLine(ctx, rec, stop)
			}
		case startStopped, startWaiting:
			return nil
		}
	}
	return r.stopLine(ctx, rec, reasonCulpritNotDisabled)
}

// splitCulprits are the features that stay in the replacement and those it turns off.
func splitCulprits(rec *recoveryRow, ordered []trainFeature, culprits map[string]string) (feats, off []trainFeature) {
	for _, f := range rec.Features {
		if culprits[f.Node] == "" {
			feats = append(feats, f)
		}
	}
	for _, f := range ordered {
		if culprits[f.Node] != "" {
			off = append(off, f)
		}
	}
	return feats, off
}

// replacementValues are the exact values of the replacement: the replacement base with the features of off set off. The
// variants the probes' configuration resolved are read only when the base is that configuration.
func replacementValues(rec *recoveryRow, off []trainFeature) (map[string]string, string) {
	var resolved map[string]string
	if !rec.SeparateBase {
		resolved = rec.Resolved
	}
	return switchedValues(rec, rec.replaceBase(), resolved, off)
}

// checkReplacement asserts what a replacement must be before it begins: every culprit switch at its off variant (fixed by
// the candidate, or the flag's own default, which a proposal of the default leaves as defined and which serves it with
// no targeting), on the failed train's source and artifact. The reason is "" when it holds.
func checkReplacement(rec *recoveryRow, mx candidate.Matrix, off []trainFeature) string {
	exact := mx.Exact()
	for _, f := range off {
		if !slices.ContainsFunc(exact.Flags(), func(fv candidate.FlagValue) bool {
			return fv.Key == f.SwitchKey && fv.Mode != candidate.ModeCodeDefault && fv.Variant == f.OffVariant
		}) {
			return reasonCulpritNotDisabled
		}
	}
	if exact.Source() != rec.Candidate.SHA || exact.ArtifactDigest() != rec.Candidate.Artifact {
		return reasonReplacementFailed
	}
	return ""
}

func nodesOf(feats []trainFeature) []string {
	out := make([]string, 0, len(feats))
	for _, f := range feats {
		out = append(out, f.Node)
	}
	slices.Sort(out)
	return out
}

// closeDependents adds to the culprits, transitively, every feature with a dependency that requires a culprit switch at
// a variant that is not its off variant, when the feature is on (it is, in the failed values).
func closeDependents(ordered []trainFeature, deps []candidate.Dependency, culprits map[string]string) {
	for changed := true; changed; {
		changed = false
		for _, d := range deps {
			for _, c := range ordered {
				if culprits[c.Node] == "" || c.SwitchKey != d.Requires || d.Is == c.OffVariant {
					continue
				}
				for _, f := range ordered {
					if culprits[f.Node] == "" && f.SwitchKey == d.Switch && f.OnVariant == d.When {
						culprits[f.Node] = reasonDependsOnEjects
						changed = true
					}
				}
			}
		}
	}
}

// growCulprits adds the features a rejection of the replacement points at: a dependency the candidate found unsatisfied
// names the switch of a feature that still needs a culprit. It reports whether the set grew.
func growCulprits(ordered []trainFeature, deps []candidate.Dependency, culprits map[string]string, mre *candidate.MatrixRejectError) bool {
	n := len(culprits)
	if mre != nil {
		for _, re := range mre.Legs {
			for _, rs := range re.Reasons {
				if rs.Code != candidate.CodeUnsatisfiedDep {
					continue
				}
				for _, f := range ordered {
					if culprits[f.Node] == "" && f.SwitchKey == rs.Dependency.Switch {
						culprits[f.Node] = reasonDependsOnEjects
					}
				}
			}
		}
	}
	closeDependents(ordered, deps, culprits)
	return len(culprits) > n
}
