package socketauthority

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/pion/stun/v4"
)

func TestPassiveTCPMuxRoutesRegisteredUfrag(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	localIP := ln.Addr().(*net.TCPAddr).IP
	pktConn, err := mux.GetConnByUfrag("ufrag1", false, localIP)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	peer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	rawSTUN := writeSTUNBindingFrame(t, peer, "ufrag1:remote")

	if pktConn.LocalAddr().String() != ln.Addr().String() {
		t.Fatalf("LocalAddr = %s, want %s", pktConn.LocalAddr(), ln.Addr())
	}

	buf := make([]byte, 512)
	_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	n, rAddr, err := pktConn.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if rAddr.String() != peer.LocalAddr().String() {
		t.Fatalf("remote addr = %s, want %s", rAddr, peer.LocalAddr())
	}
	if !bytes.Equal(buf[:n], rawSTUN) {
		t.Fatalf("first packet mismatch: got %d bytes, want %d", n, len(rawSTUN))
	}

	reply := []byte("echo-response-payload")
	written, err := pktConn.WriteTo(reply, rAddr)
	if err != nil || written != len(reply) {
		t.Fatalf("WriteTo = (%d, %v), want (%d, nil)", written, err, len(reply))
	}
	_ = peer.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	echoBuf := make([]byte, 128)
	echoN, err := readStreamingPacket(peer, echoBuf)
	if err != nil {
		t.Fatalf("peer read echo: %v", err)
	}
	if !bytes.Equal(echoBuf[:echoN], reply) {
		t.Fatalf("echo = %q, want %q", echoBuf[:echoN], reply)
	}
}

func TestPassiveTCPMuxFragmentedRFC4571AndMultiplePackets(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	pktConn, err := mux.GetConnByUfrag("frag", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	peer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	msg := stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername("frag:peer"))
	second := []byte("second-framed-datagram")
	third := []byte("third-framed-datagram")

	var wire bytes.Buffer
	appendRFC4571(&wire, msg.Raw)
	appendRFC4571(&wire, nil) // zero-length frame must be skipped cleanly
	appendRFC4571(&wire, second)
	appendRFC4571(&wire, third)

	// Deliver byte-by-byte to prove framing does not assume single-Read packets.
	for _, b := range wire.Bytes() {
		if _, err := peer.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}

	_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	buf := make([]byte, 512)
	for index, want := range [][]byte{msg.Raw, second, third} {
		n, _, err := pktConn.ReadFrom(buf)
		if err != nil {
			t.Fatalf("packet %d ReadFrom: %v", index, err)
		}
		if !bytes.Equal(buf[:n], want) {
			t.Fatalf("packet %d = %q, want %q", index, buf[:n], want)
		}
	}
}

