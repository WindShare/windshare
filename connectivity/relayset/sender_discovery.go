package relayset

import (
	"context"
	"slices"

	"github.com/windshare/windshare/connectivity/relayplan"
)

// If the wave is full, a server-requested backoff can yield its slot before
// dialing. Never cancel and restart the same URL: late callbacks from its
// first lifecycle could otherwise retire the new one.
func (f *startupFallback) reserveDiscoverySlot() string {
	if len(f.active) == f.limit {
		for _, url := range slices.Backward(f.active) {
			if !f.routes[url].ServerRetryAt.IsZero() {
				f.dropActive(url)
				return url
			}
		}
	}
	return ""
}

// A lookup keeps startup alive if every known endpoint fails immediately.
// It never counts as a registration, occupies a dial permit or delays a win.
func (s *Sender) startDiscoveryLocked(f *startupFallback, deferred string) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelDiscovery = cancel
	s.pendingRegistrations++
	s.workers.Go(func() {
		defer cancel()
		c, ok := f.discover(ctx)
		s.mu.Lock()
		s.cancelDiscovery = nil
		var notify func()
		if ctx.Err() == nil && !s.stopping && !s.frozen && s.firstReady == "" && !s.everReady {
			notify = s.finishDiscoveryLocked(f, deferred, c, ok)
		}
		s.releaseIdleStartupLocked()
		s.finishPendingLocked()
		s.notifyObserverLocked()
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
	})
}

func (s *Sender) finishDiscoveryLocked(f *startupFallback, deferred string, c relayplan.Candidate, ok bool) func() {
	_, active := s.routes[c.URL]
	_, planned := f.routes[c.URL]
	next := deferred
	if ok && c.Source == relayplan.Community && c.Verified && c.URL != "" && !active && !planned {
		next = c.URL
		f.routes[next] = c
		if deferred != "" {
			f.standbyWaves = append(f.standbyWaves, []string{deferred})
		}
	}
	if next == "" {
		return nil
	}
	var replace string
	if len(f.active) >= f.limit {
		replace = s.failedOfficialToRetireLocked(f)
		if replace == "" {
			f.standbyWaves = append(f.standbyWaves, []string{next})
			return s.communityDuringAuthorizationLocked(f)
		}
	}
	return s.startAlternativeLocked(f, replace, next, FallbackReasonDiscovery)
}
