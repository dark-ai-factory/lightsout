// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidates

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// Commits lists the commits reachable from head and not from base. forge.DiffReader is one.
type Commits interface {
	Commits(ctx context.Context, repo forge.RepoID, base, head string) ([]forge.Commit, error)
}

// Ancestry answers whether one commit contains another.
type Ancestry struct {
	Forge Commits
	// Cache remembers definitive answers; nil disables caching. Commits are immutable, so a definitive answer never
	// changes.
	Cache *AncestryCache
}

type ancestryKey struct {
	repo       forge.RepoID
	ancestor   string
	descendant string
}

// AncestryCache is a bounded, concurrency-safe memory of definitive ancestry answers. When full, it evicts the oldest
// inserted key. The zero value is a disabled cache that stores nothing; [NewAncestryCache] is the constructor.
type AncestryCache struct {
	mu      sync.Mutex
	size    int
	answers map[ancestryKey]bool
	order   []ancestryKey // FIFO ring of the keys in answers
	next    int           // the slot the next insert takes once the ring is full
}

// NewAncestryCache returns a cache holding at most size answers; a size below 1 becomes 1.
func NewAncestryCache(size int) *AncestryCache {
	size = max(size, 1)
	return &AncestryCache{size: size, answers: make(map[ancestryKey]bool, size)}
}

func (c *AncestryCache) get(k ancestryKey) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.size < 1 {
		return false, false
	}
	v, ok := c.answers[k]
	return v, ok
}

func (c *AncestryCache) put(k ancestryKey, v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.size < 1 {
		return
	}
	if _, ok := c.answers[k]; ok {
		c.answers[k] = v
		return
	}
	if len(c.order) < c.size {
		c.order = append(c.order, k)
	} else {
		delete(c.answers, c.order[c.next])
		c.order[c.next] = k
		c.next = (c.next + 1) % c.size
	}
	c.answers[k] = v
}

// Contains reports whether descendant contains ancestor: they are the same commit, or ancestor is reachable from
// descendant. It asks for the commits reachable from ancestor and not from descendant: an empty, complete answer proves
// containment. A non-empty answer, or commits with no common ancestor ([forge.ErrNotFound]), prove there is none. An
// incomplete answer proves nothing, whatever its cause (a count mismatch, a malformed ID or a cycle), so it is false:
// the picker never relies on containment it cannot show. Any other error is returned.
//
// With a Cache, a definitive answer (a successful listing, complete or not-empty) for two full SHAs is remembered,
// keyed by repository, and asked of the forge once. Errors, [forge.ErrNotFound], [forge.ErrIncomplete] and ref names
// are never cached: a ref moves, and a failed read proves nothing.
func (a Ancestry) Contains(ctx context.Context, repo forge.RepoID, ancestor, descendant string) (bool, error) {
	if ancestor == descendant {
		return true, nil
	}
	key := ancestryKey{repo: repo, ancestor: ancestor, descendant: descendant}
	cacheable := a.Cache != nil && fullSHA.MatchString(ancestor) && fullSHA.MatchString(descendant)
	if cacheable {
		if v, ok := a.Cache.get(key); ok {
			return v, nil
		}
	}
	cs, err := a.Forge.Commits(ctx, repo, descendant, ancestor)
	switch {
	case errors.Is(err, forge.ErrNotFound), errors.Is(err, forge.ErrIncomplete):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("list commits for ancestry: %w", err)
	}
	contains := len(cs) == 0
	if cacheable {
		a.Cache.put(key, contains)
	}
	return contains, nil
}
