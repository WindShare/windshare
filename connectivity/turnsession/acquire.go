package turnsession

import (
	"context"
	"errors"

	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
)

// Selection reads a stable snapshot without nesting session and resolver locks.
// Acquisition checks again because overlapping demands can publish meanwhile.
type issueBatch struct {
	registry *grantRegistry
	reusable map[string]bool
	prior    map[string]p.TURNGrantID
	// Guarded by registry.mu: calls records any in-flight call started or joined
	// by this batch; owned records calls started by this batch so publish can
	// clear unconsumed pending entries without clobbering a newer call.
	calls map[string]*credentialCall
	owned map[string]*credentialCall
}

func (b *issueBatch) CanReuse(service string) bool { return b.reusable[service] }

type credentialCall struct {
	done       chan struct{}
	prior      p.TURNGrantID
	credential turngrant.Credential
	err        error
}

// Discovery and multi-service batches can finish out of order. A success stays
// joinable until install publishes the corresponding grant under the same lock.
func (b *issueBatch) Acquire(ctx context.Context, service string, fetch turngrant.FetchCredential) (turngrant.Credential, error) {
	s := b.registry
	s.mu.Lock()
	state := s.service(service)
	if grant, ok := s.reusable(state.latest); ok {
		credential := s.issued[grant.GrantID].credential
		s.mu.Unlock()
		return credential, nil
	}
	if call := state.pending; call != nil {
		b.calls[service] = call
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return turngrant.Credential{}, ctx.Err()
		case <-call.done:
			return call.credential, call.err
		}
	}
	call := &credentialCall{done: make(chan struct{}), prior: state.latest}
	state.pending = call
	b.calls[service] = call
	b.owned[service] = call
	s.mu.Unlock()

	call.credential, call.err = fetch()
	s.mu.Lock()
	if call.err != nil {
		if state.pending == call {
			state.pending = nil
		}
		// A timeout may already have cost one upstream attempt. Fall back to
		// rebinding until normal renewal instead of forcing another issuance.
		if _, denied := errors.AsType[*turngrant.QuotaDenied](call.err); !denied {
			state.negotiation.clearSuspicion()
		}
	}
	close(call.done)
	s.mu.Unlock()
	return call.credential, call.err
}
