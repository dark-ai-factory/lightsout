// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/runrecord"
)

// receiptLimit is the most characters a receipt has: a forge comment holds 65536.
const receiptLimit = 60000

// Limits of what a receipt shows of one string from the repository.
const (
	keyLimit  = 96
	idLimit   = 80
	gateLimit = 96
)

// gateText names a gate by its check and its pinned revision. Every part is escaped.
func gateText(g contract.GateRef) string {
	rev := g.WorkflowRevision
	if len(rev) > 12 {
		rev = rev[:12]
	}
	return markdown.Escape(g.CheckID, gateLimit) + " @ " + markdown.Escape(rev, 16)
}

func code(s string, limit int) string { return markdown.Code(s, limit) }

// receipt is the Markdown being built, a line at a time.
type receipt struct{ b strings.Builder }

func (w *receipt) linef(format string, args ...any) {
	fmt.Fprintf(&w.b, format, args...)
	w.b.WriteByte('\n')
}

// render is the receipt of a train event. Everything that comes from the repository (switch keys, gate names, reasons
// a leg was rejected) is escaped; the rest is fixed text, IDs and numbers (SEC-1).
func (s *Service) render(t *trainRow, event string, mq *candidate.MatrixQualification, totals *runrecord.Totals, defaults map[string]string, notes []string) string {
	w := &receipt{}
	w.header(t, event)
	w.recoveryNotes(notes)
	w.features(t, defaults)
	w.configurations(t, mq)
	w.failing(t)
	if mq != nil && len(mq.Reasons) > 0 {
		var rs []string
		for _, r := range mq.Reasons {
			rs = append(rs, markdown.Escape(r, keyLimit))
		}
		w.linef("")
		w.linef("Reasons: %s", strings.Join(rs, ", "))
	}
	w.rejections(t)
	w.attempts(t)
	if totals != nil {
		w.linef("")
		w.linef("Cost: %d CI seconds, %d tokens over %d records.", totals.All.CISeconds, totals.All.Tokens, totals.Records)
	}
	out, err := markdown.FitLines(w.b.String(), receiptLimit, "lines")
	if err != nil {
		return w.b.String()[:min(w.b.Len(), receiptLimit)]
	}
	return out
}

func (w *receipt) header(t *trainRow, event string) {
	w.linef("**Union train %d: %s**", t.Seq, markdown.Escape(event, 32))
	w.linef("")
	w.linef("- train: %s", code(t.ID, 200))
	if t.Reason != "" {
		w.linef("- reason: %s", markdown.Escape(t.Reason, keyLimit))
	}
	if t.Candidate.SHA != "" {
		w.linef("- candidate: %s, artifact %s", code(t.Candidate.SHA, 80), code(t.Candidate.Artifact, 80))
		w.linef("- policy revision: %s, install revision: %s", code(t.Policy.Revision, 80), code(t.Policy.InstallRevision, 80))
	}
	switch {
	case t.Kind == kindReplacement || t.Kind == kindProbe:
		// A train of a recovery runs an explicit configuration derived from the failed train, not the factory default.
		w.linef("- configuration: recovery %s of %s, exact manifest %s", markdown.Escape(t.Kind, 32), code(t.Recovery, 200), code(t.Legs[string(candidate.LegExact)], 200))
	case t.ProposalRef != "":
		w.linef("- proposal: %s", markdown.Escape(t.ProposalRef, idLimit))
	default:
		w.linef("- proposal: factory default: accepted switches on")
	}
}

