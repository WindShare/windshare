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
	catalog pcpCatalog
	cancel  context.CancelFunc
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
			if EgressID(candidate.InterfaceIndex) == pcp.Egress && candidate.IP.Is4() == pcp.Server.Addr().Is4() {
				address = candidate
				break
			}
		}
		if address.IP.IsValid() {
			for _, candidate := range addresses {
				if candidate.InterfaceIndex == address.InterfaceIndex && candidate.IP.Is4() {
					address = candidate
					break
				}
			}
			gateways[i] = &discoveredPCP{discovery: d, key: discoveryKey{snapshot.GenerationID(), address.InterfaceIndex}, address: address, fallback: pcp}
		}
	}
	return gateways
}

// Entries are immutable after publication. Parsing once also decouples cached
// server groups from the platform's DHCP buffers.
func (d *Discovery) lookup(key discoveryKey, address networkstate.Address) pcpCatalog {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || key.generation != d.generation {
		return pcpCatalog{}
	}
	if entry := d.entries[key]; entry != nil {
		return entry.catalog
	}
	if len(d.entries) >= MaxDiscoveryEntries {
		return pcpCatalog{}
	}
	// Reserve the entry before waiting for a worker. Concurrent probes share
	// one waiter per interface, bounded by MaxDiscoveryEntries per generation.
	ctx, cancel := context.WithCancel(context.Background())
	entry := &discoveryEntry{cancel: cancel}
	d.entries[key] = entry
	go d.acquire(ctx, key, address, entry)
	return pcpCatalog{}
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
	d.publishChanges(key, catalog)
}

// A DHCP completion must not rewind probes on other networks. Multiple
// interfaces can finish before maintenance runs, so merge their wakeups.
func (d *Discovery) publishChanges(key discoveryKey, catalog pcpCatalog) {
	var changed []r.GatewayNetwork
	for _, route := range d.routes {
		if route.InterfaceIndex != key.index || !catalog.hasAlternativeTo(route.Gateway) {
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
	server netip.AddrPort
	token  any
}

func (p *discoveredPCP) Create(ctx context.Context, request r.Request) (r.Lease, error) {
	if err := ctx.Err(); err != nil {
		return r.Lease{}, err
	}
	router := p.fallback.Server.Addr()
	if request.Endpoint.Egress != p.fallback.Egress || request.Endpoint.Local.Addr().Is4() != router.Is4() {
		return r.Lease{}, r.ErrUnavailable
	}
	catalog := p.discovery.lookup(p.key, p.address)
	servers := catalog.forRoute(router, p.fallback.Egress)
	return p.createFrom(ctx, request, servers)
}

// All candidates share the gateway step's deadline. A fast rejection leaves
// its unused time for later addresses, while silence cannot consume their share.
func (p *discoveredPCP) createFrom(ctx context.Context, request r.Request, servers []PCPServer) (r.Lease, error) {
	remaining := 0
	for _, server := range servers {
		remaining += len(server.Addresses)
	}
	ctx, cancel := pcpWindow(ctx)
	defer cancel()
	for _, server := range servers {
		// RFC 7488 section 3: alternate addresses of one server share the
		// mapping identity. Independent servers require separate nonces.
		token, err := p.fallback.newToken()
		if err != nil {
			return r.Lease{}, err
		}
		for _, address := range server.Addresses {
			client := *p.fallback
			client.Server = netip.AddrPortFrom(address, controlPort)
			lease, err := client.tryAddress(ctx, request, token, remaining)
			if err == nil {
				lease.Token = discoveredToken{server: client.Server, token: lease.Token}
				return lease, nil
			}
			if ctx.Err() != nil {
				return r.Lease{}, ctx.Err()
			}
			remaining--
			if remaining > 0 {
				client.trace(request, "pcp-candidate-failed", err)
			}
		}
	}
	return r.Lease{}, r.ErrUnavailable
}

func (p *discoveredPCP) Renew(ctx context.Context, request r.Request, lease r.Lease) (r.Lease, error) {
	token, ok := lease.Token.(discoveredToken)
	if !ok {
		return r.Lease{}, r.ErrInvalid
	}
	client := *p.fallback
	client.Server = token.server
	lease.Token = token.token
	lease, err := client.Renew(ctx, request, lease)
	if err == nil {
		lease.Token = discoveredToken{server: client.Server, token: lease.Token}
	}
	return lease, err
}

func (p *discoveredPCP) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	token, ok := lease.Token.(discoveredToken)
	if !ok {
		return r.ErrInvalid
	}
	client := *p.fallback
	client.Server = token.server
	lease.Token = token.token
	return client.Delete(ctx, request, lease)
}
