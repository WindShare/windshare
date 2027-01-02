package pairing

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine/internal/share"
)

// Open waits for activation. Only a validated target may replace an existing
// offer, and failure never automatically registers another.
func (p *Pool) Open(ctx context.Context, owner *share.Controller, source Source, mode share.PairingMode) (uint64, error) {
	route, err := p.Directory.Route(source.Frontend)
	if ctx == nil || err != nil {
		return 0, ErrService
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	offer, err := owner.BeginPairing(mode)
	if err != nil {
		return 0, err
	}
	kind := wire.Single
	if mode == share.ReusablePickup {
		kind = wire.Reusable
	}
	ready := make(chan error, 1)
	err = offer.Start(func(lifetime context.Context, trace diagnostics.Sink) {
		s := sender{pool: p, offer: offer, trace: trace, attempts: make(attempts)}
		// Discovery belongs to this generation. A slow response must never
		// replace a newer code or outlive the share that requested it.
		endpoint, err := p.Directory.Resolve(lifetime, route)
		if route.DiscoveryURL != "" {
			s.log("discovery", err, 0)
		}
		if err != nil {
			offer.RegistrationFailed()
			ready <- err
			return
		}
		s.target = source.bind(route, endpoint)
		defer s.withdraw()
		ttl, err := s.register(lifetime, kind)
		if err != nil {
			s.log("registration", err, 0)
			offer.RegistrationFailed()
			ready <- err
			return
		}
		s.log("activated", nil, ttl)
		ready <- nil
		s.serve(lifetime, ttl)
	})
	if err != nil {
		return 0, err
	}
	select {
	case <-ctx.Done():
		if offer.CancelRegistration() {
			return 0, ctx.Err()
		}
		// Activation may already have won, including an immediate pickup.
		err = <-ready
	case err = <-ready:
	}
	if err != nil {
		return 0, err
	}
	return offer.Generation(), nil
}

// One worker per explicit offer owns its remote lease and attempt routes.
// A new socket always gets a new inbox, fencing events from its predecessor.
type sender struct {
	pool     *Pool
	target   Service
	offer    share.PairingOffer
	trace    diagnostics.Sink
	conn     *connection
	inbox    <-chan wire.RoutedEvent
	remote   wire.Lease
	local    share.PairingLease
	epoch    uint32
	attempts attempts
}

func (s *sender) register(ctx context.Context, mode wire.Mode) (time.Duration, error) {
	c, err := s.pool.acquire(ctx, s.target)
	if err != nil {
		return 0, err
	}
	s.conn = c
	s.remote, err = c.register(ctx, mode)
	if err != nil {
		return 0, err
	}
	s.inbox, err = c.bind(s.remote)
	if err != nil {
		return 0, err
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	binding, err := pairing.NewContext(s.target.BaseURL(), s.remote.Slot())
	if err != nil {
		return 0, err
	}
	prepared, err := s.offer.Prepare(binding)
	if err != nil {
		return 0, err
	}
	ttl, err := c.live(ctx, s.remote.Activate)
	if err != nil {
		return 0, err
	}
	s.local, err = prepared.Activate(ttl)
	return ttl, err
}

func (s *sender) withdraw() {
	if s.conn == nil {
		return
	}
	if s.inbox != nil {
		s.conn.unbind(s.remote)
		if s.conn.ctx.Err() == nil {
			s.log("release", s.conn.release(s.remote), 0)
		}
	}
	s.conn.drop()
}

// A lost reply may have changed the remote binding. Preserve the lease
// for Resume instead of releasing it on the previous socket.
func (s *sender) disconnect() {
	if s.conn == nil {
		return
	}
	if s.inbox != nil {
		s.conn.unbind(s.remote)
	}
	s.conn.retire()
	s.conn, s.inbox = nil, nil
}

func (s *sender) serve(ctx context.Context, ttl time.Duration) {
	for ctx.Err() == nil {
		err := s.pump(ctx, ttl)
		if ctx.Err() != nil {
			return
		}
		s.log("interrupted", err, 0)
		if !errors.Is(err, ErrUnavailable) {
			s.local.Lost()
			return
		}
		s.local.Suspend()
		s.disconnect()
		ttl, err = s.reconnect(ctx)
		if err != nil {
			s.local.Lost()
			return
		}
	}
}

func (s *sender) pump(ctx context.Context, ttl time.Duration) error {
	renew := time.NewTimer(renewAfter(ttl))
	defer renew.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.conn.ctx.Done():
			return ErrUnavailable
		case <-renew.C:
			if !s.local.NeedsRenewal() {
				continue
			}
			ttl, err := s.conn.live(ctx, s.remote.Renew)
			if err == nil {
				err = s.local.Renew(ttl)
			}
			s.log("renew", err, ttl)
			if err != nil {
				return err
			}
			renew.Reset(renewAfter(ttl))
		case event, ok := <-s.inbox:
			if !ok {
				return ErrBusy
			}
			err := s.conn.write(ctx, func() ([]byte, error) {
				return s.attempts.respond(s.local, event)
			})
			if err != nil {
				return err
			}
		}
	}
}

// Leave a third of each grant for transport recovery.
func renewAfter(ttl time.Duration) time.Duration {
	return ttl - ttl/3
}

const (
	initialRetry = 250 * time.Millisecond
	maxRetry     = 3 * time.Second
)

func (s *sender) reconnect(ctx context.Context) (time.Duration, error) {
	for delay := initialRetry; ctx.Err() == nil; delay = min(2*delay, maxRetry) {
		ttl, err := s.resume(ctx)
		s.log("resume", err, ttl)
		if !errors.Is(err, ErrUnavailable) {
			return ttl, err
		}
		s.disconnect()
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(delay):
		}
	}
	return 0, ctx.Err()
}

func (s *sender) resume(ctx context.Context) (time.Duration, error) {
	if !s.local.CanResume() {
		return 0, pairing.ErrInactive
	}
	c, err := s.pool.acquire(ctx, s.target)
	if err != nil {
		return 0, err
	}
	s.conn = c
	s.inbox, err = c.bind(s.remote)
	if err != nil {
		return 0, err
	}
	ttl, err := c.live(ctx, func(id wire.Request) ([]byte, error) {
		// The server may have accepted a request whose ACK never arrived.
		// This counter advances on send, the share epoch only on success.
		s.epoch++
		return s.remote.Resume(id, s.epoch)
	})
	if err != nil {
		return 0, err
	}
	resumed, err := s.local.Resume(ttl)
	if err == nil {
		s.local = resumed
	}
	return ttl, err
}

func (s *sender) log(operation string, err error, ttl time.Duration) {
	if !s.trace.Enabled() {
		return
	}
	result := "ok"
	switch {
	case errors.Is(err, ErrBusy):
		result = "busy"
	case errors.Is(err, ErrDenied):
		result = "denied"
	case errors.Is(err, ErrLost):
		result = "lost"
	case errors.Is(err, ErrUnavailable):
		result = "transport"
	case errors.Is(err, ErrService):
		result = "unsupported"
	case errors.Is(err, context.Canceled), errors.Is(err, pairing.ErrInactive):
		result = "cancelled"
	case err != nil:
		result = "failed"
	}
	s.trace.Emit(diagnostics.New("pairing_transport", diagnostics.Fields{
		"generation":   diagnostics.Uint(s.offer.Generation()),
		"operation":    diagnostics.Text(operation),
		"result":       diagnostics.Text(result),
		"resume_epoch": diagnostics.Uint(uint64(s.epoch)),
		"ttl_ms":       diagnostics.Millis(ttl),
	}))
}
