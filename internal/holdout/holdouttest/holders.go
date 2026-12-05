// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// backendHolders tracks which tests hold a Backend from the suite's factory. A holder that opens a second Backend,
// or whose ancestor holds one, could wait on a blocking factory for a slot that only a test it is waiting on can
// free (the cleanup of a test with parallel subtests runs after them).
type backendHolders struct {
	mu    sync.Mutex
	names map[string]bool
}

// acquire records name as a holder. When name, or an ancestor test of name, already holds a Backend, it returns that
// holder's name and false and records nothing.
func (h *backendHolders) acquire(name string) (holder string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for p := name; ; {
		if h.names[p] {
			return p, false
		}
		i := strings.LastIndexByte(p, '/')
		if i < 0 {
			break
		}
		p = p[:i]
	}
	h.names[name] = true
	return "", true
}

func (h *backendHolders) release(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.names, name)
}

// holderTB is the part of *testing.T that open uses, so a test can drive the refusal path with a fake.
type holderTB interface {
	Helper()
	Name() string
	Cleanup(func())
	Fatalf(format string, args ...any)
}

// guard wraps next so a test that breaks the holder rule fails instead of risking a deadlock.
func (h *backendHolders) guard(next NewBackend) NewBackend {
	return func(t *testing.T, clock func() time.Time) Backend {
		t.Helper()
		return h.open(t, func() Backend { return next(t, clock) })
	}
}

// open records t as a holder and then calls create. When t or an ancestor already holds a Backend it fails t and
// returns the zero Backend without calling create, even if Fatalf does not stop the goroutine.
func (h *backendHolders) open(t holderTB, create func() Backend) Backend {
	t.Helper()
	name := t.Name()
	if holder, ok := h.acquire(name); !ok {
		t.Fatalf("holdouttest: %s opens a backend while %s holds one; a blocking backend factory could deadlock: "+
			"give each subtest its own backend, or share the holder's in sequential subtests", name, holder)
		return Backend{}
	}
	// Registered before create's own cleanups, so the release runs after them.
	t.Cleanup(func() { h.release(name) })
	return create()
}
