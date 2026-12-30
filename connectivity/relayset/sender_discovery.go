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
	s.lookupCommunityLocked(func(ctx context.Context) []relayplan.Candidate {
		c, ok := f.discover(ctx)
		if !ok {
			return nil
		}
		return []relayplan.Candidate{c}
	}, func(peers []relayplan.Candidate) func() {
		next := deferred
		if len(peers) != 0 && s.acceptReferralLocked(f, peers[0]) {
			next = peers[0].URL
			if f.standbys != nil {
				f.standbysFor = next
			}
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
				f.addStandbys([]relayplan.Candidate{f.routes[next]})
				return s.communityDuringAuthorizationLocked(f)
			}
		}
		return s.startAlternativeLocked(f, replace, next, FallbackReasonDiscovery)
	})
}

func (s *Sender) lookupStandbysLocked(f *startupFallback, url string) {
	s.lookupCommunityLocked(f.standbys, func(peers []relayplan.Candidate) func() {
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
		return s.advanceStartupLocked(url, s.routes[url], false)
	})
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
func (s *Sender) lookupCommunityLocked(lookup func(context.Context) []relayplan.Candidate, apply func([]relayplan.Candidate) func()) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelDiscovery = cancel
	s.pendingRegistrations++
	s.workers.Go(func() {
		defer cancel()
		peers := lookup(ctx)
		s.mu.Lock()
		s.cancelDiscovery = nil
		var notify func()
		if ctx.Err() == nil && !s.stopping && !s.frozen && s.firstReady == "" && !s.everReady {
			notify = apply(peers)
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
