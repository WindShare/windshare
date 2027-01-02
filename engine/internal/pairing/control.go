package pairing

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/core/pairing/wire"
)

const (
	replyTimeout   = 5 * time.Second
	releaseTimeout = time.Second
)

type command func(wire.Request) ([]byte, error)

type request struct {
	conn  *connection
	id    wire.Request
	reply chan wire.ControlReply
}

func (r request) forget() {
	r.conn.mu.Lock()
	delete(r.conn.pending, r.id)
	r.conn.mu.Unlock()
}

func (c *connection) submit(ctx context.Context, encode command) (request, error) {
	r := request{conn: c, reply: make(chan wire.ControlReply, 1)}
	err := c.write(ctx, func() ([]byte, error) {
		c.sequence++
		r.id = c.sequence
		if r.id == 0 {
			c.cancel()
			return nil, ErrUnavailable
		}
		data, err := encode(r.id)
		if err == nil {
			c.mu.Lock()
			c.pending[r.id] = r.reply
			c.mu.Unlock()
		}
		return data, err
	})
	if err != nil {
		r.forget()
	}
	return r, err
}

func (c *connection) call(ctx context.Context, encode command) (wire.ControlReply, error) {
	r, err := c.submit(ctx, encode)
	if err != nil {
		return nil, err
	}
	defer r.forget()
	return r.wait(ctx)
}

func (r request) wait(ctx context.Context) (wire.ControlReply, error) {
	timer := time.NewTimer(replyTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.conn.ctx.Done():
		return nil, ErrUnavailable
	case <-timer.C:
		return nil, ErrUnavailable
	case result := <-r.reply:
		if rejected, ok := result.(wire.Rejected); ok {
			return nil, rejection(rejected.Reason)
		}
		return result, nil
	}
}

func rejection(reason wire.Rejection) error {
	switch reason {
	case wire.Full, wire.Throttled:
		return ErrBusy
	case wire.Forbidden, wire.GenerationMismatch:
		return ErrDenied
	default:
		return ErrLost
	}
}

func (c *connection) register(ctx context.Context, mode wire.Mode) (wire.Lease, error) {
	r, err := c.submit(ctx, func(id wire.Request) ([]byte, error) { return wire.Register(id, mode) })
	if err != nil {
		return wire.Lease{}, err
	}
	defer r.forget()
	reply, err := r.wait(ctx)
	if err != nil && errors.Is(err, ctx.Err()) {
		// This is the only control response that mints ownership. Keep
		// its request number briefly so a late reservation on a shared
		// socket can be released without ever preparing a new code.
		cleanup, cancel := context.WithTimeout(c.ctx, releaseTimeout)
		defer cancel()
		reply, err = r.wait(cleanup)
	}
	if err != nil {
		return wire.Lease{}, err
	}
	reserved, ok := reply.(wire.Reserved)
	if !ok {
		return wire.Lease{}, wire.ErrFrame
	}
	return reserved.Lease, nil
}

func (c *connection) live(ctx context.Context, encode command) (time.Duration, error) {
	// Deduct the entire round trip. Time spent waiting for an ACK must
	// never be added to the service's grant, including after sleep.
	started := time.Now()
	reply, err := c.call(ctx, encode)
	if err != nil {
		return 0, err
	}
	live, ok := reply.(wire.Live)
	if !ok {
		return 0, wire.ErrFrame
	}
	now := time.Now()
	elapsed := max(now.Sub(started), now.Round(0).Sub(started.Round(0)))
	remaining := time.Duration(live.TTLSeconds)*time.Second - elapsed
	if remaining <= 0 {
		return 0, ErrLost
	}
	return remaining, nil
}

func (c *connection) release(lease wire.Lease) error {
	ctx, cancel := context.WithTimeout(c.ctx, releaseTimeout)
	defer cancel()
	reply, err := c.call(ctx, lease.Release)
	if err != nil {
		return err
	}
	if _, ok := reply.(wire.Released); !ok {
		return wire.ErrFrame
	}
	return nil
}
