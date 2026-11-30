// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidates

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/switches"
)

// Override sets one flag to a variant.
type Override struct {
	Key     string `json:"key"`
	Variant string `json:"variant"`
}

// SwitchConfig is the configuration Acceptance runs a candidate with (PIP-3). Each override is served ENABLED with
// defaultVariant set to Variant and no targeting, for every evaluation; every other flag is served as the tree at SHA
// defines it. Overrides are sorted by Key, distinct and non-empty. Today there is one, the feature switch; the list
// leaves room for the flag dependency closure without a format change.
//
// FlagSet is the digest of the tree's detected switch set ([switches.Set.Digest]), so the configuration pins what
// "every other flag" means. It is public data only.
type SwitchConfig struct {
	SHA       string     `json:"sha"`
	FlagSet   string     `json:"flag_set"`
	Overrides []Override `json:"overrides"`
}

const switchConfigDomain = "lightsout/acceptance/switch-config/v1\n"

var (
	fullSHA    = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	sha256Ref  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	errInvalid = errors.New("candidates: invalid switch configuration")
)

// ErrNotServable says the feature switch cannot be served on at a commit: it is missing, invalid, conflicting, not a
// boolean with one true and one false variant, or the tree's switches cannot be read reliably.
var ErrNotServable = errors.New("candidates: the switch cannot be served on")

// Digest is "sha256:" and the lowercase hex SHA-256 of the domain-separated canonical JSON of the configuration. An
// invalid configuration has no digest.
func (c SwitchConfig) Digest() (string, error) {
	if err := c.validate(); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c); err != nil {
		return "", fmt.Errorf("encode switch configuration: %w", err)
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	h := sha256.New()
	h.Write([]byte(switchConfigDomain))
	h.Write(body)
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func (c SwitchConfig) validate() error {
	switch {
	case !fullSHA.MatchString(c.SHA):
		return fmt.Errorf("%w: the commit is not a full SHA", errInvalid)
	case !sha256Ref.MatchString(c.FlagSet):
		return fmt.Errorf("%w: the flag set is not a sha256 digest", errInvalid)
	case len(c.Overrides) == 0:
		return fmt.Errorf("%w: no overrides", errInvalid)
	}
	for i, o := range c.Overrides {
		switch {
		case o.Key == "" || o.Variant == "":
			return fmt.Errorf("%w: an override has an empty key or variant", errInvalid)
		case i > 0 && o.Key <= c.Overrides[i-1].Key:
			return fmt.Errorf("%w: overrides are not sorted and distinct", errInvalid)
		}
	}
	return nil
}

// SwitchConfigAt reads the tree of sha and returns the configuration that serves key on. The Picker and the driver
// both call it, always with the default limits (as [candidate.Build] does), so they cannot disagree about a tree. A
// switch that cannot be served on is [ErrNotServable]; a failed read is wrapped and is not.
func SwitchConfigAt(ctx context.Context, trees candidate.TreeReader, repo forge.RepoID, sha, key string) (SwitchConfig, error) {
	tree, err := trees.Tree(ctx, repo, sha)
	if err != nil {
		return SwitchConfig{}, fmt.Errorf("read source tree: %w", err)
	}
	set, err := switches.Detect(ctx, tree, switches.DefaultLimits())
	if errors.Is(err, switches.ErrTooLarge) || errors.Is(err, switches.ErrUnsupportedTree) {
		// The tree is immutable, so this never changes: the commit is not servable, not a transient fault.
		return SwitchConfig{}, fmt.Errorf("%w: the switches cannot be read", ErrNotServable)
	}
	if err != nil {
		return SwitchConfig{}, fmt.Errorf("detect switches: %w", err)
	}
	flagSet, err := set.Digest()
	if err != nil {
		return SwitchConfig{}, fmt.Errorf("%w: the switch set is unusable", ErrNotServable)
	}
	sw, ok := set.Switches[key]
	if !ok {
		return SwitchConfig{}, fmt.Errorf("%w: the switch is not defined", ErrNotServable)
	}
	if st := sw.Status(); st == switches.StatusInvalid || st == switches.StatusConflicting || st == switches.StatusNotBoolean {
		return SwitchConfig{}, fmt.Errorf("%w: the switch is not a usable boolean", ErrNotServable)
	}
	on, _, ok := candidate.SwitchOnOff(sw)
	if !ok {
		return SwitchConfig{}, fmt.Errorf("%w: the switch has no single on and off variant", ErrNotServable)
	}
	return SwitchConfig{SHA: sha, FlagSet: flagSet, Overrides: []Override{{Key: key, Variant: on}}}, nil
}
