// Package gateway implements bounded, egress-bound gateway control protocols.
package gateway

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
)

const controlPort = 5351
const maxDatagram = 1100

// Only a failed dial or send rules out a write. A canceled read can race
// the gateway applying the datagram, including during shutdown.
var errDatagramNotSent = errors.New("gateway datagram not sent")

type Exchange func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error)

// DatagramExchange uses a connected UDP socket so replies from a different
// gateway/source port cannot be mistaken for a control response.
func DatagramExchange(ctx context.Context, local netip.Addr, server netip.AddrPort, request []byte) ([]byte, error) {
	conn, err := dialDatagram(ctx, local, server)
	if err != nil {
		return nil, errors.Join(errDatagramNotSent, err)
	}
	return exchangeAndClose(ctx, conn, request)
}

func dialDatagram(ctx context.Context, local netip.Addr, server netip.AddrPort) (net.Conn, error) {
	network := "udp6"
	if local.Is4() {
		network = "udp4"
	}
	dialer := net.Dialer{LocalAddr: net.UDPAddrFromAddrPort(netip.AddrPortFrom(local, 0))}
	conn, err := dialer.DialContext(ctx, network, server.String())
	if err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	return conn, nil
}

func exchangeAndClose(ctx context.Context, conn io.ReadWriteCloser, request []byte) ([]byte, error) {
	defer closeOnCancel(ctx, conn)()
	return sendDatagram(ctx, conn, request)
}

// Each exchange owns its socket. Closing on cancellation gives the context
// sole control of the deadline, so a later socket deadline cannot undo it.
func closeOnCancel(ctx context.Context, conn io.Closer) func() {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	return func() {
		if stop() {
			_ = conn.Close()
		}
	}
}

func sendDatagram(ctx context.Context, conn io.ReadWriter, request []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(errDatagramNotSent, err)
	}
	// The authority retries a canceled probe for surviving demand, but
	// advances to another gateway on an independent network failure.
	if _, err := conn.Write(request); err != nil {
		return nil, errors.Join(errDatagramNotSent, cmp.Or(ctx.Err(), err))
	}
	response := make([]byte, maxDatagram+1)
	n, err := conn.Read(response)
	if err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	return response[:n], nil
}
