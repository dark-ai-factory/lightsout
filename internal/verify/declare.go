// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

// MaxBodyBytes bounds the pull request body ParseDeclaration reads.
const MaxBodyBytes = 64 << 10

// Declaration is the impact and recovery a lights-on approval binds to (CON-8, PIP-9). Each revision is "sha256:" and
// the hex digest of the trimmed section bytes, so an edit of either section, however small, is a new revision.
type Declaration struct {
	ImpactRevision   string
	RecoveryRevision string
}

// ParseDeclaration reads the "## Impact" and "## Recovery" sections of a pull request body. A heading counts only
// when it is exactly those words at column zero; a section runs to the next heading of any level (a line that starts
// with "#"). A duplicate section, a missing or empty one, a body over [MaxBodyBytes] and a body that is not valid
// UTF-8 are not ok.
func ParseDeclaration(body string) (Declaration, bool) {
	if len(body) > MaxBodyBytes || !utf8.ValidString(body) {
		return Declaration{}, false
	}
	body = strings.ReplaceAll(body, "\r\n", "\n")
	sections := map[string]string{}
	seen := map[string]bool{}
	var current string
	var buf []string
	flush := func() {
		if current != "" {
			sections[current] = strings.TrimSpace(strings.Join(buf, "\n"))
		}
		buf = buf[:0]
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#") {
			flush()
			current = ""
			if line == "## Impact" || line == "## Recovery" {
				name := line[3:]
				if seen[name] {
					return Declaration{}, false
				}
				seen[name], current = true, name
			}
			continue
		}
		if current != "" {
			buf = append(buf, line)
		}
	}
	flush()
	impact, recovery := sections["Impact"], sections["Recovery"]
	if impact == "" || recovery == "" {
		return Declaration{}, false
	}
	return Declaration{ImpactRevision: sectionRevision(impact), RecoveryRevision: sectionRevision(recovery)}, true
}

func sectionRevision(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}
