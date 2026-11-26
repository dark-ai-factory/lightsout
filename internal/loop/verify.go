// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Subject types of the verify orchestrator (WI-18).
const (
	subjectPR     = "pr"
	subjectVerify = "verify"
	// verifyRepoID is the ID of a repository's verify subject.
	verifyRepoID = "repo"
)

// PRSubject is the subject whose re-read the verify orchestrator owns for one pull request: type "pr", ID
// "n<number>". The repository is part of the key and the number never changes within it.
func PRSubject(forgeName string, repo forge.RepoID, number int) store.SubjectKey {
	return store.SubjectKey{Forge: forgeName, Repo: string(repo), Type: subjectPR, ID: "n" + strconv.Itoa(number)}
}

// VerifySubject is the repository-wide verify subject: type "verify", ID "repo". Check, job, run, merge-group and ref
// events all coalesce into it, and its re-read is the repository pass that wakes the pull requests.
func VerifySubject(forgeName string, repo forge.RepoID) store.SubjectKey {
	return store.SubjectKey{Forge: forgeName, Repo: string(repo), Type: subjectVerify, ID: verifyRepoID}
}

// VerifyRereader re-reads a pull request, and the repository, for the verify orchestrator. Each returns the function
// the loop runs in its transaction; a nil function means nothing to write.
type VerifyRereader interface {
	RereadPullRequest(ctx context.Context, repo forge.RepoID, number int) (func(ctx context.Context, tx store.Txn) error, error)
	RereadRepo(ctx context.Context, repo forge.RepoID) (func(ctx context.Context, tx store.Txn) error, error)
}

// canonicalNumber parses a pull request number a hint carries. ok is false for an absent, zero or non-canonical one.
func canonicalNumber(s string) (int, bool) {
	if !issueNumber(s) {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n > 0
}
