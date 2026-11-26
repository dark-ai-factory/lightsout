// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// TrailerMiss is a commit that lacks required trailers (NFR-6). Missing holds the required keys, as the contract
// spells them, that the commit's trailer block does not carry with a value.
type TrailerMiss struct {
	SHA     string
	Missing []string
}

// CheckTrailers returns one miss per commit whose trailer block lacks any required key. The required keys are
// [DefaultTrailer] and every key in keys, matched ASCII case-insensitively.
//
// The trailer block is the final paragraph of the message and is never the subject: a one-paragraph message has no
// trailers. Every line of it must be "Key: value" or a continuation (a line that starts with a space or a tab); a
// block that holds any other line is not a trailer block, so a sentence that happens to contain a colon cannot supply
// a trailer. A key counts only with a non-empty value.
func CheckTrailers(commits []forge.Commit, keys []string) []TrailerMiss {
	required := []string{DefaultTrailer}
	for _, k := range keys {
		if !slices.ContainsFunc(required, func(r string) bool { return strings.EqualFold(r, k) }) {
			required = append(required, k)
		}
	}
	var out []TrailerMiss
	for i := range commits {
		have := trailerKeys(commits[i].Message)
		var missing []string
		for _, r := range required {
			if !have[strings.ToLower(r)] {
				missing = append(missing, r)
			}
		}
		if len(missing) > 0 {
			out = append(out, TrailerMiss{SHA: commits[i].SHA, Missing: missing})
		}
	}
	return out
}

// trailerKeys returns the lower-cased keys, with a value, of the message's trailer block.
func trailerKeys(msg string) map[string]bool {
	msg = strings.ReplaceAll(msg, "\r\n", "\n")
	lines := strings.Split(strings.TrimRight(msg, " \t\r\n"), "\n")
	// The last paragraph: the lines after the last blank line.
	start := 0
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			start = i + 1
			break
		}
	}
	if start == 0 {
		return nil // a single paragraph is the subject
	}
	keys := map[string]bool{}
	var current string
	for _, l := range lines[start:] {
		if l != "" && (l[0] == ' ' || l[0] == '\t') {
			if current == "" {
				return nil
			}
			if strings.TrimSpace(l) != "" {
				keys[current] = true
			}
			continue
		}
		key, value, ok := strings.Cut(l, ":")
		if !ok || !validTrailerKey(key) {
			return nil
		}
		current = strings.ToLower(key)
		if strings.TrimSpace(value) != "" {
			keys[current] = true
		} else {
			delete(keys, current)
		}
	}
	return keys
}

func validTrailerKey(k string) bool {
	if k == "" {
		return false
	}
	for i := range len(k) {
		c := k[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && (c != '-' || i == 0) {
			return false
		}
	}
	return true
}
