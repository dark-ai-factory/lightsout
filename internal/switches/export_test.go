// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switches

import "github.com/elliott-davis/lightsout/internal/markdown"

// breakWWW is [markdown.BreakWWW], kept so the escaping tests of this package read as before the move.
func breakWWW(s string) string { return markdown.BreakWWW(s) }
