package nativepeer

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type pinholeGateway struct{ mappedGateway }

func (g *pinholeGateway) Create(_ context.Context, request reachability.Request) reachability.LeaseResult {
	return reachability.Granted(reachability.Lease{External: request.Endpoint.Local, Lifetime: time.Minute, GatewayID: "fake", ResourceID: "pinhole", Kind: "pcp"})
}
func (g *pinholeGateway) Renew(ctx context.Context, request reachability.Request, _ reachability.Lease) reachability.LeaseResult {
	return g.Create(ctx, request)
}

type addressedPacket struct {
	net.PacketConn
	address *net.UDPAddr
}

func (p addressedPacket) LocalAddr() net.Addr { return p.address }

func TestNativeIPv6PinholeRetainedByExactSelectedHostPair(t *testing.T) {
	h := newHarness(t)
	ip := netip.MustParseAddr("2001:4860::123")
	h.monitor.state = networkstate.State{Addresses: []networkstate.Address{{IP: ip, InterfaceIndex: 1}}, Routes: []networkstate.Route{{InterfaceIndex: 1, Family: 6}}}
	sockets := socketauthority.New(socketauthority.Config{ListenPacket: func(string, string) (net.PacketConn, error) {
		conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		port := conn.LocalAddr().(*net.UDPAddr).Port
		return addressedPacket{conn, &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: port}}, nil
	}})
	h.native.config.Sockets = sockets
	defer sockets.Close()
	gateway := &pinholeGateway{}
	h.native.config.Reachability = reachability.New(reachability.Config{Now: func() time.Time { return h.now }, Gateways: []reachability.Gateway{gateway}})
	req := request(1)
	_, _ = h.native.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false)
	_, _ = h.native.NewPeerConnection(context.Background(), req)
	h.native.Maintain(context.Background())
	h.now = h.now.Add(3 * time.Second)
	h.native.Maintain(context.Background())
	path := h.native.paths[pathKey{req.ProtocolSessionID, req.Binding.PeerPathID}]
	if !h.native.hasMappingLocked(path) {
		t.Fatal("pinhole not recognized")
	}
	if len(h.native.mappedLocked(path)) != 0 {
		t.Fatal("native IPv6 host synthesized as srflx")
	}
	local := h.requests[0].SocketLease.Endpoints()[0]
	h.requests[0].Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{LocalAddress: local.Addr().String(), LocalPort: local.Port(), Protocol: "udp"}})
	h.native.SetAdmitted(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	h.now = h.now.Add(4 * time.Second)
	h.native.Maintain(context.Background())
	if gateway.deletes.Load() != 0 || path.mappedLocal != local || path.mappedProtocol != reachability.UDP {
		t.Fatal("selected pinhole lost retention", gateway.deletes.Load(), path.mappedLocal)
	}
	_ = h.native.Close(context.Background())
	if gateway.deletes.Load() != 1 {
		t.Fatal("pinhole not released", gateway.deletes.Load())
	}
}
func TestProvenTCPAllocatesMappingBeforeFreshAttemptAndRetainsOnlyExactProtocol(t *testing.T) {
	h := newHarness(t)
	gateway := &mappedGateway{}
	h.native.config.Reachability = reachability.New(reachability.Config{Now: func() time.Time { return h.now }, Gateways: []reachability.Gateway{gateway}})
	req := request(1)
	_, _ = h.native.ApplyControl(req.ProtocolSessionID, controlBytes(t, 1, protocolsession.PeerPathDemand, ControlLifetime))
	_, _ = h.native.NewPeerConnection(context.Background(), req)
	if len(h.requests[0].SocketLease.TCPEndpoints()) == 0 {
		t.Fatal("capability did not prepare exact TCP socket")
	}
	h.native.Maintain(context.Background())
	h.now = h.now.Add(3 * time.Second)
	h.native.Maintain(context.Background())
	_, _ = h.native.NewPeerConnection(context.Background(), request(2))
	var tcp int
	for _, endpoint := range h.requests[1].MappedEndpoints {
		if endpoint.Protocol == "tcp" {
			tcp++
		}
	}
	if tcp != 1 {
		t.Fatal("production TCP mapping not supplied", h.requests[1].MappedEndpoints)
	}
	h.requests[1].Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{LocalAddress: "8.8.8.8", LocalPort: 4242, Protocol: "tcp"}})
	h.native.SetAdmitted(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	h.now = h.now.Add(4 * time.Second)
	h.native.Maintain(context.Background())
	var retained int
	for _, fact := range h.native.config.Reachability.Facts() {
		if fact.GatewayID != "" {
			retained++
			if fact.Endpoint.Protocol != reachability.TCP {
				t.Fatal("unselected UDP mapping retained", fact)
			}
		}
	}
	if retained != 1 {
		t.Fatal("selected TCP mapping lost", retained)
	}
	_ = h.native.Close(context.Background())
}

