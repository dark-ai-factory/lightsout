// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import "github.com/elliott-davis/lightsout/internal/store"

// Cooling reports whether key is in a refusal cooldown. Repair cannot show this: every path that leaves a subject
// dirty with nothing outstanding also clears the cooldown in deadReread.
func Cooling(e *Events, key store.SubjectKey) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.cooling[key]
	return ok
}
