// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidates_test

import (
	"crypto/sha256"
	"encoding/hex"
)

func hashDomain(domain, body string) string {
	sum := sha256.Sum256([]byte(domain + body))
	return "sha256:" + hex.EncodeToString(sum[:])
}
