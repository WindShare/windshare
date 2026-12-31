package publicdial

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/proxyroute"
)

func TestSOCKSResolvesCommunityHostname(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	result := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			result <- ""
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		var greeting [3]byte
		if _, err := io.ReadFull(c, greeting[:]); err != nil || greeting != [3]byte{5, 1, 0} {
			result <- ""
			return
		}
		_, _ = c.Write([]byte{5, 0})
		var request [5]byte
		if _, err := io.ReadFull(c, request[:]); err != nil || request[3] != 3 {
			result <- ""
			return
		}
		domain := make([]byte, int(request[4]))
		_, _ = io.ReadFull(c, domain)
		result <- string(domain)
	}()
	routes := Routes{Proxy: proxyroute.Selector(func(k string) string {
		if k == "ALL_PROXY" {
			return "socks5://" + ln.Addr().String()
		}
		return ""
	}), Policy: Policy{Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
		return nil, errors.New("unexpected local resolution")
	}}}
	client := routes.CommunityClient().HTTPClient()
	client.Timeout = 3 * time.Second
	defer client.CloseIdleConnections()
	_, err = client.Get("https://relay.example")
	_ = ln.Close()
	if domain := <-result; err == nil || domain != "relay.example" {
		t.Fatalf("SOCKS target=%q err=%v", domain, err)
	}
}

func TestSyntheticDNSAllowsLocalAndGatewayFakeIPWithoutPublicAnswer(t *testing.T) {
	lan := networkstate.Address{IP: netip.MustParseAddr("192.168.1.100"), InterfaceIndex: 1,
		OnLinkPrefix: netip.MustParsePrefix("192.168.1.0/24"), Class: networkstate.ClassEthernet}
	vpn := networkstate.Address{IP: netip.MustParseAddr("198.18.0.1"), InterfaceIndex: 2,
		OnLinkPrefix: netip.MustParsePrefix("198.18.0.0/30"), Class: networkstate.ClassVPN}
	lab := networkstate.Address{IP: netip.MustParseAddr("198.18.0.5"), InterfaceIndex: 3,
		OnLinkPrefix: netip.MustParsePrefix("198.18.0.0/24"), Class: networkstate.ClassEthernet}
	fake := netip.MustParseAddr("198.18.0.57")
	fakeOtherSubnet := netip.MustParseAddr("198.18.2.57")
	fake6 := netip.MustParseAddr("2001:2::39")
	public := netip.MustParseAddr("1.1.1.1")
	for _, tc := range []struct {
		name          string
		interfaces    []networkstate.Address
		answers, want []netip.Addr
	}{
		{"empty snapshot", nil, []netip.Addr{fake}, nil},
		{"gateway fake ip dual stack", []networkstate.Address{lan}, []netip.Addr{fake, fake6}, []netip.Addr{fake, fake6}},
		{"lab only", []networkstate.Address{lab}, []netip.Addr{fake}, nil},
		{"routed lab subnet", []networkstate.Address{lab}, []netip.Addr{fakeOtherSubnet}, nil},
		{"on link lab with VPN", []networkstate.Address{vpn, lab}, []netip.Addr{fake}, nil},
		{"interface itself", []networkstate.Address{vpn}, []netip.Addr{vpn.IP}, nil},
		{"local VPN dual stack", []networkstate.Address{vpn}, []netip.Addr{fake, fake6}, []netip.Addr{fake, fake6}},
		{"public wins", []networkstate.Address{lan, vpn}, []netip.Addr{fake6, public, fake}, []netip.Addr{public}},
		{"ordinary internal addresses", []networkstate.Address{lan, vpn}, []netip.Addr{
			netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("10.1.0.1"), netip.MustParseAddr("192.168.1.1"),
			netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("100.64.0.1"), netip.MustParseAddr("fd00::1"),
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := Routes{
				Policy: Policy{Lookup: func(context.Context, string, string) ([]netip.Addr, error) { return tc.answers, nil }},
				Snapshot: func(context.Context) (networkstate.Snapshot, error) {
					if slices.Contains(tc.answers, public) {
						t.Fatal("public fast path queried local interfaces")
					}
					s, _ := (&networkstate.Observer{}).Observe(networkstate.State{Addresses: tc.interfaces}, time.Now())
					return s, nil
				},
			}
			ips, err := routes.dialCandidates(t.Context(), "relay.example")
			if err != nil || !slices.Equal(ips, tc.want) {
				t.Fatalf("got %v %v, want %v", ips, err, tc.want)
			}
			for _, literal := range []netip.Addr{fake, fake6} {
				if _, err := routes.dialCandidates(t.Context(), literal.String()); !errors.Is(err, ErrAddress) {
					t.Fatalf("literal %s accepted: %v", literal, err)
				}
			}
		})
	}
}

func TestCommunityProxyCannotBypassOriginChecksOrFallBackToDirect(t *testing.T) {
	var attempts, lookups atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.Method != http.MethodConnect || r.Host != "relay.example:443" {
			t.Errorf("unexpected request %s %s", r.Method, r.Host)
		}
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	env := map[string]string{"ALL_PROXY": proxy.URL, "NO_PROXY": "excluded.example"}
	routes := Routes{Proxy: proxyroute.Selector(func(k string) string { return env[k] }),
		Policy: Policy{Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			lookups.Add(1)
			return []netip.Addr{netip.MustParseAddr("192.168.1.1")}, nil
		}}}
	client := routes.CommunityClient().HTTPClient()
	defer client.CloseIdleConnections()
	for _, target := range []string{"http://relay.example", "https://[::1]", "https://127.0.0.1",
		"https://198.18.0.2", "https://[2001:2::1]", "https://relay.local", "https://relay.internal"} {
		if _, err := client.Get(target); !errors.Is(err, ErrAddress) {
			t.Fatalf("%q: %v", target, err)
		}
	}
	if _, err := client.Get("https://relay.example"); err == nil || attempts.Load() != 1 || lookups.Load() != 0 {
		t.Fatalf("proxy refusal: attempts=%d lookups=%d err=%v", attempts.Load(), lookups.Load(), err)
	}
	if _, err := client.Get("https://excluded.example"); !errors.Is(err, ErrAddress) || lookups.Load() != 1 || attempts.Load() != 1 {
		t.Fatalf("exclusion skipped direct policy: attempts=%d lookups=%d err=%v", attempts.Load(), lookups.Load(), err)
	}
	routes.Proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("secret") }
	_, err := routes.CommunityClient().HTTPClient().Get("https://relay.example")
	if failure := proxyroute.ConnectFailure(err); failure == nil || failure.Problem != proxyroute.Configuration || strings.Contains(err.Error(), "secret") || lookups.Load() != 1 {
		t.Fatalf("selector failure leaked or dialed directly: %v", err)
	}
}
