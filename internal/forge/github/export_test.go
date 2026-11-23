// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

// SetOnWait sets the hook that tests use to learn that a caller is waiting on another caller's token refresh.
func SetOnWait(cfg *TokenConfig, fn func()) { cfg.onWait = fn }
