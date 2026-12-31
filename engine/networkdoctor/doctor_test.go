package networkdoctor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

type state networkstate.State

func (s state) Snapshot(ctx context.Context) (networkstate.State, error) {
	return networkstate.State(s), ctx.Err()
}

func TestLocalUsesTransferSelectionWithoutLoadingTargets(t *testing.T) {
	private := netip.MustParseAddr("192.168.1.10")
	vpn := netip.MustParseAddr("100.64.0.1")
	source := state{
		Addresses: []networkstate.Address{
			{IP: netip.MustParseAddr("198.18.0.2"), Class: networkstate.ClassVPN, InterfaceIndex: 3},
			{IP: netip.MustParseAddr("fe80::1"), InterfaceIndex: 1},
			{IP: vpn, InterfaceIndex: 2, Class: networkstate.ClassVPN},
			{IP: private, InterfaceIndex: 1, InterfaceName: "wifi"},
		}, Routes: []networkstate.Route{{Family: 4, InterfaceIndex: 1}},
	}
	d := Doctor{source: source, Settings: func() (relayconfig.Config, error) { panic("local inspection read relay settings") }, Network: func() (*networkconfig.Config, error) { panic("network loaded") }}
	r := d.Run(t.Context(), false)
	if len(r.Checks) != 0 || r.Active || r.HasErrors() || len(r.Addresses) != 2 || r.Addresses[0].IP != private || !r.Addresses[0].DefaultRoute || r.Addresses[1].IP != vpn {
		t.Fatalf("local inspection: %+v", r)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r := d.Run(ctx, true); !r.HasErrors() || len(r.Checks) != 1 || r.Checks[0].Reason != Canceled {
		t.Fatal(r)
	}
}

func TestInvalidSettingsDoNotFallBackToPublicServices(t *testing.T) {
	d := Doctor{source: state{}, Network: func() (*networkconfig.Config, error) { panic("network loaded") }, Settings: func() (relayconfig.Config, error) {
		return relayconfig.Config{}, errors.New("settings contain secret")
	}}
	r := d.Run(t.Context(), true)
	if !r.HasErrors() || checkFor(t, r, Settings).Reason != SettingsUnavailable || checkFor(t, r, Relay).Status != Skipped {
		t.Fatal(r)
	}
	data, _ := json.Marshal(r)
	if strings.Contains(string(data), "secret") {
		t.Fatal("unsafe settings detail")
	}
	sockets := socketPlan{bind: socketauthority.AddressPlan{Primary: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}
	checks := d.plan(t.Context()).probeSockets(t.Context(), sockets, socketauthority.Config{})
	if checks[0].Status != Passed || checks[1].Status != Passed || checks[2] != skipped(STUN, SettingsUnavailable) {
		t.Fatal("settings failure must preserve local socket evidence", checks)
	}
}

func TestSelectedRelayUpgradeDoesNotRegisterOrLeakQuery(t *testing.T) {
	var calls atomic.Int32
	closed := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("share_id") == "" || r.URL.Query().Get("ticket") != "private-query" || r.Header.Get("Authorization") != "" {
			t.Error("invalid probe headers or routing")
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			closed <- err
			return
		}
		defer conn.CloseNow()
		// Derive the timeout from t.Context() instead of r.Context().
		// After HTTP 101 is flushed, ProbeWebSocket immediately closes the socket;
		// if net/http's background reader sees that EOF before Hijack aborts it,
		// r.Context() is already canceled even though no data was sent.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, _, err = conn.Read(ctx)
		if err == nil {
			closed <- errors.New("client sent application data")
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			closed <- errors.New("client left socket open")
			return
		}
		if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) && websocket.CloseStatus(err) == -1 {
			closed <- err
			return
		}
		closed <- nil
	}))
	defer server.Close()
	address := server.URL + "?ticket=private-query"
	d := Doctor{source: state{}, Settings: func() (relayconfig.Config, error) {
		return relayconfig.Config{ConfiguredOnly: true, Profiles: []relayprofile.Candidate{{PublicURL: address}}, ActiveRelays: []string{address}}, nil
	}}
	report := d.Run(t.Context(), true)
	if report.HasErrors() || calls.Load() != 1 || checkFor(t, report, Relay).Status != Passed {
		t.Fatal(report)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(report)
	if strings.Contains(string(data), "private-query") {
		t.Fatal("probe disclosed endpoint query")
	}
}

