// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// FixSpecFile is the path under [SpecDir] of a fix's spec. A fix has no plan key of its own: its plan is keyed
// "issue-<n>" and carries no scenarios (INT-17), so the QE scenario and the reproducer ride in this file.
func FixSpecFile(issue int) string {
	return fmt.Sprintf("%s/issue-%d/fix.md", SpecDir, issue)
}

var fixRevision = regexp.MustCompile(`^[0-9a-f]{64}$`)

// fixBlock is the machine-readable block of a fix spec. The oracle harness reads the reproducer from it (INT-17).
type fixBlock struct {
	FixRevision    string `json:"fix_revision"`
	ReproducerPath string `json:"reproducer_path"`
	ReproducerName string `json:"reproducer_name"`
}

// RenderFixSpec renders the spec of a fix: the one visible scenario QE wrote, validated as a feature's is, and a
// fenced JSON block with the fix revision and the reproducer's path and name. The values are checked (the revision is
// 64 lowercase hex digits, the reproducer path a valid path, its name printable ASCII) and then escaped, so nothing
// in the record can forge a line or close the fence. The file is committed by the factory and agents may not edit it.
func RenderFixSpec(issue int, revision string, sc Scenario, reproducerPath, reproducerName string) (string, error) {
	if issue <= 0 {
		return "", bad("fix.issue", "must be positive")
	}
	if !fixRevision.MatchString(revision) {
		return "", bad("fix.revision", "must be 64 lowercase hex digits")
	}
	if err := ValidateScenarios([]Scenario{sc}); err != nil {
		return "", err
	}
	if err := pathglob.ValidatePath(reproducerPath); err != nil || len(reproducerPath) > 512 || !printableASCII(reproducerPath) {
		return "", bad("fix.reproducer_path", "must be a valid printable repository path of at most 512 bytes")
	}
	if reproducerName == "" || len(reproducerName) > 256 || !printableASCII(reproducerName) {
		return "", bad("fix.reproducer_name", "must be 1 to 256 printable ASCII bytes")
	}
	js, err := json.Marshal(fixBlock{FixRevision: revision, ReproducerPath: reproducerPath, ReproducerName: reproducerName})
	if err != nil {
		return "", fmt.Errorf("encode fix block: %w", err)
	}
	// "#" is escaped too: the text may reach a CI log, where GitHub's runner parser finds "##[" anywhere in a line.
	// "`" is escaped so a name or path can never close the fence.
	block := strings.ReplaceAll(strings.ReplaceAll(string(js), "#", `\u0023`), "`", `\u0060`)
	var b strings.Builder
	b.WriteString("# Lightsout fix spec\n\n")
	fmt.Fprintf(&b, "- Issue: #%d\n", issue)
	fmt.Fprintf(&b, "- Fix revision: %s\n", markdown.Code(revision, 64))
	fmt.Fprintf(&b, "- Reproducer: %s in %s\n", markdown.Code(reproducerName, escShort), markdown.Code(reproducerPath, escShort))
	renderScenarios(&b, []Scenario{sc})
	b.WriteString("\n## Machine-readable\n\n```json\n")
	b.WriteString(block)
	b.WriteString("\n```\n")
	return b.String(), nil
}

func printableASCII(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
