package relayset

import (
	"context"

	"github.com/windshare/windshare/connectivity/relayplan"
)

func (s *Sender) awaitingDiscoverySnapshotLocked() bool {
	f := s.startup
	return s.cancelDiscovery != nil && f != nil && (f.discover != nil || f.standbys != nil)
}

func (s *Sender) startDiscoveryLocked(f *startupFallback) {
	ctx := s.beginDiscoveryLocked()
	s.workers.Go(func() {
		c, ok := f.discover(ctx)
		s.mu.Lock()
		var notify func()
		if s.startupOpenLocked() {
			notify = s.applyDiscoveryLocked(f, c, ok)
		}
		s.finishDiscoveryLocked()
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
	})
}

func (s *Sender) applyDiscoveryLocked(f *startupFallback, c relayplan.Candidate, ok bool) func() {
	f.discover = nil
	if !ok || !s.acceptReferralLocked(f, c) {
		f.standbys = nil
		return nil
	}
	if len(f.active) < f.limit {
		return s.startAlternativeLocked(f, "", c.URL, FallbackReasonDiscovery)
	}
	return s.offerStandbysLocked(f, []relayplan.Candidate{c})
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
			if !s.startupOpenLocked() {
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
	return s.offerStandbysLocked(f, verified)
}

// Once all slots are occupied, a foreground referral competes under the
// same rules as a verified result from the captured refresh.
func (s *Sender) offerStandbysLocked(f *startupFallback, verified []relayplan.Candidate) func() {
	f.addStandbys(verified)
	if notify, advanced := s.advanceWaveLocked("", false); advanced {
		return notify
	}
	return s.communityFallbackLocked(f)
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

func (s *Sender) finishDiscoveryLocked() {
	s.cancelDiscovery()
	s.cancelDiscovery = nil
	s.releaseIdleStartupLocked()
	s.finishPendingLocked()
	s.notifyObserverLocked()
}