func TestPassiveTCPMuxMultipleRemotePeersSameUfrag(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	pktConn, err := mux.GetConnByUfrag("multi", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	peer1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer1.Close()
	peer2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer2.Close()

	writeSTUNBindingFrame(t, peer1, "multi:p1")
	writeSTUNBindingFrame(t, peer2, "multi:p2")

	_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	seen := make(map[string]net.Addr, 2)
	buf := make([]byte, 512)
	for range 2 {
		_, rAddr, err := pktConn.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom initial bindings: %v", err)
		}
		seen[rAddr.String()] = rAddr
	}
	addr1, ok1 := seen[peer1.LocalAddr().String()]
	addr2, ok2 := seen[peer2.LocalAddr().String()]
	if !ok1 || !ok2 {
		t.Fatalf("missing remote peers: got %v", seen)
	}

	// Verify WriteTo routes distinctly to each peer.
	if _, err := pktConn.WriteTo([]byte("to-peer-1"), addr1); err != nil {
		t.Fatal(err)
	}
	if _, err := pktConn.WriteTo([]byte("to-peer-2"), addr2); err != nil {
		t.Fatal(err)
	}
	assertReadFrame(t, peer1, []byte("to-peer-1"))
	assertReadFrame(t, peer2, []byte("to-peer-2"))

	// Closing peer1 must not kill peer2 or prevent peer3 from connecting.
	_ = peer1.Close()
	deadline := time.Now().Add(tcpCloseTestTimeout)
	for time.Now().Before(deadline) {
		if _, err := pktConn.WriteTo([]byte("gone"), addr1); errors.Is(err, io.ErrClosedPipe) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := pktConn.WriteTo([]byte("gone"), addr1); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("WriteTo closed peer1 = %v, want io.ErrClosedPipe", err)
	}

	writeRawFrame(t, peer2, []byte("still-alive"))
	n, rAddr, err := pktConn.ReadFrom(buf)
	if err != nil || rAddr.String() != addr2.String() || !bytes.Equal(buf[:n], []byte("still-alive")) {
		t.Fatalf("peer2 read after peer1 EOF = (%q, %v, %v)", buf[:n], rAddr, err)
	}

	// Close peer2 (now 0 active TCP sockets) and prove peer3 can still attach.
	_ = peer2.Close()
	peer3, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer3.Close()
	want3 := writeSTUNBindingFrame(t, peer3, "multi:p3")
	n, rAddr, err = pktConn.ReadFrom(buf)
	if err != nil || rAddr.String() != peer3.LocalAddr().String() || !bytes.Equal(buf[:n], want3) {
		t.Fatalf("peer3 read after all prior peers closed = (%d bytes, %v, %v)", n, rAddr, err)
	}
}

func TestPassiveTCPMuxSharedRefcountAndHandleIsolation(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	ip := net.IPv4(127, 0, 0, 1)
	h1, err := mux.GetConnByUfrag("shared", false, ip)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := mux.GetConnByUfrag("shared", false, ip)
	if err != nil {
		t.Fatal(err)
	}

	readErr := make(chan error, 1)
	go func() {
		_, _, err := h1.ReadFrom(make([]byte, 64))
		readErr <- err
	}()
	if err := h1.Close(); err != nil {
		t.Fatal(err)
	}
	// Closing h1 twice is idempotent and unblocks h1's ReadFrom without closing h2.
	if err := h1.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("h1 ReadFrom after close = %v, want io.ErrClosedPipe", err)
		}
	case <-time.After(tcpCloseTestTimeout):
		t.Fatal("h1 ReadFrom did not unblock on h1.Close")
	}
	if _, err := h1.WriteTo([]byte("x"), ln.Addr()); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("h1 WriteTo after close = %v, want io.ErrClosedPipe", err)
	}
	if err := h1.SetReadDeadline(time.Now()); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("h1 SetReadDeadline after close = %v, want io.ErrClosedPipe", err)
	}

	// h2 must still receive packets from a peer.
	peer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	want := writeSTUNBindingFrame(t, peer, "shared:peer")
	_ = h2.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	buf := make([]byte, 512)
	n, _, err := h2.ReadFrom(buf)
	if err != nil || !bytes.Equal(buf[:n], want) {
		t.Fatalf("h2 ReadFrom after h1 close = (%d bytes, %v)", n, err)
	}

	if err := h2.Close(); err != nil {
		t.Fatal(err)
	}
	assertPeerClosed(t, peer)
	waitUntilMuxConnCount(t, mux, 0)
}

