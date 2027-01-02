package share

import (
	"context"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/pairing"
)

func (o PairingOffer) Generation() uint64 { return o.generation }

// A registration belongs to the published share, even after the caller
// that waited for activation leaves. Retirement cancels only this generation.
func (o PairingOffer) Start(run func(context.Context, diagnostics.Sink)) error {
	return o.update(func(s *pairingState, _ time.Time) error {
		if s.stopWorker != nil || s.status.Phase != PairingRegistering {
			return pairing.ErrInactive
		}
		a := &o.owner.activity
		ctx, cancel := context.WithCancel(a.ctx)
		s.stopWorker = cancel
		trace := s.trace
		a.pairingWorkers.Go(func() {
			defer cancel()
			run(ctx, trace)
		})
		return nil
	})
}

func (c *Controller) ClosePairing(generation uint64) {
	PairingOffer{c, generation}.Close()
}

func (o PairingOffer) CancelRegistration() (cancelled bool) {
	_ = o.update(func(s *pairingState, _ time.Time) error {
		if s.status.Phase == PairingRegistering {
			s.retire(PairingClosed)
			cancelled = true
		}
		return nil
	})
	return cancelled
}

// A delayed request from an old panel cannot read the replacement code.
func (c *Controller) PairingCode(generation uint64) (pairing.Code, error) {
	var code pairing.Code
	err := (PairingOffer{c, generation}).update(func(s *pairingState, _ time.Time) error {
		if s.status.Phase != PairingActive || s.status.Suspended {
			return pairing.ErrInactive
		}
		code = s.code
		return nil
	})
	return code, err
}

// The last Live grant can cover the entire remaining pickup or receipt
// window. Further renewals would converge on the same service deadline.
func (l PairingLease) NeedsRenewal() (needed bool) {
	_ = l.update(func(s *pairingState, _ time.Time) error {
		until := s.status.ExpiresAt
		if s.status.Phase == PairingConsumed {
			for _, attempt := range s.attempts {
				until = attempt.deadline
			}
		}
		needed = until.IsZero() || s.leaseUntil.Before(until)
		return nil
	})
	return needed
}

func (l PairingLease) CanResume() (allowed bool) {
	_ = l.offer.update(func(s *pairingState, _ time.Time) error {
		allowed = s.live() && s.status.Suspended && s.epoch == l.epoch
		return nil
	})
	return allowed
}

func (l PairingLease) Renew(ttl time.Duration) error {
	return l.update(func(s *pairingState, now time.Time) error {
		if ttl <= 0 {
			return pairing.ErrInactive
		}
		s.leaseUntil = now.Add(ttl)
		return nil
	})
}

// Only a live grant may be extended. A wake or a late reply cannot
// resurrect a slot whose ownership is no longer known.
func (l PairingLease) Lost() {
	_ = l.offer.update(func(s *pairingState, now time.Time) error {
		if s.live() && s.epoch == l.epoch {
			s.loseLease(now)
		}
		return nil
	})
}

func (s *pairingState) loseLease(now time.Time) {
	for id, attempt := range s.attempts {
		if attempt.phase == awaitingReceipt {
			s.finishDelivery(id, DeliveryUnconfirmed, now)
		}
	}
	s.retire(PairingLost)
}

func (l PairingLease) Holds(a PairingAttempt) (held bool) {
	if a.offer == l.offer {
		_ = l.update(func(s *pairingState, _ time.Time) error {
			held = s.attempts[a.id] != nil
			return nil
		})
	}
	return held
}
