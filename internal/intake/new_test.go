// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"testing"

	"github.com/elliott-davis/lightsout/internal/intake"
)

func TestNew_RequiresThePlanSide(t *testing.T) { // INT-15
	t.Parallel()
	r := newRig(t)
	for name, mut := range map[string]func(*intake.Deps){
		"scenario writer": func(d *intake.Deps) { d.Scenarios = nil },
		"spec writer":     func(d *intake.Deps) { d.Specs = nil },
		"switch catalog":  func(d *intake.Deps) { d.Switches = nil },
		"spec committer":  func(d *intake.Deps) { d.Committer = nil },
		"holdouts":        func(d *intake.Deps) { d.Holdouts = nil },
	} {
		d := r.deps
		mut(&d)
		if _, err := intake.New(d, r.cfg); err == nil {
			t.Errorf("a nil %s was accepted", name)
		}
	}
	for _, n := range []int{0, -1} {
		cfg := r.cfg
		cfg.Replans = n
		if _, err := intake.New(r.deps, cfg); err == nil {
			t.Errorf("replans %d was accepted", n)
		}
	}
	cfg := r.cfg
	cfg.Replans = 1
	if _, err := intake.New(r.deps, cfg); err != nil {
		t.Errorf("replans 1: %v", err)
	}
}
