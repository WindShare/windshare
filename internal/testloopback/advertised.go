package testloopback

import (
	"net"
	"net/netip"
)

// ICE rejects loopback candidates. Keep the real, independently allocated
// ports while presenting the interface addresses from a synthetic snapshot.
type advertisedPacket struct {
	net.PacketConn
	local *net.UDPAddr
}

func (p advertisedPacket) LocalAddr() net.Addr { return p.local }

type advertisedListener struct {
	net.Listener
	local *net.TCPAddr
}

func (l advertisedListener) Addr() net.Addr { return l.local }

// ListenPacketAs is a net.ListenPacket substitute. The caller owns the socket.
func ListenPacketAs(_, address string) (net.PacketConn, error) {
	requested, err := netip.ParseAddrPort(address)
	if err != nil {
		return nil, err
	}
	conn, err := listenUDP()
	if err != nil {
		return nil, err
	}
	port := conn.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	local := netip.AddrPortFrom(requested.Addr().Unmap(), port)
	return advertisedPacket{conn, net.UDPAddrFromAddrPort(local)}, nil
}

// ListenTCPAs is a net.Listen substitute. The caller owns the listener.
func ListenTCPAs(_, address string) (net.Listener, error) {
	requested, err := netip.ParseAddrPort(address)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(loopbackIPv4Address, "0"))
	if err != nil {
		return nil, err
	}
	port := listener.Addr().(*net.TCPAddr).AddrPort().Port()
	local := netip.AddrPortFrom(requested.Addr().Unmap(), port)
	return advertisedListener{listener, net.TCPAddrFromAddrPort(local)}, nil
}
