// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"errors"
	"math"
	"testing"
)

func observe(t *testing.T, h History, d *Declaration) History {
	t.Helper()
	got, err := h.Observe(d)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func declB() *Declaration {
	d := newDecl()
	d.Rationale = "another"
	return d
}

func TestHistory_EditThenRestoreBumpsGeneration(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	h := observe(t, History{}, newDecl())
	if h.Generation != 1 {
		t.Fatalf("first generation = %d", h.Generation)
	}
	h = observe(t, h, declB())
	if h.Generation != 2 {
		t.Fatalf("after edit = %d", h.Generation)
	}
	h = observe(t, h, newDecl())
	if h.Generation != 3 || h.Digest != newDecl().Digest() {
		t.Fatalf("after restore = %+v", h)
	}
}

func TestHistory_RemoveThenRestoreNeverReuses(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	h := observe(t, History{}, newDecl())
	h = observe(t, h, nil)
	if h.Generation != 2 || h.Digest != "" {
		t.Fatalf("after removal = %+v", h)
	}
	h = observe(t, h, newDecl())
	if h.Generation != 3 {
		t.Fatalf("after restore = %d", h.Generation)
	}
}

func TestHistory_MalformedIntermediateBumps(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	h := observe(t, History{}, newDecl())
	m := newDecl()
	m.Paths = nil
	h = observe(t, h, m)
	if h.Generation != 2 {
		t.Fatalf("malformed = %d", h.Generation)
	}
	h = observe(t, h, newDecl())
	if h.Generation != 3 {
		t.Fatalf("restored = %d", h.Generation)
	}
	a, b := newDecl(), newDecl()
	a.Change, b.Change = "a\xff", "a\xfe"
	if observedDigest(a) == observedDigest(b) {
		t.Error("two different invalid-UTF-8 declarations share a digest")
	}
	if observedDigest(a) == observedDigest(nil) || observedDigest(a) == newDecl().Digest() {
		t.Error("a malformed declaration shares a digest with none or a valid one")
	}
	// A field boundary is not ambiguous.
	c, e := newDecl(), newDecl()
	c.Paths, e.Paths = []string{"a", "b"}, []string{"ab"}
	c.Effects, e.Effects = nil, nil
	if observedDigest(c) == observedDigest(e) {
		t.Error("list boundaries are ambiguous")
	}
}

func TestHistory_IdenticalObservationKeepsGeneration(t *testing.T) { // PIP-9
	t.Parallel()
	h := observe(t, History{}, newDecl())
	if again := observe(t, h, newDecl()); again != h {
		t.Errorf("identical observation = %+v, want %+v", again, h)
	}
	if again := observe(t, History{}, nil); again != (History{}) {
		t.Errorf("observing nothing twice = %+v", again)
	}
	m := newDecl()
	m.Paths = nil
	hm := observe(t, h, m)
	if again := observe(t, hm, m); again != hm {
		t.Errorf("identical malformed observation = %+v", again)
	}
}

func TestHistory_Overflow(t *testing.T) { // PIP-9
	t.Parallel()
	h := History{Generation: math.MaxInt, Digest: "x"}
	if _, err := h.Observe(newDecl()); !errors.Is(err, ErrGenerationOverflow) {
		t.Errorf("Observe = %v, want overflow", err)
	}
	if got, err := (History{Generation: math.MaxInt, Digest: newDecl().Digest()}).Observe(newDecl()); err != nil || got.Generation != math.MaxInt {
		t.Errorf("an identical observation at the limit = %+v, %v", got, err)
	}
}

func TestHistory_ObservedDigestPinned(t *testing.T) { // PIP-9, SEC-10
	t.Parallel()
	d := newDecl()
	d.Change, d.Paths, d.Migration = "a\xff", nil, &Migration{ID: "m", Phase: "x"}
	const want = "invalid:1b003a9db9c9df9dcf43738eaeac109f33dccd501378028f31bd6a89a3ae9390" // computed before streaming
	if got := observedDigest(d); got != want {
		t.Errorf("observedDigest = %s, want %s", got, want)
	}
}
