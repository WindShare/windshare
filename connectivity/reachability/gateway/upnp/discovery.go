package upnp

import (
	"cmp"
	"context"
	"errors"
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

var (
	errRouteCooldown  = errors.New("UPnP route cooldown active")
	errDiscoveryEmpty = fmt.Errorf("%w: no UPnP service discovered", r.ErrUnavailable)
)

type routeCooldown struct {
	until time.Time
	cause error
}

func (c routeCooldown) active(now time.Time) bool {
	return c.cause != nil && now.Before(c.until)
}

type upnpRoute struct {
	generation     uint64
	egress         string
	local, gateway netip.Addr
}

func (route upnpRoute) matches(service serviceCandidate) bool {
	if service.Egress != route.egress {
		return false
	}
	if route.gateway.Is4() {
		return service.Gateway.Is4() && isIPv4MappingService(service.Type)
	}
	return route.gateway.Is6() && service.Gateway.Is6() && service.Type == WANIPv6Firewall
}

func (route upnpRoute) hasMatch(services []serviceCandidate) bool {
	return slices.ContainsFunc(services, route.matches)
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

type publishServices func([]serviceCandidate) bool
type upnpDiscover func(context.Context, upnpRoute, publishServices) error

// A description is only a candidate. Unverified services and transient or
// incomplete discovery failures are never shared; only deterministic route
// unavailability (router policy refusal or a clean empty SSDP window) cools
// down for upnpServiceTTL within the current network generation.
type upnpCache struct {
	mu      sync.Mutex
	entries map[upnpRoute]*upnpEntry
	seq     uint64
}

type upnpEntry struct {
	services protocolServices
	cooldown routeCooldown
	terminal terminalSet
	active   *upnpSearch
	users    int
	lastUsed uint64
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
	services []serviceCandidate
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
	probes     probePlan
	seenCached bool
}

func (c *upnpCache) nextSeq() uint64 {
	c.seq++
	return c.seq
}

func (c *upnpCache) entryLocked(route upnpRoute, now time.Time) (*upnpEntry, error) {
	if entry := c.entries[route]; entry != nil {
		entry.lastUsed = c.nextSeq()
		return entry, nil
	}
	for key, stale := range c.entries {
		if stale.users != 0 {
			continue
		}
		if key.generation < route.generation ||
			(!stale.services.valid(now) && !stale.cooldown.active(now) && stale.terminal.len() == 0) {
			delete(c.entries, key)
		}
	}
	if len(c.entries) >= maxRouteCacheEntries {
		var victim upnpRoute
		var victimFound, victimExpired bool
		var victimUsed uint64
		for key, candidate := range c.entries {
			if candidate.users != 0 {
				continue
			}
			expired := !candidate.services.valid(now) && !candidate.cooldown.active(now)
			if !victimFound ||
				(expired && !victimExpired) ||
				(expired == victimExpired && candidate.lastUsed < victimUsed) {
				victim, victimFound, victimExpired, victimUsed = key, true, expired, candidate.lastUsed
			}
		}
		if !victimFound {
			return nil, r.ErrCapacity
		}
		delete(c.entries, victim)
	}
	if c.entries == nil {
		c.entries = make(map[upnpRoute]*upnpEntry)
	}
	entry := &upnpEntry{lastUsed: c.nextSeq()}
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
	if entry.terminal.has(terminalKey{req.Endpoint, req.Scope}) {
		entry.lastUsed = c.nextSeq()
		return true
	}
	return false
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

// markCooldown records a route-level cooldown after a deterministic router
// policy reply (such as FirewallEnabled=0 or InboundPinholeAllowed=0),
// clearing any previously cached service on that route.
func (c *upnpCache) markCooldown(route upnpRoute, cause error) {
	if cause == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	entry, err := c.entryLocked(route, now)
	if err != nil {
		return
	}
	entry.services = protocolServices{}
	entry.cooldown = routeCooldown{until: now.Add(upnpServiceTTL), cause: cause}
}

func (c *upnpCache) open(route upnpRoute, local netip.Addr, protocol r.Protocol) (*upnpCandidates, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	entry, err := c.entryLocked(route, now)
	if err != nil {
		return nil, err
	}
	if !entry.services.valid(now) && entry.cooldown.active(now) {
		return nil, fmt.Errorf("%w: %w", errRouteCooldown, entry.cooldown.cause)
	}
	entry.users++
	it := &upnpCandidates{cache: c, route: route, entry: entry, local: local, probes: make(probePlan)}
	it.preferred, it.sibling = entry.services.slots(protocol)
	if it.preferred.valid(now) {
		it.cached = *it.preferred
	} else if it.sibling.valid(now) {
		it.cached = *it.sibling
	}
	return it, nil
}

// A reader waiting for SSDP must also be able to accept a cached SOAP reply.
// Snapshot the next candidate and wakeup under the same lock as publication.
func (it *upnpCandidates) poll(ctx context.Context, discover upnpDiscover) (probeTarget, <-chan struct{}, error) {
	it.cache.mu.Lock()
	defer it.cache.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return probeTarget{}, nil, err
	}
	if it.search == nil {
		it.search = it.join(ctx, discover)
	}
	search := it.search
	// A probe reply can unlock an earlier description while other SSDP
	// replies are still arriving. Each reader owns its own probe history.
	for _, candidate := range search.services {
		if !candidate.supports(it.local) {
			continue
		}
		target, ok := it.probes.next(candidate)
		if !ok {
			continue
		}
		if target.Service == it.cached.service {
			it.seenCached = true
			continue
		}
		return target, nil, nil
	}
	if search.err != nil {
		return probeTarget{}, nil, search.err
	}
	return probeTarget{}, search.changed, nil
}

// Caller holds the cache lock. A short-lived first caller must not constrain
// the discovery budget of a sibling that still needs more candidates.
func (it *upnpCandidates) join(ctx context.Context, discover upnpDiscover) *upnpSearch {
	entry := it.entry
	if entry.active == nil {
		if discover == nil {
			discover = func(ctx context.Context, route upnpRoute, publish publishServices) error {
				return discoverUPnP(ctx, route, publish, nil)
			}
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
	// A fresh confirmed installation supersedes any earlier route cooldown.
	it.entry.cooldown = routeCooldown{}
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
	err := discover(ctx, route, func(services []serviceCandidate) bool {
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
	now := time.Now()
	// Cool down only after a clean empty scan that neither found a matching
	// service nor raced a confirmed service or a more specific policy cooldown.
	if ctx.Err() == nil && errors.Is(err, errDiscoveryEmpty) &&
		!route.hasMatch(search.services) &&
		!entry.services.valid(now) && !entry.cooldown.active(now) {
		entry.cooldown = routeCooldown{until: now.Add(upnpServiceTTL), cause: errDiscoveryEmpty}
	}
	search.err = cmp.Or(ctx.Err(), err, r.ErrUnavailable)
	close(search.changed)
}
