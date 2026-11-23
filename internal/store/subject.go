// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"strings"
)

// Size bounds of a [SubjectKey]'s parts. They keep "reread/<key>/<n>" inside [MaxKeyBytes].
const (
	maxSubjectForge = 32
	maxSubjectRepo  = 32
	maxSubjectType  = 32
	maxSubjectID    = 80
)

// SubjectKey names one thing the event loop keeps a durable re-read schedule for: a comment, an issue, a pull
// request, and so on, on one forge. ID is the forge's stable numeric or node ID of the object, never a number a
// transfer can change. Repo is the repository ID the event named, or empty for an installation-level event.
type SubjectKey struct {
	Forge string `json:"forge"`
	Repo  string `json:"repo"`
	Type  string `json:"type"`
	ID    string `json:"id"`
}

// String is "forge/repo/type/id". No part may contain '/', so the string is unambiguous.
func (k SubjectKey) String() string { return k.Forge + "/" + k.Repo + "/" + k.Type + "/" + k.ID }

// Validate checks the key. The error wraps [ErrInvalid].
func (k SubjectKey) Validate() error {
	for _, p := range []struct {
		name, v  string
		max      int
		optional bool
	}{
		{"subject forge", k.Forge, maxSubjectForge, false},
		{"subject repo", k.Repo, maxSubjectRepo, true},
		{"subject type", k.Type, maxSubjectType, false},
		{"subject id", k.ID, maxSubjectID, false},
	} {
		if p.v == "" && p.optional {
			continue
		}
		if p.v == "" || len(p.v) > p.max || strings.Trim(p.v, subjectChars) != "" {
			return invalidf("%s must be 1..%d bytes of [A-Za-z0-9._:-]", p.name, p.max)
		}
	}
	return nil
}

const subjectChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._:-"

// Subject is the durable scheduling state of one [SubjectKey]. It makes coalescing safe: a delivery that is
// deduplicated into an outstanding re-read still bumps Wanted, so the re-read that is running knows another one is
// still needed. Wanted counts requests, Done is the last request count a finished re-read covered, and a subject is
// dirty while Wanted > Done.
//
// Allocated counts the re-read work items ever created for the subject. It never decreases, so the keys derived
// from it are never reused for the life of the installation.
type Subject struct {
	Key SubjectKey
	// Version is the compare-and-swap counter. It is set on read and ignored by [Txn.PutSubject], which takes the
	// expected version separately.
	Version   Version
	Wanted    int64
	Done      int64
	Allocated int64
	// Outstanding is the work key of the re-read that is queued or running, or empty if there is none.
	Outstanding string
}

// Dirty reports whether a re-read is still needed.
func (s Subject) Dirty() bool { return s.Wanted > s.Done }

// Validate checks the subject's own invariants. The error wraps [ErrInvalid].
func (s Subject) Validate() error {
	if err := s.Key.Validate(); err != nil {
		return err
	}
	if s.Done < 0 || s.Done > s.Wanted || s.Allocated < 0 {
		return invalidf("subject counters wanted=%d done=%d allocated=%d", s.Wanted, s.Done, s.Allocated)
	}
	if s.Outstanding != "" {
		if err := checkKey("subject outstanding key", s.Outstanding); err != nil {
			return err
		}
	}
	return nil
}

// monotone reports whether next only moves the counters forward from s.
func (s Subject) monotone(next Subject) bool {
	return next.Wanted >= s.Wanted && next.Done >= s.Done && next.Allocated >= s.Allocated
}

// CheckSubjectUpdate validates next as an update of have: the counters must not move backwards, so a stale
// writer cannot lose a wanted increment or reuse a work key. The error wraps [ErrInvalid]. Stores call it.
func CheckSubjectUpdate(have, next Subject) error {
	if err := next.Validate(); err != nil {
		return err
	}
	if !have.monotone(next) {
		return invalidf("subject counters moved backwards")
	}
	return nil
}

// ValidateSubjectLimit checks the limit of a dirty-subject scan. The error wraps [ErrInvalid].
func ValidateSubjectLimit(limit int) error {
	if limit < 1 || limit > 1000 {
		return invalidf("subject scan limit %d, want 1..1000", limit)
	}
	return nil
}
