package peerset

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

type addressedPacket struct {
	net.PacketConn
	address *net.UDPAddr
}

func (p addressedPacket) LocalAddr() net.Addr { return p.address }

// The ICE read loop must block inside the synctest bubble. OS netpoll would
// prevent Wait from observing quiescence while a lane is being supervised.
type idlePacket struct{ net.Conn }

func (p idlePacket) ReadFrom(buf []byte) (int, net.Addr, error) {
	n, err := p.Read(buf)
	return n, nil, err
}
func (p idlePacket) WriteTo(buf []byte, _ net.Addr) (int, error) { return len(buf), nil }

func supervisionSockets() *socketauthority.Authority {
	return socketauthority.New(supervisionSocketConfig())
}

func supervisionSocketConfig() socketauthority.Config {
	return socketauthority.Config{
		ListenPacket: func(_, address string) (net.PacketConn, error) {
			local, err := netip.ParseAddrPort(address)
			if err != nil {
				return nil, err
			}
			conn, _ := net.Pipe()
			return addressedPacket{idlePacket{conn}, net.UDPAddrFromAddrPort(netip.AddrPortFrom(local.Addr(), 40001))}, nil
		},
		ListenTCP: func(string, string) (net.Listener, error) { return nil, net.ErrClosed },
	}
}

func testSocketAuthority(t *testing.T, capacity int) *socketauthority.Authority {
	t.Helper()
	authority := socketauthority.New(socketauthority.Config{
		UDPCapacity: capacity,
		ListenPacket: func(_, address string) (net.PacketConn, error) {
			requested, err := netip.ParseAddrPort(address)
			if err != nil {
				return nil, err
			}
			conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			port := conn.LocalAddr().(*net.UDPAddr).AddrPort().Port()
			return addressedPacket{PacketConn: conn, address: net.UDPAddrFromAddrPort(netip.AddrPortFrom(requested.Addr().Unmap(), port))}, nil
		},
	})
	t.Cleanup(func() { _ = authority.Close() })
	return authority
}

func newTestPeerSet(t *testing.T, config Config) (*PeerSet, error) {
	t.Helper()
	return New(config)
}

func newTestNative(t *testing.T, config nativepeer.Config) *nativepeer.NativePeerConnectivity {
	t.Helper()
	if config.Admission == nil {
		config.Admission = nativepeer.NewAdmission(nativepeer.AdmissionClock{})
	}
	if config.Sockets == nil {
		config.Sockets = testSocketAuthority(t, 0)
	}
	native, err := nativepeer.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := native.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return native
}