func TestPassiveTCPMuxIPv4AndIPv6AndGetAllConns(t *testing.T) {
	addresses := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	if probe, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		_ = probe.Close()
		addresses = append(addresses, netip.MustParseAddr("::1"))
	}

	authority := New(Config{UDPCapacity: 4, TCPCapacity: 4})
	defer authority.Close()
	lease, err := authority.Acquire([16]byte{2}, 1, [16]byte{2}, addresses)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := lease.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	mux := lease.TCP()
	endpoints := lease.TCPEndpoints()
	if len(endpoints) != len(addresses) {
		t.Fatalf("TCPEndpoints = %d, want %d", len(endpoints), len(addresses))
	}

	for index, addr := range addresses {
		isIPv6 := addr.Is6()
		ip := net.IP(addr.AsSlice())
		// Mismatched family flag must fail.
		if _, err := mux.GetAllConns("fam", !isIPv6, ip); !errors.Is(err, ErrInvalid) {
			t.Fatalf("GetAllConns wrong family for %s = %v, want ErrInvalid", addr, err)
		}
		conns, err := mux.GetAllConns("fam", isIPv6, ip)
		if err != nil || len(conns) != 1 {
			t.Fatalf("GetAllConns(%s) = (%d, %v), want (1, nil)", addr, len(conns), err)
		}
		pktConn := conns[0]
		peer, err := net.Dial("tcp", endpoints[index].String())
		if err != nil {
			t.Fatal(err)
		}
		want := writeSTUNBindingFrame(t, peer, "fam:remote")
		_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
		buf := make([]byte, 512)
		n, rAddr, err := pktConn.ReadFrom(buf)
		if err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("ReadFrom(%s) = (%d, %v)", addr, n, err)
		}
		if _, err := pktConn.WriteTo([]byte("ok"), rAddr); err != nil {
			t.Fatal(err)
		}
		assertReadFrame(t, peer, []byte("ok"))
		_ = peer.Close()
		_ = pktConn.Close()
	}
}

func TestPassiveTCPMuxRemoveConnByUfrag(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	ip := net.IPv4(127, 0, 0, 1)
	dropConn, err := mux.GetConnByUfrag("drop", false, ip)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dropConn.Close() }()
	keepConn, err := mux.GetConnByUfrag("keep", false, ip)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = keepConn.Close() }()

	dropPeer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer dropPeer.Close()
	keepPeer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer keepPeer.Close()

	writeSTUNBindingFrame(t, dropPeer, "drop:r")
	writeSTUNBindingFrame(t, keepPeer, "keep:r")
	buf := make([]byte, 512)
	_ = dropConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	if _, _, err := dropConn.ReadFrom(buf); err != nil {
		t.Fatal(err)
	}
	_ = keepConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	if _, _, err := keepConn.ReadFrom(buf); err != nil {
		t.Fatal(err)
	}

	readErr := make(chan error, 1)
	go func() {
		_, _, err := dropConn.ReadFrom(make([]byte, 64))
		readErr <- err
	}()
	mux.RemoveConnByUfrag("drop")

	select {
	case err := <-readErr:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("ReadFrom after RemoveConnByUfrag = %v, want io.ErrClosedPipe", err)
		}
	case <-time.After(tcpCloseTestTimeout):
		t.Fatal("RemoveConnByUfrag did not unblock ReadFrom")
	}
	assertPeerClosed(t, dropPeer)

	// Unrelated ufrag must continue unaffected.
	writeRawFrame(t, keepPeer, []byte("still-open"))
	n, _, err := keepConn.ReadFrom(buf)
	if err != nil || !bytes.Equal(buf[:n], []byte("still-open")) {
		t.Fatalf("keepConn read after removing drop = (%q, %v)", buf[:n], err)
	}
}

