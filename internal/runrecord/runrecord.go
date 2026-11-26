// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package runrecord is the cost ledger's vocabulary: one [Record] per launched agent session or CI job execution,
// attributed to a feature, a team and optionally a train, and the [Ledger] that stores them (COST-5).
//
// It is a leaf. It imports only the standard library, so the stores (memrecord, pgstore) and the meter (internal/cost)
// can all depend on it without a cycle.
//
// Records are insert-only. A replayed report is the same record ID: the first write's attribution and time stand,
// and only the source fields (ID, source, source reference, repo, outcome and usage) must match. Team and train
// totals are sums over records, so they reconcile to the run records by construction: for every [Dim], the sum over
// [Ledger.SumBy] equals [Ledger.Sum] of the same [Filter].
package runrecord

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"
)

// Errors.
var (
	// ErrInvalid means a record or filter breaks its invariants.
	ErrInvalid = errors.New("runrecord: invalid")
	// ErrConflict means a record ID was reused with a different source, outcome or usage. Nothing changed.
	ErrConflict = errors.New("runrecord: record ID reused with different content")
	// ErrOverflow means a total would exceed the largest int64.
	ErrOverflow = errors.New("runrecord: total overflows int64")
)

// Source is where a record came from.
type Source string

// Sources.
const (
	SourceSession Source = "session"
	SourceCIJob   Source = "ci-job"
)

// Outcome is how the attempt ended. A failed attempt still cost something and is counted in every total.
type Outcome string

// Outcomes.
const (
	OutcomeSucceeded Outcome = "succeeded"
	OutcomeFailed    Outcome = "failed"
)

// Dim is a dimension SumBy groups by.
type Dim string

// Dimensions.
const (
	DimFeature Dim = "feature"
	DimTeam    Dim = "team"
	DimTrain   Dim = "train"
)

// Bounds on one record's usage.
const (
	MaxTokens     int64 = 1e12
	MaxGPUSeconds int64 = 1e9
	MaxCISeconds  int64 = 35 * 86400
)

// Usage is what one attempt consumed.
type Usage struct {
	Tokens     int64
	GPUSeconds int64
	CISeconds  int64
}

// Add returns u+o, or [ErrOverflow] if any field would pass the largest int64.
func (u Usage) Add(o Usage) (Usage, error) {
	var out Usage
	var err error
	if out.Tokens, err = addChecked(u.Tokens, o.Tokens); err != nil {
		return Usage{}, err
	}
	if out.GPUSeconds, err = addChecked(u.GPUSeconds, o.GPUSeconds); err != nil {
		return Usage{}, err
	}
	if out.CISeconds, err = addChecked(u.CISeconds, o.CISeconds); err != nil {
		return Usage{}, err
	}
	return out, nil
}

func addChecked(a, b int64) (int64, error) {
	if a < 0 || b < 0 {
		return 0, fmt.Errorf("%w: negative operand", ErrInvalid)
	}
	if a > math.MaxInt64-b {
		return 0, ErrOverflow
	}
	return a + b, nil
}

// Totals is the sum of a set of records. Failed is the share of All that came from failed attempts.
type Totals struct {
	All     Usage
	Failed  Usage
	Records int64
}

// AddRecord adds r to t with checked arithmetic.
func (t *Totals) AddRecord(r Record) error {
	all, err := t.All.Add(r.Usage)
	if err != nil {
		return err
	}
	failed := t.Failed
	if r.Outcome == OutcomeFailed {
		if failed, err = t.Failed.Add(r.Usage); err != nil {
			return err
		}
	}
	if t.Records == math.MaxInt64 {
		return ErrOverflow
	}
	t.All, t.Failed = all, failed
	t.Records++
	return nil
}

// Record is one attempt's cost.
//
// A train's total is the sum of the records tagged with that train, and a record has at most one train by
// construction, so no record is counted in two trains. Feature and Train are independent tags: a record may have
// both, either (a train-wide CI run has no feature), but not neither.
type Record struct {
	// ID is 64 lowercase hex digits, a digest of the source (see internal/cost).
	ID        string
	Source    Source
	SourceRef string
	Repo      string
	// Feature is the node ID of the feature's issue. Change is the factory change within it, and needs a Feature.
	Feature      string
	Change       string
	PlanRevision string
	Train        string
	// Team is the quota team charged at record time.
	Team    string
	Role    string
	Outcome Outcome
	// At is UTC, aligned to a microsecond.
	At    time.Time
	Usage Usage
}

