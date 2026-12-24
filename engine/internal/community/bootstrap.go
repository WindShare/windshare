package community

import (
	"context"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/serviceauthority"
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

// UnknownSeeds are provisional probe targets. The planner deduplicates
// official and configured identities before a target can start any I/O.
func (p *Pool) UnknownSeeds(origins []string) []string {
	var seeds []string
	for _, raw := range origins {
		origin, err := p.policy.RelayOrigin(raw)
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

// No seed is trusted as a relay. Only a signed record for the exact planned
// endpoint can reach live verification, which also checks anonymous access
// and the receiver frontend's Origin before the route can enter the link.
func (p *Pool) VerifyCandidate(ctx context.Context, scope Scope, candidate relayplan.Candidate) error {
	if !p.known(candidate.Identity) {
		if err := p.discoverSeed(ctx, candidate); err != nil {
			return err
		}
	}
	return p.Verify(ctx, scope, candidate.Identity)
}

func (p *Pool) discoverSeed(ctx context.Context, candidate relayplan.Candidate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return context.Canceled
	}
	identity := candidate.Identity
	if _, ok := p.peers[identity]; ok {
		p.mu.Unlock()
		return nil
	}
	job := p.seedChecks[identity]
	if job == nil {
		job = &probe{done: make(chan struct{})}
		p.seedChecks[identity] = job
		p.workers.Add(1)
		go func() {
			defer p.workers.Done()
			job.err = p.sample(p.ctx, candidate.URL)
			p.mu.Lock()
			defer p.mu.Unlock()
			if _, ok := p.peers[identity]; !ok && job.err == nil {
				job.err = serviceauthority.ErrExpired
			}
			delete(p.seedChecks, identity)
			close(job.done)
		}()
	}
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.ctx.Done():
		return p.ctx.Err()
	case <-job.done:
		return job.err
	}
}
