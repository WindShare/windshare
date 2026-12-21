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

// Independent servers cannot share a mapping, so reserve a separate window
// for each one before scheduling its addresses.
func pcpShare(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	if remaining == 1 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, pcpSlot(ctx, remaining))
}

// Probe the snapshot admitted by the plan. A late DHCP response must not
// redirect an authorized write to a server with an outstanding mapping.
func (p *discoveredPCP) CreateOn(ctx context.Context, request r.Request, batch r.RouterBatch) r.LeaseResult {
	ctx, cancel := pcpWindow(ctx)
	defer cancel()
	servers := batch.Groups
	for i, server := range servers {
		if err := ctx.Err(); err != nil {
			return r.Failed(err)
		}
		if (i > 0 || batch.Continuing()) && pcpTimeLeft(ctx) < pcpMinReplyTime {
			break
		}
		// RFC 7488 §§3–4: all addresses of a server refer to one mapping.
		// Independent servers must never share a nonce or compete for a lease.
		token, err := p.fallback.newToken()
		if err != nil {
			return r.Failed(err)
		}
		window, stop := pcpShare(ctx, len(servers)-i)
		result := p.fallback.probeServer(window, request, token, server)
		outcome := result.finish(window, request)
		stop()
		// Commit the hold before another server can succeed or cancellation
		// can erase the failed rollback. The plan retains independent servers.
		if outcome.Status == r.LeaseGranted || outcome.Outstanding != nil {
			outcome.Router = r.RouterSelection{Server: result.client.Server, Group: server}
			if outcome.Status == r.LeaseGranted {
				outcome.Lease.Token = discoveredToken{router: outcome.Router, token: outcome.Lease.Token}
			}
			return outcome
		}
		if ctx.Err() != nil {
			return r.Failed(ctx.Err())
		}
		if i+1 < len(servers) {
			result.client.trace(request, "pcp-server-failed", outcome.Err)
		}
	}
	return r.Failed(r.ErrUnavailable)
}

// A probe owns its socket until it completes or the scheduler retires it.
// Both roles use the server deadline. Only the scheduler knows whether the
// alternate still needs to yield its slot to another address.
type pcpAddressProbe struct {
	client    PCP
	done      <-chan pcpResult
	cancel    context.CancelFunc
	staggerAt time.Time
	rotateAt  time.Time
}

func (probe pcpAddressProbe) stop() pcpResult {
	probe.cancel()
	return <-probe.done
}

type pcpServerProbes struct {
	client    PCP
	request   r.Request
	previous  r.Lease
	addresses []netip.Addr
	next      int

	preferred, alternate pcpAddressProbe
}

func (s *pcpServerProbes) canStart(ctx context.Context) bool {
	return s.next < len(s.addresses) && ctx.Err() == nil && pcpTimeLeft(ctx) >= pcpMinReplyTime
}

func (s *pcpServerProbes) startNext(ctx context.Context) pcpAddressProbe {
	client := s.client
	client.Server = netip.AddrPortFrom(s.addresses[s.next], controlPort)
	if s.next > 0 {
		client.trace(s.request, "pcp-alternate", nil)
	}
	now := time.Now()
	slot := pcpSlot(ctx, len(s.addresses)-s.next)
	s.next++
	work, cancel := context.WithCancel(ctx)
	done := make(chan pcpResult, 1)
	go func() {
		result := client.attempt(work, s.request, s.previous, createMapping)
		cancel()
		done <- result
	}()
	return pcpAddressProbe{
		client:    client,
		done:      done,
		cancel:    cancel,
		staggerAt: now.Add(min(pcpAlternateDelay, slot)),
		rotateAt:  now.Add(slot),
	}
}

func (s *pcpServerProbes) nextWake(ctx context.Context) <-chan time.Time {
	if !s.canStart(ctx) {
		return nil
	}
	if s.alternate.done != nil {
		return time.After(time.Until(s.alternate.rotateAt))
	}
	return time.After(time.Until(s.preferred.staggerAt))
}

// A completed probe leaves at most one listener, always in the preferred slot.
func (s *pcpServerProbes) wait(ctx context.Context) pcpResult {
	for {
		select {
		case result := <-s.preferred.done:
			// Promotion preserves the in-flight MAP and measures the next
			// stagger from its original send, even after a late rejection.
			s.preferred, s.alternate = s.alternate, pcpAddressProbe{}
			if result.err != nil && s.preferred.done != nil && ctx.Err() == nil {
				s.preferred.client.trace(s.request, "pcp-alternate-promoted", nil)
			}
			return result
		case result := <-s.alternate.done:
			s.alternate = pcpAddressProbe{}
			return result
		case <-s.nextWake(ctx):
			if !s.canStart(ctx) {
				continue
			}
			if s.alternate.done == nil {
				s.alternate = s.startNext(ctx)
				continue
			}
			// Cancellation may race a grant already read from the socket.
			result := s.alternate.stop()
			s.alternate = pcpAddressProbe{}
			if errors.Is(result.err, context.Canceled) && ctx.Err() == nil {
				result.client.trace(s.request, "pcp-alternate-expired", nil)
				continue
			}
			return result
		}
	}
}

func (p PCP) probeServer(ctx context.Context, request r.Request, token pcpToken, addresses []netip.Addr) pcpResult {
	previous := r.Lease{Token: token}
	if len(addresses) == 1 || pcpTimeLeft(ctx) < pcpMinReplyTime {
		p.Server = netip.AddrPortFrom(addresses[0], controlPort)
		return p.attempt(ctx, request, previous, createMapping)
	}

	probes := pcpServerProbes{client: p, request: request, previous: previous, addresses: addresses}
	probes.preferred = probes.startNext(ctx)
	var failure pcpResult
	for {
		result := probes.wait(ctx)
		if result.err == nil {
			// Both addresses refer to one mapping. Join the other probe
			// before returning the winner, without revoking a second grant.
			if probes.preferred.done != nil {
				probes.preferred.stop()
			}
			return result
		}
		// All aliases use one nonce. If none is usable, revoke once and
		// retain the longest term that could survive a lost deletion reply.
		if !errors.Is(failure.err, errUnusablePCPMapping) || result.lease.Lifetime > failure.lease.Lifetime {
			failure = result
		}
		if ctx.Err() == nil {
			result.client.trace(request, "pcp-candidate-failed", result.err)
		}
		if probes.preferred.done == nil {
			if !probes.canStart(ctx) {
				return failure
			}
			probes.preferred = probes.startNext(ctx)
		}
	}
}