var (
	idPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	trainPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	rolePattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// printable reports whether s is between lo and hi bytes of printable non-space ASCII (0x21..0x7e).
func printable(s string, lo, hi int) bool {
	if len(s) < lo || len(s) > hi {
		return false
	}
	for i := range len(s) {
		if s[i] < '!' || s[i] > '~' {
			return false
		}
	}
	return true
}

// Validate checks every invariant. The error wraps [ErrInvalid].
func (r Record) Validate() error {
	switch {
	case !idPattern.MatchString(r.ID):
		return invalidf("id is not 64 lowercase hex digits")
	case r.Source != SourceSession && r.Source != SourceCIJob:
		return invalidf("unknown source")
	case !printable(r.SourceRef, 1, 256):
		return invalidf("source reference is 1 to 256 printable characters without spaces")
	case !printable(r.Repo, 1, 256):
		return invalidf("repo is 1 to 256 printable characters without spaces")
	case !printable(r.Feature, 0, 256):
		return invalidf("feature is at most 256 printable characters without spaces")
	case !printable(r.Change, 0, 256):
		return invalidf("change is at most 256 printable characters without spaces")
	case r.Change != "" && r.Feature == "":
		return invalidf("a change needs a feature")
	case !printable(r.PlanRevision, 0, 128):
		return invalidf("plan revision is at most 128 printable characters without spaces")
	case r.Train != "" && !trainPattern.MatchString(r.Train):
		return invalidf("train does not match %s", trainPattern)
	case !printable(r.Team, 1, 193):
		return invalidf("team is 1 to 193 printable characters without spaces")
	case r.Role != "" && !rolePattern.MatchString(r.Role):
		return invalidf("role does not match %s", rolePattern)
	case r.Feature == "" && r.Train == "":
		return invalidf("a record needs a feature or a train")
	case r.Outcome != OutcomeSucceeded && r.Outcome != OutcomeFailed:
		return invalidf("unknown outcome")
	}
	if err := checkTime("at", r.At, false); err != nil {
		return err
	}
	u := r.Usage
	switch {
	case u.Tokens < 0 || u.GPUSeconds < 0 || u.CISeconds < 0:
		return invalidf("usage is negative")
	case u.Tokens > MaxTokens:
		return invalidf("tokens above %d", MaxTokens)
	case u.GPUSeconds > MaxGPUSeconds:
		return invalidf("GPU seconds above %d", MaxGPUSeconds)
	case u.CISeconds > MaxCISeconds:
		return invalidf("CI seconds above %d", MaxCISeconds)
	case r.Source == SourceSession && u.CISeconds != 0:
		return invalidf("a session has no CI seconds")
	case r.Source == SourceCIJob && (u.Tokens != 0 || u.GPUSeconds != 0):
		return invalidf("a CI job has no tokens or GPU seconds")
	}
	return nil
}

// checkTime requires t in UTC and aligned to a microsecond (the store's resolution). A zero t is an error unless
// zeroOK.
func checkTime(name string, t time.Time, zeroOK bool) error {
	if t.IsZero() {
		if zeroOK {
			return nil
		}
		return invalidf("%s is zero", name)
	}
	if t.Location() != time.UTC {
		return invalidf("%s is not UTC", name)
	}
	if !t.Equal(t.Truncate(time.Microsecond)) {
		return invalidf("%s is not aligned to a microsecond", name)
	}
	return nil
}

// SameSource reports whether o is a replay of r: the same ID, source, source reference, repo, outcome and usage. The
// attribution fields (feature, change, plan revision, train, team, role) and At are not compared, because a replay
// may be attributed differently (a repo moved teams, two features share a merge-group job) and the first write wins.
func (r Record) SameSource(o Record) bool {
	return r.ID == o.ID && r.Source == o.Source && r.SourceRef == o.SourceRef && r.Repo == o.Repo &&
		r.Outcome == o.Outcome && r.Usage == o.Usage
}

// Filter selects records. The set fields are ANDed. From is inclusive and To exclusive, and a zero bound is open. A
// zero Filter selects everything.
type Filter struct {
	Feature      string
	Change       string
	PlanRevision string
	Team         string
	Train        string
	From, To     time.Time
}

// Validate checks the filter. The error wraps [ErrInvalid].
func (f Filter) Validate() error {
	for _, s := range []struct {
		name string
		v    string
		max  int
	}{
		{"feature", f.Feature, 256},
		{"change", f.Change, 256},
		{"plan revision", f.PlanRevision, 128},
		{"team", f.Team, 193},
		{"train", f.Train, 128},
	} {
		if !printable(s.v, 0, s.max) {
			return invalidf("filter %s is at most %d printable characters without spaces", s.name, s.max)
		}
	}
	if f.Change != "" && f.Feature == "" {
		return invalidf("a change filter needs a feature")
	}
	if err := checkTime("from", f.From, true); err != nil {
		return err
	}
	return checkTime("to", f.To, true)
}

// Matches reports whether r is selected. It does not validate.
func (f Filter) Matches(r Record) bool {
	switch {
	case f.Feature != "" && r.Feature != f.Feature,
		f.Change != "" && r.Change != f.Change,
		f.PlanRevision != "" && r.PlanRevision != f.PlanRevision,
		f.Team != "" && r.Team != f.Team,
		f.Train != "" && r.Train != f.Train,
		!f.From.IsZero() && r.At.Before(f.From),
		!f.To.IsZero() && !r.At.Before(f.To):
		return false
	}
	return true
}

// Key returns r's value for d, or an [ErrInvalid] error for a dimension outside the set.
func (d Dim) Key(r Record) (string, error) {
	switch d {
	case DimFeature:
		return r.Feature, nil
	case DimTeam:
		return r.Team, nil
	case DimTrain:
		return r.Train, nil
	}
	return "", invalidf("unknown dimension %q", string(d))
}

// Ledger stores records.
type Ledger interface {
	// Append stores r if its ID is new and returns it with true. If the ID exists and r is a replay of the stored
	// record (SameSource), it returns the STORED record and false: the attribution and At keep their first write. If
	// the ID exists with different source, outcome or usage it returns [ErrConflict] and changes nothing.
	Append(ctx context.Context, r Record) (stored Record, isNew bool, err error)
	// Sum totals the records the filter selects.
	Sum(ctx context.Context, f Filter) (Totals, error)
	// SumBy groups the selected records by a dimension. The key "" holds the records whose field is empty. The sum
	// of the groups equals [Ledger.Sum] of the same filter. A dimension outside the set is [ErrInvalid].
	SumBy(ctx context.Context, f Filter, d Dim) (map[string]Totals, error)
}
