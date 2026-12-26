// Package socketauthority owns bounded, independent per-path UDP endpoints and
// optional passive TCP listeners under separate capacity ledgers. A lease
// survives a serialized fresh ICE attempt, while no endpoint is shared between
// peer paths whose remote tuples can otherwise collide in Pion's mux.
package socketauthority

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/pion/ice/v4"
)

const (
	// DefaultUDPCapacity and DefaultTCPCapacity each accommodate four full
	// MaxAddressesPerPath paths (three active direct paths plus one reserved
	// essential opportunity) under independent ledgers so optional passive TCP
	// listeners can never starve mandatory UDP paths.
	DefaultUDPCapacity  = 64
	DefaultTCPCapacity  = 64
	MaxAddressesPerPath = 16
)

var (
	ErrClosed   = errors.New("socket authority closed")
	ErrCapacity = errors.New("socket capacity exhausted")
	ErrRetired  = errors.New("network generation retired")
	ErrActive   = errors.New("peer path already has an ICE owner")
	ErrInvalid  = errors.New("invalid socket lease request")
)

// ListenPacket is injected so allocation and failure cleanup are testable.
type ListenPacket func(network, address string) (net.PacketConn, error)

type Config struct {
	UDPCapacity  int
	TCPCapacity  int
	ListenPacket ListenPacket
	ListenTCP    func(network, address string) (net.Listener, error)
}

type pathKey struct {
	session    [16]byte
	generation uint64
	path       [16]byte
}

type pathSockets struct {
	optional bool
	key      pathKey
	// A disappearing address must not invalidate retries of the frozen
	// request. Only successful UDP binds can admit TCP or gateway work.
	requested AddressPlan
	bound     AddressPlan
	mux       *Mux
	tcp       *TCPMux
	refs      int
	owner     iceOwnership
	closing   *socketClosure
}

// Authority owns physical sockets; leases own only demand references.
type Authority struct {
	mu     sync.Mutex
	config Config
	// entries tracks every live physical socket allocation (current or
	// superseded) so Close and essential-reserve accounting cover all open
	// endpoints even after a replacement attempt supersedes an active entry.
	entries map[*pathSockets]struct{}
	// paths maps each (session, generation, path) to its latest reusable slot.
	paths          map[pathKey]*pathSockets
	retiredThrough uint64
	udpCount       int
	udpReserved    int
	tcpCount       int
	reservations   map[pathKey]*Reservation
	changed        chan struct{}
	closing        *socketClosure
}

func New(config Config) *Authority {
	if config.UDPCapacity <= 0 {
		config.UDPCapacity = DefaultUDPCapacity
	}
	if config.TCPCapacity <= 0 {
		config.TCPCapacity = DefaultTCPCapacity
	}
	if config.ListenTCP == nil {
		config.ListenTCP = net.Listen
	}
	if config.ListenPacket == nil {
		config.ListenPacket = net.ListenPacket
	}
	return &Authority{
		config:       config,
		entries:      make(map[*pathSockets]struct{}),
		paths:        make(map[pathKey]*pathSockets),
		reservations: make(map[pathKey]*Reservation),
		changed:      make(chan struct{}),
	}
}

// Existing allocations keep their endpoints across retries. The network
// owner retires the generation when required facts or a bound address change.
func (a *Authority) Acquire(session [16]byte, generation uint64, path [16]byte, addresses []netip.Addr) (*Lease, error) {
	return a.AcquirePlan(session, generation, path, AddressPlan{Primary: addresses})
}

func (a *Authority) AcquirePlan(session [16]byte, generation uint64, path [16]byte, plan AddressPlan) (*Lease, error) {
	request, err := a.Request(session, generation, path, plan)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.acquireLocked(request.key, request.plan, false)
}

// Request freezes the full admission cost without reserving or opening sockets.
func (a *Authority) Request(session [16]byte, generation uint64, path [16]byte, plan AddressPlan) (*Request, error) {
	if session == ([16]byte{}) || generation == 0 || path == ([16]byte{}) {
		return nil, ErrInvalid
	}
	plan, err := plan.freeze()
	if err != nil {
		return nil, err
	}
	// PeerPathID is session-scoped; equal values in independent authenticated
	// sessions must never share socket or exclusive ICE ownership.
	key := pathKey{session, generation, path}
	if plan.required() > a.config.UDPCapacity {
		return nil, fmt.Errorf("%w: socket request exceeds total capacity", ErrInvalid)
	}
	return &Request{authority: a, key: key, plan: plan}, nil
}

