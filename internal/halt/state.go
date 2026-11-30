// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/elliott-davis/lightsout/internal/store"
)

const schemaVersion = 1

// State is the decoded halt state.
type State struct {
	// Epoch is 64 lowercase hex digits, random, fixed when the row is created.
	Epoch string
	// Generation counts transitions. It is odd exactly when the installation is halted.
	Generation uint64
	Halted     bool
	// By is "<forge>:<id>" of the admin who made the last transition, "" before the first.
	By string
	// Decision is the decision ID of the last transition.
	Decision string
	// At is when the last transition committed.
	At time.Time
	// InstallRevision is the install config revision the last transition was authorized against.
	InstallRevision string
	// Notice is the control-issue comment that announces the current revision.
	Notice Notice
}

// Notice records the comment that announces a revision on the control issue.
type Notice struct {
	Revision string
	Comment  string
}

// payload is the v1 row payload. It is decoded strictly: an unknown or duplicate member is [ErrState].
type payload struct {
	Version         int           `json:"v"`
	Epoch           string        `json:"epoch"`
	Generation      uint64        `json:"generation"`
	Halted          bool          `json:"halted"`
	By              string        `json:"by"`
	Decision        string        `json:"decision"`
	At              time.Time     `json:"at"`
	InstallRevision string        `json:"installRevision"`
	Notice          noticePayload `json:"notice"`
}

type noticePayload struct {
	Revision string `json:"revision"`
	Comment  string `json:"comment"`
}

func encode(s State) ([]byte, error) {
	return json.Marshal(payload{
		Version: schemaVersion, Epoch: s.Epoch, Generation: s.Generation, Halted: s.Halted, By: s.By,
		Decision: s.Decision, At: s.At.UTC(), InstallRevision: s.InstallRevision,
		Notice: noticePayload{Revision: s.Notice.Revision, Comment: s.Notice.Comment},
	})
}

// row builds the store row of s. approved is the revision the transition was granted for, "" for the first row.
func row(installID string, s State, approved string, version store.Version) (store.Row, error) {
	rev, err := Revision(installID, s.Epoch, s.Generation)
	if err != nil {
		return store.Row{}, err
	}
	raw, err := encode(s)
	if err != nil {
		return store.Row{}, fmt.Errorf("encode halt state: %w", err)
	}
	return store.Row{
		Kind: store.KindHalt, ID: installID, Repo: installID, Version: version, CurrentRevision: rev,
		ApprovedRevision: approved, SchemaVersion: schemaVersion, Payload: raw,
	}, nil
}

func decode(installID string, r store.Row) (State, error) {
	if r.Kind != store.KindHalt || r.ID != installID || r.Repo != installID || r.SchemaVersion != schemaVersion {
		return State{}, fmt.Errorf("%w: row identity", ErrState)
	}
	var p payload
	if err := json.Unmarshal(r.Payload, &p, json.RejectUnknownMembers(true)); err != nil {
		return State{}, fmt.Errorf("%w: payload does not decode", ErrState)
	}
	switch {
	case p.Version != schemaVersion:
		return State{}, fmt.Errorf("%w: payload version %d", ErrState, p.Version)
	case !isHex64(p.Epoch):
		return State{}, fmt.Errorf("%w: epoch", ErrState)
	case p.Halted != (p.Generation%2 == 1):
		return State{}, fmt.Errorf("%w: generation parity", ErrState)
	case p.Notice.Revision != "" && !isHex64(p.Notice.Revision):
		return State{}, fmt.Errorf("%w: notice revision", ErrState)
	}
	want, err := Revision(installID, p.Epoch, p.Generation)
	if err != nil || r.CurrentRevision != want {
		return State{}, fmt.Errorf("%w: revision", ErrState)
	}
	return State{
		Epoch: p.Epoch, Generation: p.Generation, Halted: p.Halted, By: p.By, Decision: p.Decision, At: p.At,
		InstallRevision: p.InstallRevision, Notice: Notice{Revision: p.Notice.Revision, Comment: p.Notice.Comment},
	}, nil
}

// Load reads and checks the installation's halt state in tx. A missing row is [ErrNoState]; a row that does not
// decode strictly or breaks an invariant is [ErrState]. The returned row carries the version and revision a
// compare-and-swap needs.
func Load(ctx context.Context, tx store.Txn, installID string) (State, store.Row, error) {
	return load(ctx, tx.Get, installID)
}

// loadShared is [Load] with a shared lock on the row, held until tx ends. A halt transition waits for every
// transaction that read the state this way, which is what makes the fence a barrier (SEC-6).
func loadShared(ctx context.Context, r store.SharedReader, installID string) (State, store.Row, error) {
	return load(ctx, r.GetForShare, installID)
}

// loadForUpdate is [Load] with an exclusive lock, for the transition, which takes the row's lock before it writes
// anything else so that it orders its locks like the shared readers.
func loadForUpdate(ctx context.Context, tx store.Txn, installID string) (State, store.Row, error) {
	return load(ctx, tx.GetForUpdate, installID)
}

func load(ctx context.Context, get func(context.Context, store.Kind, string) (store.Row, error), installID string) (State, store.Row, error) {
	r, err := get(ctx, store.KindHalt, installID)
	if errors.Is(err, store.ErrNotFound) {
		return State{}, store.Row{}, ErrNoState
	}
	if err != nil {
		return State{}, store.Row{}, fmt.Errorf("get halt row: %w", err)
	}
	s, err := decode(installID, r)
	if err != nil {
		return State{}, store.Row{}, err
	}
	return s, r, nil
}
