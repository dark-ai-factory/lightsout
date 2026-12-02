// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// CheckStorable reports whether a durable backend can store st faithfully, so a read after a commit returns exactly
// what was written (NFR-4). A violation wraps [ErrInvalid] and names only the kind of problem, never a value.
//
// It refuses: an invalid suite; nil records; a record whose Revision differs from its map key; file bytes inside a
// revision record; a Status or Verdict outside the defined constants; false values in a Disclosed set; attempt
// numbers that are not positive and strictly increasing; a release that is not a defined cause, lacks its time, comes
// with an outcome or an abandonment, or sits on an unopened attempt for any cause but pins; a Session, ReportBy, abandonment or outcome on an attempt
// that was never opened; any string with invalid UTF-8 or a NUL byte, which PostgreSQL text cannot hold (File.Bytes
// are exempt); more than [MaxRevisions] revisions; an issue node longer than 256 bytes; a revision whose metadata is over [MaxMetadataBytes]; any time outside years 1..9999 or with sub-microsecond precision; and an issue number or attempt number above
// math.MaxInt32, which the integer columns cannot hold.
func CheckStorable(suite SuiteID, st *State) error {
	c := storableCheck{}
	if !suite.valid() || !c.text(string(suite.Repo)) {
		return invalidf("unstorable suite")
	}
	if suite.Issue > math.MaxInt32 {
		c.fail("integer range")
	}
	c.text(string(st.Head))
	if c.text(st.IssueNode) && len(st.IssueNode) > maxFieldBytes {
		c.fail("issue node too long")
	}
	c.texts(st.LastReject)
	c.set(st.Disclosed)
	if len(st.Revisions) > MaxRevisions {
		c.fail("too many revisions")
	}
	for key, rec := range st.Revisions {
		c.text(string(key))
		if rec == nil {
			return invalidf("unstorable state: nil revision record")
		}
		c.revision(key, rec)
	}
	for key, run := range st.Runs {
		c.text(key)
		if run == nil {
			return invalidf("unstorable state: nil run")
		}
		c.run(run)
	}
	return c.err
}

// CheckStorableFiles reports whether files can be stored as blobs, before any backend statement runs, so every
// backend agrees. There are at most [MaxFiles] of them; each is at most [MaxFileBytes] and all together at most
// [MaxBundleBytes]; each path is at most [MaxPathBytes] and, like the kind, text PostgreSQL can hold; each kind is
// [KindTest], [KindFixture] or [KindAssertion]. A violation wraps [ErrInvalid] and names no value.
func CheckStorableFiles(files []File) error {
	if len(files) > MaxFiles {
		return invalidf("unstorable files: more than %d", MaxFiles)
	}
	c := storableCheck{}
	total := 0
	for i := range files {
		f := &files[i]
		if len(f.Bytes) > MaxFileBytes {
			return invalidf("unstorable files: a file is larger than %d bytes", MaxFileBytes)
		}
		total += len(f.Bytes)
		if total > MaxBundleBytes {
			return invalidf("unstorable files: larger than %d bytes in all", MaxBundleBytes)
		}
		if len(f.Path) > MaxPathBytes {
			return invalidf("unstorable files: a path is longer than %d bytes", MaxPathBytes)
		}
		switch f.Kind {
		case KindTest, KindFixture, KindAssertion:
		default:
			c.fail("file kind")
		}
		c.text(f.Path)
		c.text(string(f.Kind))
	}
	return c.err
}

// storableCheck records the first problem it finds.
type storableCheck struct{ err error }

func (c *storableCheck) fail(kind string) {
	if c.err == nil {
		c.err = invalidf("unstorable state: %s", kind)
	}
}

// text records a failure for invalid UTF-8 or a NUL and reports whether s is fine.
func (c *storableCheck) text(s string) bool {
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		c.fail("text")
		return false
	}
	return true
}

func (c *storableCheck) texts(ss []string) {
	for _, s := range ss {
		c.text(s)
	}
}

func (c *storableCheck) set(m map[string]bool) {
	for k, v := range m {
		c.text(k)
		if !v {
			c.fail("disclosed set holds a false value")
		}
	}
}

func (c *storableCheck) time(t time.Time) {
	if t.IsZero() {
		return
	}
	if y := t.UTC().Year(); y < 1 || y > 9999 || t.Nanosecond()%1000 != 0 {
		c.fail("time")
	}
}

func (c *storableCheck) author(a Author) {
	c.text(a.Principal)
	c.text(a.Session)
}

