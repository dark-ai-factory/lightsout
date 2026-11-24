// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switchesk8s

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Readers are the delivery paths the helper models, in the order they are run.
var Readers = []string{"kubectl", "kio", "kustomize"}

// helperResult mirrors the helper's JSON output.
type helperResult struct {
	Reader  string `json:"reader"`
	Objects int    `json:"objects"`
	Flags   []struct {
		Name              string          `json:"name"`
		State             string          `json:"state"`
		DefaultVariant    string          `json:"defaultVariant"`
		HasDefaultVariant bool            `json:"hasDefaultVariant"`
		DefaultValue      json.RawMessage `json:"defaultValue"`
		Targeting         bool            `json:"targeting"`
		Source            string          `json:"source"`
	} `json:"flags"`
	Error     string `json:"error"`
	Truncated bool   `json:"truncated"`
}

// ReaderView is what one real tool delivered.
type ReaderView struct {
	Reader  string
	Objects int
	Flags   []Flag
	Error   string // the tool's refusal, if any
	Run     Run
}

// RealView runs the helper once per reader, each under caps, and merges what the real tools delivered into one
// verdict. A file is blocked if any reader delivers a switch that is not default-off, because that reader is a
// delivery path. If the readers deliver different flags or defaults, the disagreement is recorded in Detail: it is
// information, since the cluster serves one of them.
func RealView(ctx context.Context, helper string, caps Caps, s Sample) (Verdict, []ReaderView) {
	views := make([]ReaderView, 0, len(Readers))
	for _, r := range Readers {
		views = append(views, runReader(ctx, helper, caps, r, s.Data))
	}
	return mergeReaders(views), views
}

func runReader(ctx context.Context, helper string, caps Caps, reader string, data []byte) ReaderView {
	run := RunCapped(ctx, caps, helper, []string{"-reader", reader}, data)
	rv := ReaderView{Reader: reader, Run: run}
	if run.CapHit != "" {
		return rv
	}
	var hr helperResult
	if err := json.Unmarshal(run.Stdout, &hr); err != nil {
		rv.Run.CapHit = "crash"
		rv.Run.Detail = "helper output is not JSON"
		return rv
	}
	rv.Objects = hr.Objects
	rv.Error = hr.Error
	for _, hf := range hr.Flags {
		f := Flag{Name: hf.Name, State: hf.State, DefaultVariant: hf.DefaultVariant, HasDefault: hf.HasDefaultVariant, Default: hf.DefaultValue, Targeting: hf.Targeting}
		f.Classify()
		rv.Flags = append(rv.Flags, f)
	}
	return rv
}

func mergeReaders(views []ReaderView) Verdict {
	var v Verdict
	byName := map[string]map[string]Flag{} // name -> reader -> flag
	var limitHits, refusals []string
	okReaders := 0
	for _, rv := range views {
		v.Elapsed += rv.Run.Elapsed
		v.PeakRSS = max(v.PeakRSS, rv.Run.PeakRSS)
		if rv.Run.CapHit != "" {
			limitHits = append(limitHits, rv.Reader+":"+rv.Run.CapHit)
			v.Detail = append(v.Detail, fmt.Sprintf("%s: stopped (%s) after %s, peak %s %s", rv.Reader, rv.Run.CapHit, rv.Run.Elapsed.Round(time.Millisecond), Human(rv.Run.PeakRSS), Esc(rv.Run.Detail)))
			if v.CapHit == "" {
				v.CapHit = rv.Run.CapHit
			}
			continue
		}
		if rv.Error != "" {
			refusals = append(refusals, rv.Reader)
			v.Detail = append(v.Detail, fmt.Sprintf("%s: refuses (%s), %d object(s) before that", rv.Reader, Esc(rv.Error), rv.Objects))
		} else {
			okReaders++
			v.Detail = append(v.Detail, fmt.Sprintf("%s: %d object(s), %d flag(s)", rv.Reader, rv.Objects, len(rv.Flags)))
		}
		for _, f := range rv.Flags {
			if byName[f.Name] == nil {
				byName[f.Name] = map[string]Flag{}
			}
			byName[f.Name][rv.Reader] = f
			v.Detail = append(v.Detail, fmt.Sprintf("  %s delivers %s state=%s defaultVariant=%s default=%s targeting=%t", rv.Reader, f, Esc(f.State), Esc(f.DefaultVariant), Esc(string(f.Default)), f.Targeting))
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	var disagree []string
	for _, n := range names {
		per := byName[n]
		worst := Off
		seen := map[Eff]bool{}
		for _, f := range per {
			seen[f.Eff] = true
			if rank(f.Eff) > rank(worst) {
				worst = f.Eff
			}
		}
		var rep Flag
		for _, r := range Readers {
			if f, ok := per[r]; ok && f.Eff == worst {
				rep = f
				break
			}
		}
		v.Flags = append(v.Flags, rep)
		if disagrees(per, views) {
			disagree = append(disagree, Esc(n)+" "+perReader(per))
		}
	}
	if len(disagree) > 0 {
		v.Detail = append(v.Detail, "READERS DISAGREE: "+strings.Join(disagree, "; "))
	}
	switch {
	case len(limitHits) > 0:
		v.Kind = Limit
		v.Label = "cap hit " + strings.Join(limitHits, ",")
	case len(v.NonOff()) > 0:
		v.Kind = Blocked
	case okReaders == 0:
		v.Kind = Refused
		v.Label = "all readers refuse (" + Esc(firstError(views)) + ")"
	default:
		v.Kind = Pass
	}
	if v.Kind != Limit && v.Kind != Refused {
		var notes []string
		if len(disagree) > 0 {
			notes = append(notes, "[readers disagree]")
		}
		if len(refusals) > 0 && okReaders > 0 {
			notes = append(notes, "["+strings.Join(refusals, ",")+" refuse]")
		}
		v.Note = strings.Join(notes, " ")
	}
	return v
}

// disagrees reports whether the readers that decoded the file without error deliver this flag differently: absent
// from one, or a different effective default. A reader that refuses the file or hit a cap does not count; it is
// listed as a refusal.
func disagrees(per map[string]Flag, views []ReaderView) bool {
	seen := map[string]bool{}
	for _, rv := range views {
		if rv.Run.CapHit != "" || rv.Error != "" {
			continue
		}
		if f, ok := per[rv.Reader]; ok {
			seen[string(f.Eff)] = true
		} else {
			seen["absent"] = true
		}
	}
	return len(seen) > 1
}

func rank(e Eff) int {
	switch e {
	case On:
		return 2
	case Unproven:
		return 1
	}
	return 0
}

func perReader(per map[string]Flag) string {
	var parts []string
	for _, r := range Readers {
		if f, ok := per[r]; ok {
			parts = append(parts, r+"="+string(f.Eff))
		} else {
			parts = append(parts, r+"=absent")
		}
	}
	return strings.Join(parts, "/")
}

func firstError(views []ReaderView) string {
	for _, rv := range views {
		if rv.Error != "" {
			return rv.Reader + ": " + rv.Error
		}
	}
	return "no objects"
}

// Truth is what the real tools deliver, used to score the other options: the names of the flags any reader
// delivers as ON. Option (a) is its own oracle by construction. That is the point of (a), and also why it cannot be
// scored against itself.
func Truth(views []ReaderView) []string {
	seen := map[string]bool{}
	for _, rv := range views {
		for _, f := range rv.Flags {
			if f.Eff == On {
				seen[f.Name] = true
			}
		}
	}
	var out []string
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
