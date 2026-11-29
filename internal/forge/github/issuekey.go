// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"regexp"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// GitHub has no create-if-absent and no idempotency key, so CreateIssue writes one into the body of the issue it makes:
// a last line "<!-- lightsout:issue-key:v1:<repo ID>:<key> -->" after a blank line. The repo ID is the repository the key
// was minted for, so an issue transferred in from another repo does not answer for a key of this one. The v1 grammar is
// permanent: an issue made today is looked up by it for as long as it lives, so a change would orphan every issue
// already created. A new grammar needs a new version in the prefix, and the old one must stay readable.
const (
	markerPrefix = forge.IssueKeyMarkerStem + ":v1:"
	markerSuffix = " -->"
)

var markerRepo = regexp.MustCompile(`^[1-9]\d{0,19}$`)

// footer is the text CreateIssue appends to a body.
func footer(repo forge.RepoID, key string) string {
	return "\n\n" + markerPrefix + string(repo) + ":" + key + markerSuffix
}

// parseMarker splits a raw body into the body the factory wrote and the marker it ends with. The marker must be the last
// line, after trailing whitespace is trimmed, and exactly well-formed; a body without one is not ok. The body is the text
// before the marker's separator (a blank line, in LF or CRLF form), byte for byte.
func parseMarker(raw string) (body string, repo forge.RepoID, key string, ok bool) {
	t := strings.TrimRight(raw, " \t\r\n")
	start := strings.LastIndexByte(t, '\n') + 1
	line := strings.TrimSuffix(t[start:], "\r")
	rest, found := strings.CutPrefix(line, markerPrefix)
	if !found {
		return "", "", "", false
	}
	rest, found = strings.CutSuffix(rest, markerSuffix)
	if !found {
		return "", "", "", false
	}
	r, k, found := strings.Cut(rest, ":")
	if !found || !markerRepo.MatchString(r) || !forge.ValidIssueKey(k) {
		return "", "", "", false
	}
	before := t[:start]
	if before == "" {
		return "", forge.RepoID(r), k, true
	}
	for _, sep := range []string{"\r\n\r\n", "\n\r\n", "\n\n"} {
		if b, cut := strings.CutSuffix(before, sep); cut {
			return b, forge.RepoID(r), k, true
		}
	}
	return "", "", "", false
}

// hasMarkerText reports whether s contains the start of a marker, in any case. Text a caller supplies must not, so it
// cannot plant a marker of its own.
func hasMarkerText(s string) bool {
	return strings.Contains(strings.ToLower(s), forge.IssueKeyMarkerStem)
}
