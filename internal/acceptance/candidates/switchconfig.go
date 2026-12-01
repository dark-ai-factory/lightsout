// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidates

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/switches"
)

var fullSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

var sha256Ref = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ErrNotServable says the feature switch cannot be served on at a commit: it is missing, invalid, conflicting, not a
// boolean with one true and one false variant, or the tree's switches cannot be read reliably.
var ErrNotServable = errors.New("candidates: the switch cannot be served on")

// SwitchConfigAt reads the tree of sha and returns the [acceptance.SwitchConfig] (format v2) that serves key on: the
// overrides hold only the feature switch. The prerequisite closure and dependencies arrive with WI-26a as v3. The
// Picker and the driver both call it, always with the default limits (as [candidate.Build] does), so they cannot
// disagree about a tree. A switch that cannot be served on is [ErrNotServable], and so is one whose key or variant
// cannot be written in canonical form (too long, or a control character); a failed read is wrapped and is not.
func SwitchConfigAt(ctx context.Context, trees candidate.TreeReader, repo forge.RepoID, sha, key string) (acceptance.SwitchConfig, error) {
	tree, err := trees.Tree(ctx, repo, sha)
	if err != nil {
		return acceptance.SwitchConfig{}, fmt.Errorf("read source tree: %w", err)
	}
	set, err := switches.Detect(ctx, tree, switches.DefaultLimits())
	if errors.Is(err, switches.ErrTooLarge) || errors.Is(err, switches.ErrUnsupportedTree) {
		// The tree is immutable, so this never changes: the commit is not servable, not a transient fault.
		return acceptance.SwitchConfig{}, fmt.Errorf("%w: the switches cannot be read", ErrNotServable)
	}
	if err != nil {
		return acceptance.SwitchConfig{}, fmt.Errorf("detect switches: %w", err)
	}
	flagSet, err := set.Digest()
	if err != nil {
		return acceptance.SwitchConfig{}, fmt.Errorf("%w: the switch set is unusable", ErrNotServable)
	}
	sw, ok := set.Switches[key]
	if !ok {
		return acceptance.SwitchConfig{}, fmt.Errorf("%w: the switch is not defined", ErrNotServable)
	}
	if st := sw.Status(); st == switches.StatusInvalid || st == switches.StatusConflicting || st == switches.StatusNotBoolean {
		return acceptance.SwitchConfig{}, fmt.Errorf("%w: the switch is not a usable boolean", ErrNotServable)
	}
	on, _, ok := candidate.SwitchOnOff(sw)
	if !ok {
		return acceptance.SwitchConfig{}, fmt.Errorf("%w: the switch has no single on and off variant", ErrNotServable)
	}
	cfg := acceptance.SwitchConfig{
		V: acceptance.SwitchConfigVersion, SHA: sha, FlagSet: flagSet, Feature: key,
		Overrides: []acceptance.Override{{Key: key, Variant: on}},
	}
	if _, err = cfg.Canonical(); err != nil {
		return acceptance.SwitchConfig{}, fmt.Errorf("%w: the configuration has no canonical form", ErrNotServable)
	}
	return cfg, nil
}
