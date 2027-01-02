package pairing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
)

// A disconnected receiver can still occupy its route until the service sees
// the close. Bound recovery independently by both the sender window and the
// number of connections, even when every upgrade fails immediately.
var rejoinDelays = [...]time.Duration{
	200 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second,
	4 * time.Second, 4 * time.Second, 4 * time.Second,
}

type submitted struct {
	id       wire.AttemptID
	pending  pairing.DeliveryReceiver
	proof    []byte
	recovery pairing.DeliveryRecovery
}

func (p *pickup) delivery(ctx context.Context, attempt *submitted) (pairing.OpenedDelivery, error) {
	if p.conn != nil {
		event, err := readJoin[wire.Delivery](ctx, p.conn, replyTimeout)
		if err == nil {
			defer clear(event.Payload)
			opened, err := attempt.pending.Open(event.Payload)
			return opened, deliveryFailure(ctx, err)
		}
		// Only a refusal on the original socket answers the initial proof.
		// A later refusal can describe the recovery route alone.
		if errors.Is(err, ErrRefused) || errors.Is(err, ErrBusy) {
			return pairing.OpenedDelivery{}, err
		}
		if !errors.Is(err, ErrUnavailable) {
			return pairing.OpenedDelivery{}, deliveryFailure(ctx, err)
		}
	}
	opened, err := p.recoverDelivery(ctx, attempt)
	return opened, deliveryFailure(ctx, err)
}

func deliveryFailure(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return fmt.Errorf("%w: %w", ErrUncertain, err)
}

func (p *pickup) recoverDelivery(ctx context.Context, attempt *submitted) (pairing.OpenedDelivery, error) {
	defer func() {
		attempt.recovery.Destroy()
		clear(attempt.proof)
	}()
	err := ErrUnavailable
	for _, delay := range rejoinDelays {
		p.disconnect()
		p.log("recovering", err)
		if busy, ok := errors.AsType[*busyUpgrade](err); ok {
			delay = max(delay, busy.retryAfter)
			// Waiting past the only delivery window cannot recover anything.
			if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
				return pairing.OpenedDelivery{}, err
			}
		}
		select {
		case <-ctx.Done():
			return pairing.OpenedDelivery{}, ctx.Err()
		case <-time.After(delay):
		}
		if err := ctx.Err(); err != nil {
			return pairing.OpenedDelivery{}, err
		}
		var opened pairing.OpenedDelivery
		opened, err = p.rejoin(ctx, attempt)
		// A busy route may clear as the old socket closes. A source rate
		// limit is an explicit instruction to stop spending that quota.
		switch {
		case errors.Is(err, errRateLimited):
			return pairing.OpenedDelivery{}, err
		case errors.Is(err, ErrUnavailable), errors.Is(err, ErrBusy):
			continue
		default:
			return opened, err
		}
	}
	return pairing.OpenedDelivery{}, err
}

func (p *pickup) rejoin(ctx context.Context, attempt *submitted) (pairing.OpenedDelivery, error) {
	var err error
	p.conn, err = p.connect(ctx, p.binding.Endpoint())
	if err != nil {
		return pairing.OpenedDelivery{}, err
	}
	frame, err := wire.Rejoin(p.binding.Slot(), attempt.id)
	if err != nil {
		return pairing.OpenedDelivery{}, err
	}
	if err = writeJoin(ctx, p.conn, frame); err != nil {
		return pairing.OpenedDelivery{}, err
	}
	proof, err := readJoin[wire.RecoveryProof](ctx, p.conn, replyTimeout)
	if errors.Is(err, ErrRefused) {
		// The sender can still be restoring its lease. A missing recovery
		// route says nothing about whether the original code was valid.
		return pairing.OpenedDelivery{}, ErrUnavailable
	}
	if err != nil {
		return pairing.OpenedDelivery{}, err
	}
	request, err := attempt.request(proof.Proof)
	if err != nil {
		return pairing.OpenedDelivery{}, err
	}
	if err = writeJoin(ctx, p.conn, request); err != nil {
		return pairing.OpenedDelivery{}, err
	}
	event, err := readJoin[wire.Delivery](ctx, p.conn, replyTimeout)
	if err != nil {
		return pairing.OpenedDelivery{}, err
	}
	defer clear(event.Payload)
	return attempt.recovery.Open(event.Payload)
}

func (a *submitted) request(proof []byte) ([]byte, error) {
	// BeginRecovery consumes the original exchange. A second lost frame
	// must advance its authenticated counter, never reset it.
	if a.proof == nil {
		recovery, err := a.pending.BeginRecovery(proof)
		if err != nil {
			return nil, err
		}
		a.proof, a.recovery = proof, recovery
	} else if !bytes.Equal(a.proof, proof) {
		return nil, pairing.ErrInvalidDelivery
	}
	request := a.recovery.Request()
	defer clear(request)
	return wire.Recover(request)
}

func (p *pickup) acknowledge(ctx context.Context, opened pairing.OpenedDelivery) {
	defer p.disconnect()
	defer opened.Destroy()
	window, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	err := sendReceipt(window, p.conn, opened.Receipt())
	p.log("receipt", err)
	if err != nil {
		return
	}
	// Finish normally closes the socket. At most one exact replay racing
	// adoption gets the same receipt, without another application callback.
	duplicate, err := readJoin[wire.Delivery](window, p.conn, writeTimeout)
	if err != nil {
		return
	}
	defer clear(duplicate.Payload)
	p.log("receipt_replay", sendReceipt(window, p.conn, opened.ReplayReceipt(duplicate.Payload)))
}

func sendReceipt(ctx context.Context, conn socket, tag []byte) error {
	defer clear(tag)
	frame, err := wire.Acknowledge(tag)
	if err != nil {
		return err
	}
	return writeJoin(ctx, conn, frame)
}
