package gateway

import (
	"cmp"
	"context"
	"net/netip"
	"slices"
	"sync"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const upnpServiceTTL = time.Minute

type upnpRoute struct {
	generation     uint64
	egress         string
	local, gateway netip.Addr
}

type upnpDiscover func(context.Context, upnpRoute, func([]Service) bool) error

// A description is only a candidate. Sharing an unverified service or a failed
// search would spend a later endpoint's only opportunity to try this gateway.
type upnpCache struct {
	mu      sync.Mutex
	entries map[upnpRoute]*upnpEntry
}

type upnpEntry struct {
	mapping, firewall confirmedService
	active            *upnpSearch
	users             int
}

type confirmedService struct {
	service Service
	until   time.Time
}

func (s *confirmedService) valid(now time.Time) bool {
	return now.Before(s.until)
}

// The scan is shared, but each endpoint can consume the stream at its own pace
// while trying SOAP operations without holding the cache lock.
type upnpSearch struct {
	cancel   context.CancelFunc
	changed  chan struct{}
	services []Service
	err      error
	waiters  int
}

type upnpCandidates struct {
	cache     *upnpCache
	route     upnpRoute
	entry     *upnpEntry
	local     netip.Addr
	preferred *confirmedService
	cached    confirmedService
	exclude   Service
	search    *upnpSearch
	index     int
}

func (c *upnpCache) open(route upnpRoute, local netip.Addr) (*upnpCandidates, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[route]
	if entry == nil {
		now := time.Now()
		for key, stale := range c.entries {
			if stale.users == 0 && !stale.mapping.valid(now) && !stale.firewall.valid(now) {
				delete(c.entries, key)
			}
		}
		if len(c.entries) >= MaxDiscoveryEntries {
			return nil, r.ErrCapacity
		}
		if c.entries == nil {
			c.entries = make(map[upnpRoute]*upnpEntry)
		}
		entry = &upnpEntry{}
		c.entries[route] = entry
	}
	entry.users++
	preferred := &entry.mapping
	if local.Is6() {
		preferred = &entry.firewall
	}
	return &upnpCandidates{cache: c, route: route, entry: entry, local: local, preferred: preferred}, nil
}

func (it *upnpCandidates) next(ctx context.Context, discover upnpDiscover) (Service, error) {
	c := it.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Service{}, err
	}
	if it.search == nil {
		if it.cached.until.IsZero() && it.preferred.valid(time.Now()) {
			it.cached = *it.preferred
			return it.cached.service, nil
		}
		it.search = it.join(ctx, discover)
	}
	search := it.search
	for ctx.Err() == nil {
		for it.index < len(search.services) {
			svc := search.services[it.index]
			it.index++
			if svc.supports(it.local) && svc != it.exclude {
				return svc, nil
			}
		}
		if search.err != nil {
			return Service{}, search.err
		}
		changed := search.changed
		c.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		c.mu.Lock()
	}
	return Service{}, ctx.Err()
}

// Caller holds the cache lock. A short-lived first caller must not constrain
// the discovery budget of a sibling that still needs more candidates.
func (it *upnpCandidates) join(ctx context.Context, discover upnpDiscover) *upnpSearch {
	entry := it.entry
	if entry.active == nil {
		if discover == nil {
			discover = discoverUPnP
		}
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.DefaultOperationTimeout)
		entry.active = &upnpSearch{cancel: cancel, changed: make(chan struct{})}
		go it.cache.run(work, it.route, entry, entry.active, discover)
	}
	entry.active.waiters++
	return entry.active
}

// A stale control URL can silently drop requests. Reserve most of the
// endpoint's budget for rediscovery and installation on a fresh service.
func (it *upnpCandidates) probe(ctx context.Context, client *UPnP, request r.Request) (netip.Addr, error) {
	if it.search != nil {
		return client.probe(ctx, request)
	}
	const probeShare = 4
	budget := r.DefaultOperationTimeout
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline))
	}
	probe, cancel := context.WithTimeout(ctx, budget/probeShare)
	defer cancel()
	address, err := client.probe(probe, request)
	// If SSDP confirms the same slow URL, a shortened read-only probe
	// may be retried with the remaining budget. Never replay a write.
	if probe.Err() == nil || err == nil {
		it.exclude = it.cached.service
	}
	return address, err
}

// Do not invalidate a newer service selected by a concurrent endpoint.
func (it *upnpCandidates) invalidateCached() {
	if it.search != nil {
		return
	}
	it.cache.mu.Lock()
	defer it.cache.mu.Unlock()
	if *it.preferred == it.cached {
		*it.preferred = confirmedService{}
	}
}

func (it *upnpCandidates) confirm(service Service) {
	if it.search == nil {
		return
	}
	it.cache.mu.Lock()
	defer it.cache.mu.Unlock()
	*it.preferred = confirmedService{service: service, until: time.Now().Add(upnpServiceTTL)}
}

func (it *upnpCandidates) close() {
	it.cache.mu.Lock()
	defer it.cache.mu.Unlock()
	it.entry.users--
	if s := it.search; s != nil {
		s.waiters--
		if s.waiters == 0 && it.entry.active == s {
			it.entry.active = nil
			s.cancel()
		}
	}
}

func (c *upnpCache) run(ctx context.Context, route upnpRoute, entry *upnpEntry, search *upnpSearch, discover upnpDiscover) {
	defer search.cancel()
	err := discover(ctx, route, func(services []Service) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if entry.active != search || ctx.Err() != nil {
			return true
		}
		before := len(search.services)
		for _, svc := range services {
			if !slices.Contains(search.services, svc) {
				search.services = append(search.services, svc)
			}
		}
		if len(search.services) > before {
			close(search.changed)
			search.changed = make(chan struct{})
		}
		return false
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry.active != search {
		return
	}
	entry.active = nil
	search.err = cmp.Or(ctx.Err(), err, r.ErrUnavailable)
	close(search.changed)
}
