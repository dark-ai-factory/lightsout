// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// subjectTrain is the subject type of a repository's Union trains (WI-26, PIP-11).
const subjectTrain = "train"

// trainSubjectID is the ID of the one train subject of a repository: the schedule is per repository.
const trainSubjectID = "repo"

// TrainSubject is the subject whose re-read the Union scheduler owns for one repository: type "train", ID "repo".
func TrainSubject(forgeName string, repo forge.RepoID) store.SubjectKey {
	return store.SubjectKey{Forge: forgeName, Repo: string(repo), Type: subjectTrain, ID: trainSubjectID}
}

// TrainRereader re-reads a repository's Union schedule and returns the function the loop runs in its transaction. A
// nil function means nothing to write. A *[RetryError] with Deferred set (a halt, a full pending queue) defers the
// item without counting an attempt.
type TrainRereader interface {
	RereadTrain(ctx context.Context, repo forge.RepoID) (func(ctx context.Context, tx store.Txn) error, error)
}
