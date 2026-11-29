// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package forge

import "regexp"

const (
	// MaxIssueTitleRunes is the longest issue title CreateIssue accepts, in runes (GitHub's limit).
	MaxIssueTitleRunes = 256
	// MaxIssueBodyBytes is the longest issue body CreateIssue and UpdateIssueBody accept: GitHub's 65536 bytes less 1 KiB of
	// headroom for the marker an adapter appends.
	MaxIssueBodyBytes = 64512
)

// IssueKeyMarkerStem is the start of the comment an adapter may write into an issue body to record its key. No body a
// caller supplies to CreateIssue or UpdateIssueBody may contain it, in any case: such a body is ErrInvalid, so a caller
// cannot plant a marker of its own.
const IssueKeyMarkerStem = "<!-- lightsout:issue-key"

var issueKey = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// ValidIssueKey reports whether k is an idempotency key CreateIssue accepts: 1 to 128 characters of lowercase ASCII
// letters, digits, '.', '_' and '-', starting with a letter or a digit. The limited alphabet lets an adapter embed
// the key in a comment marker without escaping.
func ValidIssueKey(k string) bool { return issueKey.MatchString(k) }
