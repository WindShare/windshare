package share

import (
	"errors"
	"time"

	"github.com/windshare/windshare/core/pairing"
)

const (
	// Both peers budget one exchange. Reconnecting cannot restart either window.
	PairingHandshakeTimeout = 15 * time.Second
	PairingReceiptTimeout   = 30 * time.Second

	maxConcurrentPickups = 2
	initialBackoff       = time.Second
	maxBackoff           = 30 * time.Second
)

type pickupPhase uint8

const (
	reserved pickupPhase = iota
	awaitingProof
	preparingDelivery
	awaitingReceipt
)

type pickupAttempt struct {
	phase    pickupPhase
	deadline time.Time
	answer   []byte
	exchange pairing.SenderAttempt
	receipt  pairing.PendingReceipt
}

// An attempt is scoped to one offer, including across transport recovery.
// The peer never supplies a local attempt handle.
type PairingAttempt struct {
	offer PairingOffer
	id    uint64
}

func (s *pairingState) failureLimit() int {
	if s.status.Mode == SinglePickup {
		return singleFailureLimit
	}
	return reusableFailureLimit
}

func (s *pairingState) canReserve(now time.Time) bool {
	if len(s.attempts) >= maxConcurrentPickups || now.Before(s.status.RetryAt) {
		return false
	}
	atRisk := s.status.Failures
	for _, p := range s.attempts {
		if p.phase == reserved || p.phase == awaitingProof {
			atRisk++
		}
	}
	return atRisk < s.failureLimit()
}

// Reserve bounds expensive WSP1 work before touching the curve. Until
// ReleaseAnswer, even a lost or cancelled reservation costs no failure.
func (l PairingLease) Reserve(pA []byte) (PairingAttempt, error) {
	var attempt PairingAttempt
	var sender pairing.Sender
	err := l.update(func(s *pairingState, now time.Time) error {
		if s.status.Phase != PairingActive {
			return pairing.ErrInactive
		}
		if !s.canReserve(now) {
			s.event("admission_deferred", 0)
			return ErrPairingBusy
		}
		s.nextID++
		attempt = PairingAttempt{l.offer, s.nextID}
		s.attempts[attempt.id] = &pickupAttempt{deadline: now.Add(PairingHandshakeTimeout)}
		sender = s.sender
		s.event("reserved", attempt.id)
		return nil
	})
	if err != nil {
		return PairingAttempt{}, err
	}
	answer, exchange, err := sender.Answer(pA)
	if err != nil {
		attempt.Cancel()
		return PairingAttempt{}, err
	}
	err = attempt.update(reserved, func(_ *pairingState, p *pickupAttempt, _ time.Time) error {
		p.answer, p.exchange = answer, exchange
		return nil
	})
	if err != nil {
		clear(answer)
		exchange.Destroy()
		return PairingAttempt{}, err
	}
	return attempt, nil
}

func (a PairingAttempt) update(phase pickupPhase, fn func(*pairingState, *pickupAttempt, time.Time) error) error {
	return a.offer.update(func(s *pairingState, now time.Time) error {
		p := s.attempts[a.id]
		if p == nil || p.phase != phase || s.status.Suspended {
			return pairing.ErrInactive
		}
		return fn(s, p, now)
	})
}

// ReleaseAnswer hands WSP2 to the writer exactly once. After this point
// even an ambiguous write failure may have exposed a verification chance.
func (a PairingAttempt) ReleaseAnswer() ([]byte, error) {
	var answer []byte
	err := a.update(reserved, func(s *pairingState, p *pickupAttempt, _ time.Time) error {
		answer, p.answer = p.answer, nil
		p.phase = awaitingProof
		s.event("answered", a.id)
		return nil
	})
	return answer, err
}

func (a PairingAttempt) Cancel() {
	_ = a.offer.update(func(s *pairingState, now time.Time) error {
		s.cancel(a.id, now, "cancelled")
		return nil
	})
}

func (s *pairingState) drop(id uint64) {
	p := s.attempts[id]
	clear(p.answer)
	p.exchange.Destroy()
	p.receipt.Destroy()
	delete(s.attempts, id)
}

