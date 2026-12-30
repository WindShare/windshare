// Package relayretry tracks explicit WebSocket upgrade deadlines across shares.
package relayretry

import (
	"sync"
	"time"
)

// Deadlines belongs to one engine. Unlike reachability samples, a server
// instruction cannot be revoked by a network change or a concurrent success.
// Keys are normalized relay identities, never credentials or share URLs.
type Deadlines struct {
	mu     sync.Mutex
	active map[string]time.Time
}

func (d *Deadlines) Until(identity string, now time.Time) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	if until := d.active[identity]; until.After(now) {
		return until
	}
	return time.Time{}
}

func (d *Deadlines) Extend(identity string, now, until time.Time) bool {
	if identity == "" || !until.After(now) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !until.After(d.active[identity]) {
		return false
	}
	if d.active == nil {
		d.active = make(map[string]time.Time)
	}
	d.active[identity] = until
	return true
}

// Planning reclaims expired entries without timers or an eviction policy
// that could silently shorten a still-binding deadline.
func (d *Deadlines) Snapshot(now time.Time) map[string]time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	var result map[string]time.Time
	for identity, until := range d.active {
		if !until.After(now) {
			delete(d.active, identity)
			continue
		}
		if result == nil {
			result = make(map[string]time.Time, len(d.active))
		}
		result[identity] = until
	}
	return result
}

// Deferred distinguishes a pre-registration probe that must wait from a
// failed verification that should retire this route.
type Deferred struct{ Until time.Time }

func (*Deferred) Error() string { return "relay WebSocket upgrade deferred by server" }
