package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestPCPDiscoveryGroupsAndPrecedence(t *testing.T) {
	input := PCPDiscovery{Egress: "7", DHCPv4: []byte{8, 192, 168, 1, 1, 192, 168, 1, 2, 4, 10, 0, 0, 1}}
	servers, err := DiscoverPCP(input)
	if err != nil || len(servers) != 2 || len(servers[0].Addresses) != 2 {
		t.Fatal(servers, err)
	}
	v6 := netip.MustParseAddr("2001:4860::1").As16()
	mapped := netip.MustParseAddr("192.168.1.1").As16()
	input.DHCPv4 = nil
	input.DHCPv6 = [][]byte{v6[:], mapped[:]}
	servers, err = DiscoverPCP(input)
	if err != nil || len(servers) != 2 || !servers[1].Addresses[0].Is4() {
		t.Fatal(servers, err)
	}
	input.Configured = []PCPServer{{Egress: "7", Addresses: []netip.Addr{netip.MustParseAddr("192.168.1.3")}}}
	servers, err = DiscoverPCP(input)
	if err != nil || len(servers) != 1 || servers[0].Addresses[0].String() != "192.168.1.3" {
		t.Fatal(servers, err)
	}
	input.Configured[0].Addresses[0] = netip.MustParseAddr("192.168.1.4")
	if servers[0].Addresses[0].String() != "192.168.1.3" {
		t.Fatal("mutable config")
	}
	input = PCPDiscovery{Egress: "7", DefaultRouters: []netip.Addr{netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("127.0.0.1")}}
	servers, err = DiscoverPCP(input)
	if err != nil || len(servers) != 1 {
		t.Fatal(servers, err)
	}
	input.DHCPv4 = []byte{4, 224, 0, 0, 1}
	servers, err = DiscoverPCP(input)
	if err != nil || len(servers) != 1 {
		t.Fatal("discard multicast then fallback")
	}
	for _, bad := range []PCPDiscovery{
		{DHCPv4: []byte{0}}, {DHCPv4: []byte{3, 1, 2, 3}}, {DHCPv4: []byte{8, 1, 2, 3, 4}}, {DHCPv6: [][]byte{{1}}},
		{Egress: "7", Configured: []PCPServer{{Egress: "8", Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.1")}}}},
		{Configured: []PCPServer{{Addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}},
	} {
		if _, err := DiscoverPCP(bad); err == nil {
			t.Fatal(bad)
		}
	}
}
func TestDescriptionBoundsAndTrust(t *testing.T) {
	raw := "<root><device><serviceList><service><serviceType>" + WANIPv2 + "</serviceType><controlURL>/ctl</controlURL></service><service><serviceType>" + WANIPv6Firewall + "</serviceType><controlURL>pin</controlURL></service></serviceList></device></root>"
	gateway := netip.MustParseAddr("192.168.1.1")
	services, err := ParseDescription(strings.NewReader(raw), "http://192.168.1.1/root.xml", gateway, "7")
	if err != nil || len(services) != 2 || services[0].URL != "http://192.168.1.1/ctl" || services[1].URL != "http://192.168.1.1/pin" {
		t.Fatal(services, err)
	}
	for _, bad := range []string{
		strings.ReplaceAll(raw, "/ctl", "http://8.8.8.8/ctl"), strings.Repeat("<a>", maxXMLDepth+1),
		strings.Repeat("x", maxXMLBytes+1), "<root>", "<!DOCTYPE x><root/>",
		"<root>" + strings.Repeat("<service><serviceType>"+WANIPv1+"</serviceType><controlURL>/ctl</controlURL></service>", maxServices+1) + "</root>",
		"<root><service><service></service></service></root>",
	} {
		if _, err := ParseDescription(strings.NewReader(bad), "http://192.168.1.1/root.xml", gateway, "7"); err == nil {
			t.Fatal("accepted malformed description")
		}
	}
	if _, err := ParseDescription(strings.NewReader(raw), "http://8.8.8.8/root.xml", gateway, "7"); err == nil {
		t.Fatal("untrusted location")
	}
}
func TestGatewayDefaultsAndAutomaticUPnP(t *testing.T) {
	observer := networkstate.Observer{}
	snapshot, _ := observer.Observe(networkstate.State{
		Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.168.1.2"), InterfaceIndex: 7}},
		Routes:    []networkstate.Route{{InterfaceIndex: 7, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1")}, {InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7")}, {InterfaceIndex: 8, Family: 4}},
	}, time.Now())
	defaults := Defaults(snapshot)
	if len(defaults) != 4 || EgressID(7) != "7" {
		t.Fatal(defaults)
	}
	auto := &AutoUPnP{Gateway: netip.MustParseAddr("192.168.1.1"), Egress: "7", ControlLocal: netip.MustParseAddr("192.168.1.2"),
		Discover: func(_ context.Context, local, gw netip.Addr, egress string) ([]Service, error) {
			if local.String() != "192.168.1.2" || egress != "7" {
				t.Fatal("egress affinity")
			}
			return []Service{service("unknown"), service(WANIPv6Firewall)}, nil
		},
		HTTP: func(req *http.Request) (*http.Response, error) {
			action := req.Header.Get("SOAPAction")
			if strings.Contains(action, "GetFirewallStatus") {
				return soapResponse("<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>1</InboundPinholeAllowed>"), nil
			}
			if strings.Contains(action, "AddPinhole") {
				return soapResponse("<UniqueID>1</UniqueID>"), nil
			}
			return soapResponse(""), nil
		},
	}
	req := request()
	req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
	lease, err := auto.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	lease, err = auto.Renew(context.Background(), req, lease)
	if err != nil {
		t.Fatal(err)
	}
	if err = auto.Delete(context.Background(), req, lease); err != nil {
		t.Fatal(err)
	}
	if _, err = auto.Renew(context.Background(), req, r.Lease{}); err == nil {
		t.Fatal("invalid token")
	}
	if err = auto.Delete(context.Background(), req, r.Lease{}); err == nil {
		t.Fatal("invalid delete token")
	}
	auto.Discover = func(context.Context, netip.Addr, netip.Addr, string) ([]Service, error) {
		return nil, errors.New("discovery")
	}
	if _, err = auto.Create(context.Background(), req); err == nil {
		t.Fatal("discovery failure")
	}
	auto.Egress = "other"
	if _, err = auto.Create(context.Background(), req); err == nil {
		t.Fatal("egress")
	}
	if _, err = DiscoverUPnP(context.Background(), netip.MustParseAddr("::1"), netip.MustParseAddr("192.168.1.1"), "7"); err == nil {
		t.Fatal("IPv6 SSDP")
	}
}

func startTestSSDPResponder(t *testing.T, onProbe func(conn *net.UDPConn, from *net.UDPAddr, msg string)) netip.AddrPort {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			onProbe(conn, from, string(buf[:n]))
		}
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		wg.Wait()
	})
	return conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

func testSSDPReply(status, location string) []byte {
	return []byte(fmt.Sprintf("HTTP/1.1 %s\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:2\r\nLOCATION: %s\r\n\r\n", status, location))
}

func TestDiscoverUPnPIGDv2Only(t *testing.T) {
	igd2XML := "<root><device><serviceList>" +
		"<service><serviceType>" + WANIPv2 + "</serviceType><controlURL>/ctl/wanip2</controlURL></service>" +
		"<service><serviceType>" + WANIPv6Firewall + "</serviceType><controlURL>/ctl/v6fw</controlURL></service>" +
		"</serviceList></device></root>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(igd2XML))
	}))
	t.Cleanup(srv.Close)

	var mu sync.Mutex
	var seenST []string
	target := startTestSSDPResponder(t, func(conn *net.UDPConn, from *net.UDPAddr, msg string) {
		for _, line := range strings.Split(msg, "\r\n") {
			if strings.HasPrefix(strings.ToUpper(line), "ST:") {
				st := strings.TrimSpace(line[3:])
				mu.Lock()
				seenST = append(seenST, st)
				mu.Unlock()
				if st == "urn:schemas-upnp-org:device:InternetGatewayDevice:2" {
					_, _ = conn.WriteToUDP(testSSDPReply("200 OK", srv.URL+"/igd2.xml"), from)
				}
			}
		}
	})

	lo := netip.MustParseAddr("127.0.0.1")
	services, err := discoverUPnP(context.Background(), lo, lo, "7", target, srv.Client().Do)
	if err != nil {
		t.Fatalf("discoverUPnP failed: %v", err)
	}
	if len(services) != 2 || services[0].Type != WANIPv2 || services[1].Type != WANIPv6Firewall {
		t.Fatalf("unexpected services: %+v", services)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenST) == 0 || seenST[0] != "urn:schemas-upnp-org:device:InternetGatewayDevice:2" {
		t.Fatalf("expected IGDv2 probe first, got %v", seenST)
	}
}

