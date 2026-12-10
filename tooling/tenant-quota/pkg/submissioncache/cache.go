// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package submissioncache suppresses repeated Kusto submissions while an
// accepted ingestion is not yet query-visible.
package submissioncache

import (
	"container/list"
	"sync"
	"time"
)

// Cache is FIFO and non-sliding. Reads and duplicate inserts do not extend
// acceptance visibility or retain frequently rediscovered keys forever, so a
// submission that was accepted and then lost is written again at most one TTL
// later. Queued ingestion is not visible data: an entry is only temporary write
// suppression, and Kusto stays the durable record.
//
// The clock is read while the cache's lock is held, so entries are always in
// expiry order and only the front can be expired.
type Cache[K comparable, V any] struct {
	mu       sync.Mutex
	entries  map[K]*list.Element
	order    *list.List
	capacity int
	ttl      time.Duration
	now      func() time.Time
}

type entry[K comparable, V any] struct {
	key   K
	value V
	at    time.Time
}

// New returns a cache holding at most capacity entries for ttl each, using now
// as its clock. A capacity of zero or less disables caching: Put stores nothing.
func New[K comparable, V any](capacity int, ttl time.Duration, now func() time.Time) *Cache[K, V] {
	return &Cache[K, V]{entries: map[K]*list.Element{}, order: list.New(), capacity: capacity, ttl: ttl, now: now}
}

func (c *Cache[K, V]) prune() {
	for first := c.order.Front(); first != nil; first = c.order.Front() {
		e := first.Value.(entry[K, V])
		if c.now().Before(e.at.Add(c.ttl)) {
			break
		}
		delete(c.entries, e.key)
		c.order.Remove(first)
	}
}

// Get returns the value stored for key if it has not expired.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune()
	if element, ok := c.entries[key]; ok {
		return element.Value.(entry[K, V]).value, true
	}
	var zero V
	return zero, false
}

// Put stores value for key. A live key keeps its original value and expiry. A
// full cache first evicts its oldest entry, the one closest to expiry; an early
// eviction costs a duplicate write.
func (c *Cache[K, V]) Put(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune()
	if _, ok := c.entries[key]; ok || c.capacity <= 0 {
		return
	}
	if c.order.Len() >= c.capacity {
		first := c.order.Front()
		delete(c.entries, first.Value.(entry[K, V]).key)
		c.order.Remove(first)
	}
	c.entries[key] = c.order.PushBack(entry[K, V]{key: key, value: value, at: c.now()})
}

// Remove drops an entry early. Used to undo a reservation whose work failed,
// so the next attempt is not held off until the entry would have expired.
func (c *Cache[K, V]) Remove(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[key]; ok {
		delete(c.entries, key)
		c.order.Remove(element)
	}
}

// Size counts the entries that have not expired.
func (c *Cache[K, V]) Size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune()
	return c.order.Len()
}
