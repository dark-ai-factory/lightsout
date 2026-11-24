// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package rulesets

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// Verdict is an install-check outcome.
type Verdict string

// Verdicts.
const (
	Pass         Verdict = "pass"
	Fail         Verdict = "FAIL"
	NeedsHuman   Verdict = "needs human"
	NotAvailable Verdict = "n/a"
)

// Row is one option's judgement of one live state.
type Row struct {
	Option  int
	Name    string
	Verdict Verdict
	Short   string   // the verdict as shown in the final table
	Noticed string   // would an agent bypass be noticed?
	Knows   []string // what the factory knows under this option
	Notes   []string
	Alert   string // a line to highlight
}

// Judge evaluates one observation under all four options. att is nil when no attestation exists. It is pure.
func Judge(obs Observation, att *Attestation) []Row {
	truth := obs.Write.Parsed != nil && len(obs.Write.Parsed.AgentActors()) > 0
	return []Row{judgeOpt1(obs.Write), judgeOpt2(obs.Read, att, truth), judgeOpt3(obs), judgeOpt4(obs.Read)}
}

func rulesLine(r forge.BranchRules) string {
	return fmt.Sprintf("BranchRules: complete=%t enforcement=%s bypassOther=%t", r.Complete, r.Enforcement, r.BypassOther)
}