func TestRelayFailureDoesNotFollowRedirect(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer server.Close()
	got := probeRelay(t.Context(), relayTarget{address: server.URL}, server.Client().Transport)
	if got.Status != Failed || got.Reason != WebSocketRejected || got.HTTPStatus != http.StatusFound || calls.Load() != 1 {
		t.Fatal(got, calls.Load())
	}
}

func TestPartialBindReportsFailedSourceAndSurvivingLANSocket(t *testing.T) {
	primary := netip.MustParseAddr("2001:db8::1")
	lan := netip.MustParseAddr("127.0.0.1")
	plan := socketPlan{bind: socketauthority.AddressPlan{Primary: []netip.Addr{primary}, HostOnly: lan}}
	checks := (probePlan{}).probeSockets(t.Context(), plan, socketauthority.Config{
		ListenPacket: func(network, address string) (net.PacketConn, error) {
			if network == "udp6" {
				return nil, os.ErrPermission
			}
			return net.ListenPacket(network, address)
		},
	})
	if !slices.Contains(checks, Check{Kind: UDP, Status: Failed, Local: primary.String(), Reason: PermissionDenied}) ||
		!slices.Contains(checks, Check{Kind: UDP, Status: Passed, Local: lan.String()}) ||
		!slices.Contains(checks, skipped(STUN, NoCandidate)) {
		t.Fatalf("partial bind evidence lost: %+v", checks)
	}
}

func TestPartialTCPReportsBothAddressesWithoutFailingUDP(t *testing.T) {
	vpn := netip.MustParseAddr("192.0.2.1")
	lan := netip.MustParseAddr("127.0.0.1")
	plan := socketPlan{bind: socketauthority.AddressPlan{Primary: []netip.Addr{vpn, lan}}}
	checks := (probePlan{}).probeSockets(t.Context(), plan, socketauthority.Config{
		ListenPacket: func(network, _ string) (net.PacketConn, error) {
			return net.ListenPacket(network, "127.0.0.1:0")
		},
		ListenTCP: func(network, address string) (net.Listener, error) {
			if netip.MustParseAddrPort(address).Addr() == vpn {
				return nil, os.ErrPermission
			}
			return net.Listen(network, address)
		},
	})
	if !slices.Contains(checks, Check{Kind: UDP, Status: Passed}) ||
		!slices.Contains(checks, Check{Kind: TCP, Status: Failed, Local: vpn.String(), Reason: PermissionDenied}) ||
		!slices.Contains(checks, Check{Kind: TCP, Status: Passed, Local: lan.String()}) {
		t.Fatalf("missing TCP bind evidence: %+v", checks)
	}
}

