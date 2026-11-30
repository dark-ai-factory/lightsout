// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt

import (
	"context"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/store"
)

// Fencer stops what runs on its own while the installation is halted, such as the agent sessions a scheduler owns.
// Fence is called repeatedly while halted, so it must be idempotent, and it must not call the forge.
type Fencer interface {
	Fence(ctx context.Context) error
}

// Gate answers whether the installation is halted, from the store row. It satisfies the loop's fence and the quota
// scheduler's. Every method fails closed: a missing or corrupt row is an error, never "running".
type Gate struct {
	st        store.Store
	installID string
}

// NewGate returns the gate of installID's halt state.
func NewGate(st store.Store, installID string) *Gate { return &Gate{st: st, installID: installID} }

// Halted reads the halt state inside tx and keeps the row share-locked until tx ends. On PostgreSQL a halt
// transition therefore waits for every transaction that read "running" here to finish, so once a halt commits no
// fenced transaction that read "running" is still open (SEC-6).
func (g *Gate) Halted(ctx context.Context, tx store.Txn) (bool, error) {
	return g.HaltedShared(ctx, tx)
}

// HaltedShared is [Gate.Halted] for a transaction that is not a [store.Txn], such as the holdout backend's write
// transaction. It has the same share-lock barrier: the row stays locked until r's transaction ends (SEC-6).
func (g *Gate) HaltedShared(ctx context.Context, r store.SharedReader) (bool, error) {
	s, _, err := loadShared(ctx, r, g.installID)
	if err != nil {
		return false, err
	}
	return s.Halted, nil
}

// HaltedNow reads the halt state in a transaction of its own.
func (g *Gate) HaltedNow(ctx context.Context) (bool, error) {
	var halted bool
	err := g.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var err error
		halted, err = g.Halted(ctx, tx)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("read halt state: %w", err)
	}
	return halted, nil
}

// StateNow reads the halt state in a transaction of its own and returns whether it is halted with the revision of the
// state row, which changes on every transition. [Verifier.RevokeHalted] keys its pacing on the revision (SEC-6).
func (g *Gate) StateNow(ctx context.Context) (bool, string, error) {
	var halted bool
	var rev string
	err := g.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		s, row, err := loadShared(ctx, tx, g.installID)
		if err != nil {
			return err
		}
		halted, rev = s.Halted, row.CurrentRevision
		return nil
	})
	if err != nil {
		return false, "", fmt.Errorf("read halt state: %w", err)
	}
	return halted, rev, nil
}

// Check returns [ErrHalted] while the installation is halted, and the read's error when the state cannot be read.
func (g *Gate) Check(ctx context.Context) error {
	halted, err := g.HaltedNow(ctx)
	if err != nil {
		return err
	}
	if halted {
		return ErrHalted
	}
	return nil
}