type dualStackGateway struct {
	mappedGateway
	releaseIPv6 chan struct{}
}

func (g *dualStackGateway) Create(ctx context.Context, req reachability.Request) reachability.LeaseResult {
	if req.Endpoint.Local.Addr().Is4() {
		return g.mappedGateway.Create(ctx, req)
	}
	select {
	case <-ctx.Done():
		return reachability.Failed(ctx.Err())
	case <-g.releaseIPv6:
		return (&pinholeGateway{}).Create(ctx, req)
	}
}

func (g *dualStackGateway) Renew(ctx context.Context, req reachability.Request, _ reachability.Lease) reachability.LeaseResult {
	return g.Create(ctx, req)
}

func TestPinholeAfterTranslationWakesOnceWithoutAnotherCandidate(t *testing.T) {
	h := newHarness(t)
	h.monitor.state.Addresses = append(h.monitor.state.Addresses,
		networkstate.Address{IP: netip.MustParseAddr("2001:4860::123"), InterfaceIndex: 1},
		networkstate.Address{IP: netip.MustParseAddr("2001:4860::456"), InterfaceIndex: 1},
	)
	h.monitor.state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 6}, {InterfaceIndex: 1, Family: 4}}
	sockets := socketauthority.New(socketauthority.Config{
		ListenTCP: func(string, string) (net.Listener, error) { return nil, reachability.ErrUnavailable },
		ListenPacket: func(_, address string) (net.PacketConn, error) {
			conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			ip := netip.MustParseAddrPort(address).Addr()
			return addressedPacket{conn, &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: conn.LocalAddr().(*net.UDPAddr).Port}}, nil
		},
	})
	defer sockets.Close()
	h.native.config.Sockets = sockets
	defer h.native.Close(context.Background())
	secondIPv6 := make(chan struct{})
	gateway := &dualStackGateway{releaseIPv6: make(chan struct{})}
	staggered := &staggeredDualStackGateway{
		dualStackGateway: gateway,
		secondIPv6:       secondIPv6,
		secondIP:         netip.MustParseAddr("2001:4860::456"),
	}
	h.native.config.Reachability = reachability.New(reachability.Config{Now: func() time.Time { return h.now }, Gateways: []reachability.Gateway{staggered}})
	req := request(1)
	changes, err := h.native.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = h.native.NewPeerConnection(t.Context(), req)
	h.native.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	done := make(chan struct{})
	go func() { defer close(done); h.native.Maintain(t.Context()) }()
	select {
	case change := <-changes:
		if !change.LocalMappingReady {
			t.Error(change)
		}
	case <-time.After(time.Second):
		t.Error("IPv4 waited for IPv6")
	}
	close(gateway.releaseIPv6)
	select {
	case change := <-changes:
		if !change.LocalMappingReady {
			t.Fatal(change)
		}
	case <-time.After(time.Second):
		t.Fatal("new ingress permission was hidden by the IPv4 translation")
	}
	close(secondIPv6)
	<-done
	select {
	case extra := <-changes:
		t.Fatal("second IPv6 GUA pinhole re-emitted MappingReady", extra)
	default:
	}
	path := h.native.paths[pathKey{req.ProtocolSessionID, req.Binding.PeerPathID}]
	if mapped := h.native.mappedLocked(path); len(mapped) != 1 || !mapped[0].Local.Addr().Is4() {
		t.Fatal(mapped)
	}
	h.now = h.now.Add(time.Minute / 2)
	h.native.Maintain(t.Context())
	select {
	case extra := <-changes:
		t.Fatal("renewal retried ICE", extra)
	default:
	}
}

