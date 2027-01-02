package pairing

import (
	"context"
	"errors"

	"github.com/windshare/windshare/engine/account"
)

// Implemented by the selected account session. The source never learns a
// relay URL, and a self-hosted service never receives a ticket source.
type TicketSource interface {
	Done() <-chan struct{}
	Ticket(ctx context.Context, rejected string) (string, error)
}

var errTicketChanged = errors.New("pairing: replace authenticated connection")

func (s *sender) signedOut() <-chan struct{} {
	if s.tickets == nil {
		return nil
	}
	return s.tickets.Done()
}

func presentation(ctx context.Context, tickets TicketSource, rejected string) (string, error) {
	bearer, err := tickets.Ticket(ctx, rejected)
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, account.ErrPickupDenied):
		return "", ErrDenied
	case err != nil:
		return "", ErrUnavailable
	case bearer == "":
		return "", ErrDenied
	}
	if !selected(tickets) {
		return "", ErrDenied
	}
	return bearer, nil
}

// A shared dial or lease reply may finish after logout. Check again before
// sending a registration or publishing its result to the share.
func selected(tickets TicketSource) bool {
	if tickets == nil {
		return true
	}
	select {
	case <-tickets.Done():
		return false
	default:
		return true
	}
}

// Authority I/O must not stall handshakes on an otherwise healthy lease.
func checkTicket(ctx context.Context, tickets TicketSource, previous string) <-chan error {
	result := make(chan error, 1)
	go func() {
		bearer, err := presentation(ctx, tickets, "")
		if err == nil && bearer != previous {
			err = errTicketChanged
		}
		result <- err
	}()
	return result
}

func (s *sender) acquire(ctx context.Context) (*connection, error) {
	if s.tickets == nil {
		return s.pool.acquire(ctx, s.target)
	}
	var rejected string
	for {
		bearer, err := presentation(ctx, s.tickets, rejected)
		if err != nil {
			return nil, err
		}
		s.target.bearer = bearer
		c, err := s.pool.acquire(ctx, s.target)
		if err == nil && !selected(s.tickets) {
			c.drop()
			return nil, ErrDenied
		}
		if !errors.Is(err, errGeneration) {
			return c, err
		}
		// The worker's hint is only a refusal. Never pin a key from a
		// challenge or let a bad deployment trigger an unbounded retry.
		if rejected != "" {
			return nil, ErrDenied
		}
		rejected = bearer
		s.log("generation_mismatch", ErrDenied, 0)
	}
}
