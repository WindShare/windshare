package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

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

func TestAutomaticUPnPLifecycleAndValidation(t *testing.T) {
	route := firewallRoute()
	auto := &Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
		discover: func(_ context.Context, got upnpRoute, publish func([]Service) bool) error {
			if got.local != route.local || got.gateway != route.gateway || got.egress != route.egress {
				return errors.New("egress affinity")
			}
			publish([]Service{ipv6Service("unknown"), ipv6Service(WANIPv6Firewall)})
			return nil
		},
		HTTP: func(req *http.Request) (*http.Response, error) {
			action := req.Header.Get("SOAPAction")
			if strings.Contains(action, "GetFirewallStatus") {
				return soapReply(req, "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>1</InboundPinholeAllowed>"), nil
			}
			if strings.Contains(action, "AddPinhole") {
				return soapReply(req, "<UniqueID>1</UniqueID>"), nil
			}
			return soapReply(req, ""), nil
		},
	}
	req := request()
	req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
	leaseResult := auto.Create(context.Background(), req)
	lease, err := leaseResult.Lease, leaseResult.Err
	if err != nil {
		t.Fatal(err)
	}
	leaseResult = auto.Renew(context.Background(), req, lease)
	lease, err = leaseResult.Lease, leaseResult.Err
	if err != nil {
		t.Fatal(err)
	}
	if err = auto.Delete(context.Background(), req, lease); err != nil {
		t.Fatal(err)
	}
	if err = auto.Renew(context.Background(), req, r.Lease{}).Err; err == nil {
		t.Fatal("invalid token")
	}
	if err = auto.Delete(context.Background(), req, r.Lease{}); err == nil {
		t.Fatal("invalid delete token")
	}
	req.Endpoint.Generation++
	auto.discover = func(context.Context, upnpRoute, func([]Service) bool) error {
		return errors.New("discovery")
	}
	if err = auto.Create(context.Background(), req).Err; err == nil {
		t.Fatal("discovery failure")
	}
	auto.Egress = "other"
	if err = auto.Create(context.Background(), req).Err; err == nil {
		t.Fatal("egress")
	}
	if err = discoverUPnP(context.Background(), upnpRoute{local: netip.MustParseAddr("::1"), gateway: auto.Gateway}, nil, nil); err == nil {
		t.Fatal("IPv6 SSDP")
	}
}

