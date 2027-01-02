package share

import (
	"time"

	"github.com/windshare/windshare/core/pairing"
)

// Always take activity.mu before task.mu. Idle expiry may itself request a
// task stop, and change notifications reenter the task, so neither belongs
// inside WhileRunning. Pairing never counts as a visit or a transfer.
func (a *shareActivity) withPairing(decide func(*shareActivity, time.Time) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.updatePairingLocked(decide)
}

func (a *shareActivity) updatePairingLocked(decide func(*shareActivity, time.Time) error) error {
	if _, ok := a.checkLocked(); !ok || a.control.WhileRunning == nil {
		a.pairing.retire(PairingClosed)
		return pairing.ErrInactive
	}
	before, deadline := a.pairing.snapshot(), a.pairing.deadline()
	var err error
	var elapsed time.Duration
	running := a.control.WhileRunning(func() {
		now := a.control.Now().Round(0)
		// The task lock can be contended across a suspend or an idle boundary.
		if a.inFlight == 0 && a.status.Timeout > 0 {
			elapsed = now.Sub(a.lastAccess)
			if elapsed >= a.status.Timeout {
				err = pairing.ErrInactive
				return
			}
		}
		a.pairing.advance(now)
		if decide != nil {
			err = decide(a, now)
		}
	})
	if !running {
		a.pairing.retire(PairingClosed)
		return pairing.ErrInactive
	}
	if a.expireLocked(elapsed) {
		return pairing.ErrInactive
	}
	if deadline != a.pairing.deadline() {
		a.signalLocked()
	}
	if before != a.pairing.snapshot() {
		a.control.NotifyStateChanged()
	}
	return err
}

func (s *pairingState) snapshot() PairingStatus {
	if s == nil {
		return PairingStatus{}
	}
	return s.status
}

func (c *Controller) PairingStatus() PairingStatus {
	a := &c.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pairing != nil {
		_ = a.updatePairingLocked(nil)
	}
	status := a.pairing.snapshot()
	// A visit defers idle expiry. Sample the deadline without subscribing
	// the desktop to each transfer read or extending the share ourselves.
	if status.Mode == ReusablePickup && status.Phase == PairingActive && a.status.Timeout > 0 && a.inFlight == 0 {
		status.IdleExpiresAt = a.lastAccess.Add(a.status.Timeout)
	}
	return status
}

// Share the idle scheduler, including when a real read defers idle expiry.
// A shorter offer lifetime always truncates recovery.
func (s *pairingState) deadline() time.Time {
	if s == nil || !s.live() {
		return time.Time{}
	}
	next := s.status.ExpiresAt
	if next.IsZero() || s.leaseUntil.Before(next) {
		next = s.leaseUntil
	}
	for _, p := range s.attempts {
		if next.IsZero() || p.deadline.Before(next) {
			next = p.deadline
		}
	}
	return next
}

func (s *pairingState) advance(now time.Time) {
	if s == nil || !s.live() {
		return
	}
	if until := s.status.ExpiresAt; s.status.Phase == PairingActive && !until.IsZero() && !now.Before(until) {
		s.retire(PairingExpired)
		return
	}
	if !now.Before(s.leaseUntil) {
		s.loseLease(now)
		return
	}
	for id, p := range s.attempts {
		if now.Before(p.deadline) {
			continue
		}
		if p.phase == awaitingReceipt {
			s.finishDelivery(id, DeliveryUnconfirmed, now)
		} else {
			s.cancel(id, now, "handshake_timeout")
		}
	}
}
