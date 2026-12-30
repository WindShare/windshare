package community

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

// The socket stays on loopback while the client observes the selected DNS address.
type mappedConn struct {
	net.Conn
	remote net.Addr
}

func (c mappedConn) RemoteAddr() net.Addr { return c.remote }

func (node *fakeCommunityNode) dialAs(ip netip.Addr, sockets *atomic.Int32) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		remote, err := netip.ParseAddrPort(addr)
		if err != nil || remote.Addr() != ip {
			return nil, fmt.Errorf("unmapped destination %q", addr)
		}
		sockets.Add(1)
		c, err := (&net.Dialer{}).DialContext(ctx, network, node.server.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return mappedConn{Conn: c, remote: net.TCPAddrFromAddrPort(remote)}, nil
	}
}

func TestPublicCommunityRegistrationReusesVerification(t *testing.T) {
	now := time.Now()
	scope := Scope{Origin: "https://share.example", Generation: 1}
	node := newFakeCommunityNode(t, "example.com", 1, scope.Origin, now, true)
	public := netip.MustParseAddr("1.1.1.1")
	var lookups, sockets atomic.Int32
	routes := publicdial.Routes{Policy: testPolicy(node.server)}
	routes.Permit = nil
	routes.Proxy = proxyroute.Selector(func(string) string { return "" })
	routes.Lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		lookups.Add(1)
		return []netip.Addr{netip.MustParseAddr("198.18.0.57"), public}, nil
	}
	routes.Snapshot = func(context.Context) (networkstate.Snapshot, error) {
		t.Error("public DNS answer triggered a Fake-IP interface check")
		return networkstate.Snapshot{}, publicdial.ErrAddress
	}
	routes.Dial = node.dialAs(public, &sockets)
	pool := New("", routes.CommunityClient(), func() time.Time { return now }, diagnostics.Sink{})
	defer pool.Close()
	if !pool.accept(node.gossip, "seed") {
		t.Fatal("seed rejected")
	}
	if err := pool.Verify(t.Context(), scope, node.identity); err != nil {
		t.Fatal(err)
	}
	if got := pool.STUN(scope.Generation); len(got) != 1 || got[0].URL != "stun:"+public.String()+":3478" {
		t.Fatalf("public peer lost STUN eligibility: %+v", got)
	}
	// Only the signed descriptor and the Origin upgrade need a connection.
	// Preparing this same node for a share must reuse both proofs.
	const maxProbeDials = 2
	dns, dials := lookups.Load(), sockets.Load()
	if dns > maxProbeDials || dials > maxProbeDials || node.probes.Load() != 1 {
		t.Fatalf("verification: lookups=%d dials=%d descriptors=%d", dns, dials, node.probes.Load())
	}
	reserve, err := pool.Registration(t.Context(), scope, node.identity)
	if err != nil {
		t.Fatal(err)
	}
	release, _ := reserve()
	if release == nil {
		t.Fatal("verified public node could not register immediately")
	}
	release()
	if lookups.Load() != dns || sockets.Load() != dials || node.probes.Load() != 1 {
		t.Fatalf("registration repeated verification: extra lookups=%d dials=%d descriptors=%d", lookups.Load()-dns, sockets.Load()-dials, node.probes.Load()-1)
	}
}

