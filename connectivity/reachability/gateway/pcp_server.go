package gateway

import (
	"context"
	"errors"
	"net/netip"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const (
	// Our entire default window is shorter than RFC 6887's recommended
	// initial timeout. Leave room for one retry and start the alternate
	// earlier so a silent preferred address need not cost a whole retry.
	pcpRetransmitAfter = r.DefaultOperationTimeout / 2
	pcpAlternateDelay  = pcpRetransmitAfter / 2
	// Avoid bursts on crowded lists and MAPs too late to collect their grant.
	pcpMinReplyTime = 100 * time.Millisecond
)

// Authority supplies the demand-bound deadline. Standalone clients share
// the same default across all servers, addresses and retransmissions.
func pcpWindow(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, r.DefaultOperationTimeout)
}

func pcpTimeLeft(ctx context.Context) time.Duration {
	deadline, _ := ctx.Deadline()
	return time.Until(deadline)
}

func pcpSlot(ctx context.Context, remaining int) time.Duration {
	return max(pcpMinReplyTime, pcpTimeLeft(ctx)/time.Duration(remaining))
}

// Reserve time for later independent servers, or for the remaining serial
// alternates. The preferred socket always has the entire server window.
func pcpShare(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	if remaining == 1 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, pcpSlot(ctx, remaining))
}

func (p *discoveredPCP) createFrom(ctx context.Context, request r.Request, servers []PCPServer) (r.Lease, error) {
	ctx, cancel := pcpWindow(ctx)
	defer cancel()
	for i, server := range servers {
		if err := ctx.Err(); err != nil {
			return r.Lease{}, err
		}
		if i > 0 && pcpTimeLeft(ctx) < pcpMinReplyTime {
			break
		}
		// RFC 7488 §§3–4: all addresses of a server refer to one mapping.
		// Independent servers must never share a nonce or compete for a lease.
		token, err := p.fallback.newToken()
		if err != nil {
			return r.Lease{}, err
		}
		window, stop := pcpShare(ctx, len(servers)-i)
		result := p.fallback.probeServer(window, request, token, server.Addresses)
		lease, err := result.finish(window, request)
		stop()
		if err == nil {
			lease.Token = discoveredToken{server: result.client.Server, token: lease.Token}
			return lease, nil
		}
		if ctx.Err() != nil {
			return r.Lease{}, ctx.Err()
		}
		if i+1 < len(servers) {
			result.client.trace(request, "pcp-server-failed", err)
		}
	}
	return r.Lease{}, r.ErrUnavailable
}

// The preferred address and one sequential chain of alternates are the
// only possible concurrent senders. Join both before returning authority:
// a late second grant is the same mapping and must never delete the winner.
func (p PCP) probeServer(ctx context.Context, request r.Request, token pcpToken, addresses []netip.Addr) pcpResult {
	p.Server = netip.AddrPortFrom(addresses[0], controlPort)
	previous := r.Lease{Token: token}
	if len(addresses) == 1 || pcpTimeLeft(ctx) < pcpMinReplyTime {
		return p.attempt(ctx, request, previous)
	}

	work, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan pcpResult, 2)
	best := pcpResult{client: p, err: r.ErrUnavailable}
	for len(addresses) > 1 {
		go func(primary PCP) { results <- primary.attempt(work, request, previous) }(p)
		timer := time.NewTimer(min(pcpAlternateDelay, pcpSlot(ctx, len(addresses))))
		select {
		case primary := <-results:
			timer.Stop()
			best = best.preferSuccess(primary)
			if primary.err == nil || ctx.Err() != nil || pcpTimeLeft(ctx) < pcpMinReplyTime {
				return best
			}
			// No other socket is listening yet. The next address can use
			// the remaining server window without delaying later alternates.
			p.trace(request, "pcp-candidate-failed", primary.err)
			addresses = addresses[1:]
			p.Server = netip.AddrPortFrom(addresses[0], controlPort)
			p.trace(request, "pcp-alternate", nil)
		case <-timer.C:
			go func() { results <- p.alternates(work, request, previous, addresses[1:]) }()
			first := <-results
			if first.err == nil {
				cancel()
			}
			second := <-results
			return best.preferSuccess(first).preferSuccess(second)
		}
	}
	return best.preferSuccess(p.attempt(work, request, previous))
}

func (p PCP) alternates(ctx context.Context, request r.Request, previous r.Lease, addresses []netip.Addr) pcpResult {
	best := pcpResult{client: p, err: r.ErrUnavailable}
	for i, address := range addresses {
		if ctx.Err() != nil || pcpTimeLeft(ctx) < pcpMinReplyTime {
			break
		}
		p.Server = netip.AddrPortFrom(address, controlPort)
		p.trace(request, "pcp-alternate", nil)
		attempt, cancel := pcpShare(ctx, len(addresses)-i)
		result := p.attempt(attempt, request, previous)
		cancel()
		if result.err == nil {
			return result
		}
		if ctx.Err() == nil {
			p.trace(request, "pcp-candidate-failed", result.err)
		}
		best = best.preferSuccess(result)
	}
	return best
}

// If nobody can supply a usable lease, retain one confirmed grant for
// revocation. A timeout or malformed datagram alone never authorizes deletion.
func (first pcpResult) preferSuccess(other pcpResult) pcpResult {
	if first.err == nil {
		return first
	}
	if other.err != nil && errors.Is(first.err, errUnusablePCPMapping) {
		return first
	}
	return other
}
