// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"
)

// History is the persisted record of the declaration a plan last showed for one change: the digest of what was
// observed and the generation it is. Editing then restoring the declaration, removing then restoring it, or passing
// through a malformed edit never reuses a generation, so an approval of an earlier state is stale (SEC-10).
type History struct {
	Generation int
	Digest     string
}

// ErrGenerationOverflow is returned by [History.Observe] when the generation cannot grow.
var ErrGenerationOverflow = errors.New("nonswitch: declaration generation overflow")

// observedDigest is the digest of what the plan showed: "" for no declaration, the declaration's digest when it is
// valid, and otherwise "invalid:" and the digest of a lossless encoding of every field, so a malformed declaration
// is told apart from any valid one and from another malformed one.
func observedDigest(d *Declaration) string {
	if d == nil {
		return ""
	}
	if d.Validate() == nil {
		return d.Digest()
	}
	// The fields are streamed into the hash: a malformed declaration may be large, and nothing is buffered whole.
	h := sha256.New()
	var scratch [binary.MaxVarintLen64]byte
	h.Write([]byte(observedDomain))
	str := func(s string) {
		h.Write(binary.AppendUvarint(scratch[:0], uint64(len(s))))
		_, _ = io.WriteString(h, s) // hash.Hash writes never fail
	}
	list := func(items []string) {
		h.Write(binary.AppendUvarint(scratch[:0], uint64(len(items))))
		for _, s := range items {
			str(s)
		}
	}
	str(d.Change)
	h.Write(binary.AppendVarint(scratch[:0], int64(d.PR)))
	str(string(d.Category))
	str(d.Rationale)
	list(d.Paths)
	list(d.Effects)
	list(d.Callers)
	list(d.RolloutOrder)
	str(string(d.Recovery.Kind))
	list(d.Recovery.Steps)
	if d.Migration == nil {
		h.Write([]byte{0})
	} else {
		h.Write([]byte{1})
		str(d.Migration.ID)
		str(string(d.Migration.Phase))
	}
	return "invalid:" + hex.EncodeToString(h.Sum(nil))
}

// Observe records that the plan now shows d (nil for no declaration). An observation equal to the last returns h
// unchanged. Any other, including a removal and a malformed edit, returns the next generation. Callers persist the
// result in the transaction that records the plan revision. It errors only when the generation would overflow.
func (h History) Observe(d *Declaration) (History, error) {
	digest := observedDigest(d)
	if digest == h.Digest {
		return h, nil
	}
	if h.Generation == math.MaxInt {
		return h, ErrGenerationOverflow
	}
	return History{Generation: h.Generation + 1, Digest: digest}, nil
}