func TestDiscoverUPnPContinuesPastUnusableRepliesAndDeduplicates(t *testing.T) {
	mediaXML := "<root><device><serviceList><service><serviceType>urn:schemas-upnp-org:service:ContentDirectory:1</serviceType><controlURL>/ctl/cd</controlURL></service></serviceList></device></root>"
	igd1XML := "<root><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>/ctl/wanip1</controlURL></service></serviceList></device></root>"
	var notFoundHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/missing.xml":
			notFoundHits.Add(1)
			http.NotFound(w, req)
		case "/bad.xml":
			_, _ = w.Write([]byte("<root><unclosed>"))
		case "/media.xml":
			_, _ = w.Write([]byte(mediaXML))
		case "/igd1.xml":
			_, _ = w.Write([]byte(igd1XML))
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)

	var replied atomic.Bool
	target := startTestSSDPResponder(t, func(conn *net.UDPConn, from *net.UDPAddr, _ string) {
		if replied.Swap(true) {
			return
		}
		_, _ = conn.WriteToUDP(testSSDPReply("500 Error", srv.URL+"/igd1.xml"), from)
		_, _ = conn.WriteToUDP(testSSDPReply("200 OK", srv.URL+"/missing.xml"), from)
		_, _ = conn.WriteToUDP(testSSDPReply("200 OK", srv.URL+"/missing.xml"), from)
		_, _ = conn.WriteToUDP(testSSDPReply("200 OK", srv.URL+"/bad.xml"), from)
		_, _ = conn.WriteToUDP(testSSDPReply("200 OK", srv.URL+"/media.xml"), from)
		_, _ = conn.WriteToUDP(testSSDPReply("200 OK", srv.URL+"/igd1.xml"), from)
	})

	lo := netip.MustParseAddr("127.0.0.1")
	services, err := discoverUPnP(context.Background(), lo, lo, "7", target, srv.Client().Do)
	if err != nil {
		t.Fatalf("discoverUPnP failed: %v", err)
	}
	if len(services) != 1 || services[0].Type != WANIPv1 || services[0].URL != srv.URL+"/ctl/wanip1" {
		t.Fatalf("unexpected services: %+v", services)
	}
	if hits := notFoundHits.Load(); hits != 1 {
		t.Fatalf("expected duplicate location to be fetched once, got %d", hits)
	}
}

