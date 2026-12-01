// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore_test

import (
	"errors"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// switchPins returns the pins a faithful job claims for run-1, with the key replaced.
func switchPins(rev holdout.Revision, key string) holdout.JobPins {
	run := hoRun(rev)
	return holdout.JobPins{
		Repo: hoRepo, Issue: 7, CandidateSHA: run.CandidateSHA, ArtifactDigest: run.ArtifactDigest,
		SwitchConfigDigest: run.SwitchConfigDigest, SwitchKey: key,
	}
}

// TestHoldoutPG_SwitchKeyAndConfigRoundTrip: the switch key and the canonical config are stored with the run and read
// back across a restart, and a retry grant with another key or config conflicts (PIP-3, NFR-4).
func TestHoldoutPG_SwitchKeyAndConfigRoundTrip(t *testing.T) { // PIP-3, NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, "a")
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	e.restart()
	err := e.st.Holdouts().View(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
		got := st.Runs["run-1"].Record
		if got.SwitchKey != hoSwitchKey || got.SwitchConfig != hoSwitchConfig {
			t.Errorf("stored key %q config %q, want %q %q", got.SwitchKey, got.SwitchConfig, hoSwitchKey, hoSwitchConfig)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*holdout.RunRecord){
		"key":    func(r *holdout.RunRecord) { r.SwitchKey = "feature-b" },
		"config": func(r *holdout.RunRecord) { r.SwitchConfig = `{"v":2}` },
	} {
		rr := hoRun(rev)
		rr.Assignment = "asg-" + name
		mut(&rr)
		if _, err := e.hs.IssueGrant(t.Context(), "scheduler", rr); !errors.Is(err, holdout.ErrConflict) {
			t.Errorf("retry with another %s: %v, want ErrConflict", name, err)
		}
	}
}

// TestHoldoutPG_OpenPinnedSwitchKeyRefused: a job naming another key, or none, is denied as pins and never opened
// (SEC-10, PIP-15).
func TestHoldoutPG_OpenPinnedSwitchKeyRefused(t *testing.T) { // WI-24cj, SEC-10, PIP-15
	baseURL(t)
	for name, key := range map[string]string{"swapped": "feature-b", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			e := newHoEnv(t, nil)
			rev := e.active(7, "a")
			if _, err := e.grant(rev); err != nil {
				t.Fatal(err)
			}
			rd, err := e.hs.OpenPinned(t.Context(), "runner:asg-1", "run-1", 1, switchPins(rev, key))
			if err != holdout.ErrDenied { //nolint:errorlint // identity is the point: the bare sentinel
				t.Fatalf("OpenPinned = %v, want the bare ErrDenied", err)
			}
			if rd != nil {
				t.Error("a reader came back with the denial")
			}
			e.assertReleased(rev, holdout.ReleasePins, false, "holdout.released")
			if got := e.denialReasons("holdout.open"); len(got) != 1 || got[0] != "pins" {
				t.Errorf("denial reasons = %v, want [pins]", got)
			}
		})
	}
}

// TestHoldoutPG_LegacyRunWithoutSwitchKey: a run stored before migration 0016 loads with empty switch values, and
// OpenPinned refuses it as pins (WI-24cj).
func TestHoldoutPG_LegacyRunWithoutSwitchKey(t *testing.T) { // WI-24cj, SEC-10
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, "a")
	run := hoRun(rev)
	oc := admin(t, e.owner)
	// What a pre-0016 database holds: the old column list, so the new columns take their defaults.
	if _, err := oc.Exec(t.Context(), `INSERT INTO holdout_runs (repo, issue, run_id, rec_run_id, rec_repo, rec_issue, suite_revision,
  intent_revision, candidate_sha, artifact_digest, switch_config_digest, assignment)
VALUES ($1, 7, 'run-1', 'run-1', $1, 7, $2, $3, $4, $5, $6, 'asg-1')`,
		string(hoRepo), string(rev), hoIntent, run.CandidateSHA, run.ArtifactDigest, run.SwitchConfigDigest); err != nil {
		t.Fatal(err)
	}
	if _, err := oc.Exec(t.Context(), `INSERT INTO holdout_attempts (run_id, number, assignment, expires_at) VALUES ('run-1', 1, 'asg-1', $1)`,
		e.clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	e.restart()
	err := e.st.Holdouts().View(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
		if got := st.Runs["run-1"].Record; got.SwitchKey != "" || got.SwitchConfig != "" {
			t.Errorf("legacy record = key %q config %q, want empty", got.SwitchKey, got.SwitchConfig)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.hs.OpenPinned(t.Context(), "runner:asg-1", "run-1", 1, switchPins(rev, hoSwitchKey)); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("OpenPinned over a legacy run = %v, want ErrDenied", err)
	}
	if got := e.denialReasons("holdout.open"); len(got) != 1 || got[0] != "pins" {
		t.Errorf("denial reasons = %v, want [pins]", got)
	}
}

// TestHoldoutPG_SwitchColumnsAppendOnly: the append-only trigger refuses an UPDATE of either new column, even from
// the schema owner (NFR-4).
func TestHoldoutPG_SwitchColumnsAppendOnly(t *testing.T) { // PIP-3, NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, "a")
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*struct{ name, dsn string }{{"runtime", e.runURL}, {"owner", e.owner}} {
		conn := admin(t, c.dsn)
		for _, q := range []string{
			`UPDATE holdout_runs SET switch_key = 'other'`, `UPDATE holdout_runs SET switch_config = '{}'`,
		} {
			if _, err := conn.Exec(t.Context(), q); err == nil {
				t.Errorf("%s: %s was accepted", c.name, q)
			}
		}
	}
}
