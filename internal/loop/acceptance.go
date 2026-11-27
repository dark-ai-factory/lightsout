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
func AcceptanceSubject(forgeName string, repo forge.RepoID, number int) store.SubjectKey {
	return store.SubjectKey{Forge: forgeName, Repo: string(repo), Type: subjectAcceptance, ID: "n" + strconv.Itoa(number)}
}

// AcceptanceRereader re-reads one feature's acceptance and returns the function the loop runs in its transaction. A
// nil function means nothing to write. A *[RetryError] with Deferred set (a halt) defers the item without counting an
// attempt.
type AcceptanceRereader interface {
	RereadAcceptance(ctx context.Context, repo forge.RepoID, number int) (func(ctx context.Context, tx store.Txn) error, error)
}