// features lists each feature with the variant its switch has at release defaults, when the train built that leg, and
// the Acceptance run it joined with (FLG-3). A feature a qualified train did not qualify says so.
func (w *receipt) features(t *trainRow, defaults map[string]string) {
	if len(t.Features) > 0 {
		w.linef("- features:")
		for i := range t.Features {
			f := &t.Features[i]
			line := "  - " + markdown.Escape(f.SwitchKey, keyLimit) + " (#" + strconv.Itoa(f.Number) + ")"
			if v, ok := defaults[f.SwitchKey]; ok {
				line += ": default " + defaultSide(f, v) + markdown.Escape(v, keyLimit)
			}
			line += ", Acceptance run " + code(f.RunID, idLimit)
			if t.State == stateQualified && !slices.Contains(t.QualifiedFeatures, f.Node) {
				line += ", not qualified by this train"
			}
			w.linef("%s", line)
		}
	}
	if len(t.LeftOut) > 0 {
		var out []string
		for _, l := range t.LeftOut {
			out = append(out, "#"+strconv.Itoa(l.Number)+" ("+markdown.Escape(l.Reason, keyLimit)+")")
		}
		w.linef("- left out: %s", strings.Join(out, ", "))
	}
}

// defaultSide says whether the release default variant v of the feature's switch is on or off, by the variants the
// train resolved, and keeps the variant name after it. A variant that is neither is printed by name alone.
func defaultSide(f *trainFeature, v string) string {
	switch {
	case v == f.OffVariant && v != "":
		return "off, variant "
	case v == f.OnVariant && v != "":
		return "on, variant "
	}
	return ""
}

// configurations lists each leg's manifest and verdict, or why it is unsatisfiable.
func (w *receipt) configurations(t *trainRow, mq *candidate.MatrixQualification) {
	if len(t.Legs) == 0 && len(t.Unsatisfiable) == 0 {
		return
	}
	w.linef("")
	w.linef("Configurations:")
	for _, l := range candidate.Legs() {
		name := string(l)
		switch {
		case t.Legs[name] != "":
			w.linef("- %s: manifest %s%s", name, code(t.Legs[name], idLimit), verdictOf(mq, l))
		case len(t.Unsatisfiable[name]) > 0:
			var codes []string
			for _, c := range t.Unsatisfiable[name] {
				codes = append(codes, markdown.Escape(c, keyLimit))
			}
			w.linef("- %s: unsatisfiable (%s)", name, strings.Join(codes, ", "))
		}
	}
}

// verdictOf is ": <verdict>" of the leg, or "" when there is no verdict yet.
func verdictOf(mq *candidate.MatrixQualification, l candidate.Leg) string {
	if mq == nil {
		return ""
	}
	for i := range mq.Legs {
		if mq.Legs[i].Leg == l {
			return ": " + string(mq.Legs[i].Q.Verdict)
		}
	}
	return ""
}

func (w *receipt) failing(t *trainRow) {
	if len(t.Failing) == 0 {
		return
	}
	w.linef("")
	w.linef("Failing configurations:")
	for i := range t.Failing {
		f := &t.Failing[i]
		var gates []string
		for _, g := range f.Gates {
			gates = append(gates, gateText(g))
		}
		w.linef("- %s (manifest %s): %s", strings.Join(f.Legs, ", "), code(f.Manifest, idLimit), strings.Join(gates, ", "))
	}
}

func (w *receipt) rejections(t *trainRow) {
	if len(t.Rejections) == 0 {
		return
	}
	w.linef("")
	w.linef("Rejected:")
	for _, r := range t.Rejections {
		text := "- " + markdown.Escape(r.Leg, 32) + ": " + markdown.Escape(r.Code, keyLimit)
		if r.Key != "" {
			text += " " + code(r.Key, keyLimit)
		}
		if r.Detail != "" {
			text += " (" + markdown.Escape(strings.ReplaceAll(r.Detail, ",", ", "), keyLimit) + ")"
		}
		w.linef("%s", text)
	}
}

// attempts lists every attempt of every gate, so an earlier failure stays visible beside the retry.
func (w *receipt) attempts(t *trainRow) {
	if len(t.Jobs) == 0 {
		return
	}
	w.linef("")
	w.linef("Attempts:")
	for i := range t.Jobs {
		j := &t.Jobs[i]
		state := "in flight"
		if j.Recorded != nil {
			state = markdown.Escape(string(j.Recorded.Conclusion), 32)
		}
		w.linef("- %s, manifest %s, attempt %d: %s", gateText(j.Gate), code(shortID(j.Manifest), 24), j.Attempt, state)
	}
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 16 {
		id = id[:16]
	}
	return id
}
