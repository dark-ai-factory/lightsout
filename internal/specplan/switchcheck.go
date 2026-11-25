// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import (
	"fmt"

	"github.com/elliott-davis/lightsout/internal/switches"
)

// Reason codes of [ErrSwitchIntroduction].
const (
	ReasonVerdict       = "verdict-not-pass"
	ReasonUnknownPR     = "unknown-pr"
	ReasonMissing       = "switch-not-added"
	ReasonWrongKey      = "wrong-switch"
	ReasonExtra         = "extra-switch"
	ReasonNotDefaultOff = "not-default-off"
	ReasonUnexpected    = "unexpected-switch"
)

func introduction(reason string) error { return fmt.Errorf("%w: %s", ErrSwitchIntroduction, reason) }

// CheckSwitchIntroduction judges the switches a pull request introduces against the plan (INT-14, FLG-1). c is the
// comparison of the pull request's head against its base. The verdict must be pass whatever c.New holds. The pull
// request that adds the switch adds exactly the plan's key, default off. Every other pull request of a feature, and
// every pull request of a task or fix, adds no switch.
func CheckSwitchIntroduction(p *Plan, prID string, c switches.Comparison) error {
	r := p.PR(prID)
	switch {
	case r == nil:
		return introduction(ReasonUnknownPR)
	case c.Verdict != switches.VerdictPass:
		return introduction(ReasonVerdict)
	}
	if p.Kind != KindFeature || !r.AddsSwitch {
		if len(c.New) != 0 {
			return introduction(ReasonUnexpected)
		}
		return nil
	}
	switch {
	case len(c.New) == 0:
		return introduction(ReasonMissing)
	case len(c.New) > 1:
		return introduction(ReasonExtra)
	case c.New[0].Key != p.Key:
		return introduction(ReasonWrongKey)
	case c.New[0] != (switches.Change{Key: p.Key, Status: switches.StatusDefaultOff}):
		return introduction(ReasonNotDefaultOff)
	}
	return nil
}
