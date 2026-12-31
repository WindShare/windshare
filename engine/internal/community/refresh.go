package community

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/relayretry"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
)

// Seeds groups untrusted bootstrap origins into ordered fallback tiers.
// Local cached peers are always consulted before any bootstrap tier.
type Seeds struct {
	Configured []string
	Active     []string
	Fallback   []string
}

func (s Seeds) clone() Seeds {
	return Seeds{
		Configured: slices.Clone(s.Configured),
		Active:     slices.Clone(s.Active),
		Fallback:   slices.Clone(s.Fallback),
	}
}

type refreshCycle struct {
	result RefreshResult
	done   chan struct{}
	scope  Scope
}

// advanceScope records a newer non-empty scope without letting a delayed
// caller roll the network generation backwards.
func (c *refreshCycle) advanceScope(next Scope) {
	if next.Origin == "" {
		return
	}
	if c.scope.Origin == "" || next.Generation > c.scope.Generation || (next.Generation == c.scope.Generation && next.Origin != c.scope.Origin) {
		c.scope = next
	}
}

// Refresh coalesces startup bootstrapping and periodic pool maintenance.
// Shared I/O runs on the pool lifetime context so caller cancellation only
// unblocks that caller's wait without poisoning coalesced refreshers or probes.
func (p *Pool) Refresh(ctx context.Context, scope Scope, seeds Seeds) RefreshResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if p == nil || ctx.Err() != nil {
		return RefreshResult{}
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return RefreshResult{}
	}
	running := p.cycle
	if running != nil {
		previous := running.scope
		running.advanceScope(scope)
		if running.scope != previous {
			p.notifyDiscoveryLocked()
		}
	} else {
		running = &refreshCycle{done: make(chan struct{}), scope: scope}
		p.cycle = running
		cursor := p.cursor
		p.cursor += fanout
		clonedSeeds := seeds.clone()
		p.workers.Go(func() {
			p.runRefresh(running, cursor, clonedSeeds)
			p.mu.Lock()
			p.cycle = nil
			close(running.done)
			p.notifyDiscoveryLocked()
			p.mu.Unlock()
		})
	}
	p.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-p.ctx.Done():
	case <-running.done:
		return running.result
	}
	return RefreshResult{}
}

func (p *Pool) runRefresh(cycle *refreshCycle, cursor int, seeds Seeds) {
	records := p.records()
	cached := make([]string, 0, len(records))
	for _, entry := range records {
		cached = append(cached, entry.d.RelayBaseURL())
	}
	var initial sync.WaitGroup
	var initialAttempted []string
	var warmedScope Scope
	// Overlap verification with the rest of the batch. A slow sibling must
	// neither stall a cold share nor be cancelled before it can populate the cache.
	startWarm := sync.OnceFunc(func() {
		p.mu.Lock()
		warmedScope = cycle.scope
		p.mu.Unlock()
		initial.Go(func() { initialAttempted = p.warm(p.ctx, warmedScope, cursor, fanout, nil) })
	})
	if len(records) > 0 {
		startWarm()
	}
	pass := discoveryPass{Pool: p, startWarm: startWarm}
	pulled := pass.pull(cursor, cached, seeds)
	cycle.result.ProxyFailure = proxyroute.SharedFailure(pass.attempts)
	records = p.records()
	if p.path != "" && len(records) > 0 && p.ctx.Err() == nil {
		raw := make([]json.RawMessage, 0, len(records))
		for _, r := range records {
			raw = append(raw, r.raw)
		}
		data, _ := json.Marshal(raw)
		if err := statefile.Write(p.ctx, p.path, data); err != nil && p.ctx.Err() == nil {
			p.trace("community_cache_failed", p.path, err.Error())
		}
	}
	initial.Wait()
	if p.ctx.Err() != nil {
		return
	}
	p.mu.Lock()
	currentScope := cycle.scope
	p.mu.Unlock()
	if warmedScope.Origin == "" {
		warmedScope = currentScope
		if warmedScope.Origin != "" {
			p.warm(p.ctx, warmedScope, cursor, fanout, nil)
		}
	} else if warmedScope == currentScope {
		// Stale caches may fail initial warming before pull discovers healthy
		// peers from seeds; fill remaining fanout slots once without re-probing
		// peers already attempted in this cycle or amplifying offline probes.
		verified := p.verifiedCount(warmedScope)
		if verified < fanout && (pulled || verified > 0) {
			exclude := make(map[string]struct{}, len(initialAttempted))
			for _, id := range initialAttempted {
				exclude[id] = struct{}{}
			}
			p.warm(p.ctx, warmedScope, cursor, fanout-verified, exclude)
		}
	}
	// A coalesced caller may arrive mid-cycle with a newer frontend origin or
	// network generation. Re-warm once for that latest scope so callers do not
	// wait until the next scheduled refresh with only old observations.
	p.mu.Lock()
	latestScope := cycle.scope
	p.mu.Unlock()
	if latestScope.Origin != "" && latestScope != warmedScope && p.ctx.Err() == nil {
		p.warm(p.ctx, latestScope, cursor, fanout, nil)
	}
}

