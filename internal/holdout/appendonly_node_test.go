// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

func TestCheckAppendOnly_IssueNode(t *testing.T) { // NFR-4, AGT-6
	t.Parallel()
	node := func(n string) *holdout.State { return &holdout.State{IssueNode: n} }
	cases := []struct {
		name          string
		before, after *holdout.State
		conflict      bool
	}{
		{"bind from empty", node(""), node("I_a"), false},
		{"unbound stays unbound", node(""), node(""), false},
		{"bound stays", node("I_a"), node("I_a"), false},
		{"rebound", node("I_a"), node("I_b"), true},
		{"cleared", node("I_a"), node(""), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := holdout.CheckAppendOnly(tc.before, tc.after)
			if tc.conflict != errors.Is(err, holdout.ErrConflict) {
				t.Errorf("CheckAppendOnly = %v, want conflict=%v", err, tc.conflict)
			}
		})
	}
}

func TestCheckStorable_IssueNode(t *testing.T) { // NFR-4, SEC-1
	t.Parallel()
	suite := holdout.SuiteID{Repo: forge.RepoID("github:1"), Issue: 7}
	for name, tc := range map[string]struct {
		node string
		ok   bool
	}{
		"empty":           {"", true},
		"a node":          {"I_kwDOA", true},
		"256 bytes":       {strings.Repeat("n", 256), true},
		"257 bytes":       {strings.Repeat("n", 257), false},
		"a NUL":           {"I_a\x00b", false},
		"invalid UTF-8":   {"I_\xff", false},
		"unicode is text": {"I_é", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := holdout.CheckStorable(suite, &holdout.State{IssueNode: tc.node})
			if tc.ok != (err == nil) || (err != nil && !errors.Is(err, holdout.ErrInvalid)) {
				t.Errorf("CheckStorable = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