func TestDiscoverUPnPContinuesPastHTTPFetchError(t *testing.T) {
	igd2XML := "<root><device><serviceList><service><serviceType>" + WANIPv2 + "</serviceType><controlURL>/ctl/wanip2</controlURL></service></serviceList></device></root>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(igd2XML))
	}))
	t.Cleanup(srv.Close)

	var replied atomic.Bool
	target := startTestSSDPResponder(t, func(conn *net.UDPConn, from *net.UDPAddr, _ string) {
		if replied.Swap(true) {
			return
		}
		_, _ = conn.WriteToUDP(testSSDPReply("200 OK", srv.URL+"/broken.xml"), from)
		_, _ = conn.WriteToUDP(testSSDPReply("200 OK", srv.URL+"/igd2.xml"), from)
	})

	lo := netip.MustParseAddr("127.0.0.1")
	do := func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/broken.xml" {
			return nil, errors.New("connection refused")
		}
		return srv.Client().Do(req)
	}
	services, err := discoverUPnP(context.Background(), lo, lo, "7", target, do)
	if err != nil {
		t.Fatalf("discoverUPnP failed: %v", err)
	}
	if len(services) != 1 || services[0].Type != WANIPv2 {
		t.Fatalf("unexpected services: %+v", services)
	}
}