func (a *Authority) acquireLocked(key pathKey, plan AddressPlan, optional bool) (*Lease, error) {
	for {
		if a.closing != nil {
			return nil, ErrClosed
		}
		if key.generation <= a.retiredThrough {
			return nil, ErrRetired
		}
		entry := a.paths[key]
		if entry == nil {
			break
		}
		if entry.closing != nil {
			closing := entry.closing
			a.mu.Unlock()
			_ = closing.wait()
			a.mu.Lock()
			continue
		}
		if !entry.requested.sameRequired(plan) {
			return nil, ErrInvalid
		}
		if entry.owner == iceActive {
			// A live ICE owner (for example, a still half-open direct lane)
			// holds this mux exclusively. Leave it retained by its existing
			// leases and allocate an isolated replacement below.
			break
		}
		entry.refs++
		return &Lease{authority: a, entry: entry}, nil
	}
	free := a.config.UDPCapacity - a.udpCount - a.udpReserved
	if a.reservations[key] != nil || free < plan.required() {
		return nil, a.udpCapacityLocked(plan.required())
	}
	// A spare host socket must never spend the reserve for a new receiver.
	reserve := 0
	if plan.HostOnly.IsValid() {
		reserve = a.essentialReserveLocked()
		if optional {
			reserve = max(reserve, plan.required())
		}
	}
	mux, bound, err := a.bindUDP(key, plan, max(plan.required(), free-reserve))
	if err != nil {
		return nil, err
	}
	entry := &pathSockets{optional: optional, key: key, requested: plan, bound: bound, mux: mux, refs: 1}
	a.entries[entry] = struct{}{}
	a.paths[key] = entry
	a.udpCount += len(mux.endpoints)
	return &Lease{authority: a, entry: entry}, nil
}

// A network snapshot can outlive an address. Keep the surviving candidates
// in preference order and report the bind causes if no local path remains.
func (a *Authority) bindUDP(key pathKey, plan AddressPlan, capacity int) (*Mux, AddressPlan, error) {
	mux := &Mux{}
	var failures []error
	bind := func(address netip.Addr, hostOnly bool) bool {
		network := "udp6"
		if address.Is4() {
			network = "udp4"
		}
		conn, err := a.config.ListenPacket(network, net.JoinHostPort(address.String(), "0"))
		if err != nil {
			slog.Debug("udp_bind_skipped", "generation", key.generation, "path", key.path,
				"network", network, "host_only", hostOnly, "error", err)
			failures = append(failures, fmt.Errorf("allocate %s endpoint: %w", network, err))
			return false
		}
		mux.endpoints = append(mux.endpoints, ice.NewUniversalUDPMuxDefault(ice.UniversalUDPMuxParams{
			UDPConn: conn,
			Logger:  newUDPMuxLogger(),
			// A fresh attempt must observe the current NAT binding even on coarse clocks.
			XORMappedAddrCacheTTL: -time.Nanosecond,
		}))
		return true
	}
	bound := AddressPlan{Primary: make([]netip.Addr, 0, len(plan.Primary))}
	for _, address := range plan.Primary {
		if bind(address, false) {
			bound.Primary = append(bound.Primary, address)
		}
	}
	if plan.HostOnly.IsValid() && len(bound.Primary) < capacity && bind(plan.HostOnly, true) {
		bound.HostOnly = plan.HostOnly
	}
	if len(mux.endpoints) == 0 {
		return nil, AddressPlan{}, errors.Join(failures...)
	}
	return mux, bound, nil
}

// BoundHostOnly includes superseded allocations still held by active ICE owners.
// A reservation alone owns no endpoints and can use the latest standby.
func (a *Authority) BoundHostOnly(generation uint64) []netip.Addr {
	a.mu.Lock()
	defer a.mu.Unlock()
	var bound []netip.Addr
	for entry := range a.entries {
		if entry.key.generation == generation && entry.closing == nil && entry.bound.HostOnly.IsValid() {
			bound = append(bound, entry.bound.HostOnly)
		}
	}
	return bound
}

// Retire prevents new demand but lets existing admitted lanes release normally.
func (a *Authority) Retire(generation uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if generation > a.retiredThrough {
		a.retiredThrough = generation
		a.notifyLocked()
	}
}

// Lease is a separately releasable demand reference. Retain never revives a
// released lease or a retired network generation.
type Lease struct {
	authority *Authority
	entry     *pathSockets
	released  bool
}

func (l *Lease) Retain() (*Lease, error) {
	if l == nil {
		return nil, ErrInvalid
	}
	a := l.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := l.unavailableLocked(); err != nil {
		return nil, err
	}
	l.entry.refs++
	return &Lease{authority: a, entry: l.entry}, nil
}

func (l *Lease) SessionID() [16]byte  { return l.entry.key.session }
func (l *Lease) GenerationID() uint64 { return l.entry.key.generation }
func (l *Lease) PathID() [16]byte     { return l.entry.key.path }

// SameAllocation reports whether two leases refer to the same physical socket set.
func (l *Lease) SameAllocation(other *Lease) bool {
	return l != nil && other != nil && l.authority == other.authority && l.entry == other.entry
}

// HostOnly identifies the socket excluded from STUN and gateway discovery.
func (l *Lease) HostOnly() netip.Addr { return l.entry.bound.HostOnly }

// PrimaryEndpoints excludes the spare tail on either transport. TCP can
// be entirely unavailable even when all primary UDP sockets are healthy.
func (l *Lease) PrimaryEndpoints() (udp, tcp []netip.AddrPort) {
	n := len(l.entry.bound.Primary)
	udp, tcp = l.Endpoints(), l.TCPEndpoints()
	return udp[:n], tcp[:min(n, len(tcp))]
}

func (l *Lease) Endpoints() []netip.AddrPort {
	addresses := l.entry.mux.GetListenAddresses()
	result := make([]netip.AddrPort, 0, len(addresses))
	for _, addr := range addresses {
		result = append(result, addr.(*net.UDPAddr).AddrPort())
	}
	return result
}
