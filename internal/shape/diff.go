// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"bytes"
	"math"
)

// countLines is the number of lines of data: every "\n" ends one, and a last line without it counts too.
func countLines(data []byte) int {
	n := bytes.Count(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		n++
	}
	return n
}

// intern splits a and b into lines (each keeping its terminator, so "x" and "x\n" differ, and so do "\r\n" and
// "\n") and gives equal lines equal numbers.
func intern(a, b []byte) (x, y []int) {
	ids := map[string]int{}
	conv := func(data []byte) []int {
		var out []int
		for len(data) > 0 {
			end := bytes.IndexByte(data, '\n') + 1
			if end == 0 {
				end = len(data)
			}
			line := string(data[:end])
			id, ok := ids[line]
			if !ok {
				id = len(ids)
				ids[line] = id
			}
			out = append(out, id)
			data = data[end:]
		}
		return out
	}
	return conv(a), conv(b)
}

// changedLines returns the number of lines added plus lines deleted between a and b (git's numstat added+deleted).
// It strips the common prefix and suffix and runs Myers' O(ND) greedy algorithm on the rest. Its work is counted
// in steps and stops at maxWork: then ok is false and the caller falls back to an upper bound. spent is the work
// done either way.
func changedLines(a, b []byte, maxWork int) (changed, spent int, ok bool) {
	x, y := intern(a, b)
	spent = len(x) + len(y)
	if spent > maxWork {
		return 0, spent, false
	}
	for len(x) > 0 && len(y) > 0 && x[0] == y[0] {
		x, y = x[1:], y[1:]
	}
	for len(x) > 0 && len(y) > 0 && x[len(x)-1] == y[len(y)-1] {
		x, y = x[:len(x)-1], y[:len(y)-1]
	}
	if len(x) == 0 || len(y) == 0 {
		return len(x) + len(y), spent, true
	}
	d, w, ok := myers(x, y, maxWork-spent)
	return d, spent + w, ok
}

// myers is the length of the shortest edit script (insertions plus deletions) from a to b, or ok false when it
// would take more than maxWork steps.
func myers(a, b []int, maxWork int) (edits, work int, ok bool) {
	n, m := len(a), len(b)
	// d steps cost about d*d/2, so the work bound also bounds d and with it the size of v.
	if maxWork <= 0 {
		return 0, 0, false
	}
	dmax := n + m
	if bound := int(math.Sqrt(float64(2*maxWork))) + 2; bound < dmax {
		dmax = bound
	}
	offset := dmax + 1
	v := make([]int, 2*dmax+3)
	for d := range dmax + 1 {
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			work++
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
				work++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				return d, work, true
			}
			if work > maxWork {
				return 0, work, false
			}
		}
	}
	return 0, work, false
}
