package pionpeer

import (
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"time"

	pion "github.com/pion/webrtc/v4"
)

// Keep Pion ICE's existing discovery deadline, independently of trickle delivery.
const mdnsQueryTimeout = 5 * time.Second

// Pion gets the numeric destination before pairing. Only diagnostics need the
// signaled name, so even a collision between aliases cannot change routing.
type hostKey struct {
	endpoint   netip.AddrPort
	foundation string
	component  uint16
	tcpType    string
}

type remoteHosts struct {
	attempt  [16]byte
	ctx      context.Context
	cancel   context.CancelFunc
	add      func(pion.ICECandidateInit) error
	resolver func() (hostResolver, error)
	workers  sync.WaitGroup

	mu      sync.Mutex
	queries map[string]func() (netip.Addr, error)
	names   map[hostKey]string
}

func newRemoteHosts(attempt [16]byte, add func(pion.ICECandidateInit) error, open func() (hostResolver, error)) *remoteHosts {
	ctx, cancel := context.WithCancel(context.Background())
	return &remoteHosts{
		attempt: attempt, ctx: ctx, cancel: cancel, add: add, resolver: sync.OnceValues(open),
	}
}

func (r *remoteHosts) close() {
	r.mu.Lock()
	r.cancel()
	started := r.queries != nil
	r.mu.Unlock()
	r.workers.Wait()
	if !started {
		return
	}
	if resolver, err := r.resolver(); err == nil {
		if err := resolver.Close(); err != nil {
			slog.Debug("direct_mdns_close_failed", "attempt", r.attempt, "error", err)
		}
	}
}

func (r *remoteHosts) lookup(name string) (netip.Addr, error) {
	resolver, err := r.resolver()
	if err != nil {
		return netip.Addr{}, err
	}
	ctx, cancel := context.WithTimeout(r.ctx, mdnsQueryTimeout)
	defer cancel()
	_, ip, err := resolver.QueryAddr(ctx, name)
	if err != nil {
		// A timeout is not an answer. A later trickle can retry discovery.
		r.mu.Lock()
		delete(r.queries, name)
		r.mu.Unlock()
	}
	return ip.Unmap(), err
}

// Each direct attempt owns one PeerConnection. Multiple ports or repeated
// signaling of the same host share its answer only for this attempt.
func (r *remoteHosts) enqueue(candidate *namedHost) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return
	}
	if r.queries == nil {
		r.queries = make(map[string]func() (netip.Addr, error))
		r.names = make(map[hostKey]string)
	}
	name := candidate.parsed.Address()
	query := r.queries[name]
	if query == nil {
		query = sync.OnceValues(func() (netip.Addr, error) { return r.lookup(name) })
		r.queries[name] = query
	}
	r.workers.Go(func() { r.resolve(candidate, query) })
}

func (r *remoteHosts) resolve(candidate *namedHost, query func() (netip.Addr, error)) {
	ip, err := query()
	if r.ctx.Err() != nil {
		return
	}
	host := candidate.parsed
	if err != nil || !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() {
		slog.Debug("direct_mdns_unresolved", "attempt", r.attempt, "port", host.Port(), "error", err)
		return
	}
	key := hostKey{netip.AddrPortFrom(ip, uint16(host.Port())), host.Foundation(), host.Component(), host.TCPType().String()}
	r.mu.Lock()
	if old, ok := r.names[key]; ok && old != host.Address() {
		r.names[key] = ""
	} else {
		r.names[key] = host.Address()
	}
	r.mu.Unlock()

	// Preserve protocol, priority, ufrag and all candidate extensions. Pion
	// would marshal an unresolved TCP hostname as UDP until it has an IP.
	init := candidate.init
	init.Candidate = strings.Replace(init.Candidate, " "+host.Address()+" ", " "+ip.String()+" ", 1)
	if err := r.add(init); err != nil {
		slog.Debug("direct_mdns_candidate_rejected", "attempt", r.attempt, "port", host.Port(), "error", err)
	}
}

func (r *remoteHosts) selected(host *pion.ICECandidate) (string, netip.Addr) {
	ip, err := netip.ParseAddr(host.Address)
	if err != nil {
		return host.Address, netip.Addr{}
	}
	ip = ip.Unmap()
	key := hostKey{netip.AddrPortFrom(ip, host.Port), host.Foundation, host.Component, host.TCPType}
	r.mu.Lock()
	name := r.names[key]
	r.mu.Unlock()
	if name == "" {
		name = host.Address
	}
	return name, ip
}

// DestinationIP belongs to this selection. A later candidate cannot change it.
func (p PairFacts) DestinationIP() netip.Addr {
	if p.RemotePort == 0 {
		return netip.Addr{}
	}
	if p.resolvedRemote.IsValid() {
		return p.resolvedRemote
	}
	ip, _ := netip.ParseAddr(p.RemoteAddress)
	return ip.Unmap()
}
