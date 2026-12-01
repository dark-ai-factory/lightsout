// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/markdown"
)

// recoveryNotes are the lines a train's receipt owes a recovery or a line stop: fixed text, one line each.
func (w *receipt) recoveryNotes(notes []string) {
	for _, n := range notes {
		w.linef("- %s", markdown.Escape(n, keyLimit))
	}
}

// failingLines lists the failing configurations of a train row, with the check of each gate.
func (w *receipt) failingLines(label string, rows []failingRow) {
	if len(rows) == 0 {
		return
	}
	w.linef("- %s:", label)
	for i := range rows {
		f := &rows[i]
		var gates []string
		for _, g := range f.Gates {
			gates = append(gates, gateText(g))
		}
		w.linef("  - %s (manifest %s): %s", strings.Join(f.Legs, ", "), code(f.Manifest, idLimit), strings.Join(gates, ", "))
	}
}

func (w *receipt) fit() string {
	out, err := markdown.FitLines(w.b.String(), receiptLimit, "lines")
	if err != nil {
		return w.b.String()[:min(w.b.Len(), receiptLimit)]
	}
	return out
}

// renderEjected is the receipt on the issue of a feature a switched recovery left out (REC-1): the failed train and its
// failing manifests and checks, the probe that showed the switch was the cause, the replacement that passed without it,
// the switch, now off, and where the source stays. Everything from the repository is escaped (SEC-1).
func renderEjected(c culpritRow, rec *recoveryRow, failed, probe, solo, replacement *trainRow) string {
	w := &receipt{}
	w.linef("**Union: feature ejected**")
	w.linef("")
	w.linef("- feature: #%d, switch %s, now off", c.Number, code(c.SwitchKey, keyLimit))
	w.linef("- why: %s", markdown.Escape(c.Reason, keyLimit))
	w.linef("- failed train: %s, candidate %s, artifact %s", code(failed.ID, 200), code(failed.Candidate.SHA, 80), code(failed.Candidate.Artifact, 80))
	w.failingLines("failed manifests and their failing checks", failed.Failing)
	if probe != nil {
		w.linef("- culprit probe: train %s", code(probe.ID, 200))
		w.failingLines("the probe's failing manifest and checks", probe.Failing)
	} else {
		// Defensive: a recovery that ejects ran a confirming probe that failed.
		w.linef("- culprit probe: none recorded")
	}
	switch c.Reason {
	case reasonCulpritWithEarlier:
		if solo != nil {
			w.linef("- isolation: with only the switch and what it needs on, train %s passed: the failure needs earlier features too", code(solo.ID, 200))
		} else {
			w.linef("- isolation: none recorded")
		}
	case reasonCulpritUnisolated:
		w.linef("- isolation: the candidate refused the isolated configuration")
	}
	w.linef("- replacement train: %s, exact manifest %s, qualified without the switch on", code(replacement.ID, 200), code(replacement.Legs["exact"], idLimit))
	w.linef("- the source stays in artifact %s at source %s", code(rec.Candidate.Artifact, 80), code(rec.Candidate.SHA, 80))
	w.linef("")
	w.linef("The feature is not qualified. Its switch stays off until its Acceptance passes again under a new run.")
	return w.fit()
}

// renderChangeEjected is the receipt on the pull request of a change an unflagged recovery left out (REC-2, REC-3).
func renderChangeEjected(rec *recoveryRow, c changeRow, probe, replacement *trainRow) string {
	w := &receipt{}
	w.linef("**Union: change ejected**")
	w.linef("")
	w.linef("- change: #%d at %s", c.Number, code(c.SHA, 80))
	w.linef("- method: %s", markdown.Escape(rec.Method, keyLimit))
	w.linef("- failed train: %s", code(rec.Failed, 200))
	if probe != nil {
		w.linef("- confirming probe: train %s", code(probe.ID, 200))
		w.failingLines("the probe's failing manifest and checks", probe.Failing)
	} else {
		w.linef("- confirming probe: none recorded")
	}
	if id := passTrain(rec); id != "" {
		w.linef("- passing bound confirmed: train %s", code(id, 200))
	}
	w.linef("- replacement train: %s, exact manifest %s, qualified", code(replacement.ID, 200), code(replacement.Legs["exact"], idLimit))
	w.linef("- replacement candidate: %s, artifact %s", code(replacement.Candidate.SHA, 80), code(replacement.Candidate.Artifact, 80))
	if rec.Method == methodInverse && rec.Inverse != nil {
		w.linef("- inverse: pull request #%d, attempt %d, merge %s, verify run %s", rec.Inverse.PR, rec.Inverse.Attempt,
			code(rec.Inverse.MergeSHA, 80), code(rec.Inverse.VerifyRun, 80))
	}
	return w.fit()
}

// renderLineStop is the receipt on each issue of the failed train when the line stops (REC-4).
func renderLineStop(failed *trainRow, d StopDetail) string {
	w := &receipt{}
	w.linef("**Union: the line is stopped**")
	w.linef("")
	w.linef("- reason: %s", markdown.Escape(d.Reason, keyLimit))
	w.linef("- failed train: %s", code(failed.ID, 200))
	if d.LastEligibleManifest != "" {
		w.linef("- last eligible manifest: %s", code(d.LastEligibleManifest, idLimit))
	} else {
		w.linef("- last eligible manifest: none")
	}
	if len(d.FailingChecks) > 0 {
		var cs []string
		for _, c := range d.FailingChecks {
			cs = append(cs, markdown.Escape(c, gateLimit))
		}
		w.linef("- failing checks: %s", strings.Join(cs, ", "))
	}
	if len(d.Attempts) > 0 {
		w.linef("- recovery tried:")
		for _, a := range d.Attempts {
			line := "  - " + markdown.Escape(a.Kind, 32) + ": " + markdown.Escape(a.Verdict, 32)
			if a.Change > 0 {
				line += ", change #" + strconv.Itoa(a.Change)
			}
			if a.PR > 0 {
				line += ", pull request #" + strconv.Itoa(a.PR)
			}
			w.linef("%s", line)
		}
	}
	w.linef("")
	w.linef("No train is judged until the owner acts or a train qualifies.")
	return w.fit()
}
