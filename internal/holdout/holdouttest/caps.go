// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// revisionCount reads how many revisions the suite holds, straight from the backend.
func (e *env) revisionCount() (n int, head holdout.Revision) {
	e.t.Helper()
	err := e.raw.View(e.ctx(), suite, func(st *holdout.State, _ holdout.ReadTx) error {
		n, head = len(st.Revisions), st.Head
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return n, head
}

// proposeEntries counts the audit entries of Propose with the given outcome.
func (e *env) proposeEntries(outcome string) int {
	n := 0
	entries := e.entries()
	for i := range entries {
		if entries[i].Target == targetPropose && entries[i].Outcome == outcome {
			n++
		}
	}
	return n
}

func (s scenarios) revisionCapAtAndPastLimit(t *testing.T) { // INT-6, SEC-1
	t.Parallel()
	e := newEnv(t, s.nb)
	for i := range holdout.BaseRevisionLimit {
		rev := e.propose(e.successor("", "content-"+strconv.Itoa(i)))
		e.reject(rev)
	}
	n, head := e.revisionCount()
	if n != holdout.BaseRevisionLimit {
		t.Fatalf("suite holds %d revisions, want %d", n, holdout.BaseRevisionLimit)
	}
	okBefore := e.proposeEntries(outcomeOK)
	refusedBefore := e.proposeEntries(outcomeRefused)
	_, err := e.store.Propose(e.ctx(), "qe", e.successor("", "one-too-many"))
	if !errors.Is(err, holdout.ErrLimit) {
		t.Fatalf("propose past the cap: %v, want ErrLimit", err)
	}
	if n2, head2 := e.revisionCount(); n2 != n || head2 != head {
		t.Errorf("after the refusal: %d revisions, head %q; want %d, %q", n2, head2, n, head)
	}
	if got := e.proposeEntries(outcomeOK); got != okBefore {
		t.Errorf("ok propose entries = %d, want %d", got, okBefore)
	}
	if got := e.proposeEntries(outcomeRefused); got != refusedBefore+1 {
		t.Errorf("refused propose entries = %d, want %d", got, refusedBefore+1)
	}
	if got := reasonsOf(e.entries(), targetPropose, outcomeRefused); len(got) != 1 || got[0] != "limit" {
		t.Errorf("refusal reasons = %v, want [limit]", got)
	}
}

// A suite at the cap is closed to every proposal, a Correction of a frozen head included: ErrLimit is checked before the
// parent, conflict and freeze checks, and no reset exists.
func (s scenarios) revisionCapRefusesCorrection(t *testing.T) { // INT-6, INT-9, PIP-15, SEC-1
	t.Parallel()
	// The control below proves the refusal in "at the cap" comes only from ErrLimit: the same correction below the cap is accepted.
	t.Run("at the cap", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, s.nb)
		for i := range holdout.BaseRevisionLimit - 1 {
			rev := e.propose(e.successor("", "content-"+strconv.Itoa(i)))
			e.reject(rev)
		}
		rev := e.active()
		e.failRun(rev, run1, asg1, credRunnerA)
		n, head := e.revisionCount()
		if n != holdout.BaseRevisionLimit || head != rev {
			t.Fatalf("setup: %d revisions, head %q; want %d, %q", n, head, holdout.BaseRevisionLimit, rev)
		}
		if got, err := e.store.Read(e.ctx(), "qe", suite, rev); err != nil || got.Status != holdout.StatusFrozen {
			t.Fatalf("setup: head status %q, err %v; want frozen", got.Status, err)
		}
		okBefore := e.proposeEntries(outcomeOK)
		refusedBefore := e.proposeEntries(outcomeRefused)
		reasonsBefore := len(reasonsOf(e.entries(), targetPropose, outcomeRefused))
		_, err := e.store.Propose(e.ctx(), "qe", capCorrection(e, rev))
		if !errors.Is(err, holdout.ErrLimit) {
			t.Fatalf("correction at the cap: %v, want ErrLimit", err)
		}
		if n2, head2 := e.revisionCount(); n2 != n || head2 != head {
			t.Errorf("after the refusal: %d revisions, head %q; want %d, %q", n2, head2, n, head)
		}
		if got := e.proposeEntries(outcomeOK); got != okBefore {
			t.Errorf("ok propose entries = %d, want %d", got, okBefore)
		}
		if got := e.proposeEntries(outcomeRefused); got != refusedBefore+1 {
			t.Errorf("refused propose entries = %d, want %d", got, refusedBefore+1)
		}
		got := reasonsOf(e.entries(), targetPropose, outcomeRefused)
		if len(got) != reasonsBefore+1 || got[len(got)-1] != "limit" {
			t.Errorf("refusal reasons = %v, want one new \"limit\" after %d", got, reasonsBefore)
		}
	})
	t.Run("control below the cap", func(t *testing.T) {
		t.Parallel()
		c := newEnv(t, s.nb)
		crev := c.active()
		c.failRun(crev, run1, asg1, credRunnerA)
		if _, err := c.store.Propose(c.ctx(), "qe", capCorrection(c, crev)); err != nil {
			t.Fatalf("control: the same correction below the cap was refused: %v", err)
		}
	})
}

// capCorrection returns a successor of rev that corrects it after the failed run1.
func capCorrection(e *env, rev holdout.Revision) holdout.Bundle {
	corr := e.successor(rev, "corrected")
	corr.Correction = &holdout.Correction{Replaces: rev, FailedRun: run1, Reason: reasonAssertionWrong}
	return corr
}

