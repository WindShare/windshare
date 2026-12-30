package community

import (
	"context"
	"iter"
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

type seedSample struct {
	probe
	identities []string
}

func (p *Pool) startSeed(seed string) *seedSample {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	job := p.seedChecks[seed]
	if job == nil {
		job = &seedSample{probe: probe{done: make(chan struct{})}}
		p.seedChecks[seed] = job
		p.workers.Go(func() {
			job.identities, job.err = p.sample(p.ctx, seed)
			if job.err != nil && p.ctx.Err() == nil {
				p.tracePullFailure(seed, job.err)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			delete(p.seedChecks, seed)
			close(job.done)
			p.notifyDiscoveryLocked()
		})
	}
	return job
}

// RelayRound follows only the work of one startup. A refresh may schedule
// another warm batch after its first proof, even while registration runs.
type RelayRound struct {
	pool      *Pool
	scope     Scope
	refresh   *refreshCycle
	seen      int
	checks    map[string]*verification
	seeds     []*seedSample
	verified  []string
	referrals []string
	attempted []string
}

func (p *Pool) BeginRelayRound(scope Scope) *RelayRound {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := &RelayRound{pool: p, scope: scope}
	if p.cycle != nil && p.cycle.scope == scope {
		r.refresh = p.cycle
		r.seen = len(p.cycle.relays)
	}
	for _, job := range p.inflight {
		r.trackLocked(job)
	}
	return r
}

func (r *RelayRound) trackLocked(job *verification) {
	key := job.key
	if key.scope != r.scope || !key.relay || r.pool.peers[key.identity].d.NodeKey != key.nodeKey {
		return
	}
	r.track(job)
}

func (r *RelayRound) track(job *verification) {
	if r.checks == nil {
		r.checks = make(map[string]*verification)
	}
	r.checks[job.key.identity] = job
}

func (r *RelayRound) Exclude(identity string) {
	delete(r.checks, identity)
}

func (r *RelayRound) Pending() bool {
	return r.refresh != nil || len(r.checks) != 0 || len(r.seeds) != 0
}

// A failed check or an empty last seed must also release a waiting share.
// Notifications carry no eligibility: unrelated activity cannot extend a round.
func (p *Pool) notifyDiscoveryLocked() {
	if p.discoveryChanged != nil {
		close(p.discoveryChanged)
		p.discoveryChanged = nil
	}
}

func (r *RelayRound) watch() <-chan struct{} {
	p := r.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if cycle := r.refresh; cycle != nil {
		for _, job := range cycle.relays[r.seen:] {
			r.trackLocked(job)
		}
		r.seen = len(cycle.relays)
		if p.cycle != cycle || cycle.scope != r.scope {
			r.refresh = nil
		}
	}
	if p.discoveryChanged == nil {
		p.discoveryChanged = make(chan struct{})
	}
	return p.discoveryChanged
}

func (r *RelayRound) wait(ctx context.Context, changed <-chan struct{}) bool {
	if !r.Pending() {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-r.pool.ctx.Done():
		return false
	case <-changed:
		return true
	}
}

// Only replies from the seeds already in this round may supply a cold
// verification after the first route yields. Never resample a finished seed.
func (r *RelayRound) collect() {
	r.seeds = slices.DeleteFunc(r.seeds, func(job *seedSample) bool {
		select {
		case <-job.done:
			r.referrals = append(r.referrals, job.identities...)
			return true
		default:
			return false
		}
	})
	for identity, job := range r.checks {
		select {
		case <-job.done:
			delete(r.checks, identity)
			if job.cached {
				r.verified = append(r.verified, identity)
			}
		default:
		}
	}
}

func (r *RelayRound) probe(ctx context.Context, identity string) {
	if len(r.attempted) >= fanout || slices.Contains(r.attempted, identity) {
		return
	}
	r.attempted = append(r.attempted, identity)
	job, err := r.pool.beginCheck(ctx, r.scope, identity, 0, probeLaneForeground)
	if job == nil {
		// Another caller can finish verification between ranking and joining.
		if err == nil {
			r.verified = append(r.verified, identity)
		}
		return
	}
	// A server deadline can reject the probe synchronously. No worker will
	// signal discovery in that case.
	select {
	case <-job.done:
		if !job.cached {
			return
		}
	default:
	}
	r.track(job)
}

// Filtering before ranking prevents ineligible identities from consuming
// the planner's limited reserve.
type RankRelays func([]relayplan.Candidate) []relayplan.Candidate

func (r *RelayRound) split(candidates []relayplan.Candidate) (ready, cold []relayplan.Candidate) {
	for _, c := range candidates {
		if c.Verified {
			r.Exclude(c.Identity)
			ready = append(ready, c)
		} else {
			cold = append(cold, c)
		}
	}
	if len(ready) == 0 {
		r.prune(cold)
	}
	return ready, cold
}

// The first registration can proceed without waiting for any sibling.
func (r *RelayRound) Discover(ctx context.Context, seeds []string, eligible RankRelays) (relayplan.Candidate, bool) {
	for ctx.Err() == nil {
		changed := r.watch()
		r.collect()
		peers := r.pool.Candidates(r.scope)
		// A single free slot can hide an already verified sibling in the
		// ranked plan. Keep the scoped proofs so it can compete for that
		// same slot once the first route yields.
		r.verified = nil
		for _, c := range peers {
			if c.Verified {
				r.verified = append(r.verified, c.Identity)
			}
		}
		ready, cold := r.split(eligible(peers))
		if len(ready) > 0 {
			return ready[0], true
		}
		r.verified = nil
		// A shared refresh may already have supplied a winner since planning.
		// Start the foreground sample at most once and only on a cache miss.
		for _, seed := range seeds[:min(len(seeds), fanout)] {
			if ctx.Err() != nil {
				return relayplan.Candidate{}, false
			}
			if job := r.pool.startSeed(seed); job != nil {
				r.seeds = append(r.seeds, job)
			}
		}
		seeds = nil
		r.referrals = nil
		for _, c := range cold {
			r.probe(ctx, c.Identity)
		}
		if len(r.verified) != 0 {
			continue
		}
		if !r.wait(ctx, changed) {
			break
		}
	}
	return relayplan.Candidate{}, false
}

// A disabled identity or a cooled route cannot keep startup alive just
// because a different share is checking it.
func (r *RelayRound) prune(candidates []relayplan.Candidate) {
	for id := range r.checks {
		if !slices.ContainsFunc(candidates, func(c relayplan.Candidate) bool { return c.Identity == id }) {
			r.Exclude(id)
		}
	}
}

func (r *RelayRound) outsideRound(c relayplan.Candidate) bool {
	return r.checks[c.Identity] == nil && !slices.Contains(r.verified, c.Identity) && !slices.Contains(r.referrals, c.Identity)
}

// Standbys starts with an immediate snapshot so an idle watch cannot mask a
// login prompt. Each later batch is ranked together, independent of map order.
func (r *RelayRound) Standbys(ctx context.Context, eligible RankRelays) iter.Seq[[]relayplan.Candidate] {
	return func(yield func([]relayplan.Candidate) bool) {
		first := true
		for ctx.Err() == nil {
			changed := r.watch()
			r.collect()
			peers := slices.DeleteFunc(r.pool.Candidates(r.scope), r.outsideRound)
			r.verified = nil
			ready, cold := r.split(eligible(peers))
			if (first || len(ready) > 0) && !yield(ready) {
				return
			}
			first = false
			for _, c := range cold {
				if slices.Contains(r.referrals, c.Identity) {
					r.probe(ctx, c.Identity)
				}
			}
			r.referrals = nil
			if len(r.verified) != 0 {
				continue
			}
			if !r.wait(ctx, changed) {
				return
			}
		}
	}
}