func warmEligible(entry peer) bool {
	return entry.d.OffersCommunityService()
}

func warmVerified(entry peer, scope Scope, now time.Time) bool {
	if !warmEligible(entry) {
		return false
	}
	if entry.d.PublicRelay == serviceauthority.RelayAnonymous && entry.d.Services.Relay {
		return entry.verified(scope, now)
	}
	return entry.host.valid(scope.Generation, now)
}

func (p *Pool) verifiedCount(scope Scope) int {
	if scope.Origin == "" {
		return 0
	}
	now := p.now()
	count := 0
	for _, entry := range p.records() {
		if warmVerified(entry, scope, now) {
			count++
		}
	}
	return count
}

func (p *Pool) warm(ctx context.Context, scope Scope, cursor, limit int, exclude map[string]struct{}) []string {
	if scope.Origin == "" || limit <= 0 {
		return nil
	}
	records := p.records()
	now := p.now()
	// Prefer names for the supplemental slot. Rotate within each tier so a
	// stale peer cannot monopolize the bounded startup probes.
	var candidates []peer
	for i := range records {
		entry := records[(cursor+i)%len(records)]
		if !warmEligible(entry) || entry.warmBlocked(scope, now) || !p.probeRetryAt(entry, scope, probeLaneBackground, now).IsZero() {
			continue
		}
		if exclude != nil {
			if _, skip := exclude[entry.d.RelayEndpoint]; skip || warmVerified(entry, scope, now) {
				continue
			}
		}
		candidates = append(candidates, entry)
	}
	if len(candidates) == 0 {
		return nil
	}
	isLiteral := func(x peer) bool {
		u, _ := url.Parse(x.d.RelayEndpoint)
		_, err := netip.ParseAddr(u.Hostname())
		return err == nil
	}
	slices.SortStableFunc(candidates, func(a, b peer) int {
		ra, rb := a.d.PublicRelay == serviceauthority.RelayAnonymous, b.d.PublicRelay == serviceauthority.RelayAnonymous
		if ra != rb {
			if ra {
				return -1
			}
			return 1
		}
		if isLiteral(a) == isLiteral(b) {
			return 0
		}
		if isLiteral(a) {
			return 1
		}
		return -1
	})
	selected := candidates[:min(limit, len(candidates))]
	attempted := make([]string, 0, len(selected))
	var workers sync.WaitGroup
	for _, entry := range selected {
		attempted = append(attempted, entry.d.RelayEndpoint)
		workers.Go(func() {
			_ = p.check(ctx, scope, entry.d.RelayEndpoint, minWarmValidity, probeLaneBackground)
		})
	}
	workers.Wait()
	return attempted
}

type probeLane uint8

const (
	probeLaneBackground probeLane = iota
	probeLaneForeground
)

type probeKey struct {
	scope    Scope
	identity string
	nodeKey  string
	relay    bool
}

// A published relay can outlive its discovery entry. A different key or a
// STUN-only probe at the same endpoint cannot establish its binding.
func verificationKey(scope Scope, d serviceauthority.GossipDescriptor) probeKey {
	return probeKey{scope, d.RelayEndpoint, d.NodeKey, d.Services.Relay && d.PublicRelay == serviceauthority.RelayAnonymous}
}

type verification struct {
	// Discovery can follow a shared refresh, but a queued check has no I/O
	// deadline until it owns a probe slot. Both fields are protected by Pool.mu.
	refresh *refreshCycle
	started time.Time
	done    chan struct{}
	err     error
	key     probeKey
	host    hostObservation
	cached  bool
}

func (p *Pool) Verify(ctx context.Context, scope Scope, identity string) error {
	_, err := p.verifiedRelay(ctx, scope, identity)
	return err
}

