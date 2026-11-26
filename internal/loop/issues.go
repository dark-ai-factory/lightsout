// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// IssueSubject is the subject whose re-read the intake state machine owns: type "issue", ID "n<number>". The
// repository is part of the key and the number never changes within it.
func IssueSubject(forgeName string, repo forge.RepoID, number int) store.SubjectKey {
	return store.SubjectKey{Forge: forgeName, Repo: string(repo), Type: subjectIssue, ID: "n" + strconv.Itoa(number)}
}

// issueNumberOf parses the ID of an issue subject key. Only "n<number>" with a canonical positive number is an issue
// key a re-read can act on.
func issueNumberOf(id string) (int, bool) {
	if len(id) < 2 || id[0] != 'n' || !issueNumber(id[1:]) {
		return 0, false
	}
	n, err := strconv.Atoi(id[1:])
	return n, err == nil && n > 0
}

// WantReread records one more request for the subject and makes sure a re-read is outstanding, in tx. It is what
// [Events] does for a delivery, available to state machines that need another look at a subject after their own write:
// the counter is bumped, and a re-read is enqueued only when none is outstanding (the subject is written before the
// work item, see [commit]). A caller that also writes a state row must call it first, so every transaction takes the
// subject's lock before the row's.
func WantReread(ctx context.Context, tx store.Txn, key store.SubjectKey) error {
	s, err := tx.GetSubject(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		s, err = store.Subject{Key: key}, nil
	}
	if err != nil {
		return fmt.Errorf("get subject: %w", err)
	}
	s.Wanted++
	var w *store.WorkItem
	if s.Outstanding == "" {
		it, nerr := next(&s)
		if nerr != nil {
			return nerr
		}
		w = &it
	}
	return commit(ctx, tx, s, w)
}

// IssueRereader re-reads one issue and returns the function the loop runs in its transaction. It is the intake state
// machine's entry point. A nil function means nothing to write.
type IssueRereader interface {
	RereadIssue(ctx context.Context, repo forge.RepoID, number int) (func(context.Context, store.Txn) error, error)
}

// IssueCommand is a command on an issue (not a pull request), handed to an [IssueHandler] after the router re-read it.
type IssueCommand struct {
	// Comment is the re-read comment.
	Comment forge.Comment
	// Issue is the issue as the router just re-read it.
	Issue forge.Issue
	// Command is the parsed command line.
	Command Command
	// Decision is built by the router with [CommentDecision]. Its Location is the repository scope of the comment's
	// repository and the subject {issue, the repository the router's subject rule picks, Issue.NodeID}.
	Decision authz.Decision
}

// IssueHandler handles a command on an issue. It builds its own authz target for each execution.
type IssueHandler interface {
	// HandleIssueCommand runs after the re-read and the rate limit, outside any transaction, and returns the
	// function the loop runs in its transaction. An error wrapping [ErrRefused] means no action.
	HandleIssueCommand(ctx context.Context, cmd IssueCommand) (func(ctx context.Context, tx store.Txn) error, error)
}

// IssueVerb is a registered command that acts on an issue through an [IssueHandler]. It shares one namespace with
// [Verb] and [ChangeVerb].
type IssueVerb struct {
	Name      string
	Operation authz.Operation
	// Choice says the verb takes a second argument.
	Choice bool
	// Control marks an installation control verb (SEC-6; only halt and resume set it). It runs while the
	// installation is halted, is charged only to the principal's rate-limit bucket (not the repository's, so a flood
	// from others cannot lock out the admins), and also receives comments on pull requests, which its handler must
	// deny and audit.
	Control bool
	// Exempt, set with Control, says whether the re-read comment is where the verb is exempt from the repository's
	// rate-limit bucket: for halt and resume, only the configured control issue. A control verb anywhere else is
	// charged like any command, so a flood of them on another issue cannot make the exemption a way around the
	// limit (SEC-11). Nil, or false, charges the repository bucket. It is called before the charge and must not
	// block on the forge. An error (the install config could not be read) is a plain retryable failure: nothing is
	// charged, recorded or audited, and the command is delivered again, so a config outage cannot get a command
	// refused or deferred as if it were charged.
	Exempt  func(ctx context.Context, c forge.Comment) (bool, error)
	Handler IssueHandler
}

func (v IssueVerb) validate() error {
	if !validVerbName(v.Name) {
		return fmt.Errorf("loop: issue verb name %q must match [a-z][a-z-]*, at most 32 bytes", v.Name)
	}
	if v.Operation == "" || v.Handler == nil {
		return fmt.Errorf("loop: issue verb %q needs an operation and a handler", v.Name)
	}
	// Control verbs run while halted and skip the fence, so only the verbs that halt and resume may be one (SEC-6).
	if v.Control && v.Operation != authz.OpHalt && v.Operation != authz.OpResume {
		return fmt.Errorf("loop: issue verb %q is a control verb but its operation is not halt or resume", v.Name)
	}
	if v.Exempt != nil && !v.Control {
		return fmt.Errorf("loop: issue verb %q has Exempt without Control", v.Name)
	}
	return nil
}
