// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix

import (
	"errors"

	"github.com/elliott-davis/lightsout/internal/oracle"
)

// Route says where a change should go after a refusal or an oracle difference.
type Route string

// Routes.
const (
	// RouteNone: nothing to reroute. The change is decided by its own checks.
	RouteNone Route = ""
	// RouteReclassify: the change is not the kind it was classified as. A Fix that needs a switch, is outside every
	// class of its owner, or differs in ways nothing authorized should be proposed as a Feature or a Task again; a
	// Task that changed behavior is a Fix or a Feature.
	RouteReclassify Route = "reclassify"
)

// Reroute decides whether a change's refusal or oracle decision means it was classified wrongly (INT-3, INT-17).
// authErr is the error of [Authorize] for a fix, or nil. od is the oracle decision, or nil, and rd the reproducer
// decision, or nil. It returns
// [RouteReclassify] when:
//
//   - the kind is fix and authErr is a *[RefusalError] with switch-required, outside-class, no-fix-class or
//     reproducer-path;
//   - the kind is fix and an oracle result is an unauthorized difference;
//   - the kind is fix and the reproducer decision is delta-unobserved (an authorized delta no difference showed);
//   - the kind is task and an oracle result is a difference.
//
// Everything else is [RouteNone]: a conflict, a protected path or an oracle mismatch is a defect to fix, not a
// reason to change the kind, and an error that is not a refusal never reroutes.
func Reroute(kind oracle.Kind, authErr error, od *oracle.Decision, rd *ReproducerDecision) Route {
	switch kind {
	case oracle.KindFix:
		var re *RefusalError
		if errors.As(authErr, &re) {
			for _, c := range []Code{CodeSwitchRequired, CodeOutsideClass, CodeNoFixClass, CodeReproducerPath} {
				if re.Has(c) {
					return RouteReclassify
				}
			}
		}
		if hasReason(od, oracle.ReasonUnauthorizedDifference) {
			return RouteReclassify
		}
		if rd != nil && rd.Reason == ReasonDeltaUnobserved {
			return RouteReclassify
		}
	case oracle.KindTask:
		if hasReason(od, oracle.ReasonDifference) {
			return RouteReclassify
		}
	case oracle.KindFeatureDark:
	}
	return RouteNone
}

func hasReason(od *oracle.Decision, want oracle.Reason) bool {
	if od == nil {
		return false
	}
	for i := range od.Oracles {
		if od.Oracles[i].Reason == want {
			return true
		}
	}
	return false
}
