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
		if len(f.standbyWaves) == 0 {
			s.startup = nil
		}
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
	before := slices.Clone(f.active)
	if len(f.active) < f.limit {
		f.active = append(f.active, next)
		f.pendingInitialAttempts[next] = struct{}{}
		s.startLocked(next, f.dial)
	} else if replace := s.failedOfficialToRetireLocked(f); replace != "" {
		s.replaceActiveLocked(f, replace, next)
	} else {
		f.standbyWaves = append(f.standbyWaves, []string{next})
		return nil
	}
	return f.notification(FallbackReasonDiscovery, before, []string{next})
}
