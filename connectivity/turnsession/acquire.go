package turnsession

import (
	"context"

	"github.com/windshare/windshare/core/session/turngrant"
)

type credentialCall struct {
	done       chan struct{}
	credential turngrant.Credential
	err        error
}

// Discovery and multi-service batches can finish out of order. A success stays
// joinable until install publishes the corresponding grant under the same lock.
func (s *grantRegistry) acquire(ctx context.Context, service string, fetch turngrant.FetchCredential) (turngrant.Credential, error) {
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
			return call.credential, call.err
		}
	}
	call := &credentialCall{done: make(chan struct{})}
	state.pending = call
	s.mu.Unlock()

	call.credential, call.err = fetch()
	s.mu.Lock()
	if call.err != nil {
		state.pending = nil
	}
	close(call.done)
	s.mu.Unlock()
	return call.credential, call.err
}
