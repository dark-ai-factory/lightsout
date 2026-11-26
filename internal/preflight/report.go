// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package preflight

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"slices"

	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Status is the outcome of one check.
type Status string

// Statuses. A skipped check did not run because something it needs failed: it is not a pass.
const (
	StatusPass Status = "pass"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
)

// Check is one named check and what it found. Reason is a short code. Detail is escaped, bounded text for a
// human.
type Check struct {
	Name   string
	Status Status
	Reason string
	Detail string
}

// Report is the ordered result of a preflight run. Check names are unique.
type Report struct {
	Checks []Check
}

// OK reports whether every check passed. A skipped check, and a report without checks, are not OK.
func (r Report) OK() bool {
	if len(r.Checks) == 0 {
		return false
	}
	for _, c := range r.Checks {
		if c.Status != StatusPass {
			return false
		}
	}
	return true
}

// Failures returns the checks that failed.
func (r Report) Failures() []Check {
	var out []Check
	for _, c := range r.Checks {
		if c.Status == StatusFail {
			out = append(out, c)
		}
	}
	return out
}

// WriteText writes one line per check: "ok <name>", "fail <name>: <reason>: <detail>" (without the detail if it is
// empty) or "skip <name>: <reason>". Every part is escaped, so a line cannot be forged from text a cluster supplied.
func (r Report) WriteText(w io.Writer) error {
	for _, c := range r.Checks {
		var err error
		switch c.Status {
		case StatusPass:
			_, err = fmt.Fprintf(w, "ok %s\n", c.Name)
		case StatusSkip:
			_, err = fmt.Fprintf(w, "skip %s: %s\n", c.Name, c.Reason)
		case StatusFail:
			if c.Detail == "" {
				_, err = fmt.Fprintf(w, "fail %s: %s\n", c.Name, c.Reason)
			} else {
				_, err = fmt.Fprintf(w, "fail %s: %s: %s\n", c.Name, c.Reason, c.Detail)
			}
		}
		if err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}
	return nil
}

// maxField bounds a name, reason or detail in a report.
const maxField = 256

// builder collects checks with unique names. Adding a name twice keeps one check: a failure beats a skip, which beats
// a pass, and the first of equals wins. Two names are the same if their raw text is the same: a name that is too long
// to show is cut and gets a hash of the raw name, so a shared prefix cannot merge two checks.
type builder struct {
	checks []Check
	index  map[string]int
	names  namer
}

func newBuilder() *builder {
	return &builder{index: map[string]int{}, names: namer{seen: map[string]string{}}}
}

func severity(s Status) int {
	switch s {
	case StatusFail:
		return 2
	case StatusSkip:
		return 1
	case StatusPass:
		return 0
	}
	return 0
}

func (b *builder) add(name string, status Status, reason, detail string) {
	c := Check{Name: displayName(name), Status: status, Reason: yamlsafe.Escape(reason, maxField), Detail: yamlsafe.Escape(detail, maxField)}
	if i, ok := b.index[name]; ok {
		if severity(c.Status) > severity(b.checks[i].Status) {
			b.checks[i] = c
		}
		return
	}
	b.index[name] = len(b.checks)
	b.checks = append(b.checks, c)
}

// displayName escapes a check name. One that does not fit maxField is cut short and ends in "~" and the first 16 hex
// characters of the SHA-256 of the raw name, so two long names with a common prefix stay distinct.
func displayName(name string) string {
	if full := yamlsafe.Escape(name, 1<<30); len(full) <= maxField {
		return full
	}
	sum := sha256.Sum256([]byte(name))
	return yamlsafe.Escape(name, maxField-17) + "~" + hex.EncodeToString(sum[:])[:16]
}

func (b *builder) pass(name string)                 { b.add(name, StatusPass, "", "") }
func (b *builder) fail(name, reason, detail string) { b.add(name, StatusFail, reason, detail) }
func (b *builder) skip(name, reason string)         { b.add(name, StatusSkip, reason, "") }
func (b *builder) report() Report                   { return Report{Checks: slices.Clone(b.checks)} }
func (b *builder) allPassed() bool                  { return b.report().OK() }

var dnsSubdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// namer turns names a cluster or runtime supplied into parts that are safe in a check name: a DNS-1123 subdomain is
// used as it is, anything else becomes _invalid-<n> (the same text always the same n), and the escaped original goes
// in the detail (see [builder.add], which escapes it). The underscore keeps an alias from ever being a DNS-1123
// subdomain, so no real name can equal one.
type namer struct {
	n    int
	seen map[string]string
}

// part returns the name part for v and the detail that explains an alias, which is "" for a valid name. The detail
// holds v as it is: the builder escapes every detail once.
func (nm *namer) part(v string) (name, detail string) {
	if len(v) <= 253 && dnsSubdomain.MatchString(v) {
		return v, ""
	}
	alias, ok := nm.seen[v]
	if !ok {
		nm.n++
		alias = fmt.Sprintf("_invalid-%d", nm.n)
		nm.seen[v] = alias
	}
	return alias, alias + " is " + v
}

// joinDetail joins non-empty details.
func joinDetail(parts ...string) string {
	var out string
	for _, p := range parts {
		if p == "" {
			continue
		}
		if out != "" {
			out += "; "
		}
		out += p
	}
	return out
}