func (p *Pool) verifiedRelay(ctx context.Context, scope Scope, identity string) (peer, error) {
	if err := p.check(ctx, scope, identity, 0, probeLaneForeground); err != nil {
		return peer{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	entry := p.peers[identity]
	if entry.d.Authority != nil || entry.d.PublicRelay != serviceauthority.RelayAnonymous || !entry.d.Services.Relay || !entry.verified(scope, now) || int64(entry.d.ExpiresAt) <= now.Unix() {
		return peer{}, errors.New("anonymous relay unavailable")
	}
	return entry, nil
}

func (p *Pool) check(ctx context.Context, scope Scope, identity string, minValidity time.Duration, lane probeLane) error {
	if ctx == nil {
		ctx = context.Background()
	}
	running, err := p.beginCheck(ctx, scope, identity, minValidity, lane)
	if running == nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.ctx.Done():
		return p.ctx.Err()
	case <-running.done:
		if running.err == nil && !running.cached {
			return serviceauthority.ErrExpired
		}
		return running.err
	}
}

func (p *Pool) beginCheck(ctx context.Context, scope Scope, identity string, minValidity time.Duration, lane probeLane) (*verification, error) {
	if p == nil {
		return nil, serviceauthority.ErrExpired
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, p.ctx.Err()
	}
	now := p.now()
	entry, ok := p.peers[identity]
	if !ok || int64(entry.d.ExpiresAt) <= now.Unix() {
		return nil, serviceauthority.ErrExpired
	}
	relayTarget := entry.d.PublicRelay == serviceauthority.RelayAnonymous && entry.d.Services.Relay
	fresh := entry.host.valid(scope.Generation, now.Add(minValidity))
	if relayTarget {
		fresh = entry.verified(scope, now.Add(minValidity))
	}
	if fresh {
		return nil, nil
	}
	// Fast-fail policy refusals and live-signed relay unavailability so concurrent
	// plans do not re-dial a node that already refused this scope. Transient
	// errors still allow an explicit Verify when relayplan falls back to the sole
	// remaining candidate.
	if entry.d.PublicRelay == serviceauthority.RelayAnonymous && entry.relaySuppressed(now) {
		return nil, errors.New("anonymous relay unavailable")
	}
	if b, failed := entry.failureState(scope, now); failed && b.blocksVerification(now) {
		return nil, errors.New("community verification backed off")
	}
	running := p.startProbeLocked(scope, entry, lane)
	if lane == probeLaneBackground {
		running.refresh = p.cycle
	}
	return running, nil
}

func (p *Pool) probeRetryAt(entry peer, scope Scope, lane probeLane, now time.Time) time.Time {
	d := entry.d
	if !d.Services.Relay || d.PublicRelay != serviceauthority.RelayAnonymous {
		return time.Time{}
	}
	// A throttled peer needs a warm slot only to refresh an independent
	// STUN observation that is missing, expiring or from another network.
	if lane == probeLaneBackground && d.Services.STUN && !entry.host.valid(scope.Generation, now.Add(minWarmValidity)) {
		return time.Time{}
	}
	return p.deadlines.Until(d.RelayEndpoint, now)
}

func (p *Pool) startProbeLocked(scope Scope, entry peer, lane probeLane) *verification {
	d := entry.d
	key := verificationKey(scope, d)
	if running := p.inflight[key]; running != nil {
		return running
	}
	running := &verification{done: make(chan struct{}), key: key}
	if until := p.probeRetryAt(entry, scope, lane, p.now()); !until.IsZero() {
		running.err = &relayretry.Deferred{Until: until}
		close(running.done)
		return running
	}
	p.inflight[key] = running
	p.workers.Go(func() { p.runProbe(running, d, lane) })
	return running
}

func (p *Pool) probeSlots(lane probeLane) chan struct{} {
	if lane == probeLaneForeground {
		return p.verifyProbes
	}
	return p.warmProbes
}

func (p *Pool) runProbe(running *verification, d serviceauthority.GossipDescriptor, lane probeLane) {
	job := running.key
	slots := p.probeSlots(lane)
	select {
	case slots <- struct{}{}:
		p.mu.Lock()
		running.started = time.Now()
		p.mu.Unlock()
		ctx, cancel := context.WithDeadline(p.ctx, running.started.Add(requestTimeout))
		running.host, running.err = p.verify(ctx, job.scope, d)
		cancel()
		<-slots
	case <-p.ctx.Done():
		running.err = p.ctx.Err()
	}
	p.mu.Lock()
	if running.err == nil {
		running.cached = p.rememberLocked(d, job.scope, running.host)
	} else if p.ctx.Err() == nil {
		p.recordProbeFailureLocked(job.identity, job.scope, d, running.err, p.now())
	}
	delete(p.inflight, job)
	close(running.done)
	p.notifyDiscoveryLocked()
	p.mu.Unlock()
}

func publicPrefix(ip netip.Addr) netip.Prefix {
	bits := 48
	if ip.Is4() {
		bits = 24
	}
	return netip.PrefixFrom(ip, bits).Masked()
}

func (p *Pool) Transport() *http.Client { return p.http }

// STUN returns live-verified community STUN endpoints for the current network
// generation. Native UDP STUN does not depend on browser WebSocket Origin, so
// validity is keyed on network generation, descriptor lifetime, and dial policy.
func (p *Pool) STUN(generation uint64) []icepolicy.Endpoint {
	if p == nil || generation == 0 {
		return nil
	}
	now := p.now()
	var out []icepolicy.Endpoint
	admitted := make(sourceSet)
	for _, r := range p.records() {
		v := r.host
		if v.generation != generation || !v.until.After(now) || len(v.stun) == 0 || !p.client.Permits(v.publicIP) {
			continue
		}
		if !admitted.add(r.quotaKey()) {
			continue
		}
		family := "ipv6"
		if v.publicIP.Is4() {
			family = "ipv4"
		}
		for _, raw := range v.stun {
			out = append(out, icepolicy.Endpoint{ID: "community:" + raw, URL: raw, Trust: "community", FailureDomain: publicPrefix(v.publicIP).String(), Family: family, Enabled: true})
		}
	}
	return out
}
