// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// subjectAcceptance is the subject type of a feature's acceptance (WI-24, PIP-3).
const subjectAcceptance = "acceptance"

// AcceptanceSubject is the subject whose re-read the acceptance scheduler owns for one feature issue: type
// "acceptance", ID "n<number>". The repository is part of the key and the number never changes within it.
//
// Subject order (NFR-5, P6). A re-read always takes its own subject first (Events settles it before running the act).
// After that, every transaction that takes more than one subject (today Events.handleEvent for an issue event and
// verify's repository pass applyRepo) takes the others in this order: pull request subjects, then issue subjects, then
// acceptance subjects, each group in ascending number. The rule is not yet global: verify's pull request re-read can still take the verify subject or other pull request subjects after its
// own, and a resulting deadlock (40P01) is retried through store.ErrRetry.
func AcceptanceSubject(forgeName string, repo forge.RepoID, number int) store.SubjectKey {
	return store.SubjectKey{Forge: forgeName, Repo: string(repo), Type: subjectAcceptance, ID: "n" + strconv.Itoa(number)}
}

// AcceptanceRereader re-reads one feature's acceptance and returns the function the loop runs in its transaction. A
// nil function means nothing to write. A *[RetryError] with Deferred set (a halt) defers the item without counting an
// attempt.
type AcceptanceRereader interface {
	RereadAcceptance(ctx context.Context, repo forge.RepoID, number int) (func(ctx context.Context, tx store.Txn) error, error)
}
