// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package harness

import "os/exec"

// setGroupKill is a no-op where process groups are not available: only the harness process is killed.
func setGroupKill(*exec.Cmd) {}

// killGroup is a no-op where process groups are not available.
func killGroup(*exec.Cmd) {}