func TestTranslationAfterPinholeWakesOnce(t *testing.T) {
	h := newHarness(t)
	h.monitor.state.Addresses = append(h.monitor.state.Addresses,
		networkstate.Address{IP: netip.MustParseAddr("2001:4860::123"), InterfaceIndex: 1},
		networkstate.Address{IP: netip.MustParseAddr("2001:4860::456"), InterfaceIndex: 1},
	)
	h.monitor.state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 6}, {InterfaceIndex: 1, Family: 4}}
	sockets := socketauthority.New(socketauthority.Config{
		ListenPacket: func(_, address string) (net.PacketConn, error) {
			conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			ip := netip.MustParseAddrPort(address).Addr()
			return addressedPacket{conn, &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: conn.LocalAddr().(*net.UDPAddr).Port}}, nil
		},
	})
	defer sockets.Close()
	h.native.config.Sockets = sockets
	defer h.native.Close(context.Background())
	releaseIPv4 := make(chan struct{})
	releaseIPv4TCP := make(chan struct{})
	gateway := &pinholeFirstGateway{releaseIPv4: releaseIPv4, releaseIPv4TCP: releaseIPv4TCP}
	h.native.config.Reachability = reachability.New(reachability.Config{Now: func() time.Time { return h.now }, Gateways: []reachability.Gateway{gateway}})
	req := request(1)
	changes, err := h.native.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = h.native.NewPeerConnection(t.Context(), req)
	h.native.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	done := make(chan struct{})
	go func() { defer close(done); h.native.Maintain(t.Context()) }()
	select {
	case change := <-changes:
		if !change.LocalMappingReady {
			t.Fatal(change)
		}
	case <-time.After(time.Second):
		t.Fatal("IPv6 pinhole did not emit MappingReady")
	}
	close(releaseIPv4)
	select {
	case change := <-changes:
		if !change.LocalMappingReady {
			t.Fatal(change)
		}
	case <-time.After(time.Second):
		t.Fatal("late IPv4 translation was hidden by earlier IPv6 pinhole")
	}
	close(releaseIPv4TCP)
	<-done
	select {
	case extra := <-changes:
		t.Fatal("second translated protocol re-emitted MappingReady", extra)
	default:
	}
}

type pinholeFirstGateway struct {
	mappedGateway
	releaseIPv4    chan struct{}
	releaseIPv4TCP chan struct{}
}

func (g *pinholeFirstGateway) Create(ctx context.Context, req reachability.Request) reachability.LeaseResult {
	if req.Endpoint.Local.Addr().Is6() {
		return (&pinholeGateway{}).Create(ctx, req)
	}
	wait := g.releaseIPv4
	if req.Endpoint.Protocol == reachability.TCP {
		wait = g.releaseIPv4TCP
	}
	select {
	case <-ctx.Done():
		return reachability.Failed(ctx.Err())
	case <-wait:
		return g.mappedGateway.Create(ctx, req)
	}
}

func (g *pinholeFirstGateway) Renew(ctx context.Context, req reachability.Request, _ reachability.Lease) reachability.LeaseResult {
	return g.Create(ctx, req)
}

type staggeredDualStackGateway struct {
	*dualStackGateway
	secondIPv6 chan struct{}
	secondIP   netip.Addr
}