func (s *pairingState) cancel(id uint64, now time.Time, reason string) {
	p := s.attempts[id]
	if p == nil || p.phase == awaitingReceipt {
		return
	}
	s.drop(id)
	if p.phase == awaitingProof {
		s.status.Failures++
		delay := min(initialBackoff<<(s.status.Failures-1), maxBackoff)
		s.status.RetryAt = now.Add(delay)
	}
	s.event(reason, id)
	if s.status.Failures >= s.failureLimit() {
		s.retire(PairingExhausted)
	}
}

// Commit accepts only this attempt's WSP3. The constant-time proof check
// settles its reservation before cancellation can charge it. Portable
// encoding, randomness and encryption stay outside both lifecycle locks.
func (a PairingAttempt) Commit(cA []byte) ([]byte, error) {
	var authenticated pairing.AuthenticatedAttempt
	err := a.update(awaitingProof, func(s *pairingState, p *pickupAttempt, now time.Time) error {
		var err error
		authenticated, err = p.exchange.Authenticate(cA)
		switch {
		case err == nil:
			p.phase = preparingDelivery
		case errors.Is(err, pairing.ErrAuthentication):
			s.cancel(a.id, now, "invalid_proof")
		default:
			s.drop(a.id)
			s.event("verification_error", a.id)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	prepared, err := authenticated.Prepare(a.offer.owner.ready.Capability)
	if err != nil {
		_ = a.update(preparingDelivery, func(s *pairingState, _ *pickupAttempt, now time.Time) error {
			s.cancel(a.id, now, "preparation_failed")
			return nil
		})
		return nil, err
	}
	defer prepared.Destroy()
	var payload []byte
	err = a.update(preparingDelivery, func(s *pairingState, p *pickupAttempt, now time.Time) error {
		var err error
		payload, p.receipt, err = prepared.Commit()
		if err != nil {
			s.drop(a.id)
			return err
		}
		p.phase = awaitingReceipt
		p.deadline = now.Add(PairingReceiptTimeout)
		if s.status.Mode == SinglePickup {
			// No other session may obtain a delivery, even if the writer
			// fails before the peer receives a single byte.
			s.status.Phase = PairingConsumed
			if s.status.ExpiresAt.Before(p.deadline) {
				p.deadline = s.status.ExpiresAt
			}
			s.sender.Destroy()
			s.sender = pairing.Sender{}
			s.code = pairing.Code{}
			for id := range s.attempts {
				if id != a.id {
					s.drop(id)
				}
			}
		}
		s.event("committed", a.id)
		return nil
	})
	return payload, err
}

func (l PairingLease) pending(a PairingAttempt, fn func(*pairingState, pairing.PendingReceipt, time.Time)) {
	if a.offer != l.offer {
		return
	}
	_ = l.update(func(s *pairingState, now time.Time) error {
		if p := s.attempts[a.id]; p != nil && p.phase == awaitingReceipt {
			fn(s, p.receipt, now)
		}
		return nil
	})
}

func (l PairingLease) RecoveryProof(a PairingAttempt) (proof []byte) {
	l.pending(a, func(_ *pairingState, receipt pairing.PendingReceipt, _ time.Time) {
		proof = receipt.RecoveryProof()
	})
	return proof
}

func (l PairingLease) Recover(a PairingAttempt, request []byte) (payload []byte) {
	l.pending(a, func(s *pairingState, receipt pairing.PendingReceipt, _ time.Time) {
		payload = receipt.Recover(request)
		if payload != nil {
			s.event("recovered", a.id)
		}
	})
	return payload
}

func (l PairingLease) Confirm(a PairingAttempt, wsp5 []byte) (confirmed bool) {
	l.pending(a, func(s *pairingState, receipt pairing.PendingReceipt, now time.Time) {
		if confirmed = receipt.Confirm(wsp5); confirmed {
			s.finishDelivery(a.id, DeliveryConfirmed, now)
		}
	})
	return confirmed
}

func (s *pairingState) finishDelivery(id uint64, result DeliveryResult, now time.Time) {
	s.drop(id)
	s.status.LastDelivery, s.status.LastDeliveryAt = result, now
	final := PairingUnconfirmed
	if result == DeliveryConfirmed {
		s.status.Confirmed++
		final = PairingConfirmed
	}
	s.event(string(result), id)
	if s.status.Mode == SinglePickup {
		s.retire(final)
	}
}
