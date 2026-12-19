package content

import "time"

func (s *RevisionStore) now() time.Time {
	if s.manualClock != nil {
		return s.manualClock.Now()
	}
	return time.Now()
}

// A share can outlive its last receiver. One wakeup per store bounds idle
// retention without polling or giving timers authority over individual files.
// All changes, including the callback's handoff, are serialized by pool.mu.
type revisionExpiry struct {
	deadline time.Time
	timer    *time.Timer
}

func (s *RevisionStore) refreshExpiryLocked() {
	if s.closed {
		return
	}
	var next time.Time
	if head := s.idle.head; head != nil {
		next = head.recoveryUntil
	}
	for _, lease := range s.leases {
		if next.IsZero() || lease.expiresAt.Before(next) {
			next = lease.expiresAt
		}
	}
	// A detached revision with a pending read is not eligible for eviction.
	// Its cache still expires on time, while finishRead owns physical close.
	for revision := range s.readingRevisions {
		if revision.lifecycle == revisionLifecycleActive && revision.activeLeases == 0 &&
			!revision.recoveryUntil.IsZero() && (next.IsZero() || revision.recoveryUntil.Before(next)) {
			next = revision.recoveryUntil
		}
	}
	s.scheduleExpiryLocked(next)
}

func (s *RevisionStore) scheduleExpiryLocked(next time.Time) {
	expiry := &s.expiry
	if next.Equal(expiry.deadline) {
		return
	}
	// A manual deadline still lets reapLocked skip scans, but runtime timers
	// cannot predict when the caller will advance that clock.
	if s.manualClock != nil {
		expiry.deadline = next
		return
	}
	if !expiry.deadline.IsZero() {
		if !expiry.timer.Stop() {
			// The callback already owns the wakeup and its closeWG pin.
			// It will recompute from live state once it acquires pool.mu.
			return
		}
		s.closeWG.Done()
	}
	expiry.deadline = next
	if next.IsZero() {
		return
	}
	s.closeWG.Add(1)
	delay := time.Until(next)
	if expiry.timer == nil {
		expiry.timer = time.AfterFunc(delay, s.expire)
	} else {
		expiry.timer.Reset(delay)
	}
}

func (s *RevisionStore) expire() {
	defer s.closeWG.Done()
	var effects reapEffects
	s.pool.mu.Lock()
	s.expiry.deadline = time.Time{}
	s.reapLocked(s.now(), &effects)
	s.pool.mu.Unlock()
	effects.run()
}