func TestDelegatedCommunityRelay(t *testing.T) {
	const front = "https://share.example"
	cases := []struct {
		name  string
		route publicdial.Route
		addr  networkstate.Address
	}{
		{name: "proxy", route: publicdial.ExplicitProxy},
		{name: "local_tunnel", route: publicdial.BenchmarkDNS, addr: networkstate.Address{
			InterfaceIndex: 2, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("198.18.0.1"),
		}},
		{name: "gateway_fake_ip", route: publicdial.BenchmarkDNS, addr: networkstate.Address{
			InterfaceIndex: 1, Class: networkstate.ClassEthernet,
			IP: netip.MustParseAddr("192.168.1.100"), OnLinkPrefix: netip.MustParsePrefix("192.168.1.0/24"),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			node := newFakeCommunityNode(t, "example.com", 1, front, now, true)
			policy := testPolicy(node.server)
			routes := publicdial.Routes{Policy: policy}
			var sockets atomic.Int32
			switch tc.route {
			case publicdial.ExplicitProxy:
				// The policy treats loopback as public in this fixture. A check
				// of RemoteAddr alone would therefore admit the proxy as STUN.
				proxy := connectProxy(t, node, &sockets)
				routes.Proxy = proxyroute.Selector(func(k string) string {
					if k == "HTTPS_PROXY" {
						return proxy.URL
					}
					return ""
				})
				routes.Lookup = func(context.Context, string, string) ([]netip.Addr, error) {
					return nil, errors.New("proxy target was resolved locally")
				}
			case publicdial.BenchmarkDNS:
				synthetic := netip.MustParseAddr("198.18.0.57")
				routes.Permit = nil
				routes.Lookup = func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{synthetic}, nil
				}
				snapshot, _ := (&networkstate.Observer{}).Observe(networkstate.State{Addresses: []networkstate.Address{tc.addr}}, now)
				routes.Snapshot = func(context.Context) (networkstate.Snapshot, error) { return snapshot, nil }
				routes.Dial = node.dialAs(synthetic, &sockets)
			}
			pool := New("", routes.CommunityClient(), func() time.Time { return now }, diagnostics.Sink{})
			defer pool.Close()
			scope := Scope{Origin: front, Generation: 1}
			pool.Refresh(t.Context(), scope, Seeds{Configured: []string{node.base}})
			if got := pool.Candidates(scope); len(got) != 1 || !got[0].Verified || node.pulls.Load() != 1 || node.probes.Load() != 1 {
				t.Fatalf("candidates=%+v pulls=%d probes=%d", got, node.pulls.Load(), node.probes.Load())
			}
			if got := pool.STUN(1); len(got) != 0 {
				t.Fatalf("delegated address admitted as STUN: %+v", got)
			}
			if entry := pool.records()[0]; entry.host.publicIP.IsValid() || entry.host.delegatedSite != "example.com" {
				t.Fatalf("unexpected address evidence %+v", entry)
			}
			// The sender reuses this client after verification and on reconnect.
			for range 2 {
				conn, _, err := websocket.Dial(t.Context(), node.identity, &websocket.DialOptions{
					HTTPClient: pool.Transport(), HTTPHeader: http.Header{"Origin": {front}},
				})
				if err != nil {
					t.Fatal(err)
				}
				_ = conn.CloseNow()
			}
			if sockets.Load() < 3 {
				t.Fatalf("WebSockets escaped selected route: %d sockets", sockets.Load())
			}
		})
	}
}

func connectProxy(t *testing.T, node *fakeCommunityNode, sockets *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect || req.Host != strings.TrimPrefix(node.base, "https://") {
			t.Errorf("unexpected tunnel %s %s", req.Method, req.Host)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		upstream, err := net.Dial("tcp", node.server.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		downstream, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer downstream.Close()
		sockets.Add(1)
		_, _ = io.WriteString(downstream, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() {
			_, _ = io.Copy(upstream, downstream)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(downstream, upstream)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestCommunityDiagnosticsDistinguishProxyFromTarget(t *testing.T) {
	now := time.Now()
	scope := Scope{Origin: "https://share.example", Generation: 42}
	const id = "wss://node.example/v2/ws"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	routes := publicdial.Routes{Proxy: proxyroute.Selector(func(name string) string {
		if name == "HTTPS_PROXY" {
			return strings.Replace(proxy.URL, "http://", "http://user:secret@", 1)
		}
		return ""
	})}
	p := New("", routes.CommunityClient(), func() time.Time { return now }, stream.Sink())
	defer p.Close()
	if !p.accept(envelope(t, id, serviceauthority.GossipDomain, now, time.Hour), "seed") {
		t.Fatal("invalid fixture")
	}
	if err := p.Verify(t.Context(), scope, id); err == nil {
		t.Fatal("expected proxy rejection")
	}
	if got := p.Candidates(scope); len(got) != 1 || got[0].ProbeFailed || !got[0].CooldownUntil.IsZero() || got[0].Verified {
		t.Fatalf("proxy refusal changed peer health or granted admission: %+v", got)
	}
	pass := discoveryPass{Pool: p, startWarm: func() { t.Error("rejected seed succeeded") }}
	pass.pullBatch(t.Context(), []string{"https://node.example"})
	stream.Close()
	seen := map[string]bool{}
	for record := range stream.Records() {
		if record.Name() != "community_probe_failed" && record.Name() != "community_pull_failed" {
			continue
		}
		fields := record.Payload()
		if fields.Get("connection_problem").Text() != "proxy_auth" || fields.Get("proxy_status").Uint() != http.StatusProxyAuthRequired || strings.Contains(fields.Get("reason").Text(), "secret") {
			t.Fatalf("incorrect proxy diagnostic: %+v", fields)
		}
		if record.Name() == "community_probe_failed" && fields.Get("network_generation").Uint() != scope.Generation {
			t.Fatal("missing generation")
		}
		seen[record.Name()] = true
	}
	if len(seen) != 2 {
		t.Fatal("missing proxy diagnostics", seen)
	}
}
