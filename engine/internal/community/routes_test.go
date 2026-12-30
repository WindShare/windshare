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
	"github.com/windshare/windshare/connectivity/proxyenv"
	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/diagnostics"
)

// Report the same synthetic remote address that a TUN socket exposes to Go.
type mappedConn struct {
	net.Conn
	remote net.Addr
}

func (c mappedConn) RemoteAddr() net.Addr { return c.remote }

func TestDelegatedCommunityRelay(t *testing.T) {
	const front = "https://share.example"
	cases := []struct {
		name  string
		route publicdial.Route
		addr  networkstate.Address
	}{
		{name: "proxy", route: publicdial.Proxy},
		{name: "local_tunnel", route: publicdial.Tunnel, addr: networkstate.Address{
			InterfaceIndex: 2, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("198.18.0.1"),
		}},
		{name: "gateway_fake_ip", route: publicdial.Tunnel, addr: networkstate.Address{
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
			case publicdial.Proxy:
				// The policy treats loopback as public in this fixture. A check
				// of RemoteAddr alone would therefore admit the proxy as STUN.
				proxy := connectProxy(t, node, &sockets)
				routes.Proxy = proxyenv.Selector(func(k string) string {
					if k == "HTTPS_PROXY" {
						return proxy.URL
					}
					return ""
				})
				routes.Lookup = func(context.Context, string, string) ([]netip.Addr, error) {
					return nil, errors.New("proxy target was resolved locally")
				}
			case publicdial.Tunnel:
				routes.Permit = nil
				routes.Lookup = func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("198.18.0.57")}, nil
				}
				snapshot, _ := (&networkstate.Observer{}).Observe(networkstate.State{Addresses: []networkstate.Address{tc.addr}}, now)
				routes.Snapshot = func(context.Context) (networkstate.Snapshot, error) { return snapshot, nil }
				routes.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
					remote, err := netip.ParseAddrPort(addr)
					if err != nil || remote.Addr() != netip.MustParseAddr("198.18.0.57") {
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
			pool := New("", routes, func() time.Time { return now }, diagnostics.Sink{})
			defer pool.Close()
			scope := Scope{Origin: front, Generation: 1}
			pool.Refresh(t.Context(), scope, Seeds{Configured: []string{node.base}})
			if got := pool.Candidates(scope); len(got) != 1 || !got[0].Verified || node.pulls.Load() != 1 || node.probes.Load() != 1 {
				t.Fatalf("candidates=%+v pulls=%d probes=%d", got, node.pulls.Load(), node.probes.Load())
			}
			if got := pool.STUN(1); len(got) != 0 {
				t.Fatalf("delegated address admitted as STUN: %+v", got)
			}
			if host := pool.records()[0].host; host.publicIP.IsValid() || host.delegatedSite != "example.com" {
				t.Fatalf("unexpected address evidence %+v", host)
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

func TestDelegatedQuotaIsIndependentOfPublicAddresses(t *testing.T) {
	now := time.Now()
	p := New("", publicdial.Policy{}, func() time.Time { return now }, diagnostics.Sink{})
	defer p.Close()
	entry := func(host string) hostObservation {
		return hostObservation{generation: 1, until: now.Add(time.Minute), delegatedSite: quotaSite(host)}
	}
	for i := range maxPeersPerSite {
		name := fmt.Sprintf("n%d.Example.co.uk.", i)
		p.peers[name] = peer{host: entry(name)}
	}
	if p.withinAddressQuotaLocked("new", entry("next.example.co.uk")) || !p.withinAddressQuotaLocked("n0.Example.co.uk.", entry("n0.example.co.uk")) {
		t.Fatal("site limit or refresh exemption failed")
	}
	for i := len(p.peers); i < maxDelegatedPeers; i++ {
		name := fmt.Sprintf("relay%d.example", i)
		if !p.withinAddressQuotaLocked(name, entry(name)) {
			t.Fatal("unrelated domain blocked", name)
		}
		p.peers[name] = peer{host: entry(name)}
	}
	if p.withinAddressQuotaLocked("extra", entry("extra.example")) {
		t.Fatal("delegated pool overflow")
	}
	direct := hostObservation{generation: 1, until: now.Add(time.Minute), publicIP: netip.MustParseAddr("1.1.1.1")}
	if !p.withinAddressQuotaLocked("direct", direct) {
		t.Fatal("delegated peers blocked a public IP")
	}
	next := entry("extra.example")
	next.generation++
	if !p.withinAddressQuotaLocked("extra", next) {
		t.Fatal("stale generation blocked a new route")
	}
}
