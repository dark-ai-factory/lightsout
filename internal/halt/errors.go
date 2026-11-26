// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt

import "errors"

// Errors.
var (
	// ErrHalted means the installation is halted.
	ErrHalted = errors.New("halt: installation halted")
	// ErrNoState means the installation has no halt row yet: [Service.Ensure] has not run. Callers fail closed.
	ErrNoState = errors.New("halt: no halt state")
	// ErrState means the halt row is corrupt: it does not decode strictly, or breaks an invariant (parity of the
	// generation, the revision derived from the epoch). Callers fail closed.
	ErrState = errors.New("halt: invalid halt state")
)
