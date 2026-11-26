// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package deployment_test

import "testing"

func mkfifo(t *testing.T, _ string) {
	t.Helper()
	t.Skip("FIFOs need a unix system")
}
