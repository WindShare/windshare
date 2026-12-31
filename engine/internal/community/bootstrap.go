package community

import (
	"context"
	"slices"
	"time"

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

type seedPull struct{ finished bool }

func (p *Pool) startSeeds(ctx context.Context, seeds []string) []*seedPull {
	p.mu.Lock()
	defer p.mu.Unlock()
	pulls := make([]*seedPull, 0, len(seeds))
	for _, seed := range seeds {
		if p.closed || ctx.Err() != nil {
			break
		}
		if pull := p.seedChecks[seed]; pull != nil {
			pulls = append(pulls, pull)
			continue
		}
		pull := &seedPull{}
		p.seedChecks[seed] = pull
		pulls = append(pulls, pull)
		p.workers.Go(func() {
			if err := p.sample(p.ctx, seed); err != nil && p.ctx.Err() == nil {
				p.tracePullFailure(seed, err)
			}
			p.mu.Lock()
			pull.finished = true
			delete(p.seedChecks, seed)
			p.notifyDiscoveryLocked()
			p.mu.Unlock()
		})
	}
	return pulls
}

func (p *Pool) notifyDiscoveryLocked() {
	if p.discoveryChanged != nil {
		close(p.discoveryChanged)
		p.discoveryChanged = nil
	}
}

// Discovery belongs to one share. Any eligible cached proof can win, but
// only overlapping work and checks this share joins can keep it waiting.
type Discovery struct {
	pool        *Pool
	scope       Scope
	refresh     *refreshCycle
	checks      []*verification
	searchUntil time.Time
}

func (p *Pool) BeginDiscovery(scope Scope) *Discovery {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := &Discovery{pool: p, scope: scope}
	if p.cycle != nil && p.cycle.scope == scope {
		d.refresh = p.cycle
	}
	for key, check := range p.inflight {
		if key.scope == scope && key.relay {
			d.checks = append(d.checks, check)
		}
	}
	return d
}

func (d *Discovery) Scope() Scope { return d.scope }

func (d *Discovery) HasOverlap() bool {
	return d.refresh != nil || len(d.checks) > 0
}

type discoveryWatch struct {
	changed   <-chan struct{}
	sampling  bool
	verifying []string
}

func (w discoveryWatch) canAdvance(peers []relayplan.Candidate) bool {
	return w.sampling || slices.ContainsFunc(peers, func(c relayplan.Candidate) bool {
		return slices.Contains(w.verifying, c.Identity)
	})
}

// Subscribe before reading the cache so a final success or failure cannot
// slip between the snapshot and the wait. Only an active seed or refresh
// can supply an as-yet unknown candidate before the cutoff.
func (d *Discovery) watch(pulls []*seedPull, searching bool) discoveryWatch {
	p := d.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.discoveryChanged == nil {
		p.discoveryChanged = make(chan struct{})
	}
	w := discoveryWatch{changed: p.discoveryChanged}
	if searching {
		refreshing := d.refresh != nil && d.refresh == p.cycle && d.refresh.scope == d.scope
		w.sampling = refreshing || slices.ContainsFunc(pulls, func(pull *seedPull) bool { return !pull.finished })
		if w.sampling {
			return w
		}
	}
	for key, check := range p.inflight {
		if !key.relay || key.scope != d.scope || p.peers[key.identity].d.NodeKey != key.nodeKey {
			continue
		}
		if (d.refresh == nil || check.refresh != d.refresh) && !slices.Contains(d.checks, check) {
			continue
		}
		if !searching && (check.started.IsZero() || !check.started.Before(d.searchUntil)) {
			continue
		}
		w.verifying = append(w.verifying, key.identity)
	}
	return w
}

func (d *Discovery) probe(ctx context.Context, peers []relayplan.Candidate, attempted []string) []string {
	for _, c := range peers {
		if len(attempted) >= fanout || slices.Contains(attempted, c.Identity) {
			continue
		}
		attempted = append(attempted, c.Identity)
		check, _ := d.pool.beginCheck(ctx, d.scope, c.Identity, 0, probeLaneForeground)
		if check != nil {
			d.checks = append(d.checks, check)
		}
	}
	return attempted
}

// The sender performs the foreground lookup and optional standby lookup
// serially. Neither a standby nor a late proof restarts the discovery budget.
func (d *Discovery) Lookup(ctx context.Context, seeds []string, eligible func([]relayplan.Candidate) []relayplan.Candidate) []relayplan.Candidate {
	p := d.pool
	if d.searchUntil.IsZero() {
		d.searchUntil = time.Now().Add(p.seedPullBudget)
	}
	search, cancel := context.WithDeadline(ctx, d.searchUntil)
	defer cancel()
	seeds = seeds[:min(len(seeds), fanout)]
	var pulls []*seedPull
	var attempted []string
	for ctx.Err() == nil && p.ctx.Err() == nil {
		searching := search.Err() == nil
		watch := d.watch(pulls, searching)
		peers := eligible(p.Candidates(d.scope))
		var ready []relayplan.Candidate
		for _, c := range peers {
			if c.Verified {
				ready = append(ready, c)
			}
		}
		if len(ready) > 0 {
			return ready
		}
		if searching && len(seeds) > 0 {
			if pulls == nil {
				pulls = p.startSeeds(search, seeds)
				continue
			}
			before := len(attempted)
			attempted = d.probe(search, peers, attempted)
			if len(attempted) != before {
				continue
			}
		}
		if !watch.canAdvance(peers) {
			return nil
		}
		var cutoff <-chan struct{}
		if searching {
			cutoff = search.Done()
		}
		select {
		case <-p.ctx.Done():
			return nil
		case <-ctx.Done():
			return nil
		case <-cutoff:
		case <-watch.changed:
		}
	}
	return nil
}
