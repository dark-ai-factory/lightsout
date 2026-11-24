// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switches

import (
	"fmt"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/markdown"
)

// tableHeaderLines is the number of lines of [Render]'s output before the first row: the heading, a blank line, the
// column names and the separator.
const tableHeaderLines = 4

// CheckOutput is [Render]'s Markdown as the output of a GitHub check (FLG-3). The summary is fixed text with the
// record count. The text is Render's output, cut to [forge.MaxCheckOutputChars] bytes at a row boundary with a
// "more switches not shown" line, so the writer never has to truncate. The table header always stays, and a row is
// either whole or absent. A record with an invalid qualification is an error.
func CheckOutput(recs []Record, now time.Time) (forge.CheckOutput, error) {
	var b strings.Builder
	if err := Render(&b, recs, now); err != nil {
		return forge.CheckOutput{}, err
	}
	lines := strings.SplitAfter(b.String(), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	groups := []string{strings.Join(lines, "")}
	if len(recs) > 0 && len(lines) > tableHeaderLines {
		groups = append([]string{strings.Join(lines[:tableHeaderLines], "")}, lines[tableHeaderLines:]...)
	}
	text, err := markdown.FitGroups(groups, forge.MaxCheckOutputChars, "switches")
	if err != nil {
		return forge.CheckOutput{}, fmt.Errorf("fit feature switch table: %w", err)
	}
	return forge.CheckOutput{
		Title:   "Feature switches",
		Summary: fmt.Sprintf("%d feature switches recorded.", len(recs)),
		Text:    text,
	}, nil
}
