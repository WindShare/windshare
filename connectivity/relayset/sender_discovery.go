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

func (s *Sender) startDiscoveryLocked(f *startupFallback, deferred string) {
	ctx := s.beginDiscoveryLocked()
	s.workers.Go(func() {
		c, ok := f.discover(ctx)
		s.mu.Lock()
		var notify func()
		if s.canDiscoverLocked(ctx) {
			notify = s.applyDiscoveryLocked(f, deferred, c, ok)
		}
		s.finishDiscoveryLocked()
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
	})
}

func (s *Sender) applyDiscoveryLocked(f *startupFallback, deferred string, c relayplan.Candidate, ok bool) func() {
	f.discover = nil
	next := deferred
	if ok && s.acceptReferralLocked(f, c) {
		next = c.URL
		if deferred != "" {
			f.standbyWaves = append(f.standbyWaves, []string{deferred})
		}
	} else {
		f.standbys = nil
	}
	if next == "" {
		return nil
	}
	var replace string
	if len(f.active) >= f.limit {
		replace = s.failedOfficialToRetireLocked(f)
		if replace == "" {
			f.addStandbys([]relayplan.Candidate{f.routes[next]})
			return s.communityDuringAuthorizationLocked(f)
		}
	}
	return s.startAlternativeLocked(f, replace, next, FallbackReasonDiscovery)
}

// A yielding community route releases its reserve immediately. Otherwise
// consider the whole set after promoting known alternatives: consuming a
// second seed can start a cold check while the first peer is still dialing.
func (s *Sender) needsCommunityReserveLocked(f *startupFallback, url string) bool {
	if f.routes[url].Source == relayplan.Community {
		return true
	}
	for _, reg := range s.routes {
		if !reg.canYield() && !reg.waitingAuthorization() && !reg.retryInFlight() {
			return false
		}
	}
	return true
}

func (s *Sender) lookupStandbysLocked(f *startupFallback) {
	ctx := s.beginDiscoveryLocked()
	standbys := f.standbys
	s.workers.Go(func() {
		for peers := range standbys(ctx) {
			s.mu.Lock()
			if !s.canDiscoverLocked(ctx) {
				s.mu.Unlock()
				break
			}
			f.standbys = nil
			notify := s.applyStandbysLocked(f, peers)
			s.notifyObserverLocked()
			s.mu.Unlock()
			if notify != nil {
				notify()
			}
		}
		s.mu.Lock()
		f.standbys = nil
		s.finishDiscoveryLocked()
		s.mu.Unlock()
	})
}

func (s *Sender) applyStandbysLocked(f *startupFallback, peers []relayplan.Candidate) func() {
	var verified []relayplan.Candidate
	for _, c := range peers {
		if s.acceptReferralLocked(f, c) {
			verified = append(verified, c)
			if len(verified) == f.limit {
				break
			}
		}
	}
	f.addStandbys(verified)
	if notify, advanced := s.advanceWaveLocked("", false); advanced {
		return notify
	}
	return s.communityDuringAuthorizationLocked(f)
}

func (s *Sender) acceptReferralLocked(f *startupFallback, c relayplan.Candidate) bool {
	_, active := s.routes[c.URL]
	_, planned := f.routes[c.URL]
	if c.Source != relayplan.Community || !c.Verified || c.URL == "" || active || planned {
		return false
	}
	f.routes[c.URL] = c
	return true
}

// Lookups keep startup alive if every known endpoint fails immediately.
// Neither pool access nor admission binding may hold the sender lock.
func (s *Sender) beginDiscoveryLocked() context.Context {
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelDiscovery = cancel
	s.pendingRegistrations++
	return ctx
}

func (s *Sender) canDiscoverLocked(ctx context.Context) bool {
	return ctx.Err() == nil && !s.stopping && !s.frozen && s.firstReady == "" && !s.everReady
}

func (s *Sender) finishDiscoveryLocked() {
	s.cancelDiscovery()
	s.cancelDiscovery = nil
	s.releaseIdleStartupLocked()
	s.finishPendingLocked()
	s.notifyObserverLocked()
}
