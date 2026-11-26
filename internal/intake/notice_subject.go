// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Person is a person as the forge's stable ID, never a login.
type Person struct {
	Forge string
	ID    string
}

// NoticeSubject is who a cost notice is about (COST-1): the issue's bound ideator and the paths of its approved
// classification, from which the code owners are resolved. It is read from the issue row alone, so it exists before
// any feature row does.
type NoticeSubject struct {
	// Current is true when the issue row is bound to the issue as it lives now (same repository and number). A
	// transferred issue is not Current until intake adopts it, and then its Ideator and Paths are empty.
	Current bool
	// Ideator is nil when no ideator is bound.
	Ideator *Person
	Paths   []string
}

// NoticeSubject returns a deep copy of the ideator and the classification paths of the issue, read in one
// transaction. An issue without a row is [store.ErrNotFound] (wrapped). The row is checked against the issue as it
// lives now: a row of another repository or number (a transferred issue) yields an empty subject (SEC-10).
func (s *Service) NoticeSubject(ctx context.Context, issue forge.Issue) (NoticeSubject, error) {
	var out NoticeSubject
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		out = NoticeSubject{}
		row, err := tx.Get(ctx, store.KindIssue, issue.NodeID)
		if err != nil {
			return fmt.Errorf("get issue row: %w", err)
		}
		st, err := decodeRow(row)
		if err != nil {
			return err
		}
		if st.Ident != identOf(issue) {
			return nil
		}
		out.Current = true
		if p := st.Ideator; p != nil {
			out.Ideator = &Person{Forge: p.Forge, ID: p.ID}
		}
		if c := st.Classification; c != nil {
			out.Paths = slices.Clone(c.Paths)
		}
		return nil
	})
	return out, err
}
