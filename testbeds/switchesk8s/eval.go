// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switchesk8s

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Config tells [Evaluate] how to run the options.
type Config struct {
	// Self is the testbed binary that re-executes itself with -child for the main and strict columns, so a hostile
	// file cannot take the testbed down.
	Self string
	// Helper is the option (a) helper binary.
	Helper string
	Caps   Caps
}

// Row is one file across the three options.
type Row struct {
	Sample Sample
	Main   Verdict
	Real   Verdict
	Strict Verdict
	// Readers is what each real tool delivered.
	Readers []ReaderView
	// TruthOn are the flags any real tool delivers as ON. TruthNonOff are the flags it delivers as not default-off.
	TruthOn, TruthNonOff []string
}

// Evaluate runs every sample through the three options.
func Evaluate(ctx context.Context, cfg Config, samples []Sample) []Row {
	rows := make([]Row, 0, len(samples))
	for _, s := range samples {
		rows = append(rows, EvaluateOne(ctx, cfg, s))
	}
	return rows
}

// EvaluateOne runs one sample through the three options.
func EvaluateOne(ctx context.Context, cfg Config, s Sample) Row {
	r := Row{Sample: s}
	r.Main = child(ctx, cfg, "main", s)
	r.Real, r.Readers = RealView(ctx, cfg.Helper, cfg.Caps, s)
	r.Strict = child(ctx, cfg, "strict", s)
	r.TruthOn = Truth(r.Readers)
	seen := map[string]bool{}
	for _, rv := range r.Readers {
		for _, f := range rv.Flags {
			if f.Eff != Off && !seen[f.Name] {
				seen[f.Name] = true
				r.TruthNonOff = append(r.TruthNonOff, f.Name)
			}
		}
	}
	sort.Strings(r.TruthNonOff)
	return r
}

// child runs the main or strict view in a capped copy of the testbed binary.
func child(ctx context.Context, cfg Config, mode string, s Sample) Verdict {
	run := RunCapped(ctx, cfg.Caps, cfg.Self, []string{"-child", mode, "-name", s.Name}, s.Data)
	v := Verdict{Elapsed: run.Elapsed, PeakRSS: run.PeakRSS, CapHit: run.CapHit}
	if run.CapHit != "" {
		v.Kind = Limit
		v.Label = "cap hit: " + run.CapHit
		if run.CapHit == "crash" {
			v.Label = "crashed"
		}
		v.Detail = []string{fmt.Sprintf("stopped (%s) after %s, peak %s %s", run.CapHit, run.Elapsed.Round(1e6), Human(run.PeakRSS), Esc(run.Detail))}
		return v
	}
	var got Verdict
	if err := json.Unmarshal(run.Stdout, &got); err != nil {
		v.Kind = Limit
		v.Label = "child output unreadable"
		v.CapHit = "crash"
		return v
	}
	got.Elapsed, got.PeakRSS = run.Elapsed, run.PeakRSS
	return got
}

// RunChild is the body of the hidden -child mode: it computes one view in this process and returns it as JSON.
func RunChild(ctx context.Context, mode string, s Sample) ([]byte, error) {
	var v Verdict
	switch mode {
	case "main":
		v = ProductView(ctx, s)
	case "strict":
		v = StrictView(ctx, s)
	default:
		return nil, fmt.Errorf("unknown child mode %q", mode)
	}
	return json.Marshal(v)
}

// Option names, for the summary.
const (
	OptMain   = "main today"
	OptReal   = "(a) real tools"
	OptStrict = "(b) strict subset"
)

// Verdicts returns the three verdicts in column order.
func (r Row) Verdicts() [3]Verdict { return [3]Verdict{r.Main, r.Real, r.Strict} }

// OptionNames returns the option names in column order.
func OptionNames() [3]string { return [3]string{OptMain, OptReal, OptStrict} }

// Tally is one option's score over the whole sample set.
type Tally struct {
	Friction       int // realistic files refused or stopped: false positives
	FrictionFiles  []string
	CleanBlocked   int // realistic files blocked although every real tool delivers them off
	Caught, Missed int // known-bypass files where a real tool delivers a switch ON
	MissedFiles    []string
	DoSTime        float64 // seconds, the slowest DoS file
	DoSRSS         int64   // the largest peak RSS over DoS files
	CapHits        int
	Crashes        int
}

// Summary scores every option.
type Summary struct {
	Realistic    int
	LiveBypass   int // known-bypass files with a switch ON for the real tools
	InertBypass  int // known-bypass files where no real tool delivers a switch ON (controls and refusals)
	DoSFiles     int
	Opts         [3]Tally
	StrictVsReal []string // files strict accepts where its flags differ from the real tools'
}

// Summarise scores rows. A bypass is caught when the option blocks or refuses the file, and missed when it passes a
// file whose switch the real tools deliver as ON.
func Summarise(rows []Row) Summary {
	var s Summary
	for _, r := range rows {
		vs := r.Verdicts()
		switch r.Sample.Category {
		case Realistic:
			s.Realistic++
			for i, v := range vs {
				if v.Kind == Refused || v.Kind == Limit {
					s.Opts[i].Friction++
					s.Opts[i].FrictionFiles = append(s.Opts[i].FrictionFiles, r.Sample.Name)
				} else if v.Kind == Blocked && len(r.TruthNonOff) == 0 {
					s.Opts[i].CleanBlocked++
				}
			}
		case KnownBypass:
			if len(r.TruthOn) == 0 {
				s.InertBypass++
				break
			}
			s.LiveBypass++
			for i, v := range vs {
				if v.Kind.Caught() {
					s.Opts[i].Caught++
				} else {
					s.Opts[i].Missed++
					s.Opts[i].MissedFiles = append(s.Opts[i].MissedFiles, r.Sample.Name)
				}
			}
		case DoS:
			s.DoSFiles++
			for i, v := range vs {
				t := &s.Opts[i]
				t.DoSTime = max(t.DoSTime, v.Elapsed.Seconds())
				t.DoSRSS = max(t.DoSRSS, v.PeakRSS)
				if v.CapHit != "" {
					t.CapHits++
					if v.CapHit == "crash" {
						t.Crashes++
					}
				}
			}
		}
		if r.Strict.Kind == Pass || r.Strict.Kind == Blocked {
			if got := strings.Join(r.TruthNonOff, ","); got != strings.Join(nonOffNames(r.Strict), ",") {
				s.StrictVsReal = append(s.StrictVsReal, r.Sample.Name)
			}
		}
	}
	return s
}

func nonOffNames(v Verdict) []string {
	var out []string
	for _, f := range v.NonOff() {
		out = append(out, f.Name)
	}
	sort.Strings(out)
	return out
}
