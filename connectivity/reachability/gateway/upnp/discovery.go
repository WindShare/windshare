package upnp

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const (
	upnpServiceTTL       = time.Minute
	maxRouteCacheEntries = 16
	maxTerminalEntries   = r.DefaultCapacity
)

var errFirewallAbsentCached = fmt.Errorf("%w: cached IGD has no IPv6 firewall service", r.ErrUnavailable)

type upnpRoute struct {
	generation     uint64
	egress         string
	local, gateway netip.Addr
}

type terminalKey struct {
	endpoint r.Endpoint
	scope    r.Scope
}

// terminalSet bounds per-generation terminal records with FIFO eviction so
// currently active endpoints (at most DefaultCapacity) remain protected even
// in long-lived processes without silently dropping new terminal decisions.
type terminalSet struct {
	entries map[terminalKey]struct{}
	order   []terminalKey
	head    int
}

func (s *terminalSet) has(key terminalKey) bool {
	_, ok := s.entries[key]
	return ok
}

func (s *terminalSet) len() int {
	return len(s.entries)
}

func (s *terminalSet) clear() {
	clear(s.entries)
	s.order = s.order[:0]
	s.head = 0
}

func (s *terminalSet) add(key terminalKey) {
	if _, exists := s.entries[key]; exists {
		return
	}
	if s.entries == nil {
		s.entries = make(map[terminalKey]struct{})
	}
	if len(s.order) < maxTerminalEntries {
		s.order = append(s.order, key)
	} else {
		delete(s.entries, s.order[s.head])
		s.order[s.head] = key
		s.head = (s.head + 1) % maxTerminalEntries
	}
	s.entries[key] = struct{}{}
}

// FirewallGate coordinates terminal IPv6 firewall decisions (authorization
// denial, inbound policy refusal, or unconfirmed AddPinhole writes) across
// native IPv6 and same-egress IPv4 compatibility UPnP gateways while keeping
// each gateway's discovery cache and OperationTimeout independent.
type FirewallGate struct {
	mu         sync.Mutex
	generation uint64
	blocked    terminalSet
}

func (g *FirewallGate) isBlocked(req r.Request) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if req.Endpoint.Generation != g.generation {
		return false
	}
	return g.blocked.has(terminalKey{req.Endpoint, req.Scope})
}

func (g *FirewallGate) block(req r.Request) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if req.Endpoint.Generation < g.generation {
		return
	}
	if req.Endpoint.Generation > g.generation {
		g.generation = req.Endpoint.Generation
		g.blocked.clear()
	}
	g.blocked.add(terminalKey{req.Endpoint, req.Scope})
}

type upnpDiscover func(context.Context, upnpRoute, func([]Service) bool) error

// A description is only a candidate. Sharing an unverified service or a failed
// search would spend a later endpoint's only opportunity to try this gateway.
type upnpCache struct {
	mu      sync.Mutex
	entries map[upnpRoute]*upnpEntry
}

type upnpEntry struct {
	mapping, firewall protocolServices
	noFirewallUntil   time.Time
	terminal          terminalSet
	active            *upnpSearch
	users             int
}

// Discovery is shared, but one WAN may accept only one transport protocol.
// A first attempt can borrow the other protocol's hit without another scan.
type protocolServices struct {
	udp, tcp confirmedService
}

func (s *protocolServices) valid(now time.Time) bool {
	return s.udp.valid(now) || s.tcp.valid(now)
}

func (s *protocolServices) slots(protocol r.Protocol) (preferred, sibling *confirmedService) {
	if protocol == r.TCP {
		return &s.tcp, &s.udp
	}
	return &s.udp, &s.tcp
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
	cache      *upnpCache
	route      upnpRoute
	entry      *upnpEntry
	local      netip.Addr
	preferred  *confirmedService
	sibling    *confirmedService
	cached     confirmedService
	search     *upnpSearch
	index      int
	seenCached bool
}

