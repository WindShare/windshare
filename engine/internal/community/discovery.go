package community

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
)

// Report a shared proxy problem only when every attempted origin agrees.
// Neither a direct failure nor a successful sibling can implicate the proxy.
type RefreshResult struct {
	ProxyFailure *proxyroute.Failure
}

type discoveryPass struct {
	*Pool
	startWarm func()
	attempts  []error
}

func (p *discoveryPass) pullBatch(ctx context.Context, targets []string) bool {
	if len(targets) == 0 || ctx.Err() != nil {
		return false
	}
	results := make([]error, len(targets))
	pull := func(i int) {
		_, err := p.sample(ctx, targets[i])
		results[i] = err
		if err == nil {
			p.startWarm()
		} else if p.ctx.Err() == nil {
			p.tracePullFailure(targets[i], err)
		}
	}
	if len(targets) == 1 {
		pull(0)
	} else {
		var workers sync.WaitGroup
		for i := range targets {
			workers.Go(func() { pull(i) })
		}
		workers.Wait()
	}
	p.attempts = append(p.attempts, results...)
	return slices.Contains(results, nil)
}

func (p *discoveryPass) pull(cursor int, cached []string, seeds Seeds) bool {
	tried := make(map[string]struct{}, fanout+maxSeedAttempts)
	if len(cached) > 0 && p.ctx.Err() == nil {
		if p.pullBatch(p.ctx, p.nextTargets(cached, cursor, fanout, tried)) {
			return true
		}
	}
	if p.ctx.Err() != nil {
		return false
	}
	return p.pullSeeds(cursor, seeds, tried)
}

// pullSeeds walks bootstrap tiers in strict preference order and advances past
// unreachable seeds within per-tier, total-attempt, and wall-clock caps so a
// dead tier or offline network cannot stall recovery indefinitely.
func (p *discoveryPass) pullSeeds(cursor int, seeds Seeds, tried map[string]struct{}) bool {
	tiers := slices.DeleteFunc([][]string{seeds.Configured, seeds.Active, seeds.Fallback}, func(t []string) bool { return len(t) == 0 })
	if len(tiers) == 0 {
		return false
	}
	budget := p.seedPullBudget
	if budget <= 0 {
		budget = defaultSeedPullBudget
	}
	seedCtx, cancel := context.WithTimeout(p.ctx, budget)
	defer cancel()
	attempts := 0
	deadline, _ := seedCtx.Deadline()
	for i, tier := range tiers {
		// Reserve time and at least one attempt for every remaining tier.
		// Fast failures leave their unused time available to later origins.
		remaining := len(tiers) - i
		tierCtx, endTier := context.WithTimeout(seedCtx, time.Until(deadline)/time.Duration(remaining))
		available := min(maxTierAttempts, maxSeedAttempts-attempts-(remaining-1))
		for available > 0 && tierCtx.Err() == nil {
			limit := min(fanout, available)
			batch := p.nextTargets(tier, cursor, limit, tried)
			if len(batch) == 0 {
				break
			}
			attempts += len(batch)
			available -= len(batch)
			if p.pullBatch(tierCtx, batch) {
				endTier()
				return true
			}
		}
		endTier()
	}
	return false
}

func (p *Pool) targetKey(raw string) string {
	if origin, err := p.client.RelayOrigin(raw); err == nil {
		return origin.String()
	}
	return raw
}

func (p *Pool) nextTargets(targets []string, start, limit int, tried map[string]struct{}) []string {
	if len(targets) == 0 || limit <= 0 {
		return nil
	}
	out := make([]string, 0, min(limit, len(targets)))
	n := len(targets)
	offset := ((start % n) + n) % n
	for i := 0; i < n && len(out) < limit; i++ {
		target := targets[(offset+i)%n]
		key := p.targetKey(target)
		if _, seen := tried[key]; seen {
			continue
		}
		tried[key] = struct{}{}
		out = append(out, target)
	}
	return out
}
