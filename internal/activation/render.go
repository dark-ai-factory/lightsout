// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"fmt"
	"io"

	"github.com/elliott-davis/lightsout/internal/contract"
)

// Render writes the owner-facing view of the plan: the commits, the changed contract files with the gates they
// declare (for an onboarder's draft these are the CI mappings the owner must review, CON-10), the validation
// results, and each area with the exact command that approves it. Everything that came from the repository is
// escaped.
func (p *Plan) Render(w io.Writer) error {
	ew := &errWriter{w: w}
	ew.printf("Contract activation plan %s\n\n", p.digest)
	ew.printf("Head: %s\n", p.head)
	ew.printf("Trusted base: %s\n", p.base)
	ew.printf("Active generation: %d\n\n", p.generation)
	ew.printf("Changed contract files (%d):\n", len(p.changed))
	for _, c := range p.changed {
		ew.printf("- %s: %s\n", c.status, contract.EscapeText(c.path))
		for _, g := range c.gates {
			ew.printf("    %s\n", gateLine(g.kind, g.name, g.ref, g.mandatory))
		}
	}
	ew.printf("\nValidation:\n")
	for _, v := range p.validation {
		ew.printf("- %s\n", v)
	}
	ew.printf("\nApprovals needed (%d). Each owner area is approved by its own comment:\n", len(p.areas))
	for _, a := range p.areas {
		ew.printf("\nArea %s\n", contract.EscapeText(a.Key))
		for _, path := range a.Paths {
			ew.printf("  %s\n", contract.EscapeText(path))
		}
		ew.printf("  Approve with: /lightsout %s %s\n", VerbName, a.Revision)
	}
	return ew.err
}

type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) printf(format string, args ...any) {
	if e.err != nil {
		return
	}
	_, e.err = fmt.Fprintf(e.w, format, args...)
}
