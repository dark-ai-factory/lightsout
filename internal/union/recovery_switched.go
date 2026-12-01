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
	var fits bool
	if rec.SearchGates, fits = searchGates(df[src.ID()]); !fits {
		return reasonTargetTooLarge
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

// orderEdges are the ordering constraints between the features: after[i] lists the features that must come after i. A
// probe turns on a prefix, so a prefix never has a feature on without what it needs. Two rules, both only for two
// different features and a dependency between two different switches:
//   - on side: a dependency that fires (its switch has the value it waits for in vals) puts the feature it requires
//     before the feature that has the switch;
//   - off side: "X=off requires Y=off" puts X before Y, because the prefix leaves the later features off: Y is still off
//     whenever X is off, and a prefix with Y on and X off would have a prefix configuration the dependency forbids.
func orderEdges(feats []trainFeature, deps []candidate.Dependency, vals map[string]string) [][]int {
	after := make([][]int, len(feats))
	add := func(from, to int) {
		if from != to && !slices.Contains(after[from], to) {
			after[from] = append(after[from], to)
		}
	}
	for _, d := range deps {
		if d.Switch == d.Requires {
			continue
		}
		for xi := range feats {
			if feats[xi].SwitchKey != d.Switch {
				continue
			}
			for yi := range feats {
				if feats[yi].SwitchKey != d.Requires {
					continue
				}
				if vals[d.Switch] == d.When {
					add(yi, xi)
				}
				if d.When == feats[xi].OffVariant && d.Is == feats[yi].OffVariant {
					add(xi, yi)
				}
			}
		}
	}
	return after
}

// orderFeatures sorts the features along [orderEdges]. Ties go by node. It is false when the dependencies are a cycle.
func orderFeatures(feats []trainFeature, deps []candidate.Dependency, vals map[string]string) ([]trainFeature, bool) {
	n := len(feats)
	after := orderEdges(feats, deps, vals)
	indeg := make([]int, n)
	for _, tos := range after {
		for _, to := range tos {
			indeg[to]++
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
		for _, si := range after[pick] {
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
// the prefixes of the ordered features, then a fresh confirming run of the configuration at the final Hi (blame needs
// two failed runs of it), then the solo probe when the culprit has earlier features that it does not need, then the
// replacement without the culprit.
func (r *reread) recoverSwitched(ctx context.Context, rec *recoveryRow) error {
	if rec.Current != "" || rec.Phase != phaseProbing {
		return r.stopLine(ctx, rec, reasonRecoveryTrainAborted)
	}
	capped := func() bool { return len(rec.Probes) >= r.s.cfg.MaxProbes }
	switch {
	case len(rec.Probes) == 0:
		return r.switchedProbe(ctx, rec, 0, probeSearch)
	case rec.Hi-rec.Lo > 1:
		if capped() {
			return r.stopLine(ctx, rec, reasonProbeCap)
		}
		return r.switchedProbe(ctx, rec, (rec.Lo+rec.Hi)/2, probeSearch)
	case !hasProbe(rec, probeConfirm):
		// Even when a search probe at Hi was bad: only a fresh run of the same configuration blames (REC-1).
		if capped() {
			return r.stopLine(ctx, rec, reasonProbeCap)
		}
		return r.switchedProbe(ctx, rec, rec.Hi, probeConfirm)
	}
	// Blame needs a bad confirming probe: a row that reached here with another verdict is damaged (REC-1).
	if probeVerdict(rec, probeConfirm) != verdictBad {
		return r.stopLine(ctx, rec, reasonRecoveryRowDamaged)
	}
	if needsSolo(rec) {
		if !hasProbe(rec, probeSolo) {
			if capped() {
				return r.stopLine(ctx, rec, reasonProbeCap)
			}
			return r.soloProbe(ctx, rec)
		}
		// A solo probe that is still pending or inconclusive says nothing about the isolation.
		if v := probeVerdict(rec, probeSolo); v != verdictGood && v != verdictBad && v != verdictRefused {
			return r.stopLine(ctx, rec, reasonRecoveryRowDamaged)
		}
	}
	return r.switchedReplacement(ctx, rec)
}

// boundOf is the bound a probe of the role sits at: Lo for the passing-bound confirmation, Hi for the others.
func boundOf(rec *recoveryRow, role string) int {
	if role == probeConfirmLo {
		return rec.Lo
	}
	return rec.Hi
}

// probeVerdict is the verdict of the probe with the role at the final bound, or "" when there is none.
func probeVerdict(rec *recoveryRow, role string) string {
	if i := slices.IndexFunc(rec.Probes, func(p probeRow) bool { return p.Role == role && p.Index == boundOf(rec, role) }); i >= 0 {
		return rec.Probes[i].Verdict
	}
	return ""
}

// hasProbe reports whether the row records a probe with the role, at the final bound.
func hasProbe(rec *recoveryRow, role string) bool {
	return slices.ContainsFunc(rec.Probes, func(p probeRow) bool { return p.Role == role && p.Index == boundOf(rec, role) })
}

// soloVerdict is the verdict of the solo probe, or "" when there is none.
func soloVerdict(rec *recoveryRow) string {
	if i := slices.IndexFunc(rec.Probes, func(p probeRow) bool { return p.Role == probeSolo }); i >= 0 {
		return rec.Probes[i].Verdict
	}
	return ""
}

// soloOnSet are the indexes of the ordered features of the solo probe: the culprit and what it needs, transitively
// (its ancestors under [orderEdges]).
func soloOnSet(rec *recoveryRow) (ordered []trainFeature, on []int) {
	ordered = orderedFeatures(rec)
	after := orderEdges(ordered, candidateDeps(rec.Dependencies), rec.Resolved)
	ci := rec.Hi - 1
	in := map[int]bool{ci: true}
	for changed := true; changed; {
		changed = false
		for from, tos := range after {
			if !in[from] && slices.ContainsFunc(tos, func(to int) bool { return in[to] }) {
				in[from], changed = true, true
			}
		}
	}
	return ordered, slices.Sorted(maps.Keys(in))
}

// needsSolo reports whether the culprit has an earlier feature it does not need: then the failure may need that feature
// on too, and a probe with only the culprit and what it needs on tells (REC-1).
func needsSolo(rec *recoveryRow) bool {
	if rec.Hi < 2 || rec.Hi > len(rec.Order) {
		return false
	}
	_, on := soloOnSet(rec)
	return len(on)-1 < rec.Hi-1
}

// switchedProbe starts the probe with the first i features on and the rest at their off variants.
func (r *reread) switchedProbe(ctx context.Context, rec *recoveryRow, i int, role string) error {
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
				Train: t.ID, Index: i, Verdict: verdictPending, Manifest: mx.Exact().ID(), Switches: slices.Compact(on), Role: role,
			})
			return ""
		},
	})
	return err
}

