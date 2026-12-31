package community

import (
	"context"
	"slices"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/networkendpoint"
)

// RelayVerified wakes bootstrap waiters without making them wait for unrelated
// seeds or probes. Subscribe before reading Candidates, which rechecks scope.
func (p *Pool) RelayVerified() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.relayVerified == nil {
		p.relayVerified = make(chan struct{})
	}
	return p.relayVerified
}

// UnknownSeeds are discovery origins. The planner deduplicates
// official and configured identities before a target can start any I/O.
func (p *Pool) UnknownSeeds(origins []string) []string {
	var seeds []string
	for _, raw := range origins {
		origin, err := p.client.RelayOrigin(raw)
		if err != nil {
			continue
		}
		base := origin.String()
		ep, err := networkendpoint.NormalizeRelay(base)
		if err != nil {
			continue
		}
		// A known but suppressed peer must not regain eligibility via its seed.
		if p.known(ep.IdentityURL) {
			continue
		}
		seeds = append(seeds, base)
	}
	return seeds
}

func (p *Pool) known(identity string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.peers[identity]
	return ok
}

func (p *Pool) startSeeds(seeds []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, seed := range seeds {
		if p.closed || p.seedChecks[seed] {
			continue
		}
		p.seedChecks[seed] = true
		p.workers.Go(func() {
			if err := p.sample(p.ctx, seed); err != nil && p.ctx.Err() == nil {
				p.tracePullFailure(seed, err)
			}
			p.mu.Lock()
			delete(p.seedChecks, seed)
			p.notifyDiscoveryLocked()
			p.mu.Unlock()
		})
	}
}

func (p *Pool) notifyDiscoveryLocked() {
	if p.discoveryChanged != nil {
		close(p.discoveryChanged)
		p.discoveryChanged = nil
	}
}

// A scoped proof is reusable regardless of which share requested it. Failures
// and empty samples must wake waiters too, so they can stop on an idle pool.
func (p *Pool) discoveryWatch(scope Scope, seeds []string) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	pending := p.cycle != nil && p.cycle.scope == scope
	for key := range p.inflight {
		if key.scope == scope && key.relay {
			pending = true
			break
		}
	}
	for _, seed := range seeds {
		pending = pending || p.seedChecks[seed]
	}
	if !pending {
		return nil
	}
	if p.discoveryChanged == nil {
		p.discoveryChanged = make(chan struct{})
	}
	return p.discoveryChanged
}

func (p *Pool) DiscoveryPending(scope Scope) bool {
	return p.discoveryWatch(scope, nil) != nil
}

// Discover returns the first usable cache snapshot. Without seeds it only
// waits for existing work, so a standby lookup cannot start new network I/O.
func (p *Pool) Discover(ctx context.Context, scope Scope, seeds []string, eligible func([]relayplan.Candidate) []relayplan.Candidate) []relayplan.Candidate {
	// Concurrent shares may continuously replenish the pool's work.
	ctx, cancel := context.WithTimeout(ctx, p.seedPullBudget)
	defer cancel()
	seeds = seeds[:min(len(seeds), fanout)]
	var attempted []string
	started := false
	for ctx.Err() == nil {
		// Subscribe before reading the cache to avoid missing the last proof.
		changed := p.discoveryWatch(scope, seeds)
		peers := eligible(p.Candidates(scope))
		var ready []relayplan.Candidate
		for _, c := range peers {
			if c.Verified {
				ready = append(ready, c)
			}
		}
		if len(ready) > 0 {
			return ready
		}
		if len(seeds) > 0 {
			if !started {
				p.startSeeds(seeds)
				started = true
				continue
			}
			before := len(attempted)
			for _, c := range peers {
				if len(attempted) < fanout && !slices.Contains(attempted, c.Identity) {
					attempted = append(attempted, c.Identity)
					_, _ = p.beginCheck(ctx, scope, c.Identity, 0, probeLaneForeground)
				}
			}
			if len(attempted) != before {
				continue
			}
		}
		if changed == nil {
			return nil
		}
		select {
		case <-p.ctx.Done():
			return nil
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
	return nil
}
