package upnp

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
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

const (
	maxConcurrentProbes   = 2
	probeHeadStartDivisor = 4
)

type upnpSelection struct {
	candidates *upnpCandidates
	auto       *Auto
	request    r.Request

	results     chan probeResult
	inFlight    int
	headStart   <-chan time.Time
	probeDenial error
}

func (a *Auto) selection(ctx context.Context, it *upnpCandidates, request r.Request) *upnpSelection {
	// A winner can retire the selector before the other HTTP request exits.
	s := &upnpSelection{candidates: it, auto: a, request: request, results: make(chan probeResult, maxConcurrentProbes)}
	if !it.cached.until.IsZero() {
		s.start(ctx, probeTarget{Service: it.cached.service, source: probeCacheHit})
	}
	return s
}

func (s *upnpSelection) client(service Service) *Client {
	return s.auto.client(service)
}

func (s *upnpSelection) start(ctx context.Context, target probeTarget) {
	s.candidates.probes.start(target)
	client := s.client(target.Service)
	switch target.source {
	case probeLocation:
		s.auto.trace(s.request, "upnp-location-probe-started", nil)
	case probeCachedRetry:
		client.trace(s.request, "upnp-cached-probe-retry", nil)
	}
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
		s.start(ctx, target)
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
	s.candidates.probes.finish(result.client.Service, s.candidates.cached.service, result.err)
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
			if s.candidates.probes.cachedRead == cachedProbeRunning {
				s.client(s.candidates.cached.service).trace(s.request, "upnp-rediscovery-started", nil)
			}
		case result := <-s.results:
			return s.finish(result), nil
		}
	}
	return probeResult{}, ctx.Err()
}

// An action fault is evidence only for the read that produced it. HTTP
// authorization failures and uncertain writes must never enable a new URL.
func allowsLocationProbe(err error) bool {
	if errors.Is(err, errControlUnsupported) || probeConnectionRefused(err) {
		return true
	}
	fault, ok := errors.AsType[*SOAPFault](err)
	return ok && fault.StatusCode == http.StatusInternalServerError &&
		(fault.Code == soapInvalidAction || fault.Code == soapOptionalActionNotImplemented)
}

func probeConnectionRefused(err error) bool {
	const wsaConnRefused syscall.Errno = 10061
	return errors.Is(err, syscall.ECONNREFUSED) || (runtime.GOOS == "windows" && errors.Is(err, wsaConnRefused))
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
		probeConnectionRefused(err) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	// Winsock reports native WSA codes, distinct from Go's POSIX constants.
	const (
		wsaConnAborted syscall.Errno = 10053
		wsaConnReset   syscall.Errno = 10054
	)
	return runtime.GOOS == "windows" && (errors.Is(err, wsaConnAborted) ||
		errors.Is(err, wsaConnReset))
}
