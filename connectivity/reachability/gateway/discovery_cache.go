package gateway

import (
	"context"
	"net/netip"
	"slices"
	"sync"

	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
)

const MaxDHCPWorkers = 2
const MaxDiscoveryEntries = 16

var platformDHCPWorkers = make(chan struct{}, MaxDHCPWorkers)

type DHCPOptions struct {
	V4 []byte
	V6 [][]byte
}
type DHCPSource interface {
	Acquire(context.Context, networkstate.Address) (DHCPOptions, error)
}
type SystemDHCPSource struct{}
type discoveryKey struct {
	generation uint64
	index      int
}
type discoveryEntry struct {
	catalog              pcpCatalog
	cancel               context.CancelFunc
	awaitingConfirmation []netip.Addr
}

// Discovery belongs to the process, not an attempt. A blocking OS DHCP call
// retains its capacity slot until the call really returns, even after retirement.
type Discovery struct {
	mu         sync.Mutex
	source     DHCPSource
	entries    map[discoveryKey]*discoveryEntry
	generation uint64
	closed     bool
	routes     []networkstate.Route
	changes    chan []r.GatewayNetwork
	workers    chan struct{}
}

func NewDiscovery(source DHCPSource) *Discovery {
	if source == nil {
		source = SystemDHCPSource{}
	}
	return &Discovery{
		source:  source,
		entries: make(map[discoveryKey]*discoveryEntry),
		changes: make(chan []r.GatewayNetwork, 1),
		workers: platformDHCPWorkers,
	}
}

func (d *Discovery) Changes() <-chan []r.GatewayNetwork { return d.changes }

func (d *Discovery) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	d.retireCatalog()
}

// Caller holds d.mu. The next generation cannot reuse any outstanding work
// or pending notification, even if the operating system recycles the interface.
func (d *Discovery) retireCatalog() {
	for _, entry := range d.entries {
		entry.cancel()
	}
	clear(d.entries)
	d.routes = nil
	select {
	case <-d.changes:
	default:
	}
}

// Gateways builds the ordered default gateways for snapshot, replacing
// default-router PCP entries with DHCP-backed discovery where available.
// Observe follows the same concurrency-safety contract as Defaults.
func (d *Discovery) Gateways(snapshot networkstate.Snapshot, observe func(r.Event)) []r.Gateway {
	d.mu.Lock()
	if !d.closed && snapshot.GenerationID() > d.generation {
		d.retireCatalog()
		d.generation = snapshot.GenerationID()
		d.routes = snapshot.Routes()
	}
	d.mu.Unlock()
	gateways := Defaults(snapshot, observe)
	addresses := snapshot.Addresses()
	for i, client := range gateways {
		pcp, ok := client.(*PCP)
		if !ok {
			continue
		}
		var address networkstate.Address
		for _, candidate := range addresses {
			if EgressID(candidate.InterfaceIndex) == pcp.Egress && candidate.IP.Is4() == pcp.Server.Addr().Is4() && pcp.Sources.Allows(candidate.IP) {
				address = candidate
				break
			}
		}
		// DHCPv4 may provision IPv6 servers. A v4 router already has a
		// matching local source and must not switch to another subnet.
		if address.IP.Is6() {
			for _, candidate := range addresses {
				if candidate.InterfaceIndex == address.InterfaceIndex && candidate.IP.Is4() {
					address = candidate
					break
				}
			}
		}
		if address.IP.IsValid() {
			gateways[i] = &discoveredPCP{discovery: d, key: discoveryKey{snapshot.GenerationID(), address.InterfaceIndex}, address: address, fallback: pcp}
		}
	}
	return gateways
}

// Caller holds d.mu through both snapshot selection and subscription, so a
// completion racing a retained listener cannot be lost between the two.
func (d *Discovery) lookupLocked(key discoveryKey, address networkstate.Address) *discoveryEntry {
	if d.closed || key.generation != d.generation {
		return nil
	}
	if entry := d.entries[key]; entry != nil {
		return entry
	}
	if len(d.entries) >= MaxDiscoveryEntries {
		return nil
	}
	// Reserve the entry before waiting for a worker. Concurrent probes share
	// one waiter per interface, bounded by MaxDiscoveryEntries per generation.
	ctx, cancel := context.WithCancel(context.Background())
	entry := &discoveryEntry{cancel: cancel}
	d.entries[key] = entry
	go d.acquire(ctx, key, address, entry)
	return entry
}

