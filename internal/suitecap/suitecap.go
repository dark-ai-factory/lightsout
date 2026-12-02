// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package suitecap holds a holdout suite's revision limit: the owner's raises on top of [holdout.BaseRevisionLimit]
// (PIP-15, INT-9, P6).
//
// The limit lives in its own row of the store, keyed by a hash of the suite, apart from the feature's acceptance row,
// so the holdout store reads it without a lock and the raise never touches the feature's state. A raise only
// increases the limit, so a stale read can only refuse a revision, never admit one too many. [Limits] is the
// [holdout.RevisionLimits] the holdout store reads; the acceptance Raiser writes it with [Get], [State.Raised] and
// [Put] inside the transaction that authorizes the raise.
package suitecap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

const (
	payloadVersion = 1

	domainRow      = "lightsout/suitecap/row/v1\n"
	domainRevision = "lightsout/suitecap/revision/v1\n"
	domainNever    = "lightsout/suitecap/revision-never/v1\n"
)

// ErrRaiseCeiling means the suite is already at [holdout.MaxRevisions], which no raise passes.
var ErrRaiseCeiling = errors.New("suitecap: the suite is at the revision ceiling")

// Raise is one owner raise, kept for the record. The audit log holds the authoritative entry.
type Raise struct {
	DecisionID string `json:"decision_id"`
	GrantSeq   uint64 `json:"grant_seq"`
	From       int    `json:"from"`
	To         int    `json:"to"`
	At         string `json:"at"`
}

// State is a suite's limit and the raises that produced it.
type State struct {
	Limit  int
	Raises []Raise
}

// Base is the state of a suite no one has raised.
func Base() State { return State{Limit: holdout.BaseRevisionLimit} }

type row struct {
	V      int     `json:"v"`
	Repo   string  `json:"repo"`
	Issue  int     `json:"issue"`
	Limit  int     `json:"limit"`
	Raises []Raise `json:"raises"`
}

// RowID is the ID of the suite's row. It is a digest, so the 256-byte repository ID and any issue number fit
// [store.MaxKeyBytes].
func RowID(s holdout.SuiteID) string {
	var b strings.Builder
	b.WriteString(domainRow)
	lp(&b, string(s.Repo))
	lp(&b, strconv.Itoa(s.Issue))
	sum := sha256.Sum256([]byte(b.String()))
	return "cap:" + hex.EncodeToString(sum[:])
}

