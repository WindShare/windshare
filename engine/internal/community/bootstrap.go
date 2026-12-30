package community

import (
	"context"
	"sync"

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

// RelayChecks belongs to a single startup. The pool owns the underlying I/O,
// so leaving the race cannot cancel a check shared with another sender.
type RelayChecks map[string]*verification

func (p *Pool) PendingRelays(scope Scope) RelayChecks {
	p.mu.Lock()
	defer p.mu.Unlock()
	var pending RelayChecks
	for key, job := range p.inflight {
		if key.scope != scope || !key.relay || p.peers[key.identity].d.NodeKey != key.nodeKey {
			continue
		}
		if pending == nil {
			pending = make(RelayChecks)
		}
		pending[key.identity] = job
	}
	return pending
}

// NextVerified joins only these jobs. Subscribe before inspecting done so
// another success cannot slip between the snapshot and a slow sibling. Failure
// doesn't signal RelayVerified, but the last job always closes its own channel.
func (p *Pool) NextVerified(ctx context.Context, pending RelayChecks) []string {
	for len(pending) != 0 && ctx.Err() == nil {
		verified := p.RelayVerified()
		var remaining <-chan struct{}
		var ready []string
		for identity, job := range pending {
			select {
			case <-job.done:
				delete(pending, identity)
				if job.cached {
					ready = append(ready, identity)
				}
			default:
				remaining = job.done
			}
		}
		// Return all completions together so map iteration cannot choose the
		// winner when a single registration slot remains.
		if len(ready) > 0 || remaining == nil {
			return ready
		}
		select {
		case <-ctx.Done():
			return nil
		case <-verified:
		case <-remaining:
		}
	}
	return nil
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

// Discover races a bounded foreground sample with the shared background
// refresh. Only the planner's eligible peers may consume verification slots.
// The first verified route can register without waiting for sibling requests.
func (p *Pool) Discover(ctx context.Context, scope Scope, seeds []string, eligible func() []relayplan.Candidate) (relayplan.Candidate, bool) {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	seeds = seeds[:min(len(seeds), fanout)]
	done := make(chan struct{}, len(seeds)+fanout)
	pending := len(seeds)
	for _, seed := range seeds {
		workers.Go(func() {
			if err := p.discoverSeed(ctx, seed); err != nil && ctx.Err() == nil {
				p.tracePullFailure(seed, err)
			}
			done <- struct{}{}
		})
	}
	attempted := make(map[string]bool, fanout)
	for ctx.Err() == nil {
		verified := p.RelayVerified()
		for _, c := range eligible() {
			if c.Verified {
				return c, true
			}
			if attempted[c.Identity] || len(attempted) >= fanout {
				continue
			}
			attempted[c.Identity] = true
			pending++
			workers.Go(func() {
				_ = p.Verify(ctx, scope, c.Identity)
				done <- struct{}{}
			})
		}
		if pending == 0 {
			break
		}
		select {
		case <-ctx.Done():
		case <-verified:
		case <-done:
			pending--
		}
	}
	return relayplan.Candidate{}, false
}

func (p *Pool) discoverSeed(ctx context.Context, seed string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return context.Canceled
	}
	job := p.seedChecks[seed]
	if job == nil {
		job = &probe{done: make(chan struct{})}
		p.seedChecks[seed] = job
		p.workers.Go(func() {
			job.err = p.sample(p.ctx, seed)
			p.mu.Lock()
			defer p.mu.Unlock()
			delete(p.seedChecks, seed)
			close(job.done)
		})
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