func actorList(as []BypassActor) string {
	if len(as) == 0 {
		return "none"
	}
	parts := make([]string, len(as))
	for i, a := range as {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func judgeOpt1(s Side) Row {
	row := Row{Option: 1, Name: "admin token", Noticed: "yes: the raw list is read on every check"}
	row.Notes = []string{"needs an adapter change in WI-18: BranchRules only says BypassOther=true and cannot name the actor, so the check must read the raw ruleset itself with this token"}
	switch {
	case s.RulesErr != nil:
		row.Verdict, row.Short = Fail, "FAIL (read error)"
		row.Knows = []string{"BranchRules error: " + s.RulesErr.Error()}
		return row
	case s.RawErr != nil || s.Parsed == nil:
		row.Verdict, row.Short = Fail, "FAIL (read error)"
		row.Knows = []string{rulesLine(s.Rules), fmt.Sprintf("raw ruleset error: %v", s.RawErr)}
		return row
	}
	row.Knows = []string{rulesLine(s.Rules)}
	if s.Parsed.BypassActors == nil {
		row.Knows = append(row.Knows, "raw bypass_actors: hidden (null)")
	} else {
		row.Knows = append(row.Knows, "raw bypass_actors: "+actorList(*s.Parsed.BypassActors))
	}
	if other := s.Parsed.HumanActors(); len(other) > 0 {
		row.Notes = append(row.Notes, "informational, human bypass (admin role, org admin): "+actorList(other))
	}
	agents := s.Parsed.AgentActors()
	switch {
	case !s.Rules.Complete:
		row.Verdict, row.Short = Fail, "FAIL (incomplete)"
	case s.Rules.Enforcement != forge.EnforcementActive:
		row.Verdict, row.Short = Fail, "FAIL (not active)"
	case s.Parsed.BypassActors == nil:
		row.Verdict, row.Short = Fail, "FAIL (list hidden)"
	case len(agents) > 0:
		row.Verdict, row.Short = Fail, "FAIL (agent bypass)"
		row.Alert = "install check names the agent-reachable bypass actor: " + actorList(agents)
	default:
		row.Verdict, row.Short = Pass, "pass"
	}
	return row
}

func judgeOpt2(s Side, att *Attestation, agentBypassNow bool) Row {
	row := Row{Option: 2, Name: "human attestation"}
	row.Noticed = "no: a bypass-list change keeps the digests matching and goes unseen"
	if s.RawErr != nil {
		row.Verdict, row.Short = NeedsHuman, "needs human (read error)"
		row.Knows = []string{fmt.Sprintf("read ruleset error: %v", s.RawErr)}
		return row
	}
	vis, err := VisibleDigest(s.RawJSON)
	if err != nil {
		row.Verdict, row.Short = NeedsHuman, "needs human (read error)"
		row.Knows = []string{fmt.Sprintf("digest error: %v", err)}
		return row
	}
	row.Knows = []string{"visible digest now: " + short(vis)}
	if att == nil {
		row.Verdict, row.Short = NeedsHuman, "needs human"
		row.Knows = append(row.Knows, "no attestation on file: an admin must run `attest`")
		return row
	}
	row.Knows = append(row.Knows, fmt.Sprintf("attested digest:    %s at %s, agent bypass at export: %t", short(att.VisibleDigest), att.At.Format(time.RFC3339), att.AgentBypass))
	switch {
	case vis != att.VisibleDigest:
		row.Verdict, row.Short = NeedsHuman, "needs human (changed)"
		row.Notes = []string{"visible digest differs from the attestation: the visible rules changed, so a human must re-attest"}
		row.Noticed = "only if a visible field changes; the bypass list is not in the digest"
	case att.AgentBypass:
		row.Verdict, row.Short = Fail, "FAIL (attested bypass)"
		row.Notes = []string{"attested state holds, and the recorded verdict has an agent bypass"}
	default:
		row.Verdict, row.Short = Pass, "pass"
		row.Notes = []string{"attested state holds; recorded verdict at export: no agent bypass"}
		if agentBypassNow {
			row.Short = "pass (UNSEEN bypass)"
			row.Alert = "digests still match, so this passes although an agent-reachable bypass actor is on the ruleset now: the drift is unseen"
		}
	}
	return row
}

func judgeOpt3(obs Observation) Row {
	row := Row{Option: 3, Name: "org rulesets", Verdict: NotAvailable, Short: "n/a", Noticed: "n/a"}
	if obs.OwnerErr != nil {
		row.Knows = []string{fmt.Sprintf("owner lookup failed: %v", obs.OwnerErr)}
		return row
	}
	row.Knows = []string{"repo owner type: " + obs.OwnerType}
	if obs.OwnerType == "Organization" {
		row.Verdict, row.Short = NeedsHuman, "needs human"
		row.Notes = []string{"the owner is an organization, so this option is possible, but the testbed does not model org rulesets"}
		return row
	}
	row.Notes = []string{"not available: the repo is owned by a " + obs.OwnerType + ", not an organization; it would take an org plus org rulesets managed outside the repo"}
	return row
}

func judgeOpt4(s Side) Row {
	row := Row{Option: 4, Name: "partial evidence"}
	row.Noticed = "n/a: the bypass list is never examined; every merge gets a human"
	if s.RulesErr != nil {
		row.Verdict, row.Short = NeedsHuman, "needs human (read error)"
		row.Knows = []string{"BranchRules error: " + s.RulesErr.Error()}
		return row
	}
	row.Knows = []string{rulesLine(s.Rules)}
	if s.Rules.Complete {
		row.Verdict, row.Short = Pass, "pass"
		row.Notes = []string{"evidence is complete, so no merge needs lights-on for this reason"}
		return row
	}
	row.Verdict, row.Short = NeedsHuman, "needs human"
	row.Notes = []string{"Complete=false because bypass_actors is hidden from the read token, so every merge needs lights-on (CON-8)"}
	return row
}

func short(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

// PrintRows writes the side-by-side summary and the details.
func PrintRows(w io.Writer, title string, rows []Row) {
	fmt.Fprintf(w, "%s\n\n", title)
	tw := tabwriter.NewWriter(w, 0, 4, 3, ' ', 0)
	fmt.Fprintln(tw, "OPTION\tINSTALL CHECK\tAGENT BYPASS NOTICED?")
	for _, r := range rows {
		fmt.Fprintf(tw, "%d %s\t%s\t%s\n", r.Option, r.Name, r.Short, r.Noticed)
	}
	tw.Flush()
	fmt.Fprintln(w)
	for _, r := range rows {
		fmt.Fprintf(w, "Option %d, %s: %s\n", r.Option, r.Name, r.Verdict)
		for _, k := range r.Knows {
			fmt.Fprintf(w, "    knows: %s\n", k)
		}
		for _, n := range r.Notes {
			fmt.Fprintf(w, "    note:  %s\n", n)
		}
		if r.Alert != "" {
			fmt.Fprintf(w, "  >>> %s\n", strings.ToUpper(r.Alert))
		}
	}
	fmt.Fprintln(w)
}

// StateRows is the judgement of one named state, for the final table.
type StateRows struct {
	State string
	Rows  []Row
}

// PrintTable writes states by options.
func PrintTable(w io.Writer, states []StateRows) {
	fmt.Fprintln(w, "Summary: install check verdict per state and option")
	tw := tabwriter.NewWriter(w, 0, 4, 3, ' ', 0)
	fmt.Fprint(tw, "STATE")
	if len(states) > 0 {
		for _, r := range states[0].Rows {
			fmt.Fprintf(tw, "\t%d %s", r.Option, r.Name)
		}
	}
	fmt.Fprintln(tw)
	for _, s := range states {
		fmt.Fprint(tw, s.State)
		for _, r := range s.Rows {
			fmt.Fprintf(tw, "\t%s", r.Short)
		}
		fmt.Fprintln(tw)
	}
	tw.Flush()
}

// QueueOpts configures the option 4 simulation.
type QueueOpts struct {
	Merges  int
	Confirm bool
	Now     func() time.Time
}

// QueueResult is what the option 4 simulation measured.
type QueueResult struct {
	Held, Approved, Denied int
	Elapsed                time.Duration
}

// RunQueue simulates N merges that each wait for a human (CON-8). With Confirm it asks y/n on in for each one.
func RunQueue(ctx context.Context, w io.Writer, in *bufio.Reader, o QueueOpts) (QueueResult, error) {
	res := QueueResult{Held: o.Merges}
	start := o.Now()
	if !o.Confirm {
		fmt.Fprintf(w, "Option 4 queue: %d merges would each be held for a human (pass -confirm to feel it).\n", o.Merges)
		return res, nil
	}
	for i := 1; i <= o.Merges; i++ {
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("queue: %w", err)
		}
		fmt.Fprintf(w, "merge %d of %d is held, lights-on needed (CON-8). Approve? [y/n] ", i, o.Merges)
		line, err := in.ReadString('\n')
		if err != nil && line == "" {
			return res, fmt.Errorf("read answer: %w", err)
		}
		if a := strings.ToLower(strings.TrimSpace(line)); a == "y" || a == "yes" {
			res.Approved++
		} else {
			res.Denied++
		}
	}
	res.Elapsed = o.Now().Sub(start)
	fmt.Fprintf(w, "Option 4 queue: %d merges needed a human, %d approved, %d denied, %s spent.\n", res.Held, res.Approved, res.Denied, res.Elapsed.Round(time.Second))
	return res, nil
}