func (d *Discovery) acquire(ctx context.Context, key discoveryKey, address networkstate.Address, entry *discoveryEntry) {
	// A full worker pool is transient. A different network's DHCP completion
	// will not cause another lookup here, so wait off the mapping path.
	select {
	case d.workers <- struct{}{}:
		defer func() { <-d.workers }()
	case <-ctx.Done():
		return
	}
	if ctx.Err() != nil {
		return
	}
	options, err := d.source.Acquire(ctx, address)
	if err != nil {
		return
	}
	catalog, err := options.catalog(EgressID(key.index))
	if err != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.entries[key] != entry || key.generation != d.generation {
		return
	}
	entry.catalog = catalog
	d.publishChanges(key, entry)
}

// A fresh listener can already probe the default. Its confirmation only
// matters to listeners that needed a provisioned server before proceeding.
func (entry *discoveryEntry) changed(router netip.Addr) bool {
	groups := entry.catalog.forFamily(router)
	if len(groups) == 0 {
		return false
	}
	if slices.Contains(entry.awaitingConfirmation, router) {
		return true
	}
	for _, group := range groups {
		for _, address := range group {
			if address != router {
				return true
			}
		}
	}
	return false
}

// Multiple interfaces can finish before maintenance runs, so merge their wakeups.
func (d *Discovery) publishChanges(key discoveryKey, entry *discoveryEntry) {
	var changed []r.GatewayNetwork
	for _, route := range d.routes {
		if route.InterfaceIndex != key.index || !mappingRouter(route) || !entry.changed(route.Gateway) {
			continue
		}
		network := r.NewGatewayNetwork(key.generation, EgressID(key.index), route.Gateway)
		if !slices.Contains(changed, network) {
			changed = append(changed, network)
		}
	}
	if len(changed) == 0 {
		return
	}
	select {
	case pending := <-d.changes:
		changed = append(pending, changed...)
	default:
	}
	// All publishers hold d.mu. The single buffered slot is empty here.
	d.changes <- changed
}

type discoveredPCP struct {
	discovery *Discovery
	key       discoveryKey
	address   networkstate.Address
	fallback  *PCP
}
type discoveredToken struct {
	router r.RouterSelection
	token  any
}

var _ r.Selector = (*discoveredPCP)(nil)

// The default route identifies the discovery source. A provisioned
// responder can be a different server and owns its own MAP token.
func (p *discoveredPCP) DiscoveryRouter() netip.Addr { return p.fallback.Server.Addr() }

func (p *discoveredPCP) Applicable(request r.Request) bool {
	return p.fallback.Applicable(request)
}

func (p *discoveredPCP) Create(ctx context.Context, request r.Request) r.LeaseResult {
	if err := ctx.Err(); err != nil {
		return r.Failed(err)
	}
	servers, err := p.CreationGroups(request)
	if err != nil {
		return r.Failed(err)
	}
	return p.CreateOn(ctx, request, r.RouterBatch{Groups: servers})
}

func (p *discoveredPCP) CreationGroups(request r.Request) ([]r.RouterGroup, error) {
	if !p.Applicable(request) {
		return nil, r.ErrUnavailable
	}
	return p.DiscoverRouters(r.DefaultRouterFallback).Groups, nil
}

func (p *discoveredPCP) DiscoverRouters(required r.RouterSource) r.RouterOffer {
	d := p.discovery
	d.mu.Lock()
	defer d.mu.Unlock()
	router := p.DiscoveryRouter()
	entry := d.lookupLocked(p.key, p.address)
	var catalog pcpCatalog
	if entry != nil {
		catalog = entry.catalog
	}
	if required == r.ProvisionedRouters && len(catalog.forFamily(router)) == 0 {
		if entry != nil && !slices.Contains(entry.awaitingConfirmation, router) {
			entry.awaitingConfirmation = append(entry.awaitingConfirmation, router)
		}
		return r.RouterOffer{}
	}
	return catalog.forRoute(router)
}

func (p *discoveredPCP) Renew(ctx context.Context, request r.Request, lease r.Lease) r.LeaseResult {
	token, ok := lease.Token.(discoveredToken)
	if !ok {
		return r.Failed(r.ErrInvalid)
	}
	client := *p.fallback
	client.Server = token.router.Server
	lease.Token = token.token
	result := client.Renew(ctx, request, lease)
	result.Router = token.router
	if result.Status == r.LeaseGranted {
		token.token = result.Lease.Token
		result.Lease.Token = token
	}
	return result
}

func (p *discoveredPCP) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	token, ok := lease.Token.(discoveredToken)
	if !ok {
		return r.ErrInvalid
	}
	client := *p.fallback
	client.Server = token.router.Server
	lease.Token = token.token
	return client.Delete(ctx, request, lease)
}
