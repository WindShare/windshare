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
	// Guarded by registry.mu: records each completed, successful call that
	// supplied a credential to this batch. Allocated lazily on acquisition.
	calls map[string]*credentialCall
}

func (b *issueBatch) CanReuse(service string) bool { return b.reusable[service] }

func (b *issueBatch) recordCall(service string, call *credentialCall) {
	if b.calls == nil {
		b.calls = make(map[string]*credentialCall)
	}
	b.calls[service] = call
}

type credentialCall struct {
	done       chan struct{}
	owner      *issueBatch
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
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return turngrant.Credential{}, ctx.Err()
		case <-call.done:
			if call.err == nil {
				s.mu.Lock()
				b.recordCall(service, call)
				s.mu.Unlock()
			}
			return call.credential, call.err
		}
	}
	call := &credentialCall{done: make(chan struct{}), owner: b, prior: state.latest}
	state.pending = call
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
	} else {
		b.recordCall(service, call)
	}
	close(call.done)
	s.mu.Unlock()
	return call.credential, call.err
}
