package gateway

import (
	"cmp"
	"context"
	"net/netip"
	"sync"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const (
	upnpServiceTTL = time.Minute
	upnpRetryDelay = 3 * time.Second
)

type upnpRoute struct {
	generation     uint64
	egress         string
	local, gateway netip.Addr
}

type upnpDiscover func(context.Context, upnpRoute, func([]Service) bool) error

// Only descriptions are shared. Each endpoint still owns its own SOAP writes,
// renewal token, cancellation and lease lifetime.
type upnpCache struct {
	mu      sync.Mutex
	entries map[upnpRoute]*upnpEntry
}

type upnpEntry struct {
	mapping, firewall serviceResult
	active            *upnpSearch
}

type serviceResult struct {
	services []Service
	err      error
	until    time.Time
}

type upnpSearch struct {
	waiters int
	cancel  context.CancelFunc
	changed chan struct{}
}

func (c *upnpCache) entry(route upnpRoute, now time.Time) *upnpEntry {
	if entry := c.entries[route]; entry != nil {
		return entry
	}
	if c.entries == nil {
		c.entries = make(map[upnpRoute]*upnpEntry)
	}
	for key, entry := range c.entries {
		if entry.active == nil && !now.Before(entry.mapping.until) && !now.Before(entry.firewall.until) {
			delete(c.entries, key)
		}
	}
	if len(c.entries) >= MaxDiscoveryEntries {
		return nil
	}
	entry := &upnpEntry{}
	c.entries[route] = entry
	return entry
}

func (c *upnpCache) lookup(ctx context.Context, route upnpRoute, local netip.Addr, discover upnpDiscover) ([]Service, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	entry := c.entry(route, now)
	if entry == nil {
		return nil, r.ErrCapacity
	}
	result := &entry.mapping
	if local.Is6() {
		result = &entry.firewall
	}
	if now.Before(result.until) {
		return result.services, result.err
	}
	if entry.active == nil {
		if discover == nil {
			discover = discoverUPnP
		}
		// The first waiter's deadline must not shorten another endpoint's probe.
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.DefaultOperationTimeout)
		entry.active = &upnpSearch{cancel: cancel, changed: make(chan struct{})}
		go c.run(work, route, entry, entry.active, discover)
	}
	search := entry.active
	search.waiters++
	for ctx.Err() == nil && search == entry.active && !now.Before(result.until) {
		changed := search.changed
		c.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		c.mu.Lock()
	}
	search.waiters--
	if search.waiters == 0 && entry.active == search {
		entry.active = nil
		search.cancel()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result.services, result.err
}

func (c *upnpCache) run(ctx context.Context, route upnpRoute, entry *upnpEntry, search *upnpSearch, discover upnpDiscover) {
	defer search.cancel()
	err := discover(ctx, route, func(services []Service) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if entry.active != search || ctx.Err() != nil {
			return true
		}
		done := entry.publish(services)
		close(search.changed)
		search.changed = make(chan struct{})
		return done
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry.active != search {
		// All waiters left. A new search may already own this entry.
		return
	}
	now := time.Now()
	for _, result := range []*serviceResult{&entry.mapping, &entry.firewall} {
		if !now.Before(result.until) {
			*result = serviceResult{err: cmp.Or(ctx.Err(), err, r.ErrUnavailable), until: now.Add(upnpRetryDelay)}
		}
	}
	close(search.changed)
	entry.active = nil
}

// A v1 description may arrive before the v2 firewall service. Let mappings
// start immediately while pinhole callers keep listening.
func (e *upnpEntry) publish(services []Service) bool {
	var mapping, firewall []Service
	for _, service := range services {
		switch service.Type {
		case WANIPv1, WANIPv2, WANPPP:
			mapping = append(mapping, service)
		case WANIPv6Firewall:
			firewall = append(firewall, service)
		}
	}
	now := time.Now()
	until := now.Add(upnpServiceTTL)
	if len(mapping) > 0 {
		e.mapping = serviceResult{services: mapping, until: until}
	}
	if len(firewall) > 0 {
		e.firewall = serviceResult{services: firewall, until: until}
	}
	return now.Before(e.mapping.until) && now.Before(e.firewall.until) && e.mapping.err == nil && e.firewall.err == nil
}
