package upnp

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"runtime"
	"syscall"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

type probeResult struct {
	client   *Client
	external netip.Addr
	err      error
}

type probeTarget struct {
	Service
	viaLocation bool
}

type probeState uint8

const (
	probeUnseen probeState = iota
	probeConsumed
	probeLocationAllowed
)

// Several descriptions can name the same endpoint. An unsupported read
// authorizes at most one distinct LOCATION alternative for that endpoint.
type probePlan map[Service]probeState

func (p probePlan) next(candidate serviceCandidate) (probeTarget, bool) {
	target := probeTarget{Service: candidate.Service}
	switch p[candidate.Service] {
	case probeConsumed:
		return probeTarget{}, false
	case probeLocationAllowed:
		if candidate.locationURL == "" {
			return probeTarget{}, false
		}
		target.URL = candidate.locationURL
		if p[target.Service] != probeUnseen {
			return probeTarget{}, false
		}
		target.viaLocation = true
		p[candidate.Service] = probeConsumed
	}
	p[target.Service] = probeConsumed
	return target, true
}

const (
	maxConcurrentProbes   = 2
	probeHeadStartDivisor = 4
)

type cachedProbeState uint8

const (
	cachedProbeSettled cachedProbeState = iota
	cachedProbeRunning
	cachedProbeRetryable
)

// Each discovered service is consumed once. Only the first cached read may
// earn a retry, before it hands a result to the serial installer.
type upnpSelection struct {
	candidates *upnpCandidates
	auto       *Auto
	request    r.Request

	results     chan probeResult
	inFlight    int
	headStart   <-chan time.Time
	cachedRead  cachedProbeState
	probeDenial error
}

func (a *Auto) selection(ctx context.Context, it *upnpCandidates, request r.Request) *upnpSelection {
	// A winner can retire the selector before the other HTTP request exits.
	s := &upnpSelection{candidates: it, auto: a, request: request, results: make(chan probeResult, maxConcurrentProbes)}
	if !it.cached.until.IsZero() {
		s.cachedRead = cachedProbeRunning
		s.start(ctx, it.cached.service)
	}
	return s
}

func (s *upnpSelection) client(service Service) *Client {
	return s.auto.client(service)
}

func (s *upnpSelection) start(ctx context.Context, service Service) {
	client := s.client(service)
	if s.inFlight == 0 {
		// Give a fast first choice exclusive access, even when SSDP published
		// several WAN services together. Late descriptions share what's left.
		deadline, _ := ctx.Deadline()
		s.headStart = time.After(time.Until(deadline) / probeHeadStartDivisor)
	} else {
		client.trace(s.request, "upnp-alternate-probe-started", nil)
	}
	s.inFlight++
	go func() {
		address, err := client.probe(ctx, s.request)
		s.results <- probeResult{client: client, external: address, err: err}
	}()
}

func (s *upnpSelection) rejectProbe(result probeResult) error {
	result.client.trace(s.request, "upnp-probe-rejected", result.err)
	if errors.Is(result.err, errUnauthorized) {
		// Authorization can differ across endpoints sharing this cache.
		s.probeDenial = result.err
	} else {
		s.candidates.invalidateCached(result.client.Service)
		// Only an explicit unsupported response to the read-only probe
		// permits another address. Install failures never enter this path.
		if errors.Is(result.err, errControlUnsupported) {
			s.candidates.probes[result.client.Service] = probeLocationAllowed
		}
	}
	return cmp.Or(s.probeDenial, result.err)
}

func (s *upnpSelection) schedule(ctx context.Context) (<-chan struct{}, error) {
	// An independent read may still succeed. Never refill a freed slot
	// or retry a rediscovered service after an authorization denial.
	if s.probeDenial != nil {
		if s.inFlight == 0 {
			return nil, s.probeDenial
		}
		return nil, nil
	}
	if s.headStart != nil || s.inFlight == maxConcurrentProbes {
		return nil, nil
	}
	target, changed, err := s.candidates.poll(ctx, s.auto.discoverFunc())
	switch {
	case err == nil && changed == nil:
		if target.viaLocation {
			s.auto.trace(s.request, "upnp-location-probe-started", nil)
		}
		s.start(ctx, target.Service)
	case s.cachedRead == cachedProbeRetryable && s.candidates.seenCached:
		// Distinct services get first choice. Consume the retry before
		// dispatch so neither another failure nor a rejected write replays it.
		s.cachedRead = cachedProbeSettled
		service := s.candidates.cached.service
		s.client(service).trace(s.request, "upnp-cached-probe-retry", nil)
		s.start(ctx, service)
	case s.inFlight == 0:
		return changed, err
	default:
		// Discovery can finish before a usable SOAP reply arrives.
		return changed, nil
	}
	return nil, nil
}

func (s *upnpSelection) finish(result probeResult) probeResult {
	s.inFlight--
	s.headStart = nil
	if s.cachedRead == cachedProbeRunning && result.client.Service == s.candidates.cached.service {
		s.cachedRead = cachedProbeSettled
		if transientProbeError(result.err) {
			s.cachedRead = cachedProbeRetryable
		}
	}
	return result
}

func (s *upnpSelection) next(ctx context.Context) (probeResult, error) {
	for ctx.Err() == nil {
		// A fallback may already have completed during a serial write.
		select {
		case result := <-s.results:
			return s.finish(result), nil
		default:
		}
		changed, err := s.schedule(ctx)
		if err != nil {
			return probeResult{}, err
		}
		select {
		case <-ctx.Done():
			return probeResult{}, ctx.Err()
		case <-changed:
		case <-s.headStart:
			s.headStart = nil
			if s.cachedRead == cachedProbeRunning {
				s.client(s.candidates.cached.service).trace(s.request, "upnp-rediscovery-started", nil)
			}
		case result := <-s.results:
			return s.finish(result), nil
		}
	}
	return probeResult{}, ctx.Err()
}

func transientProbeError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	// Winsock reports native WSA codes, distinct from Go's POSIX constants.
	const (
		wsaConnAborted syscall.Errno = 10053
		wsaConnReset   syscall.Errno = 10054
		wsaConnRefused syscall.Errno = 10061
	)
	return runtime.GOOS == "windows" && (errors.Is(err, wsaConnAborted) ||
		errors.Is(err, wsaConnReset) || errors.Is(err, wsaConnRefused))
}
