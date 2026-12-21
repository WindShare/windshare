package gateway

import (
	"cmp"
	"context"
	"errors"
	"net"
	"os"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

// The default PCP window is shorter than RFC 6887's recommended initial
// timeout. Reserve half for one retransmission, without compressing the
// interval into a burst when several addresses share the same window.
const pcpRetransmitAfter = r.DefaultOperationTimeout / 2

// The authority normally supplies a demand-bound deadline. Standalone
// clients need the same bound, shared across all addresses and retransmits.
func pcpWindow(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, r.DefaultOperationTimeout)
}

func (p *PCP) probe(ctx context.Context, request r.Request, body []byte) ([]byte, error) {
	local := request.Endpoint.Local.Addr()
	if p.Exchange != nil {
		return p.transmit(ctx, request, func(attempt context.Context) ([]byte, error) {
			return p.Exchange(attempt, local, p.Server, body)
		})
	}

	// Keep the original socket and MAP nonce so even a delayed first reply
	// can confirm this mapping. Only the overall operation owns the socket.
	conn, err := dialDatagram(ctx, local, p.Server)
	if err != nil {
		return nil, err
	}
	defer closeOnCancel(ctx, conn)()
	return p.transmit(ctx, request, func(attempt context.Context) ([]byte, error) {
		return sendPCPDatagram(attempt, conn, body)
	})
}

func sendPCPDatagram(ctx context.Context, conn net.Conn, body []byte) ([]byte, error) {
	deadline, _ := ctx.Deadline()
	if err := conn.SetReadDeadline(deadline); err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	response, err := sendDatagram(ctx, conn, body)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil, context.DeadlineExceeded
	}
	return response, err
}

func (p *PCP) transmit(ctx context.Context, request r.Request, send func(context.Context) ([]byte, error)) ([]byte, error) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= pcpRetransmitAfter {
		return send(ctx)
	}
	first, cancel := context.WithTimeout(ctx, pcpRetransmitAfter)
	response, err := send(first)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		return response, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	p.trace(request, "pcp-retransmit", err)
	return send(ctx)
}

func (p *PCP) trace(request r.Request, kind string, err error) {
	if p.Observe != nil {
		p.Observe(r.Event{Kind: kind, Endpoint: request.Endpoint, Scope: request.Scope, GatewayID: p.Server.String(), Error: err})
	}
}

func (p *PCP) tryAddress(ctx context.Context, request r.Request, token pcpToken, remaining int) (r.Lease, error) {
	if remaining > 1 {
		deadline, _ := ctx.Deadline()
		now := time.Now()
		share := deadline.Sub(now) / time.Duration(remaining)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, now.Add(share))
		defer cancel()
	}
	return p.mapping(ctx, request, r.Lease{Token: token}, leaseMapping)
}