func TestSocketLifetimeAndOptionalTCPFailure(t *testing.T) {
	addresses := socketPlan{bind: socketauthority.AddressPlan{Primary: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}
	plan := probePlan{}
	var udp net.Addr
	result := plan.probeSockets(t.Context(), addresses, socketauthority.Config{
		ListenPacket: func(network, address string) (net.PacketConn, error) {
			c, err := net.ListenPacket(network, address)
			if err == nil {
				udp = c.LocalAddr()
			}
			return c, err
		},
		ListenTCP: func(string, string) (net.Listener, error) { return nil, os.ErrPermission },
	})
	if result[0].Status != Passed || result[1].Reason != "permission_denied" || result[2].Reason != "no_stun" {
		t.Fatal(result)
	}
	reused, err := net.ListenPacket("udp4", udp.String())
	if err != nil {
		t.Fatal("probe retained socket", err)
	}
	reused.Close()
	result = plan.probeSockets(t.Context(), addresses, socketauthority.Config{
		ListenPacket: func(string, string) (net.PacketConn, error) { return nil, os.ErrPermission },
		ListenTCP:    func(string, string) (net.Listener, error) { panic("TCP opened after UDP failure") },
	})
	if result[0].Reason != "permission_denied" || result[1].Status != Skipped || result[2].Status != Skipped {
		t.Fatal(result)
	}
}

type testBinding struct {
	reachableIPv4 netip.Addr
}

func (b testBinding) DiscoverXORMappedAddr(_ context.Context, local netip.AddrPort, _ *net.UDPAddr, _ time.Duration) (netip.AddrPort, error) {
	if local.Addr().Is4() && local.Addr() != b.reachableIPv4 {
		return netip.AddrPort{}, context.DeadlineExceeded
	}
	return local, nil
}

func TestSTUNIndependentFamilyEvidence(t *testing.T) {
	pool, err := icepolicy.NewICEEndpointPool([]icepolicy.Endpoint{
		{ID: "v4", Family: "ipv4", URL: "stun:192.0.2.1:3478", Enabled: true, Trust: "local"},
		{ID: "v6", Family: "ipv6", URL: "stun:[2001:db8::1]:3478", Enabled: true, Trust: "local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	v4a := netip.MustParseAddrPort("192.0.2.2:1")
	v4b := netip.MustParseAddrPort("192.0.2.3:1")
	ula := netip.MustParseAddrPort("[fd00::2]:1")
	global := netip.MustParseAddrPort("[2001:db8::2]:1")
	// A ULA on the preferred interface can outrank a global address on a VPN.
	for _, v6 := range []struct{ first, second netip.AddrPort }{
		{ula, global},
		{global, ula},
	} {
		endpoints := []netip.AddrPort{v4a, v4b, v6.first, v6.second}
		checks := probeSTUN(t.Context(), testBinding{}, socketPlan{}.stunSamples(endpoints), pool)
		if len(checks) != 2 || checks[0].Reason != TimedOut || checks[1].Status != Passed ||
			checks[0].Local != v4a.Addr().String() || checks[1].Local != v6.first.Addr().String() {
			t.Fatalf("expected first socket per family from %v, got %+v", endpoints, checks)
		}
	}
}

func TestAddressOnMultipleInterfacesKeepsRouteOwnership(t *testing.T) {
	ip := netip.MustParseAddr("192.168.1.1")
	d := Doctor{source: state{Addresses: []networkstate.Address{
		{IP: ip, InterfaceIndex: 1, InterfaceName: "virtual", Class: networkstate.ClassVirtual},
		{IP: ip, InterfaceIndex: 2, InterfaceName: "wifi", Class: networkstate.ClassWiFi},
	}, Routes: []networkstate.Route{{Family: 4, InterfaceIndex: 2}}}}
	r := d.Run(t.Context(), false)
	if len(r.Addresses) != 2 || r.Addresses[0].Interface != "wifi" || !r.Addresses[0].DefaultRoute || r.Addresses[1].Interface != "virtual" || r.Addresses[1].DefaultRoute {
		t.Fatal(r)
	}
}

func TestDefaultRouteScopedToLocalSource(t *testing.T) {
	bound := netip.MustParseAddr("192.0.2.21")
	lan := netip.MustParseAddr("192.0.2.20")
	d := Doctor{source: state{
		Addresses: []networkstate.Address{{InterfaceIndex: 1, IP: lan}, {InterfaceIndex: 1, IP: bound}},
		Routes:    []networkstate.Route{{InterfaceIndex: 1, Family: 4, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(bound, bound.BitLen())}},
	}}
	got := d.Run(t.Context(), false).Addresses
	if len(got) != 2 || got[0].IP != bound || !got[0].DefaultRoute || got[1].IP != lan || got[1].DefaultRoute {
		t.Fatalf("diagnosed addresses = %v", got)
	}
}
