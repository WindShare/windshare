package relayset

import (
	"context"
	"slices"

	"github.com/windshare/windshare/connectivity/relayplan"
)

func (s *Sender) startDiscoveryLocked(f *startupFallback) {
	s.lookupCommunityLocked(f, func(ctx context.Context) []relayplan.Candidate {
		c, ok := f.discover(ctx)
		if !ok {
			return nil
		}
		return []relayplan.Candidate{c}
	})
}

// Lookups count as pending work so the last refusal cannot end startup
// before an independent community proof arrives.
func (s *Sender) lookupCommunityLocked(f *startupFallback, lookup func(context.Context) []relayplan.Candidate) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelDiscovery = cancel
	s.pendingRegistrations++
	s.workers.Go(func() {
		peers := lookup(ctx)
		cancel()
		s.mu.Lock()
		s.cancelDiscovery = nil
		var notify func()
		if s.startupOpenLocked() {
			notify = s.offerCommunityLocked(f, peers)
		}
		s.releaseIdleStartupLocked()
		s.settleStartupLocked()
		s.finishPendingLocked()
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
	})
}

func (s *Sender) offerCommunityLocked(f *startupFallback, peers []relayplan.Candidate) func() {
	foreground := f.discover != nil
	f.discover = nil
	var urls []string
	for _, c := range peers {
		_, active := s.routes[c.URL]
		_, planned := f.routes[c.URL]
		if c.Source != relayplan.Community || !c.Verified || c.URL == "" || active || planned {
			continue
		}
		f.routes[c.URL] = c
		urls = append(urls, c.URL)
	}
	if len(urls) == 0 {
		f.lookupStandbys = nil
		return nil
	}
	if foreground && len(f.active) < f.limit {
		before := f.active
		s.promoteLocked(f, urls, nil)
		return s.queueFallbacksLocked(f.notification(FallbackReasonDiscovery, before, urls))
	}
	// Let the planned dialable routes go first, ahead of sleeping backups.
	i := len(f.queue)
	for i > 0 && !f.routes[f.queue[i-1]].ServerRetryAt.IsZero() {
		i--
	}
	f.queue = slices.Insert(f.queue, i, urls...)
	return s.advanceWaveLocked("", false)
}

// A yielding community route releases its reserve immediately. Otherwise
// leave the cache alone until the planned routes have had a chance to dial.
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
