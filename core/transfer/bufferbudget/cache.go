package bufferbudget

import (
	"github.com/windshare/windshare/core/capacityledger"
	"github.com/windshare/windshare/core/content"
)

type Cached[K comparable] struct {
	account       *Account[K]
	key           K
	data          content.Plaintext
	hold          capacityledger.Hold
	global, local cacheLink
}

// Store consumes a matching reservation without changing the charged total.
// Only the view's plaintext length follows it from delivery into the cache.
// Rejecting an invalid handoff leaves the caller's ownership untouched.
func (a *Account[K]) Store(key K, data content.Plaintext, reservation Reservation) (*Cached[K], error) {
	b := a.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if a.ledger.Snapshot().Closed || b.ledger.Snapshot().Closed || reservation.budget != b ||
		!a.ledger.Owns(reservation.hold) || reservation.hold.Units() != uint64(data.Len()) {
		return nil, ErrReservation
	}
	hold, ok := reservation.hold.Transfer()
	if !ok {
		return nil, ErrReservation
	}
	cached := &Cached[K]{account: a, key: key, data: data, hold: hold}
	cached.global.entry, cached.local.entry = cached, cached
	cached.global.bytes, cached.local.bytes = uint64(data.Len()), uint64(data.Len())
	b.cache.pushFront(&cached.global)
	a.cache.pushFront(&cached.local)
	b.wakeLocked()
	return cached, nil
}

func (c *Cached[K]) Key() K { return c.key }
func (c *Cached[K]) Live() bool {
	c.account.budget.mu.Lock()
	defer c.account.budget.mu.Unlock()
	return c.data.Len() != 0
}

// Acquire gives the reader a separately charged view. Eviction may drop the
// cache entry immediately after this call, but cannot reclaim a live delivery.
// A live entry with an empty view means the reader must wait for capacity.
func (c *Cached[K]) Acquire() (data content.Plaintext, reservation Reservation, live bool) {
	b, a := c.account.budget, c.account
	b.mu.Lock()
	defer b.mu.Unlock()
	if c.data.Len() == 0 {
		return content.Plaintext{}, Reservation{}, false
	}
	b.cache.remove(&c.global)
	a.cache.remove(&c.local)
	reservation, ok := a.reserveLocked(uint64(c.data.Len()))
	b.cache.pushFront(&c.global)
	a.cache.pushFront(&c.local)
	if !ok {
		return content.Plaintext{}, Reservation{}, true
	}
	return c.data, reservation, true
}

func (c *Cached[K]) Drop() {
	b := c.account.budget
	b.mu.Lock()
	c.dropLocked()
	b.mu.Unlock()
}

func (c *Cached[K]) evictLocked() {
	if c.dropLocked() {
		c.account.evicted = append(c.account.evicted, c)
	}
}

func (c *Cached[K]) dropLocked() bool {
	if c.data.Len() == 0 {
		return false
	}
	a, b := c.account, c.account.budget
	c.hold.Release()
	a.cache.remove(&c.local)
	b.cache.remove(&c.global)
	c.global.entry, c.local.entry = nil, nil
	c.data = content.Plaintext{}
	b.wakeLocked()
	return true
}