func TestPassiveTCPMuxRejectsInvalidInitialStreams(t *testing.T) {
	nonBinding := stun.MustBuild(stun.TransactionID, stun.MessageType{Method: stun.MethodAllocate, Class: stun.ClassRequest}, stun.NewUsername("u:r"))
	noUser := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	emptyLocal := stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername(":remote"))

	oversized := make([]byte, rfc4571HeaderBytes+tcpMuxInitialSTUNMaxBytes+1)
	binary.BigEndian.PutUint16(oversized[:rfc4571HeaderBytes], tcpMuxInitialSTUNMaxBytes+1)

	cases := []struct {
		name  string
		write func(net.Conn)
	}{
		{name: "immediate_eof", write: func(c net.Conn) { _ = c.Close() }},
		{name: "truncated_header", write: func(c net.Conn) { _, _ = c.Write([]byte{0x00}); _ = c.Close() }},
		{name: "truncated_body", write: func(c net.Conn) { _, _ = c.Write([]byte{0x00, 0x20, 0x01, 0x02}); _ = c.Close() }},
		{name: "oversized_initial_frame", write: func(c net.Conn) { _, _ = c.Write(oversized) }},
		{name: "non_stun_bytes", write: func(c net.Conn) {
			var b bytes.Buffer
			appendRFC4571(&b, []byte("not-a-stun-packet"))
			_, _ = c.Write(b.Bytes())
		}},
		{name: "non_binding_stun", write: func(c net.Conn) {
			var b bytes.Buffer
			appendRFC4571(&b, nonBinding.Raw)
			_, _ = c.Write(b.Bytes())
		}},
		{name: "missing_username", write: func(c net.Conn) {
			var b bytes.Buffer
			appendRFC4571(&b, noUser.Raw)
			_, _ = c.Write(b.Bytes())
		}},
		{name: "empty_local_ufrag", write: func(c net.Conn) {
			var b bytes.Buffer
			appendRFC4571(&b, emptyLocal.Raw)
			_, _ = c.Write(b.Bytes())
		}},
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			tc.write(peer)
			if tc.name != "immediate_eof" && tc.name != "truncated_header" && tc.name != "truncated_body" {
				assertPeerClosed(t, peer)
			}
		})
	}
	waitUntilPendingZero(t, mux)
	mux.mu.Lock()
	conns := len(mux.conns)
	mux.mu.Unlock()
	if conns != 0 {
		t.Fatalf("invalid streams created %d packetConns, want 0", conns)
	}
}

func TestExtractSTUNBindingRequestUfrag(t *testing.T) {
	buildSTUN := func(msgType stun.MessageType, attrs ...stun.Setter) []byte {
		setters := append([]stun.Setter{stun.TransactionID, msgType}, attrs...)
		return stun.MustBuild(setters...).Raw
	}

	cases := []struct {
		name      string
		raw       []byte
		wantUfrag string
		wantOK    bool
	}{
		{
			name:      "valid_binding_request",
			raw:       buildSTUN(stun.BindingRequest, stun.NewUsername("local:remote")),
			wantUfrag: "local",
			wantOK:    true,
		},
		{
			name: "non_stun_bytes",
			raw:  []byte("not-a-stun-packet"),
		},
		{
			name: "non_binding_request",
			raw:  buildSTUN(stun.NewType(stun.MethodAllocate, stun.ClassRequest), stun.NewUsername("local:remote")),
		},
		{
			name: "binding_success_response",
			raw:  buildSTUN(stun.BindingSuccess, stun.NewUsername("local:remote")),
		},
		{
			name: "binding_error_response",
			raw:  buildSTUN(stun.BindingError, stun.NewUsername("local:remote")),
		},
		{
			name: "binding_indication",
			raw:  buildSTUN(stun.NewType(stun.MethodBinding, stun.ClassIndication), stun.NewUsername("local:remote")),
		},
		{
			name: "missing_username",
			raw:  buildSTUN(stun.BindingRequest),
		},
		{
			name: "empty_username",
			raw:  buildSTUN(stun.BindingRequest, stun.NewUsername("")),
		},
		{
			name: "colonless_username",
			raw:  buildSTUN(stun.BindingRequest, stun.NewUsername("local")),
		},
		{
			name: "empty_local_ufrag",
			raw:  buildSTUN(stun.BindingRequest, stun.NewUsername(":remote")),
		},
		{
			name: "empty_remote_ufrag",
			raw:  buildSTUN(stun.BindingRequest, stun.NewUsername("local:")),
		},
		{
			name: "extra_colon_in_username",
			raw:  buildSTUN(stun.BindingRequest, stun.NewUsername("local:remote:extra")),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractSTUNBindingRequestUfrag(tc.raw)
			if ok != tc.wantOK || got != tc.wantUfrag {
				t.Fatalf("extractSTUNBindingRequestUfrag(%s) = (%q, %v), want (%q, %v)", tc.name, got, ok, tc.wantUfrag, tc.wantOK)
			}
		})
	}
}

