package gateway

import (
	"context"
	"errors"
	"net/netip"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

type probeResult struct {
	client   *UPnP
	external netip.Addr
	err      error
}

// Each Create owns at most one cached read and one distinct WAN read. Only
// the caller consumes results or changes cache state, including after a
// rejected installation leaves another probed service eligible.
type upnpSelection struct {
	candidates *upnpCandidates
	auto       *AutoUPnP
	request    r.Request

	cached, alternate <-chan probeResult
	rediscover, retry <-chan time.Time
	cancelRead        context.CancelFunc
}

func (a *AutoUPnP) selection(ctx context.Context, it *upnpCandidates, request r.Request) *upnpSelection {
	s := &upnpSelection{candidates: it, auto: a, request: request}
	if it.cached.until.IsZero() {
		return s
	}

	// Give discovery a head start over a possible retry. Reserve the final
	// quarter for one replacement read only if SSDP confirms the same service.
	const budgetParts = 4
	budget := r.DefaultOperationTimeout
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline))
	}
	quarter := budget / budgetParts
	s.rediscover = time.After(quarter)
	s.retry = time.After(budget - quarter)
	read, cancel := context.WithCancel(ctx)
	s.cancelRead = cancel
	client := s.client(it.cached.service)
	s.cached = probeAsync(func() probeResult {
		defer cancel()
		result := s.probe(read, client)
		// Wait for the cancelled request to exit before reusing its URL.
		if read.Err() != nil && ctx.Err() == nil && errors.Is(result.err, context.Canceled) {
			return s.probe(ctx, client)
		}
		return result
	})
	return s
}

func (s *upnpSelection) client(service Service) *UPnP {
	return &UPnP{Service: service, HTTP: s.auto.HTTP, Observe: s.auto.Observe}
}

func (s *upnpSelection) probe(ctx context.Context, client *UPnP) probeResult {
	address, err := client.probe(ctx, s.request)
	return probeResult{client: client, external: address, err: err}
}

func probeAsync(read func() probeResult) <-chan probeResult {
	// A successful installation can retire the selector before the other
	// HTTP request observes cancellation.
	done := make(chan probeResult, 1)
	go func() { done <- read() }()
	return done
}

func (s *upnpSelection) next(ctx context.Context) (probeResult, error) {
	for ctx.Err() == nil {
		var changed <-chan struct{}
		if s.rediscover == nil && s.alternate == nil {
			service, wait, err := s.candidates.poll(ctx, s.auto.discover)
			switch {
			case err != nil && s.cached == nil:
				return probeResult{}, err
			case err != nil || wait != nil:
				changed = wait
			case s.cached == nil:
				return s.probe(ctx, s.client(service)), nil
			default:
				s.alternate = probeAsync(func() probeResult { return s.probe(ctx, s.client(service)) })
			}
		}
		select {
		case <-ctx.Done():
			return probeResult{}, ctx.Err()
		case <-changed:
		case <-s.rediscover:
			s.rediscover = nil
			s.client(s.candidates.cached.service).trace(s.request, "upnp-rediscovery-started", nil)
		case <-s.retry:
			s.retry = nil
			if s.candidates.rediscoveredCached() {
				s.cancelRead()
				s.client(s.candidates.cached.service).trace(s.request, "upnp-cached-probe-stalled", nil)
			}
		case result := <-s.cached:
			s.cached, s.rediscover, s.retry = nil, nil, nil
			return result, nil
		case result := <-s.alternate:
			s.alternate = nil
			return result, nil
		}
	}
	return probeResult{}, ctx.Err()
}