func TestDiscoverUPnPBoundsDescriptionFetches(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		http.NotFound(w, req)
	}))
	t.Cleanup(srv.Close)

	var replied atomic.Bool
	target := startTestSSDPResponder(t, func(conn *net.UDPConn, from *net.UDPAddr, _ string) {
		if replied.Swap(true) {
			return
		}
		for i := range maxDescriptionFetches + 4 {
			_, _ = conn.WriteToUDP(testSSDPReply("200 OK", fmt.Sprintf("%s/bad-%d.xml", srv.URL, i)), from)
		}
	})

	lo := netip.MustParseAddr("127.0.0.1")
	_, err := discoverUPnP(context.Background(), lo, lo, "7", target, srv.Client().Do)
	if !errors.Is(err, r.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable, got %v", err)
	}
	if got := hits.Load(); got != maxDescriptionFetches {
		t.Fatalf("expected %d description fetches, got %d", maxDescriptionFetches, got)
	}
}

func TestDiscoverUPnPAndAutoUPnPPreserveCancellation(t *testing.T) {
	lo := netip.MustParseAddr("127.0.0.1")

	// 1. Cancellation while waiting for SSDP replies.
	target := startTestSSDPResponder(t, func(*net.UDPConn, *net.UDPAddr, string) {})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	if _, err := discoverUPnP(ctx, lo, lo, "7", target, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SSDP wait, got %v", err)
	}

	// 2. Cancellation during description HTTP fetch stops discovery immediately.
	var replied atomic.Bool
	var fetchCalls atomic.Int32
	target2 := startTestSSDPResponder(t, func(conn *net.UDPConn, from *net.UDPAddr, _ string) {
		if replied.Swap(true) {
			return
		}
		_, _ = conn.WriteToUDP(testSSDPReply("200 OK", "http://127.0.0.1:1/first.xml"), from)
		_, _ = conn.WriteToUDP(testSSDPReply("200 OK", "http://127.0.0.1:1/second.xml"), from)
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	do := func(req *http.Request) (*http.Response, error) {
		fetchCalls.Add(1)
		cancel2()
		return nil, req.Context().Err()
	}
	if _, err := discoverUPnP(ctx2, lo, lo, "7", target2, do); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from description fetch, got %v", err)
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("expected discovery to stop after canceled fetch, got %d fetches", got)
	}

	// 3. Cancellation during AutoUPnP.Create stops trying remaining services.
	ctx3, cancel3 := context.WithCancel(context.Background())
	var soapCalls atomic.Int32
	auto := &AutoUPnP{
		Gateway:      lo,
		Egress:       "7",
		ControlLocal: lo,
		Discover: func(context.Context, netip.Addr, netip.Addr, string) ([]Service, error) {
			return []Service{
				{URL: "http://127.0.0.1/ctl1", Type: WANIPv2, Gateway: lo, Egress: "7"},
				{URL: "http://127.0.0.1/ctl2", Type: WANIPv1, Gateway: lo, Egress: "7"},
			}, nil
		},
		HTTP: func(req *http.Request) (*http.Response, error) {
			soapCalls.Add(1)
			cancel3()
			return nil, req.Context().Err()
		},
	}
	req := request()
	req.Endpoint.Local = netip.MustParseAddrPort("127.0.0.1:4000")
	if _, err := auto.Create(ctx3, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from AutoUPnP.Create, got %v", err)
	}
	if got := soapCalls.Load(); got != 1 {
		t.Fatalf("expected AutoUPnP.Create to stop on cancel, got %d SOAP calls", got)
	}
}