func TestPassiveTCPMuxRejectsInvalidInitialSTUNForRegisteredUfrag(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	pktConn, err := mux.GetConnByUfrag("reg", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	cases := []struct {
		name string
		raw  []byte
	}{
		{
			name: "binding_success",
			raw:  stun.MustBuild(stun.TransactionID, stun.BindingSuccess, stun.NewUsername("reg:remote")).Raw,
		},
		{
			name: "binding_error",
			raw:  stun.MustBuild(stun.TransactionID, stun.BindingError, stun.NewUsername("reg:remote")).Raw,
		},
		{
			name: "binding_indication",
			raw:  stun.MustBuild(stun.TransactionID, stun.NewType(stun.MethodBinding, stun.ClassIndication), stun.NewUsername("reg:remote")).Raw,
		},
		{
			name: "colonless_username",
			raw:  stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername("reg")).Raw,
		},
		{
			name: "empty_remote_ufrag",
			raw:  stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername("reg:")).Raw,
		},
		{
			name: "extra_colon_username",
			raw:  stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername("reg:remote:extra")).Raw,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			writeRawFrame(t, peer, tc.raw)
			assertPeerClosed(t, peer)
		})
	}

	waitUntilPendingZero(t, mux)
	waitUntilActiveSockets(t, mux, 0)

	// A legitimate Binding Request afterwards must still attach cleanly and be
	// the first packet observed on pktConn (proving no rejected frame leaked).
	validPeer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer validPeer.Close()
	want := writeSTUNBindingFrame(t, validPeer, "reg:remote")
	_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	buf := make([]byte, 512)
	n, rAddr, err := pktConn.ReadFrom(buf)
	if err != nil {
		t.Fatalf("valid peer ReadFrom: %v", err)
	}
	if rAddr.String() != validPeer.LocalAddr().String() || !bytes.Equal(buf[:n], want) {
		t.Fatalf("valid peer packet = (%d bytes, %v), want (%d bytes, %s)", n, rAddr, len(want), validPeer.LocalAddr())
	}
}

func TestPassiveTCPMuxReadShortBufferAndWriteLimits(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	pktConn, err := mux.GetConnByUfrag("limits", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	if _, err := pktConn.WriteTo([]byte("x"), nil); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("WriteTo(nil) = %v, want io.ErrClosedPipe", err)
	}
	if _, err := pktConn.WriteTo([]byte("x"), &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("WriteTo(unknown) = %v, want io.ErrClosedPipe", err)
	}

	peer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	writeSTUNBindingFrame(t, peer, "limits:remote")

	_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	small := make([]byte, 4)
	n, rAddr, err := pktConn.ReadFrom(small)
	if !errors.Is(err, io.ErrShortBuffer) || n != 0 || rAddr.String() != peer.LocalAddr().String() {
		t.Fatalf("short ReadFrom = (%d, %v, %v), want (0, %s, io.ErrShortBuffer)", n, rAddr, err, peer.LocalAddr())
	}

	huge := make([]byte, 65536)
	if _, err := pktConn.WriteTo(huge, rAddr); !errors.Is(err, errTCPPacketTooLarge) {
		t.Fatalf("WriteTo(65536) = %v, want errTCPPacketTooLarge", err)
	}

	// Sending a subsequent frame larger than tcpMuxReceiveMTU must disconnect that
	// peer without tearing down the mux.
	oversized := make([]byte, rfc4571HeaderBytes+tcpMuxReceiveMTU+1)
	binary.BigEndian.PutUint16(oversized[:rfc4571HeaderBytes], tcpMuxReceiveMTU+1)
	_, _ = peer.Write(oversized)
	assertPeerClosed(t, peer)
}

