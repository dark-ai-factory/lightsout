// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package switchesk8s is the engine of the WI-23b decision testbed. It runs one Kubernetes manifest through three
// ways of finding feature switches and lines the verdicts up:
//
//   - main today: the product's internal/switches Detect and Compare against an empty base;
//   - option (a): the real delivery tools (kubectl's decoder, kio, krusty) in a capped helper process;
//   - option (b): a strict fail-closed YAML subset, then a cross-check of every modelled reader.
//
// Nothing here is product code. It exists so the owner can see each option on realistic and hostile input.
package switchesk8s

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Category is the directory a sample came from.
type Category string

// Sample categories.
const (
	Realistic   Category = "realistic"
	KnownBypass Category = "known-bypass"
	DoS         Category = "dos"
)

// Sample is one input file.
type Sample struct {
	Name     string // file name, unique within a category
	Category Category
	Data     []byte
}

// Kind is the outcome class of a verdict.
type Kind string

// Verdict kinds.
const (
	// Pass means no switch that is not default-off was found.
	Pass Kind = "pass"
	// Blocked means a switch that is on, or whose default cannot be shown off, was found.
	Blocked Kind = "blocked"
	// Refused means the option declined to answer: a problem (main), a decode error (a) or a rule (b).
	Refused Kind = "refused"
	// Limit means a resource cap (wall clock, memory, CPU, output) stopped the option.
	Limit Kind = "limit"
)

// Caught reports whether the verdict stops a file whose real delivery turns a switch on.
func (k Kind) Caught() bool { return k != Pass }

// Flag is one flag an option found, reduced to what the default-off rule needs.
type Flag struct {
	Name           string          `json:"name"`
	State          string          `json:"state"`
	DefaultVariant string          `json:"defaultVariant"`
	HasDefault     bool            `json:"hasDefault"`
	Default        json.RawMessage `json:"default"` // the default variant's value as JSON, or null
	Targeting      bool            `json:"targeting"`
	// Reason overrides the derived reason a flag is unproven (the product reports a status, not a flag body).
	Reason string `json:"reason,omitempty"`
	// Eff is the effective default: On, Off or Unproven. It is set by Classify.
	Eff Eff `json:"eff"`
}

// Eff is the effective default of a flag.
type Eff string

// Effective defaults.
const (
	On       Eff = "ON"
	Off      Eff = "off"
	Unproven Eff = "unproven"
)

// Classify sets f.Eff by the default-off rule of FLG-2: on if the default value is true; off only if the flag is
// ENABLED, its default variant resolves to false and it has no targeting; unproven otherwise.
func (f *Flag) Classify() {
	switch {
	case f.HasDefault && string(f.Default) == "true":
		f.Eff = On
	case f.State == "ENABLED" && f.HasDefault && string(f.Default) == "false" && !f.Targeting:
		f.Eff = Off
	default:
		f.Eff = Unproven
	}
}

// Why says in a few words why a flag is unproven.
func (f Flag) Why() string {
	switch {
	case f.Eff != Unproven:
		return ""
	case f.Reason != "":
		return f.Reason
	case f.State != "ENABLED":
		return "state " + Esc(f.State)
	case !f.HasDefault:
		return "no default"
	case f.Targeting:
		return "targeting"
	case string(f.Default) == "null":
		return "default variant not found"
	default:
		return "not boolean"
	}
}

// String is "name=ON", "name=off" or "name=?why".
func (f Flag) String() string {
	if f.Eff == Unproven {
		return Esc(f.Name) + "=?" + f.Why()
	}
	return Esc(f.Name) + "=" + string(f.Eff)
}

// Verdict is one option's answer for one file.
type Verdict struct {
	Kind  Kind
	Label string // short reason shown in the table instead of the flags
	Note  string // short remark appended after the flags
	Flags []Flag
	// Detail is the long form, shown with -v.
	Detail []string
	// Rule is the strict rule that refused the file (option b).
	Rule string

	Elapsed time.Duration
	PeakRSS int64  // bytes, the largest of the processes involved
	CapHit  string // "timeout", "memory", "output", "cpu" or "crash"; empty if none
}

// NonOff lists the flags that are not default-off.
func (v Verdict) NonOff() []Flag {
	var out []Flag
	for _, f := range v.Flags {
		if f.Eff != Off {
			out = append(out, f)
		}
	}
	return out
}

// Cell is the table cell: the kind, then the label or the flags.
func (v Verdict) Cell() string {
	s := strings.ToUpper(string(v.Kind))
	note := ""
	if v.Note != "" {
		note = " " + v.Note
	}
	switch {
	case v.Label != "":
		return s + " " + v.Label
	case len(v.Flags) == 0:
		return s + " (no switches)" + note
	}
	parts := make([]string, 0, len(v.Flags))
	for _, f := range v.Flags {
		parts = append(parts, f.String())
	}
	sort.Strings(parts)
	return s + " " + strings.Join(parts, ",") + note
}

// Esc makes untrusted text safe for one terminal line: ASCII only, no control characters, bounded.
func Esc(s string) string {
	q := strconv.QuoteToASCII(s)
	q = q[1 : len(q)-1]
	if len(q) > 60 {
		q = q[:57] + "..."
	}
	return q
}

// Human formats a byte count.
func Human(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