func (g *staggeredDualStackGateway) Create(ctx context.Context, req reachability.Request) reachability.LeaseResult {
	if req.Endpoint.Local.Addr() == g.secondIP {
		select {
		case <-ctx.Done():
			return reachability.Failed(ctx.Err())
		case <-g.secondIPv6:
		}
	}
	return g.dualStackGateway.Create(ctx, req)
}

func (g *staggeredDualStackGateway) Renew(ctx context.Context, req reachability.Request, _ reachability.Lease) reachability.LeaseResult {
	return g.Create(ctx, req)
}

// synctestPacketConn and synctestListener block durably on closed channels so
// pion UDPMuxDefault and passiveTCPMux workers participate in synctest bubbles
// without OS netpoll I/O stalling fake-clock advancement.
type synctestPacketConn struct {
	addr   *net.UDPAddr
	closed chan struct{}
	once   sync.Once
}

func (c *synctestPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.closed
	return 0, nil, net.ErrClosed
}
func (c *synctestPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }
func (c *synctestPacketConn) Close() error                              { c.once.Do(func() { close(c.closed) }); return nil }
func (c *synctestPacketConn) LocalAddr() net.Addr                       { return c.addr }
func (c *synctestPacketConn) SetDeadline(time.Time) error               { return nil }
func (c *synctestPacketConn) SetReadDeadline(time.Time) error           { return nil }
func (c *synctestPacketConn) SetWriteDeadline(time.Time) error          { return nil }

type synctestListener struct {
	addr   *net.TCPAddr
	closed chan struct{}
	once   sync.Once
}

func (l *synctestListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}
func (l *synctestListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *synctestListener) Addr() net.Addr { return l.addr }

func synctestSocketAuthority(t *testing.T) *socketauthority.Authority {
	t.Helper()
	var nextPort atomic.Uint32
	nextPort.Store(40000)
	sockets := socketauthority.New(socketauthority.Config{
		ListenPacket: func(_, address string) (net.PacketConn, error) {
			requested, err := netip.ParseAddrPort(address)
			if err != nil {
				return nil, err
			}
			port := uint16(nextPort.Add(1))
			return &synctestPacketConn{
				addr:   net.UDPAddrFromAddrPort(netip.AddrPortFrom(requested.Addr().Unmap(), port)),
				closed: make(chan struct{}),
			}, nil
		},
		ListenTCP: func(_, address string) (net.Listener, error) {
			requested, err := netip.ParseAddrPort(address)
			if err != nil {
				return nil, err
			}
			port := uint16(nextPort.Add(1))
			return &synctestListener{
				addr:   net.TCPAddrFromAddrPort(netip.AddrPortFrom(requested.Addr().Unmap(), port)),
				closed: make(chan struct{}),
			}, nil
		},
	})
	t.Cleanup(func() { _ = sockets.Close() })
	return sockets
}

func setupMappedPathForCloseTest(t *testing.T, gw reachability.Gateway, grace time.Duration) (*harness, AttemptRequest) {
	t.Helper()
	h := newHarness(t)
	h.native.config.Sockets = synctestSocketAuthority(t)
	h.native.config.Now = time.Now
	h.native.config.Reachability = reachability.New(reachability.Config{
		Now:      time.Now,
		Grace:    grace,
		Gateways: []reachability.Gateway{gw},
	})
	req := request(1)
	if _, err := h.native.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false); err != nil {
		t.Fatal(err)
	}
	_, _ = h.native.NewPeerConnection(context.Background(), req)
	h.native.Maintain(context.Background())
	time.Sleep(reachability.DefaultHeadStart + time.Second)
	h.native.Maintain(context.Background())
	if got := len(h.native.config.Reachability.Facts()); got != 2 {
		t.Fatalf("active mapping facts = %d, want 2 (UDP+TCP)", got)
	}
	return h, req
}

