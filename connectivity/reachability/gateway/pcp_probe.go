package gateway

import (
	"cmp"
	"context"
	"errors"
	"net"
	"os"

	r "github.com/windshare/windshare/connectivity/reachability"
)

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
	if pcpTimeLeft(ctx) < pcpRetransmitAfter+pcpMinReplyTime {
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
	if pcpTimeLeft(ctx) < pcpMinReplyTime {
		return nil, err
	}
	p.trace(request, "pcp-retransmit", err)
	return send(ctx)
}

func (p *PCP) trace(request r.Request, kind string, err error) {
	if p.Observe != nil {
		p.Observe(r.Event{Kind: kind, Endpoint: request.Endpoint, Scope: request.Scope, GatewayID: p.Server.String(), Error: err})
	}
}
