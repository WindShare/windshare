package pairing

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine/internal/share"
)

type PickupRequest struct {
	Frontend string
	Code     pairing.Code
	// CanAccept checks changing local constraints before discovery, WSP1,
	// WSP3 and adoption. Callers needing only cancellation can omit it.
	CanAccept func() bool
	// Accept must atomically recheck the intent and retain the capability in
	// memory for independent JOIN retries. Return promptly, before network I/O.
	// Returning false forfeits the capability and suppresses the receipt.
	// After accepting, clear the retained read secret when access ends.
	Accept func(link.Link) bool
}

func (r PickupRequest) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.Accept == nil || (r.CanAccept != nil && !r.CanAccept()) {
		return ErrBlocked
	}
	return ctx.Err()
}

type Client struct {
	Directory Directory
	Trace     diagnostics.Sink
	connect   func(context.Context, networkendpoint.Pairing) (socket, error)
}

type pickup struct {
	Client
	binding pairing.Context
	conn    socket
	started time.Time
}

func (p *pickup) disconnect() {
	if p.conn != nil {
		_ = p.conn.CloseNow()
		p.conn = nil
	}
}

// Receive transfers the socket and receipt keys to the returned function
// only on successful adoption. Neither the code nor the application callbacks
// travel with it.
func (c Client) Receive(ctx context.Context, request PickupRequest) (acknowledge func(context.Context), err error) {
	if c.connect == nil {
		c.connect = dialJoin
	}
	p := pickup{Client: c, started: time.Now()}
	defer func() {
		if acknowledge != nil {
			return
		}
		p.disconnect()
		if ctx.Err() != nil && !errors.Is(err, ErrUncertain) {
			err = ctx.Err()
		}
		p.log("failed", err)
	}()
	if request.Code == (pairing.Code{}) {
		return nil, pairing.ErrInvalidCode
	}
	if err := request.check(ctx); err != nil {
		return nil, err
	}
	endpoint, err := c.Directory.Lookup(ctx, request.Frontend)
	if err != nil {
		return nil, err
	}
	p.binding, err = pairing.NewContext(endpoint.BaseURL, request.Code.Slot())
	if err != nil {
		return nil, ErrService
	}
	p.log("resolved", nil)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Derive before occupying a remote attempt or starting its handshake clock.
	point, receiver, err := pairing.StartReceiver(p.binding, request.Code)
	if err != nil {
		return nil, err
	}
	defer receiver.Destroy()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.conn, err = c.connect(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	return p.authenticate(ctx, request, point, receiver)
}

func (p *pickup) authenticate(ctx context.Context, request PickupRequest, point []byte, receiver pairing.Receiver) (func(context.Context), error) {
	handshake, cancel := context.WithTimeout(ctx, share.PairingHandshakeTimeout)
	defer cancel()
	if err := request.check(handshake); err != nil {
		return nil, err
	}
	join, err := wire.Join(p.binding.Slot(), point)
	if err != nil {
		return nil, err
	}
	if err := writeJoin(handshake, p.conn, join); err != nil {
		return nil, err
	}
	p.log("joined", nil)
	answer, err := readJoin[wire.Answer](handshake, p.conn, share.PairingHandshakeTimeout)
	if err != nil {
		return nil, err
	}
	proof, pending, err := receiver.Initiate(answer.Point)
	if err != nil {
		return nil, err
	}
	defer pending.Destroy()
	frame, err := wire.Prove(proof)
	clear(proof)
	if err != nil {
		return nil, err
	}
	// Once the write starts, even a local write error can mean the sender
	// committed. Only the original attempt can establish that outcome.
	if err := request.check(handshake); err != nil {
		clear(frame)
		return nil, err
	}
	err = writeJoin(handshake, p.conn, frame)
	cancel()
	p.log("proof", err)
	if err != nil {
		if !errors.Is(err, ErrUnavailable) {
			return nil, err
		}
		p.disconnect()
	}
	return p.receiveDelivery(ctx, submitted{id: answer.Attempt, pending: pending}, request)
}

func (p *pickup) receiveDelivery(ctx context.Context, attempt submitted, request PickupRequest) (ack func(context.Context), err error) {
	window, cancel := context.WithTimeout(ctx, share.PairingReceiptTimeout)
	defer cancel()
	opened, err := p.delivery(window, &attempt)
	if err != nil {
		return nil, err
	}
	defer func() {
		if ack == nil {
			opened.Destroy()
		}
	}()
	if err := request.check(window); err != nil {
		return nil, deliveryFailure(window, err)
	}
	if !opened.Accept(request.Accept) {
		return nil, deliveryFailure(window, ErrBlocked)
	}
	p.log("accepted", nil)
	return func(ctx context.Context) { p.acknowledge(ctx, opened) }, nil
}

func (p *pickup) log(phase string, err error) {
	if !p.Trace.Enabled() {
		return
	}
	result := "ok"
	switch {
	case errors.Is(err, ErrUncertain):
		result = "uncertain"
	case errors.Is(err, ErrRefused):
		result = "refused"
	case errors.Is(err, ErrBlocked):
		result = "blocked"
	case errors.Is(err, ErrBusy):
		result = "busy"
	case errors.Is(err, ErrUnavailable):
		result = "transport"
	case errors.Is(err, ErrService):
		result = "unsupported"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		result = "cancelled"
	case err != nil:
		result = "failed"
	}
	p.Trace.Emit(diagnostics.New("receive_pairing", diagnostics.Fields{
		"phase":      diagnostics.Text(phase),
		"result":     diagnostics.Text(result),
		"elapsed_ms": diagnostics.Millis(time.Since(p.started)),
	}))
}
