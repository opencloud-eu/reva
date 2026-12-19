// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// metadataTTL is how long a peer's discovery document and keys are reused.
	metadataTTL = time.Minute
	// refreshCooldown is the youngest a cached key set can be and still be refetched.
	refreshCooldown = 10 * time.Second
	// maxCachedPeers bounds the entries of each cache.
	maxCachedPeers = 128
)

type cacheEntry[V any] struct {
	value   V
	fetched time.Time
}

// cache keeps a bounded number of recent successful fetches. Failures are
// never stored, and concurrent fetches of one key share a single request.
type cache[V any] struct {
	mu      sync.Mutex
	now     func() time.Time
	ttl     time.Duration
	max     int
	entries map[string]cacheEntry[V]
	flight  singleflight.Group
}

func newCache[V any]() *cache[V] {
	return &cache[V]{
		now: time.Now, ttl: metadataTTL, max: maxCachedPeers,
		entries: make(map[string]cacheEntry[V]),
	}
}

// load returns the fresh entry for key, or fetches it once for all callers.
func (c *cache[V]) load(key string, fetch func() (V, error)) (V, error) {
	if c == nil {
		return fetch()
	}
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && c.now().Sub(e.fetched) < c.ttl {
		c.mu.Unlock()
		return e.value, nil
	}
	c.mu.Unlock()
	return c.fetch(key, fetch)
}

// reload fetches key again, unless the entry is younger than the cooldown. A
// key set fetched moments ago is as current as a new one would be, and a peer
// cannot make us refetch faster by naming keys that it does not publish.
func (c *cache[V]) reload(key string, fetch func() (V, error)) (V, error) {
	if c == nil {
		return fetch()
	}
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && c.now().Sub(e.fetched) < refreshCooldown {
		c.mu.Unlock()
		return e.value, nil
	}
	c.mu.Unlock()
	return c.fetch(key, fetch)
}

func (c *cache[V]) fetch(key string, fetch func() (V, error)) (V, error) {
	v, err, _ := c.flight.Do(key, func() (any, error) {
		value, err := fetch()
		if err != nil {
			return value, err
		}
		c.store(key, value)
		return value, nil
	})
	value, _ := v.(V)
	return value, err
}

func (c *cache[V]) store(key string, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if _, ok := c.entries[key]; !ok && len(c.entries) >= c.max {
		// Drop what has expired, then the oldest entry if that was not enough.
		var oldest string
		for k, e := range c.entries {
			if now.Sub(e.fetched) >= c.ttl {
				delete(c.entries, k)
			} else if oldest == "" || e.fetched.Before(c.entries[oldest].fetched) {
				oldest = k
			}
		}
		if len(c.entries) >= c.max {
			delete(c.entries, oldest)
		}
	}
	c.entries[key] = cacheEntry[V]{value: value, fetched: now}
}