func TestPassiveTCPMuxDeadlines(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	pktConn, err := mux.GetConnByUfrag("dl", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	// Past read deadline fails immediately.
	if err := pktConn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pktConn.ReadFrom(make([]byte, 64)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("past read deadline = %v, want os.ErrDeadlineExceeded", err)
	}

	// Clear deadline, block ReadFrom, then wake it immediately via SetReadDeadline(now).
	if err := pktConn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	readErr := make(chan error, 1)
	go func() {
		_, _, err := pktConn.ReadFrom(make([]byte, 64))
		readErr <- err
	}()
	time.Sleep(15 * time.Millisecond)
	if err := pktConn.SetReadDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("woken ReadFrom = %v, want os.ErrDeadlineExceeded", err)
		}
	case <-time.After(tcpCloseFastBound):
		t.Fatal("SetReadDeadline did not wake blocked ReadFrom")
	}

	// Verify SetDeadline / SetWriteDeadline propagate to attached TCP connections.
	if err := pktConn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	peer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	writeSTUNBindingFrame(t, peer, "dl:remote")
	_, rAddr, err := pktConn.ReadFrom(make([]byte, 512))
	if err != nil {
		t.Fatal(err)
	}
	if err := pktConn.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := pktConn.WriteTo([]byte("expired"), rAddr); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("WriteTo after expired write deadline = %v, want os.ErrDeadlineExceeded", err)
	}
	if err := pktConn.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := pktConn.WriteTo([]byte("cleared"), rAddr); err != nil {
		t.Fatalf("WriteTo after clearing deadline: %v", err)
	}
	assertReadFrame(t, peer, []byte("cleared"))
}