func (c *storableCheck) revision(key Revision, r *RevisionRecord) {
	if r.Revision != key {
		c.fail("revision record does not match its key")
	}
	c.text(string(r.Revision))
	if r.metadataBytes() > MaxMetadataBytes {
		c.fail("revision metadata too large")
	}
	b := &r.Bundle
	if len(b.Files) > 0 {
		c.fail("file bytes inside a revision record")
	}
	c.text(string(b.Suite.Repo))
	c.text(string(b.Parent))
	c.text(b.IntentRevision)
	for _, s := range b.Scenarios {
		c.text(s.ScenarioID)
		c.text(s.Layer)
		c.text(s.Entry)
		c.texts(s.Private)
	}
	if b.Correction != nil {
		c.text(string(b.Correction.Replaces))
		c.text(b.Correction.FailedRun)
		c.text(b.Correction.Reason)
	}
	for _, f := range r.Files {
		c.text(f.Path)
		c.text(string(f.Kind))
		c.text(f.SHA256)
	}
	switch r.Status {
	case StatusProposed, StatusActive, StatusRejected, StatusStale, StatusFrozen, StatusSuperseded:
	default:
		c.fail("status")
	}
	c.author(r.Author)
	c.time(r.ProposedAt)
	if rv := r.Review; rv != nil {
		if rv.Verdict != VerdictApprove && rv.Verdict != VerdictReject {
			c.fail("verdict")
		}
		c.author(rv.Reviewer)
		c.text(rv.IntentRevision)
		c.texts(rv.Mismatched)
		c.text(rv.Reason)
		c.time(rv.At)
	}
	if at := r.Attestation; at != nil {
		c.author(at.Reviewer)
		c.set(at.Disclosed)
		c.time(at.At)
	}
}

func (c *storableCheck) run(run *RunState) {
	rr := run.Record
	if !rr.Suite.valid() {
		if rr.Suite.Issue > math.MaxInt32 {
			c.fail("integer range")
		}
		c.fail("unstorable suite")
	}
	c.text(rr.RunID)
	c.text(string(rr.Suite.Repo))
	c.text(string(rr.SuiteRevision))
	c.text(rr.IntentRevision)
	c.text(rr.CandidateSHA)
	c.text(rr.ArtifactDigest)
	c.text(rr.SwitchConfigDigest)
	c.text(rr.SwitchKey)
	c.text(rr.SwitchConfig)
	c.text(rr.Assignment)
	last := 0
	for i := range run.Attempts {
		a := &run.Attempts[i]
		if a.Number <= 0 || a.Number <= last {
			c.fail("attempt numbers")
		}
		if a.Number > math.MaxInt32 {
			c.fail("integer range")
		}
		last = a.Number
		c.text(a.Assignment)
		c.text(a.Session)
		c.time(a.ExpiresAt)
		c.time(a.ReportBy)
		c.time(a.ReleasedAt)
		c.release(a)
		if !a.Opened && (a.Session != "" || !a.ReportBy.IsZero() || a.Abandoned || a.Outcome != nil) {
			c.fail("attempt state without an opening")
		}
		if a.Outcome != nil {
			c.texts(a.Outcome.FailedScenarios)
			c.symptoms(a.Outcome)
		}
	}
}

// release checks an attempt's early release (PIP-15, P6): a defined cause set together with its time, never with an
// outcome or an abandonment, and on an unopened attempt only for cause pins.
func (c *storableCheck) release(a *AttemptState) {
	if a.Released == "" {
		if !a.ReleasedAt.IsZero() {
			c.fail("attempt release time without a cause")
		}
		return
	}
	switch {
	case !a.Released.Valid():
		c.fail("attempt release cause")
	case a.ReleasedAt.IsZero():
		c.fail("attempt release without a time")
	case a.Outcome != nil || a.Abandoned:
		c.fail("attempt released and settled")
	case !a.Opened && a.Released != ReleasePins:
		c.fail("attempt released without an opening")
	case a.Opened && a.Released == ReleasePins:
		c.fail("pins release on an opened attempt")
	}
}

// symptoms checks an outcome's public symptoms (PIP-15). A pass has none. Every key is a failed scenario and every
// value a defined symptom. A failure with no symptoms is the legacy shape and stays storable, so a suite with
// failures recorded before migration 0012 can still be updated; a failure that names some but not all of its
// failed scenarios is not.
func (c *storableCheck) symptoms(o *Outcome) {
	if len(o.Symptoms) == 0 {
		return
	}
	if o.Passed || len(o.Symptoms) != len(o.FailedScenarios) {
		c.fail("outcome symptoms")
		return
	}
	for id, sy := range o.Symptoms {
		if !sy.Valid() || !slices.Contains(o.FailedScenarios, id) {
			c.fail("outcome symptoms")
			return
		}
	}
}
