package community

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/connectivity/relayretry"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/relayprofile"
)

// The endpoint, signing key and Origin belong to the published route. Its
// source observation belongs to an egress and can outlive discovery eviction.
type registrationSource struct {
	pool       *Pool
	origin     string
	binding    serviceauthority.GossipDescriptor
	generation func() uint64

	// Protected by pool.mu. A pending check never owns a registration slot.
	key     quotaKey
	pending *verification
}

func (p *Pool) Registration(ctx context.Context, origin, identity string, generation func() uint64) (relayprofile.ReserveSource, error) {
	entry, err := p.verifiedRelay(ctx, Scope{Origin: origin, Generation: generation()}, identity)
	if err != nil {
		return nil, err
	}
	source := &registrationSource{
		pool: p, origin: origin, binding: entry.d, generation: generation, key: entry.quotaKey(),
	}
	return source.reserve, nil
}

func (s *registrationSource) reserve() relayprofile.SourceReservation {
	p := s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return relayprofile.SourceReservation{Failure: p.ctx.Err(), RetryAfter: maxProbeBackoff}
	}
	generation := s.generation()
	if s.key.generation != generation {
		scope := Scope{Origin: s.origin, Generation: generation}
		host, wait := s.observeLocked(scope)
		if wait.CheckDone != nil || wait.Failure != nil {
			return wait
		}
		if p.sink.Enabled() {
			p.sink.Emit(diagnostics.New("community_registration_rebound", diagnostics.Fields{
				"endpoint":            diagnostics.Text(s.binding.RelayEndpoint),
				"previous_generation": diagnostics.Uint(s.key.generation),
				"network_generation":  diagnostics.Uint(generation),
				"delegated":           diagnostics.Bool(host.delegatedSite != ""),
			}).At(p.now()))
		}
		s.key = host.quotaKey(s.binding.RelayEndpoint)
	}
	release, changed := p.registrations.tryReserve(s.key)
	if changed != nil {
		p.trace("community_admission_deferred", s.key.identity, "source_quota")
	}
	return relayprofile.SourceReservation{Release: release, Changed: changed}
}

func (s *registrationSource) observeLocked(scope Scope) (hostObservation, relayprofile.SourceReservation) {
	p := s.pool
	now := p.now()
	entry := p.peers[s.binding.RelayEndpoint]
	if s.pending != nil && s.pending.key.scope != scope {
		// A second network change can wake the sender before this check completes.
		s.pending = nil
	}
	if entry.d.NodeKey != s.binding.NodeKey {
		// A replacement at the same URL cannot lend this share its observations.
		entry = peer{}
	}
	if entry.verified(scope, now) {
		s.pending = nil
		return entry.host, relayprofile.SourceReservation{}
	}
	if s.pending == nil {
		if delay := sourceBackoff(entry, scope, now); delay > 0 {
			return hostObservation{}, relayprofile.SourceReservation{Failure: errors.New("community verification backed off"), RetryAfter: delay}
		}
		s.pending = p.startProbeLocked(scope, peer{d: s.binding}, probeLaneForeground)
	}
	check := s.pending
	select {
	case <-check.done:
		s.pending = nil
		if check.err != nil {
			if wait, ok := errors.AsType[*relayretry.Deferred](check.err); ok {
				return hostObservation{}, relayprofile.SourceReservation{Failure: check.err, RetryAfter: max(0, wait.Until.Sub(now))}
			}
			delay := sourceBackoff(entry, scope, now)
			if delay <= 0 {
				delay = transientProbeBackoff[0]
			}
			return hostObservation{}, relayprofile.SourceReservation{Failure: check.err, RetryAfter: delay}
		}
		// Discovery may have evicted this route. Its fresh signed proof still
		// authorizes the original binding without repopulating the catalog.
		return check.host, relayprofile.SourceReservation{}
	default:
		return hostObservation{}, relayprofile.SourceReservation{CheckDone: check.done}
	}
}

func sourceBackoff(entry peer, scope Scope, now time.Time) time.Duration {
	failure, _ := entry.failureState(scope, now)
	return max(entry.relaySuppressedUntil.Sub(now), failure.until.Sub(now))
}