func (c *upnpCache) entryLocked(route upnpRoute, now time.Time) (*upnpEntry, error) {
	if entry := c.entries[route]; entry != nil {
		return entry, nil
	}
	for key, stale := range c.entries {
		if stale.users != 0 {
			continue
		}
		if key.generation < route.generation ||
			(!stale.mapping.valid(now) && !stale.firewall.valid(now) && !now.Before(stale.noFirewallUntil) && stale.terminal.len() == 0) {
			delete(c.entries, key)
		}
	}
	if len(c.entries) >= maxRouteCacheEntries {
		return nil, r.ErrCapacity
	}
	if c.entries == nil {
		c.entries = make(map[upnpRoute]*upnpEntry)
	}
	entry := &upnpEntry{}
	c.entries[route] = entry
	return entry, nil
}

func (c *upnpCache) isTerminal(route upnpRoute, req r.Request) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[route]
	if entry == nil {
		return false
	}
	return entry.terminal.has(terminalKey{req.Endpoint, req.Scope})
}

func (c *upnpCache) markTerminal(route upnpRoute, req r.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, err := c.entryLocked(route, time.Now())
	if err != nil {
		return
	}
	entry.terminal.add(terminalKey{req.Endpoint, req.Scope})
}

func (c *upnpCache) open(route upnpRoute, local netip.Addr, protocol r.Protocol) (*upnpCandidates, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	entry, err := c.entryLocked(route, now)
	if err != nil {
		return nil, err
	}
	if local.Is6() && !entry.firewall.valid(now) && now.Before(entry.noFirewallUntil) {
		return nil, errFirewallAbsentCached
	}
	entry.users++
	services := &entry.mapping
	if local.Is6() {
		services = &entry.firewall
	}
	it := &upnpCandidates{cache: c, route: route, entry: entry, local: local}
	it.preferred, it.sibling = services.slots(protocol)
	if it.preferred.valid(now) {
		it.cached = *it.preferred
	} else if it.sibling.valid(now) {
		it.cached = *it.sibling
	}
	return it, nil
}

// A reader waiting for SSDP must also be able to accept a cached SOAP reply.
// Snapshot the next candidate and wakeup under the same lock as publication.
func (it *upnpCandidates) poll(ctx context.Context, discover upnpDiscover) (Service, <-chan struct{}, error) {
	it.cache.mu.Lock()
	defer it.cache.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Service{}, nil, err
	}
	if it.search == nil {
		it.search = it.join(ctx, discover)
	}
	search := it.search
	for it.index < len(search.services) {
		svc := search.services[it.index]
		it.index++
		// A repeated description confirms identity. Only the selector knows
		// whether the original read failed before an installation was tried.
		if svc == it.cached.service {
			it.seenCached = true
		} else if svc.supports(it.local) {
			return svc, nil, nil
		}
	}
	if search.err != nil {
		return Service{}, nil, search.err
	}
	return Service{}, search.changed, nil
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

// A scan may start before the cache hit completes. Only the exact service
// snapshot rejected by this endpoint can be evicted.
func (it *upnpCandidates) invalidateCached(service Service) {
	if service != it.cached.service {
		return
	}
	it.cache.mu.Lock()
	defer it.cache.mu.Unlock()
	for _, slot := range []*confirmedService{it.preferred, it.sibling} {
		if *slot == it.cached {
			*slot = confirmedService{}
		}
	}
}

func (it *upnpCandidates) confirm(service Service) {
	it.cache.mu.Lock()
	defer it.cache.mu.Unlock()
	now := time.Now()
	// Preserve a concurrent winner. Borrowing a hit must not let UDP and
	// TCP keep an old description alive by extending each other's expiry.
	if it.preferred.valid(now) && (*it.preferred != it.cached || service == it.cached.service) {
		return
	}
	if service == it.cached.service && it.cached.valid(now) {
		*it.preferred = it.cached
		return
	}
	*it.preferred = confirmedService{service: service, until: now.Add(upnpServiceTTL)}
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
	// A full scan that received valid IGD descriptions without an IPv6
	// firewall service proves this router has none; skip repeated IPv6
	// compatibility scans for upnpServiceTTL without caching missed discovery.
	if ctx.Err() == nil && len(search.services) > 0 {
		if slices.ContainsFunc(search.services, func(s Service) bool { return s.Type == WANIPv6Firewall }) {
			entry.noFirewallUntil = time.Time{}
		} else {
			entry.noFirewallUntil = time.Now().Add(upnpServiceTTL)
		}
	}
	entry.active = nil
	search.err = cmp.Or(ctx.Err(), err, r.ErrUnavailable)
	close(search.changed)
}
