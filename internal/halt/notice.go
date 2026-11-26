// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt

import (
	"fmt"
	"strings"
)

// noticeMarker is the first line of a notice. It carries the revision, so the notice of one state is told from the
// notice of another.
func noticeMarker(revision string) string { return "<!-- lightsout:halt " + revision + " -->" }

// renderNotice is the body of the control-issue comment for state s at revision. It is deterministic: the same
// state always renders the same body, which is how an edited or foreign notice is recognized. It is multi-line, so
// the command grammar never reads it as a command, and it names who made the last transition by forge and ID, never
// by login.
func renderNotice(s State, revision string) string {
	var b strings.Builder
	b.WriteString(noticeMarker(revision))
	b.WriteString("\n")
	verb, state := verbHalt, "running"
	if s.Halted {
		verb, state = verbResume, "HALTED"
	}
	fmt.Fprintf(&b, "**Lightsout is %s** (generation %d).\n", state, s.Generation)
	if s.By != "" {
		if s.Halted {
			fmt.Fprintf(&b, "\nHalted by `%s`.\n", s.By)
		} else {
			fmt.Fprintf(&b, "\nResumed by `%s`.\n", s.By)
		}
	}
	fmt.Fprintf(&b, "\nAn installation admin can %s it by commenting exactly:\n\n```\n/lightsout %s %s\n```", verb, verb, revision)
	return b.String()
}
