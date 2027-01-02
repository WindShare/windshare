package pairing

import (
	"errors"

	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine/internal/share"
)

// Only local attempt handles survive a reconnect. The share arbitrates
// timeouts, consumption and failure budgets even when no frames arrive.
type attempts map[wire.AttemptID]share.PairingAttempt

func (m attempts) respond(lease share.PairingLease, event wire.RoutedEvent) ([]byte, error) {
	route := event.Routing()
	id := route.Attempt
	attempt := m[id]
	switch e := event.(type) {
	case wire.Incoming:
		return m.answer(lease, e)
	case wire.Departed:
		attempt.Cancel()
	case wire.Proof:
		payload, err := attempt.Commit(e.Proof)
		if err == nil {
			defer clear(payload)
			return route.Deliver(payload)
		}
		// A duplicate proof cannot discard an already committed delivery.
		if !lease.Holds(attempt) {
			delete(m, id)
			return route.Refuse(wire.Unavailable)
		}
	case wire.Reconnecting:
		if proof := lease.RecoveryProof(attempt); proof != nil {
			defer clear(proof)
			return route.SupplyProof(proof)
		}
		return route.Refuse(wire.Unavailable)
	case wire.RecoveryRequest:
		if payload := lease.Recover(attempt, e.Request); payload != nil {
			defer clear(payload)
			return route.Deliver(payload)
		}
	case wire.Receipt:
		if lease.Confirm(attempt, e.Receipt) {
			delete(m, id)
			return route.Finish()
		}
	}
	return nil, nil
}

func (m attempts) answer(lease share.PairingLease, e wire.Incoming) ([]byte, error) {
	// Deadlines can pass without Departed. Sweep before insertion to keep
	// even a reusable code's routing table bounded by the share's capacity.
	for id, attempt := range m {
		if !lease.Holds(attempt) {
			delete(m, id)
		}
	}
	if _, exists := m[e.Route.Attempt]; exists {
		return nil, nil
	}
	attempt, err := lease.Reserve(e.Point)
	if errors.Is(err, share.ErrPairingBusy) {
		return e.Route.Refuse(wire.Busy)
	}
	if err != nil {
		return e.Route.Refuse(wire.Unavailable)
	}
	answer, err := attempt.ReleaseAnswer()
	if err != nil {
		attempt.Cancel()
		return e.Route.Refuse(wire.Unavailable)
	}
	defer clear(answer)
	m[e.Route.Attempt] = attempt
	return e.Route.Answer(answer)
}
