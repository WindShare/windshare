package reachability

import (
	"context"
	"errors"
	"net/netip"
	"sync"
)

var errMappingSuperseded = errors.New("endpoint mapping belongs to a later grant")

// Only protocols whose deletion addresses the internal endpoint alone
// participate. A PCP nonce or a UPnP handle has different ownership rules.
type endpointMappingGateway interface {
	EndpointMappingServer() netip.AddrPort
}

type mappingIdentity struct {
	server   netip.AddrPort
	egress   string
	local    netip.AddrPort
	protocol Protocol
}

// A retiring authority can still have a delete in flight when its successor
// starts. Share only the order of writes and the right to revoke, never a
// lease, publication deadline or discovery decision across network changes.
type mappingWrites struct {
	mu      sync.Mutex
	entries map[mappingIdentity]*mappingEntry
}

type mappingEntry struct {
	owner *mappingClaim
	busy  chan struct{}
}

type mappingClaim struct {
	table *mappingWrites
	key   mappingIdentity
}

func (m *mappingWrites) forEndpoint(gateway *gatewayCandidate, endpoint Endpoint) *mappingClaim {
	g, ok := gateway.Gateway.(endpointMappingGateway)
	if !ok {
		return nil
	}
	return &mappingClaim{table: m, key: mappingIdentity{
		server: g.EndpointMappingServer(), egress: endpoint.Egress,
		local: endpoint.Local, protocol: endpoint.Protocol,
	}}
}

// Never hold either state lock over gateway I/O. The caller's existing
// operation deadline includes any wait for a conflicting write.
func (w *mappingClaim) begin(ctx context.Context, previous *leaseTerm) error {
	if w == nil {
		return nil
	}
	m := w.table
	for {
		m.mu.Lock()
		entry := m.entries[w.key]
		if previous != nil && (entry == nil || entry.owner != previous.claim) {
			m.mu.Unlock()
			return errMappingSuperseded
		}
		if entry == nil {
			entry = &mappingEntry{}
			m.entries[w.key] = entry
		}
		wait := entry.busy
		if wait == nil {
			entry.busy = make(chan struct{})
			m.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Only a confirmed grant supersedes the last owner. A failed probe must
// leave the previous owner's cleanup intact.
func (w *mappingClaim) finish(grant *leaseTerm) {
	if w == nil {
		return
	}
	m := w.table
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.entries[w.key]
	if grant != nil {
		entry.owner = w
		grant.claim = w
	}
	close(entry.busy)
	entry.busy = nil
	if entry.owner == nil {
		delete(m.entries, w.key)
	}
}

func (w *mappingClaim) current() bool {
	if w == nil {
		return true
	}
	m := w.table
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.entries[w.key]
	return entry != nil && entry.owner == w
}

func (w *mappingClaim) forget() {
	if w == nil {
		return
	}
	m := w.table
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.entries[w.key]
	if entry == nil || entry.owner != w {
		return
	}
	entry.owner = nil
	if entry.busy == nil {
		delete(m.entries, w.key)
	}
}