func TestCloseCancelsGraceCleanupAfterMappedPathClose(t *testing.T) {
	const wantDeletes = 2

	t.Run("ClosePath then Close(Background)", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gw := &mappedGateway{}
			h, req := setupMappedPathForCloseTest(t, gw, reachability.DefaultGrace)
			h.native.ClosePath(req.ProtocolSessionID, req.Binding.PeerPathID)

			start := time.Now()
			err := h.native.Close(context.Background())
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("Close returned error: %v", err)
			}
			if got := gw.deletes.Load(); got != wantDeletes {
				t.Fatalf("Close deletes = %d, want %d", got, wantDeletes)
			}
			if elapsed != 0 {
				t.Fatalf("Close blocked for %v waiting on obsolete grace-period cleanup timer", elapsed)
			}
		})
	})

	t.Run("ClosePath then Close(Canceled)", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gw := &mappedGateway{}
			h, req := setupMappedPathForCloseTest(t, gw, reachability.DefaultGrace)
			h.native.ClosePath(req.ProtocolSessionID, req.Binding.PeerPathID)

			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			start := time.Now()
			err := h.native.Close(canceled)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("Close(canceled) returned error: %v", err)
			}
			if got := gw.deletes.Load(); got != wantDeletes {
				t.Fatalf("Close(canceled) deletes = %d, want %d", got, wantDeletes)
			}
			if elapsed != 0 {
				t.Fatalf("Close(canceled) blocked for %v waiting on obsolete grace-period cleanup timer", elapsed)
			}
		})
	})

	t.Run("ClosePath then RetireAuthority then Close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gw := &mappedGateway{}
			h, req := setupMappedPathForCloseTest(t, gw, reachability.DefaultGrace)
			h.native.automaticReachability = true
			h.native.ClosePath(req.ProtocolSessionID, req.Binding.PeerPathID)

			// Advance network generation so applySnapshot retires the previous authority.
			start := time.Now()
			h.monitor.state.ResumeSequence++
			h.native.Maintain(context.Background())
			// Join cleanup before Close so this verifies applySnapshot itself
			// canceled the obsolete grace timer and revoked the retired authority.
			h.native.cleanup.Wait()
			if elapsed := time.Since(start); elapsed != 0 {
				t.Fatalf("retiring authority blocked cleanup for %v waiting on obsolete grace timer", elapsed)
			}
			if got := gw.deletes.Load(); got != wantDeletes {
				t.Fatalf("retired authority deletes = %d, want %d", got, wantDeletes)
			}

			closeStart := time.Now()
			if err := h.native.Close(context.Background()); err != nil {
				t.Fatalf("Close returned error: %v", err)
			}
			if elapsed := time.Since(closeStart); elapsed != 0 {
				t.Fatalf("Close blocked for %v after retired authority cleanup", elapsed)
			}
			if got := gw.deletes.Load(); got != wantDeletes {
				t.Fatalf("Close double-revoked retired authority leases: deletes = %d, want %d", got, wantDeletes)
			}
		})
	})

	t.Run("ClosePath without Close revokes after configured grace", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const customGrace = reachability.DefaultGrace + 2*time.Second
			gw := &mappedGateway{}
			h, req := setupMappedPathForCloseTest(t, gw, customGrace)
			h.native.ClosePath(req.ProtocolSessionID, req.Binding.PeerPathID)
			synctest.Wait()
			if got := gw.deletes.Load(); got != 0 {
				t.Fatalf("mapping revoked immediately on ClosePath: deletes=%d", got)
			}

			time.Sleep(customGrace - time.Nanosecond)
			synctest.Wait()
			if got := gw.deletes.Load(); got != 0 {
				t.Fatalf("mapping revoked before configured grace elapsed: deletes=%d", got)
			}

			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if got := gw.deletes.Load(); got != wantDeletes {
				t.Fatalf("grace-period cleanup deletes = %d, want %d", got, wantDeletes)
			}
			if err := h.native.Close(context.Background()); err != nil {
				t.Fatalf("Close returned error: %v", err)
			}
			if got := gw.deletes.Load(); got != wantDeletes {
				t.Fatalf("Close double-revoked already cleaned leases: deletes=%d, want %d", got, wantDeletes)
			}
		})
	})
}