// Revision is the revision an owner's raise names: 64 hex digits of a digest of the feature node, the suite and the
// limit the suite holds. It is public data only. A raise changes the limit, so a command for an earlier limit is
// stale (SEC-10, NFR-5).
func Revision(node string, suite holdout.SuiteID, limit int) string {
	var b strings.Builder
	b.WriteString(domainRevision)
	lp(&b, node)
	lp(&b, string(suite.Repo))
	lp(&b, strconv.Itoa(suite.Issue))
	lp(&b, strconv.Itoa(limit))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// DifferentRevision is a revision that is not claimed. A raise that does not stand is checked against it, so the
// check fails as stale whatever the command carries: the real revision is derivable from public data and must never
// be the one a grant is made for when there is nothing to raise.
func DifferentRevision(node, claimed string) string {
	for i := 0; ; i++ {
		var b strings.Builder
		b.WriteString(domainNever)
		lp(&b, node)
		lp(&b, strconv.Itoa(i))
		sum := sha256.Sum256([]byte(b.String()))
		if r := hex.EncodeToString(sum[:]); r != claimed {
			return r
		}
	}
}

func lp(b *strings.Builder, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	b.Write(n[:])
	b.WriteString(s)
}

// Get reads the suite's state, without a lock. A suite with no row has the base limit and version 0.
func Get(ctx context.Context, tx store.Txn, suite holdout.SuiteID) (State, store.Version, error) {
	r, err := tx.Get(ctx, store.KindAcceptance, RowID(suite))
	if errors.Is(err, store.ErrNotFound) {
		return Base(), 0, nil
	}
	if err != nil {
		return State{}, 0, fmt.Errorf("get suite cap row: %w", err)
	}
	st, err := decode(r, suite)
	if err != nil {
		return State{}, 0, err
	}
	return st, r.Version, nil
}

// Raised returns the state after one raise by [holdout.RevisionRaiseStep], made under the grant of decisionID and
// seq at time at. It refuses a suite at [holdout.MaxRevisions] with [ErrRaiseCeiling].
func (s State) Raised(decisionID string, seq uint64, at time.Time) (State, error) {
	if s.Limit+holdout.RevisionRaiseStep > holdout.MaxRevisions {
		return State{}, ErrRaiseCeiling
	}
	next := State{Limit: s.Limit + holdout.RevisionRaiseStep, Raises: append(append([]Raise(nil), s.Raises...), Raise{
		DecisionID: decisionID, GrantSeq: seq, From: s.Limit, To: s.Limit + holdout.RevisionRaiseStep,
		At: at.UTC().Format(time.RFC3339Nano),
	})}
	return next, nil
}

// Put writes st for suite. held is the version Get returned: 0 creates the row, anything else replaces exactly that
// version, so two raises that read the same state cannot both commit (the loser gets [store.ErrConflict]).
func Put(ctx context.Context, tx store.Txn, suite holdout.SuiteID, st State, held store.Version) error {
	if err := validate(st, suite); err != nil {
		return err
	}
	raw, err := json.Marshal(row{V: payloadVersion, Repo: string(suite.Repo), Issue: suite.Issue, Limit: st.Limit, Raises: st.Raises})
	if err != nil {
		return fmt.Errorf("encode suite cap row: %w", err)
	}
	r := store.Row{Kind: store.KindAcceptance, ID: RowID(suite), Repo: string(suite.Repo), SchemaVersion: payloadVersion, Payload: raw}
	if _, err = tx.Put(ctx, r, held, ""); err != nil {
		return fmt.Errorf("put suite cap row: %w", err)
	}
	return nil
}

func decode(r store.Row, suite holdout.SuiteID) (State, error) {
	var p row
	dec := json.NewDecoder(bytes.NewReader(r.Payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return State{}, fmt.Errorf("suite cap row %s payload: %w", r.ID, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return State{}, fmt.Errorf("suite cap row %s payload: trailing data", r.ID)
	}
	if p.V != payloadVersion {
		return State{}, fmt.Errorf("suite cap row %s: payload version %d", r.ID, p.V)
	}
	if r.Repo != string(suite.Repo) || p.Repo != string(suite.Repo) || p.Issue != suite.Issue {
		return State{}, fmt.Errorf("suite cap row %s names another suite", r.ID)
	}
	st := State{Limit: p.Limit, Raises: p.Raises}
	if err := validate(st, suite); err != nil {
		return State{}, fmt.Errorf("suite cap row %s: %w", r.ID, err)
	}
	return st, nil
}

// validate checks that the limit is the base plus the recorded raises, step by step, within the ceiling.
func validate(st State, suite holdout.SuiteID) error {
	if suite.Repo == "" || suite.Issue <= 0 {
		return errors.New("suitecap: invalid suite")
	}
	if st.Limit != holdout.BaseRevisionLimit+len(st.Raises)*holdout.RevisionRaiseStep || st.Limit > holdout.MaxRevisions {
		return fmt.Errorf("limit %d does not match %d raises", st.Limit, len(st.Raises))
	}
	for i, r := range st.Raises {
		from := holdout.BaseRevisionLimit + i*holdout.RevisionRaiseStep
		if r.From != from || r.To != from+holdout.RevisionRaiseStep {
			return fmt.Errorf("raise %d runs from %d to %d", i, r.From, r.To)
		}
		if _, err := time.Parse(time.RFC3339Nano, r.At); err != nil {
			return fmt.Errorf("raise %d time: %w", i, err)
		}
	}
	return nil
}

// Limits reads suites' limits from the store. It implements [holdout.RevisionLimits].
type Limits struct{ store store.Store }

var _ holdout.RevisionLimits = (*Limits)(nil)

// NewLimits returns the limits reader over s.
func NewLimits(s store.Store) (*Limits, error) {
	if s == nil {
		return nil, errors.New("suitecap: nil store")
	}
	return &Limits{store: s}, nil
}

// Limit returns the suite's current limit, read without a lock in a transaction of its own. A row that fails
// validation is an error, never a lower or higher limit.
func (l *Limits) Limit(ctx context.Context, suite holdout.SuiteID) (int, error) {
	limit := holdout.BaseRevisionLimit
	err := l.store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		st, _, gerr := Get(ctx, tx, suite)
		limit = st.Limit
		return gerr
	})
	if err != nil {
		return 0, fmt.Errorf("read revision limit: %w", err)
	}
	return limit, nil
}