func TestAutoApplicableDiscoveryRouteContract(t *testing.T) {
	v6Req := request()
	v6Req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
	for _, tc := range []struct {
		name    string
		egress  string
		gateway netip.Addr
		local   netip.Addr
		want    bool
	}{
		{"valid ipv6 route", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("fe80::2%7"), true},
		{"missing discovery local", "7", netip.MustParseAddr("fe80::1%7"), netip.Addr{}, false},
		{"non-link-local discovery local", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("2606:4700::2"), false},
		{"unscoped discovery local", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("fe80::2"), false},
		{"mismatched discovery local zone", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("fe80::2%12"), false},
		{"non-link-local gateway", "7", netip.MustParseAddr("2606:4700::1"), netip.MustParseAddr("fe80::2%7"), false},
		{"unscoped gateway", "7", netip.MustParseAddr("fe80::1"), netip.MustParseAddr("fe80::2%7"), false},
		{"mismatched gateway zone", "7", netip.MustParseAddr("fe80::1%12"), netip.MustParseAddr("fe80::2%7"), false},
		{"ipv4-mapped discovery local", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("::ffff:192.168.1.2"), false},
		{"non-numeric egress", "eth0", netip.MustParseAddr("fe80::1%eth0"), netip.MustParseAddr("fe80::2%eth0"), false},
		{"zero egress", "0", netip.MustParseAddr("fe80::1%0"), netip.MustParseAddr("fe80::2%0"), false},
		{"negative egress", "-1", netip.MustParseAddr("fe80::1%-1"), netip.MustParseAddr("fe80::2%-1"), false},
		{"signed egress", "+7", netip.MustParseAddr("fe80::1%+7"), netip.MustParseAddr("fe80::2%+7"), false},
		{"leading-zero egress", "07", netip.MustParseAddr("fe80::1%07"), netip.MustParseAddr("fe80::2%07"), false},
	} {
		t.Run("ipv6/"+tc.name, func(t *testing.T) {
			req := v6Req
			req.Endpoint.Egress = tc.egress
			var discovers atomic.Int32
			auto := &Auto{
				Egress:         tc.egress,
				Gateway:        tc.gateway,
				DiscoveryLocal: tc.local,
				discover: func(context.Context, upnpRoute, func([]Service) bool) error {
					discovers.Add(1)
					return r.ErrUnavailable
				},
			}
			if got := auto.Applicable(req); got != tc.want {
				t.Fatalf("Applicable() = %v, want %v", got, tc.want)
			}
			if tc.want {
				return
			}
			if err := auto.Create(t.Context(), req).Err; !errors.Is(err, r.ErrUnavailable) {
				t.Fatalf("Create() = %v, want ErrUnavailable", err)
			}
			if discovers.Load() != 0 || len(auto.cache.entries) != 0 {
				t.Fatalf("inapplicable IPv6 Auto started discovery=%d or allocated cache=%d", discovers.Load(), len(auto.cache.entries))
			}
			if err := discoverUPnP(t.Context(), auto.routeFor(req), nil, nil); !errors.Is(err, r.ErrUnavailable) {
				t.Fatalf("discoverUPnP() = %v, want ErrUnavailable", err)
			}
		})
	}

	v4Req := request()
	for _, tc := range []struct {
		name  string
		local netip.Addr
		want  bool
	}{
		{"omitted discovery local", netip.Addr{}, true},
		{"valid ipv4 discovery local", netip.MustParseAddr("192.168.1.2"), true},
		{"ipv6 discovery local", netip.MustParseAddr("fe80::2%7"), false},
		{"ipv4-mapped discovery local", netip.MustParseAddr("::ffff:192.168.1.2"), false},
	} {
		t.Run("ipv4/"+tc.name, func(t *testing.T) {
			var discovers atomic.Int32
			auto := &Auto{
				Egress:         "7",
				Gateway:        netip.MustParseAddr("192.168.1.1"),
				DiscoveryLocal: tc.local,
				discover: func(context.Context, upnpRoute, func([]Service) bool) error {
					discovers.Add(1)
					return r.ErrUnavailable
				},
			}
			if got := auto.Applicable(v4Req); got != tc.want {
				t.Fatalf("Applicable() = %v, want %v", got, tc.want)
			}
			if !tc.want {
				if err := auto.Create(t.Context(), v4Req).Err; !errors.Is(err, r.ErrUnavailable) {
					t.Fatalf("Create() = %v, want ErrUnavailable", err)
				}
				if discovers.Load() != 0 || len(auto.cache.entries) != 0 {
					t.Fatalf("inapplicable IPv4 Auto started discovery=%d or allocated cache=%d", discovers.Load(), len(auto.cache.entries))
				}
				if err := discoverUPnP(t.Context(), auto.routeFor(v4Req), nil, nil); !errors.Is(err, r.ErrUnavailable) {
					t.Fatalf("discoverUPnP() = %v, want ErrUnavailable", err)
				}
			}
		})
	}

	// Authority skips misconfigured IPv6 Auto at planning time without emitting
	// misleading gateway-unavailable events or touching its cache.
	synctest.Test(t, func(t *testing.T) {
		var discovers atomic.Int32
		var events []r.Event
		auto := &Auto{
			Egress:  "7",
			Gateway: netip.MustParseAddr("fe80::1%7"),
			discover: func(context.Context, upnpRoute, func([]Service) bool) error {
				discovers.Add(1)
				return r.ErrUnavailable
			},
		}
		authority := r.New(r.Config{
			Gateways: []r.Gateway{auto},
			Observe:  func(e r.Event) { events = append(events, e) },
		})
		defer authority.Close(t.Context())
		if err := authority.SetDemand(r.Demand{
			ID:       "v6",
			Content:  true,
			Endpoint: v6Req.Endpoint,
			Until:    time.Now().Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		authority.Reconcile(t.Context(), nil)
		time.Sleep(r.DefaultHeadStart)
		authority.Reconcile(t.Context(), nil)
		authority.RefreshUnavailable([]r.GatewayNetwork{v6Req.Endpoint.GatewayNetwork()})
		authority.Reconcile(t.Context(), nil)
		if discovers.Load() != 0 || len(auto.cache.entries) != 0 || len(events) != 0 {
			t.Fatalf("misconfigured IPv6 Auto ran in Authority: discovers=%d cache=%d events=%+v", discovers.Load(), len(auto.cache.entries), events)
		}
	})
}

func TestDescriptionURLBaseResolution(t *testing.T) {
	gateway := netip.MustParseAddr("192.168.1.1")
	location := "http://192.168.1.1:1900/desc/root.xml"

	cases := []struct {
		name string
		xml  string
		want string
	}{
		{
			name: "different port with root-relative controlURL",
			xml:  "<root><URLBase>http://192.168.1.1:5431/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>/ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:5431/ctl/IPConn",
		},
		{
			name: "path prefix with relative controlURL",
			xml:  "<root><URLBase>http://192.168.1.1:5431/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv2 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:5431/upnp/ctl/IPConn",
		},
		{
			name: "URLBase without trailing slash",
			xml:  "<root><URLBase>http://192.168.1.1:5431</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:5431/ctl/IPConn",
		},
		{
			name: "URLBase after device with surrounding whitespace",
			xml:  "<root><device><serviceList><service><serviceType>" + WANPPP + "</serviceType><controlURL>ctl/PPP</controlURL></service></serviceList></device><URLBase>\n  http://192.168.1.1:5431/upnp/\n</URLBase></root>",
			want: "http://192.168.1.1:5431/upnp/ctl/PPP",
		},
		{
			name: "UPnP root namespace with URLBase",
			xml:  `<root xmlns="urn:schemas-upnp-org:device-1-0"><URLBase>http://192.168.1.1:5431/upnp/</URLBase><device><serviceList><service><serviceType>` + WANIPv1 + `</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>`,
			want: "http://192.168.1.1:5431/upnp/ctl/IPConn",
		},
		{
			name: "multi-chunk CharData split by comments and entities",
			xml:  "<root><URLBase>http://192.168.1.1:5431<!-- split -->&#x2f;upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl<!-- split -->&#x2f;IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:5431/upnp/ctl/IPConn",
		},
		{
			name: "empty URLBase falls back to location",
			xml:  "<root><URLBase>   </URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:1900/desc/ctl/IPConn",
		},
		{
			name: "hostname URLBase falls back to location",
			xml:  "<root><URLBase>http://router.local:5000/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:1900/desc/ctl/IPConn",
		},
		{
			name: "unspecified 0.0.0.0 URLBase falls back to location",
			xml:  "<root><URLBase>http://0.0.0.0:5431/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:1900/desc/ctl/IPConn",
		},
		{
			name: "off-gateway IP URLBase falls back to location",
			xml:  "<root><URLBase>http://8.8.8.8:5431/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:1900/desc/ctl/IPConn",
		},
		{
			name: "non-http URLBase falls back to location",
			xml:  "<root><URLBase>https://192.168.1.1:5431/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:1900/desc/ctl/IPConn",
		},
		{
			name: "relative URLBase falls back to location",
			xml:  "<root><URLBase>/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:1900/desc/ctl/IPConn",
		},
		{
			name: "absolute controlURL overrides URLBase",
			xml:  "<root><URLBase>http://192.168.1.1:5431/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>http://192.168.1.1:49152/ctl</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:49152/ctl",
		},
		{
			name: "absolute controlURL succeeds despite unusable URLBase",
			xml:  "<root><URLBase>http://router.local:5000/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>http://192.168.1.1:49152/ctl</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:49152/ctl",
		},
		{
			name: "nested URLBase inside device is ignored",
			xml:  "<root><device><URLBase>http://192.168.1.1:5431/other/</URLBase><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>",
			want: "http://192.168.1.1:1900/desc/ctl/IPConn",
		},
		{
			name: "nested vendor controlURL inside service is ignored",
			xml:  "<root><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>/ctl/IPConn</controlURL><vendor><controlURL>/wrong</controlURL></vendor></service></serviceList></device></root>",
			want: "http://192.168.1.1:1900/ctl/IPConn",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			services, err := ParseDescription(strings.NewReader(tc.xml), location, gateway, "7")
			if err != nil {
				t.Fatalf("ParseDescription() error = %v", err)
			}
			if len(services) != 1 || services[0].URL != tc.want {
				t.Fatalf("ParseDescription() = %+v, want single service URL %q", services, tc.want)
			}
		})
	}

	t.Run("non-IGD description with dirty URLBase returns nil services", func(t *testing.T) {
		raw := "<root><URLBase>http://router.local:5000/upnp/</URLBase><device><serviceList><service><serviceType>urn:schemas-upnp-org:service:Layer3Forwarding:1</serviceType><controlURL>/ctl/L3F</controlURL></service></serviceList></device></root>"
		services, err := ParseDescription(strings.NewReader(raw), location, gateway, "7")
		if err != nil {
			t.Fatalf("ParseDescription() error = %v, want nil", err)
		}
		if len(services) != 0 {
			t.Fatalf("ParseDescription() = %+v, want empty", services)
		}
	})

	t.Run("ipv6 link-local URLBase", func(t *testing.T) {
		v6Gateway := netip.MustParseAddr("fe80::1%7")
		v6Location := "http://[fe80::1]:1900/root.xml"
		raw := "<root><URLBase>http://[fe80::1]:5431/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv6Firewall + "</serviceType><controlURL>pinhole</controlURL></service></serviceList></device></root>"
		services, err := ParseDescription(strings.NewReader(raw), v6Location, v6Gateway, "7")
		if err != nil {
			t.Fatalf("ParseDescription() error = %v", err)
		}
		if len(services) != 1 || services[0].URL != "http://[fe80::1]:5431/upnp/pinhole" {
			t.Fatalf("ParseDescription() = %+v, want http://[fe80::1]:5431/upnp/pinhole", services)
		}
		matchingZone := strings.ReplaceAll(raw, "http://[fe80::1]:5431/upnp/", "http://[fe80::1%257]:5431/upnp/")
		services, err = ParseDescription(strings.NewReader(matchingZone), v6Location, v6Gateway, "7")
		if err != nil {
			t.Fatalf("ParseDescription(matching zone) error = %v", err)
		}
		if len(services) != 1 || services[0].URL != "http://[fe80::1%257]:5431/upnp/pinhole" {
			t.Fatalf("ParseDescription(matching zone) = %+v, want http://[fe80::1%%257]:5431/upnp/pinhole", services)
		}
		badZone := strings.ReplaceAll(raw, "http://[fe80::1]:5431/upnp/", "http://[fe80::1%2512]:5431/upnp/")
		services, err = ParseDescription(strings.NewReader(badZone), v6Location, v6Gateway, "7")
		if err != nil {
			t.Fatalf("ParseDescription(wrong zone URLBase) error = %v", err)
		}
		if len(services) != 1 || services[0].URL != "http://[fe80::1]:1900/pinhole" {
			t.Fatalf("ParseDescription(wrong zone URLBase) = %+v, want fallback to http://[fe80::1]:1900/pinhole", services)
		}
	})

	for _, bad := range []struct {
		name string
		xml  string
	}{
		{
			name: "duplicate URLBase",
			xml:  "<root><URLBase>http://192.168.1.1:5431/</URLBase><URLBase>http://192.168.1.1:5432/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>/ctl</controlURL></service></serviceList></device></root>",
		},
		{
			name: "nested element inside URLBase",
			xml:  "<root><URLBase>http://192.168.1.1:5431/<x/></URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>/ctl</controlURL></service></serviceList></device></root>",
		},
		{
			name: "empty controlURL on supported service",
			xml:  "<root><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>   </controlURL></service></serviceList></device></root>",
		},
		{
			name: "nested element inside controlURL",
			xml:  "<root><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>/ctl<x/></controlURL></service></serviceList></device></root>",
		},
		{
			name: "nested element inside serviceType",
			xml:  "<root><device><serviceList><service><serviceType>" + WANIPv1 + "<x/></serviceType><controlURL>/ctl</controlURL></service></serviceList></device></root>",
		},
		{
			name: "cross-gateway resolved controlURL",
			xml:  "<root><URLBase>http://192.168.1.1:5431/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>http://8.8.8.8:5431/ctl</controlURL></service></serviceList></device></root>",
		},
	} {
		t.Run("rejects "+bad.name, func(t *testing.T) {
			if _, err := ParseDescription(strings.NewReader(bad.xml), location, gateway, "7"); !errors.Is(err, r.ErrInvalidResponse) {
				t.Fatalf("ParseDescription() error = %v, want ErrInvalidResponse", err)
			}
		})
	}
}

func TestAutoCreateUsesDescriptionURLBase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gateway := netip.MustParseAddr("192.168.1.1")
		const (
			descLocation = "http://192.168.1.1:1900/igd.xml"
			soapEndpoint = "http://192.168.1.1:5431/upnp/ctl/IPConn"
		)
		descXML := "<root><URLBase>http://192.168.1.1:5431/upnp/</URLBase><device><serviceList><service><serviceType>" + WANIPv1 + "</serviceType><controlURL>ctl/IPConn</controlURL></service></serviceList></device></root>"
		var requested []string
		httpDo := func(req *http.Request) (*http.Response, error) {
			requested = append(requested, req.Method+" "+req.URL.String())
			if req.Method == http.MethodGet && req.URL.String() == descLocation {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(descXML))}, nil
			}
			if req.Method == http.MethodPost && req.URL.String() == soapEndpoint {
				return successfulMapping(req), nil
			}
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		auto := &Auto{
			Gateway: gateway,
			Egress:  "7",
			HTTP:    httpDo,
			discover: func(ctx context.Context, route upnpRoute, publish func([]Service) bool) error {
				socket := &ssdpFixture{
					target:  netip.MustParseAddrPort(ssdpIPv4),
					replies: []ssdpReply{{source: "192.168.1.1:1900", location: descLocation}},
				}
				return searchSSDP(ctx, socket, route, httpDo, publish, nil)
			},
		}
		req := request()
		result := auto.Create(t.Context(), req)
		if result.Status != r.LeaseGranted || result.Err != nil {
			t.Fatalf("Auto.Create() = status %v err %v (requests: %v)", result.Status, result.Err, requested)
		}
		if result.Lease.External != netip.MustParseAddrPort("8.8.8.8:4000") {
			t.Fatalf("external = %v, want 8.8.8.8:4000", result.Lease.External)
		}
		if err := auto.Delete(t.Context(), req, result.Lease); err != nil {
			t.Fatalf("Auto.Delete() = %v", err)
		}
	})
}