func TestPassiveTCPMuxFirstStunTimeoutClosesIdleConn(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{
		listener:         ln,
		firstStunTimeout: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	peer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	assertPeerClosed(t, peer)
	waitUntilPendingZero(t, mux)
}

func TestPassiveTCPMuxConcurrentWritesAndLargeFrames(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	if mux.LocalAddr().String() != ln.Addr().String() {
		t.Fatalf("mux.LocalAddr() = %s, want %s", mux.LocalAddr(), ln.Addr())
	}

	pktConn, err := mux.GetConnByUfrag("cwrite", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	peer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	writeSTUNBindingFrame(t, peer, "cwrite:peer")

	_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	_, rAddr, err := pktConn.ReadFrom(make([]byte, 512))
	if err != nil {
		t.Fatal(err)
	}

	// Send frames exceeding tcpWriteStackBufferBytes concurrently from multiple
	// writers; per-socket write serialization must keep every RFC 4571 frame intact.
	const (
		writers     = 4
		perWriter   = 4
		payloadSize = tcpWriteStackBufferBytes + 256
	)
	expected := make(map[byte]int, writers)
	var wg sync.WaitGroup
	writeErrs := make(chan error, writers*perWriter)
	for w := range writers {
		tag := byte('A' + w)
		expected[tag] = perWriter
		payload := bytes.Repeat([]byte{tag}, payloadSize)
		wg.Go(func() {
			for range perWriter {
				n, wErr := pktConn.WriteTo(payload, rAddr)
				if wErr != nil || n != len(payload) {
					writeErrs <- errors.Join(wErr, io.ErrShortWrite)
					return
				}
			}
		})
	}

	_ = peer.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	recvBuf := make([]byte, payloadSize+64)
	received := make(map[byte]int, writers)
	for range writers * perWriter {
		n, rErr := readStreamingPacket(peer, recvBuf)
		if rErr != nil {
			t.Fatalf("peer readStreamingPacket: %v", rErr)
		}
		if n != payloadSize {
			t.Fatalf("received frame size = %d, want %d", n, payloadSize)
		}
		tag := recvBuf[0]
		if !bytes.Equal(recvBuf[:n], bytes.Repeat([]byte{tag}, payloadSize)) {
			t.Fatalf("corrupted/interleaved frame for tag %q", tag)
		}
		received[tag]++
	}
	wg.Wait()
	close(writeErrs)
	for wErr := range writeErrs {
		t.Fatalf("concurrent WriteTo error: %v", wErr)
	}
	for tag, wantCount := range expected {
		if received[tag] != wantCount {
			t.Fatalf("tag %q count = %d, want %d", tag, received[tag], wantCount)
		}
	}
}

func TestPassiveTCPMuxDuplicateRemoteAddrAndWildcardListener(t *testing.T) {
	t.Run("duplicate_remote_addr_rejected", func(t *testing.T) {
		pc := newTCPPacketConn(tcpPacketConnConfig{
			localAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000},
		})
		defer func() { _ = pc.Close() }()

		c1, p1 := net.Pipe()
		defer p1.Close()
		c2, p2 := net.Pipe()
		defer p2.Close()

		sameRemote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 60000}
		entry, err := pc.attachConn(c1, sameRemote)
		if err != nil {
			t.Fatalf("first attachConn: %v", err)
		}
		if _, err := pc.attachConn(c2, sameRemote); !errors.Is(err, errDuplicateTCPConn) {
			t.Fatalf("duplicate attachConn = %v, want errDuplicateTCPConn", err)
		}
		_ = c2.Close()
		go pc.serveConn(entry, nil)
	})

	t.Run("wildcard_listener_resolves_local_ip", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = mux.Close() }()

		port := ln.Addr().(*net.TCPAddr).Port
		pktConn, err := mux.GetConnByUfrag("wild", false, net.IPv4(127, 0, 0, 1))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pktConn.Close() }()
		if got := pktConn.LocalAddr().(*net.TCPAddr); !got.IP.Equal(net.IPv4(127, 0, 0, 1)) || got.Port != port {
			t.Fatalf("wildcard LocalAddr = %v, want 127.0.0.1:%d", got, port)
		}

		peer, err := net.DialTCP("tcp4", nil, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		want := writeSTUNBindingFrame(t, peer, "wild:remote")

		_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
		buf := make([]byte, 512)
		n, _, err := pktConn.ReadFrom(buf)
		if err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("wildcard ReadFrom = (%d, %v)", n, err)
		}
	})
}

func appendRFC4571(buf *bytes.Buffer, payload []byte) {
	var header [rfc4571HeaderBytes]byte
	binary.BigEndian.PutUint16(header[:], uint16(len(payload)))
	buf.Write(header[:])
	buf.Write(payload)
}

func assertReadFrame(t *testing.T, conn net.Conn, want []byte) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	buf := make([]byte, max(len(want)+16, 64))
	n, err := readStreamingPacket(conn, buf)
	if err != nil {
		t.Fatalf("readStreamingPacket: %v", err)
	}
	if !bytes.Equal(buf[:n], want) {
		t.Fatalf("frame = %q, want %q", buf[:n], want)
	}
}

func waitUntilMuxConnCount(t *testing.T, mux *passiveTCPMux, want int) {
	t.Helper()
	deadline := time.Now().Add(tcpCloseTestTimeout)
	for time.Now().Before(deadline) {
		mux.mu.Lock()
		got := len(mux.conns)
		mux.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	mux.mu.Lock()
	got := len(mux.conns)
	mux.mu.Unlock()
	t.Fatalf("mux.conns count = %d, want %d", got, want)
}

func waitUntilPendingZero(t *testing.T, mux *passiveTCPMux) {
	t.Helper()
	deadline := time.Now().Add(tcpCloseTestTimeout)
	for time.Now().Before(deadline) {
		mux.mu.Lock()
		got := len(mux.pending)
		mux.mu.Unlock()
		if got == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	mux.mu.Lock()
	got := len(mux.pending)
	mux.mu.Unlock()
	t.Fatalf("mux.pending count = %d, want 0", got)
}