// soloProbe starts the probe with only the culprit and what it needs on, every other feature off. The candidate may
// refuse that configuration (a requirement it cannot see in the dependencies): that is recorded as refused, and is no
// stop, because the probe is evidence for the receipt and the reason alone (REC-1).
func (r *reread) soloProbe(ctx context.Context, rec *recoveryRow) error {
	ordered, onIdx := soloOnSet(rec)
	var off []trainFeature
	var on []string
	for i, f := range ordered {
		if slices.Contains(onIdx, i) {
			on = append(on, f.SwitchKey)
		} else {
			off = append(off, f)
		}
	}
	slices.Sort(on)
	vals, reason := switchedValues(rec, rec.Target, rec.Resolved, off)
	if reason != "" {
		return r.stopLine(ctx, rec, reason)
	}
	out, err := r.beginRecoveryTrain(ctx, rec, recTrainSpec{
		kind: kindProbe, feats: rec.Features, cand: Candidate{SHA: rec.Candidate.SHA, ArtifactDigest: rec.Candidate.Artifact},
		exact: &candidate.Proposal{Values: vals}, deps: candidateDeps(rec.Dependencies), contains: rec.Contains, refusable: true,
		built: func(t *trainRow, mx candidate.Matrix) string {
			rec.Probes = append(rec.Probes, probeRow{
				Train: t.ID, Index: rec.Hi, Verdict: verdictPending, Manifest: mx.Exact().ID(), Switches: slices.Compact(on), Role: probeSolo,
			})
			return ""
		},
	})
	if err == nil && out.res == startRefused {
		rec.Probes = append(rec.Probes, probeRow{Index: rec.Hi, Verdict: verdictRefused, Switches: []string{}, Role: probeSolo})
		r.wake = true
	}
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
	// With a solo probe that passed, the failure needs earlier features on too: the culprit is the one whose addition
	// completed it, which is all the search can say. A refused solo says nothing, and is told apart.
	reason := reasonCulprit
	switch soloVerdict(rec) {
	case verdictGood:
		reason = reasonCulpritWithEarlier
	case verdictRefused:
		reason = reasonCulpritUnisolated
	}
	culprits := map[string]string{ordered[rec.Hi-1].Node: reason}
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

// closeDependents adds to the culprits, transitively, every feature that needs a culprit: one with a dependency that
// requires a culprit switch at a variant that is not its off variant, when the feature is on (it is, in the failed
// values), and one the culprit's off state requires off ("culprit=off requires feature=off"), for it cannot stay on.
func closeDependents(ordered []trainFeature, deps []candidate.Dependency, culprits map[string]string) {
	for changed := true; changed; {
		changed = false
		for _, d := range deps {
			for _, c := range ordered {
				if culprits[c.Node] != "" {
					changed = closeOffSide(ordered, d, c, culprits) || changed
					changed = closeOnSide(ordered, d, c, culprits) || changed
				}
			}
		}
	}
}

// closeOnSide adds the features that are on because of a dependency that requires the culprit c on.
func closeOnSide(ordered []trainFeature, d candidate.Dependency, c trainFeature, culprits map[string]string) bool {
	if c.SwitchKey != d.Requires || d.Is == c.OffVariant {
		return false
	}
	grew := false
	for _, f := range ordered {
		if culprits[f.Node] == "" && f.SwitchKey == d.Switch && f.OnVariant == d.When {
			culprits[f.Node] = reasonDependsOnEjects
			grew = true
		}
	}
	return grew
}

// closeOffSide adds the features that the culprit c's off state requires off: "c=off requires f=off".
func closeOffSide(ordered []trainFeature, d candidate.Dependency, c trainFeature, culprits map[string]string) bool {
	if c.SwitchKey != d.Switch || d.When != c.OffVariant {
		return false
	}
	grew := false
	for _, f := range ordered {
		if culprits[f.Node] == "" && f.SwitchKey == d.Requires && d.Is == f.OffVariant {
			culprits[f.Node] = reasonDependsOnEjects
			grew = true
		}
	}
	return grew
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
