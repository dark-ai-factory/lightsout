// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
)

// Domain prefixes keep a digest of one record type from being valid for another.
const (
	declarationDomain = "lightsout/non-switchable-declaration/v1\n"
	impactDomain      = "lightsout/non-switchable-impact/v1\n"
	recoveryDomain    = "lightsout/non-switchable-recovery/v1\n"
	recordDomain      = "lightsout/non-switchable-record/v1\n"
	observedDomain    = "lightsout/non-switchable-observed/v1\n"
)

// canonical returns domain followed by the JSON encoding of v without HTML escaping and without the trailing
// newline. Field order is the struct's declaration order.
func canonical(domain string, v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic("nonswitch: marshal " + domain + ": " + err.Error()) // cannot happen: only strings, ints and slices
	}
	return append([]byte(domain), bytes.TrimSuffix(buf.Bytes(), []byte("\n"))...)
}

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// sortedCopy returns a sorted copy of s, never nil, so an empty list encodes as [] and not null.
func sortedCopy[S ~string](s []S) []S {
	out := slices.Clone(s)
	if out == nil {
		out = []S{}
	}
	slices.Sort(out)
	return out
}

// listCopy returns a copy of s in order, never nil.
func listCopy(s []string) []string {
	out := slices.Clone(s)
	if out == nil {
		out = []string{}
	}
	return out
}

func compareGateRefKey(a, b [4]string) int {
	for i := range a {
		if c := cmp.Compare(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}
