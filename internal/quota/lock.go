// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"context"
	"hash/fnv"
	"slices"
)

const stripeCount = 64

// stripeOf maps a row ID to one of the stripes with FNV-1a.
func stripeOf(rowID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(rowID))
	return int(h.Sum32() % stripeCount)
}

// lock takes the in-process stripe of each row, in ascending order, so two callers cannot deadlock on each other.
// The stripes only save a round of compare-and-swap conflicts between goroutines of one instance: correctness is the
// store's. A wait honors ctx, and a cancelled wait releases what it took.
func (q *Quota) lock(ctx context.Context, ids ...string) (func(), error) {
	idx := make([]int, 0, len(ids))
	for _, id := range ids {
		idx = append(idx, stripeOf(id))
	}
	slices.Sort(idx)
	idx = slices.Compact(idx)
	taken := 0
	unlock := func() {
		for _, i := range idx[:taken] {
			<-q.stripes[i]
		}
	}
	for _, i := range idx {
		select {
		case q.stripes[i] <- struct{}{}:
			taken++
		case <-ctx.Done():
			unlock()
			return nil, ctx.Err()
		}
	}
	return unlock, nil
}
