// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

func TestReroute(t *testing.T) { // INT-3, INT-17
	t.Parallel()
	refuse := func(codes ...fix.Code) error {
		re := &fix.RefusalError{}
		for _, c := range codes {
			re.Reasons = append(re.Reasons, fix.Refusal{Code: c})
		}
		return fmt.Errorf("authorize: %w", re)
	}
	decision := func(reasons ...oracle.Reason) *oracle.Decision {
		od := &oracle.Decision{}
		for _, r := range reasons {
			od.Oracles = append(od.Oracles, oracle.Result{Reason: r})
		}
		return od
	}
	tests := []struct {
		name string
		kind oracle.Kind
		err  error
		od   *oracle.Decision
		rd   *fix.ReproducerDecision
		want fix.Route
	}{
		{"fix needs a switch", oracle.KindFix, refuse(fix.CodeSwitchRequired), nil, nil, fix.RouteReclassify},
		{"fix outside the class", oracle.KindFix, refuse(fix.CodeOutsideClass), nil, nil, fix.RouteReclassify},
		{"fix with no class", oracle.KindFix, refuse(fix.CodeNoFixClass), nil, nil, fix.RouteReclassify},
		{"fix with a reproducer outside the writable paths", oracle.KindFix, refuse(fix.CodeReproducerPath), nil, nil, fix.RouteReclassify},
		{"one reclassifying code among others", oracle.KindFix, refuse(fix.CodeProtectedPath, fix.CodeOutsideClass), nil, nil, fix.RouteReclassify},
		{"fix with a protected path only", oracle.KindFix, refuse(fix.CodeProtectedPath), nil, nil, fix.RouteNone},
		{"fix with a conflict", oracle.KindFix, refuse(fix.CodeConflict), nil, nil, fix.RouteNone},
		{"fix with the wrong oracle", oracle.KindFix, refuse(fix.CodeOracleMismatch), nil, nil, fix.RouteNone},
		{"fix with another kind of error", oracle.KindFix, errors.New("boom"), nil, nil, fix.RouteNone},
		{"fix with an invalid argument", oracle.KindFix, fmt.Errorf("x: %w", fix.ErrInvalid), nil, nil, fix.RouteNone},
		{"fix with an unauthorized difference", oracle.KindFix, nil, decision(oracle.ReasonUnauthorizedDifference), nil, fix.RouteReclassify},
		{"fix with a plain difference reason", oracle.KindFix, nil, decision(oracle.ReasonDifference), nil, fix.RouteNone},
		{"fix that passes", oracle.KindFix, nil, decision(oracle.ReasonNone), nil, fix.RouteNone},
		{"task with a difference", oracle.KindTask, nil, decision(oracle.ReasonDifference), nil, fix.RouteReclassify},
		{"task with an unauthorized difference", oracle.KindTask, nil, decision(oracle.ReasonUnauthorizedDifference), nil, fix.RouteNone},
		{"task that passes", oracle.KindTask, nil, decision(), nil, fix.RouteNone},
		{"task ignores a refusal", oracle.KindTask, refuse(fix.CodeSwitchRequired), nil, nil, fix.RouteNone},
		{"feature with a difference", oracle.KindFeatureDark, refuse(fix.CodeSwitchRequired), decision(oracle.ReasonDifference), nil, fix.RouteNone},
		{
			"fix with an authorized delta never observed", oracle.KindFix, nil, nil,
			&fix.ReproducerDecision{Disposition: oracle.Blocked, Reason: fix.ReasonDeltaUnobserved}, fix.RouteReclassify,
		},
		{
			"fix with another reproducer reason", oracle.KindFix, nil, nil,
			&fix.ReproducerDecision{Disposition: oracle.Blocked, Reason: fix.ReasonNotRedOnBaseline}, fix.RouteNone,
		},
		{
			"task ignores a reproducer reason", oracle.KindTask, nil, nil,
			&fix.ReproducerDecision{Disposition: oracle.Blocked, Reason: fix.ReasonDeltaUnobserved}, fix.RouteNone,
		},
		{"nothing at all", oracle.KindFix, nil, nil, nil, fix.RouteNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := fix.Reroute(tt.kind, tt.err, tt.od, tt.rd); got != tt.want {
				t.Errorf("Reroute = %q, want %q", got, tt.want)
			}
		})
	}
}
