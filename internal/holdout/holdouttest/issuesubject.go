// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// IssueMode is how an [Issues] fake answers.
type IssueMode int

// Modes. The zero value resolves every suite to [NodeOf].
const (
	IssueOK        IssueMode = iota // the suite's node
	IssueError                      // a port error
	IssueNotOK                      // ok=false: the issue is gone, is a pull request, or was transferred
	IssueEmpty                      // ok=true with an empty node
	IssueBadNode                    // a node with a control character
	IssueInvalid                    // a node that is not valid UTF-8
	IssueLongNode                   // a node one byte over the 256-byte bound
	IssueOtherNode                  // a different node from the one [NodeOf] returns, as after the forge disagrees
)

// ErrIssuesDown is what an [Issues] fake in [IssueError] mode returns.
var ErrIssuesDown = errors.New("holdouttest: forge unavailable")

// Issues is a fake [holdout.IssueNodes]. It counts every call, so a test can prove a path never asked the forge, and
// it answers according to a mode a test sets. The zero value is ready to use and safe for concurrent use.
type Issues struct {
	mu    sync.Mutex
	mode  IssueMode
	calls atomic.Int64
}

// NodeOf returns the node ID the fake gives s: unique per suite and valid audit subject text for the fixture repos.
func NodeOf(s holdout.SuiteID) string {
	return "I_" + string(s.Repo) + "_" + strconv.Itoa(s.Issue)
}

// Calls returns how many times IssueNode was called.
func (i *Issues) Calls() int64 { return i.calls.Load() }

// SetMode changes how the fake answers.
func (i *Issues) SetMode(m IssueMode) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.mode = m
}

// IssueNode implements [holdout.IssueNodes].
func (i *Issues) IssueNode(_ context.Context, s holdout.SuiteID) (string, bool, error) {
	i.calls.Add(1)
	i.mu.Lock()
	m := i.mode
	i.mu.Unlock()
	switch m {
	case IssueOK:
		return NodeOf(s), true, nil
	case IssueError:
		return "", false, ErrIssuesDown
	case IssueNotOK:
		return "", false, nil
	case IssueEmpty:
		return "", true, nil
	case IssueBadNode:
		return NodeOf(s) + "\x01", true, nil
	case IssueInvalid:
		return NodeOf(s) + "\xff", true, nil
	case IssueLongNode:
		return NodeOf(s) + strings.Repeat("n", 257-len(NodeOf(s))), true, nil
	case IssueOtherNode:
		return NodeOf(s) + "_moved", true, nil
	}
	return "", false, errors.New("holdouttest: unknown issue mode")
}