// paddedBundle returns a bundle whose metadata measures exactly want bytes, built from Private case IDs of at most
// 256 bytes each. It binds extra scenarios to hold them, because two scenarios hold too few.
func paddedBundle(t *testing.T, want int) holdout.Bundle {
	t.Helper()
	b := bundle("", intentV1)
	const extra = 10
	for i := range extra {
		b.Scenarios = append(b.Scenarios, holdout.Binding{
			ScenarioID: fmt.Sprintf("pad-%d", i), Layer: layerGoIntegration, Entry: fmt.Sprintf("pad-entry-%d", i),
		})
	}
	rem := want - b.MetadataBytes()
	counter := 0
	for rem > 0 {
		l := min(rem, 256)
		if rem > l && rem-l < 8 { // leave room for a final ID of at least 8 bytes
			l = rem - 8
		}
		if l < 8 {
			t.Fatalf("cannot pad the last %d bytes with a unique case ID", rem)
		}
		id := fmt.Sprintf("%07x", counter) + strings.Repeat("p", l-7)
		sc := &b.Scenarios[2+counter/holdout.MaxPrivateCases]
		sc.Private = append(sc.Private, id)
		counter++
		rem -= l
	}
	if got := b.MetadataBytes(); got != want {
		t.Fatalf("padded metadata = %d bytes, want %d", got, want)
	}
	return b
}

func (s scenarios) metadataCapAtAndPastLimit(t *testing.T) { // INT-6, SEC-1
	t.Parallel()
	e := newEnv(t, s.nb)
	over := paddedBundle(t, holdout.MaxMetadataBytes)
	over.Scenarios[2].Entry += "x" // one byte past the cap
	if got := over.MetadataBytes(); got != holdout.MaxMetadataBytes+1 {
		t.Fatalf("over-cap metadata = %d bytes", got)
	}
	_, err := e.store.Propose(e.ctx(), "qe", over)
	if !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("propose one byte over the cap: %v, want ErrInvalid", err)
	}
	if n, head := e.revisionCount(); n != 0 || head != "" {
		t.Errorf("after the refusal: %d revisions, head %q; want none", n, head)
	}
	if got := reasonsOf(e.entries(), targetPropose, outcomeRefused); len(got) != 1 || got[0] != reasonInvalid {
		t.Errorf("refusal reasons = %v, want [%s]", got, reasonInvalid)
	}
	if got := e.proposeEntries(outcomeOK); got != 0 {
		t.Errorf("ok propose entries = %d, want 0", got)
	}
	exact := paddedBundle(t, holdout.MaxMetadataBytes)
	if _, err = e.store.Propose(e.ctx(), "qe", exact); err != nil {
		t.Fatalf("propose exactly at the cap: %v", err)
	}
	if n, _ := e.revisionCount(); n != 1 {
		t.Errorf("%d revisions after the accepted proposal, want 1", n)
	}
}

func (s scenarios) layerCapsRefuseUnknownAndOverCap(t *testing.T) { // PIP-15, INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	caps := holdout.LayerCaps{layerGoIntegration: 1, layerCypress: 1}
	e.store = e.storeWith(e.top, func(c *holdout.Config) { c.LayerCaps = caps })
	const layerName, caseName = "go", "case-secret-name"
	bind := func(layer string, n int) holdout.Bundle {
		b := bundle("", intentV1)
		b.Scenarios = nil
		for i := range n {
			b.Scenarios = append(b.Scenarios, holdout.Binding{
				ScenarioID: fmt.Sprintf("S-%d", i), Layer: layer, Entry: fmt.Sprintf("%s-%d", caseName, i),
			})
		}
		return b
	}
	for name, b := range map[string]holdout.Bundle{
		"unknown layer": bind(layerName, 1),
		"over the cap":  bind(layerGoIntegration, 2),
	} {
		_, err := e.store.Propose(e.ctx(), "qe", b)
		if !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
			continue
		}
		if msg := err.Error(); strings.Contains(msg, layerName) || strings.Contains(msg, layerGoIntegration) || strings.Contains(msg, caseName) {
			t.Errorf("%s: the error names a layer or case: %q", name, msg)
		}
	}
	if got := reasonsOf(e.entries(), targetPropose, outcomeRefused); len(got) != 2 || got[0] != reasonInvalid || got[1] != reasonInvalid {
		t.Errorf("refusal reasons = %v, want [%[2]s %[2]s]", got, reasonInvalid)
	}
	ok := bundle("", intentV1) // one go-integration and one cypress scenario
	if _, err := e.store.Propose(e.ctx(), "qe", ok); err != nil {
		t.Fatalf("one scenario per capped layer: %v", err)
	}
}

func (s scenarios) capRefusalsReadNoBackend(t *testing.T) { // SEC-1
	t.Parallel()
	e := newEnv(t, s.nb)
	e.store = e.storeWith(e.top, func(c *holdout.Config) { c.LayerCaps = holdout.LayerCaps{layerCypress: 1} })
	before := e.backend.suites.Load()
	over := paddedBundle(t, holdout.MaxMetadataBytes)
	over.Scenarios[2].Entry += "x"
	for name, b := range map[string]holdout.Bundle{
		"uncapped layer": bundle("", intentV1), // binds go-integration, which has no cap here
		"metadata":       over,
	} {
		if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	if got := e.backend.suites.Load(); got != before {
		t.Errorf("View and Update calls = %d, want %d: a cap refusal read the backend", got, before)
	}
}
