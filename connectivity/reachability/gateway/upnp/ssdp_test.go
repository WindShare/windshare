package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func testUPnPRoute() upnpRoute {
	return upnpRoute{generation: 1, egress: "7", local: netip.MustParseAddr("192.168.1.2"), gateway: netip.MustParseAddr("192.168.1.1")}
}

type ssdpReply struct {
	source   string
	location string
	raw      string
}

type ssdpFixture struct {
	init     sync.Once
	closed   chan struct{}
	deadline time.Time
	target   netip.AddrPort
	searches []string
	replies  []ssdpReply
	writeErr func(version string) error
	readErr  error
}

func (s *ssdpFixture) done() chan struct{} {
	s.init.Do(func() { s.closed = make(chan struct{}) })
	return s.closed
}
func (s *ssdpFixture) Close() error {
	close(s.done())
	return nil
}

func (s *ssdpFixture) SetDeadline(end time.Time) error {
	s.deadline = end
	return nil
}

func (s *ssdpFixture) WriteToUDPAddrPort(packet []byte, target netip.AddrPort) (int, error) {
	want := s.target
	if !want.IsValid() {
		want = netip.MustParseAddrPort(ssdpIPv4)
	}
	host := strings.ToUpper(netip.AddrPortFrom(want.Addr().WithZone(""), want.Port()).String())
	if target != want || !strings.HasPrefix(string(packet), "M-SEARCH * HTTP/1.1\r\n") ||
		!strings.Contains(string(packet), "\r\nHOST: "+host+"\r\n") {
		return 0, errors.New("invalid multicast search")
	}
	_, version, _ := strings.Cut(string(packet), "\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:")
	version = strings.TrimSuffix(version, "\r\n\r\n")
	if s.writeErr != nil {
		if err := s.writeErr(version); err != nil {
			return 0, err
		}
	}
	s.searches = append(s.searches, version)
	return len(packet), nil
}

func (s *ssdpFixture) ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error) {
	reply := ssdpReply{}
	if len(s.replies) > 0 {
		reply, s.replies = s.replies[0], s.replies[1:]
	} else if s.readErr != nil {
		return 0, netip.AddrPort{}, s.readErr
	}
	if reply.source == "" {
		select {
		case <-time.After(time.Until(s.deadline)):
			return 0, netip.AddrPort{}, context.DeadlineExceeded
		case <-s.done():
			return 0, netip.AddrPort{}, context.Canceled
		}
	}
	body := reply.raw
	if body == "" {
		body = "HTTP/1.1 200 OK\r\nLocation: " + reply.location + "\r\n\r\n"
	}
	return copy(b, body), netip.MustParseAddrPort(reply.source), nil
}

func ssdpDescription(services ...string) *http.Response {
	xml := "<root><device><serviceList>"
	for _, kind := range services {
		xml += "<service><serviceType>" + kind + "</serviceType><controlURL>/ctl</controlURL></service>"
	}
	xml += "</serviceList></device></root>"
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(xml))}
}

func TestSSDPRetransmissionAndLocationTrust(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const gateway = "192.168.1.1:1900"
		const base = "http://192.168.1.1/"
		socket := &ssdpFixture{replies: []ssdpReply{
			{}, // The first pair of datagrams was lost.
			{source: "192.168.1.3:1900", location: base + "spoof"},
			{source: gateway, location: "http://192.168.1.3/wrong"},
			{source: gateway, location: "http://192.168.1.3/wrong"},
			{source: gateway, location: base + "broken"},
			{source: gateway, location: base + "broken"},
			{source: gateway, location: base + "v1"},
			{source: gateway, location: base + "v1"},
			{source: gateway, location: base + "v2"},
		}}
		var mu sync.Mutex
		var gets, published []string
		var events []r.Event
		route := testUPnPRoute()
		start := time.Now()
		err := searchSSDP(t.Context(), socket, route, func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			gets = append(gets, req.URL.Path)
			mu.Unlock()
			switch req.URL.Path {
			case "/broken":
				return nil, errors.New("missing description")
			case "/v1":
				return ssdpDescription(WANIPv1), nil
			default:
				return ssdpDescription(WANIPv2, WANIPv6Firewall), nil
			}
		}, func(services []serviceCandidate) bool {
			for _, service := range services {
				published = append(published, service.Type)
			}
			return len(published) == 3
		}, func(e r.Event) { events = append(events, e) })
		if err != nil || !slices.Equal(socket.searches, []string{"1", "2", "1", "2"}) || time.Since(start) != ssdpRetryDelay {
			t.Fatal(err, socket.searches, time.Since(start))
		}
		if len(events) != 1 || events[0].Kind != "upnp-location-rejected" ||
			events[0].Endpoint != (r.Endpoint{Generation: route.generation, Egress: route.egress}) ||
			events[0].GatewayID != route.gateway.String() ||
			!errors.Is(events[0].Error, r.ErrInvalidResponse) ||
			!strings.Contains(events[0].Error.Error(), "http://192.168.1.3/wrong") {
			t.Fatalf("events = %+v", events)
		}
		slices.Sort(gets)
		slices.Sort(published)
		if !slices.Equal(gets, []string{"/broken", "/v1", "/v2"}) || !slices.Equal(published, []string{WANIPv1, WANIPv2, WANIPv6Firewall}) {
			t.Fatal(gets, published)
		}
	})
}

func TestSSDPEquivalentIPv6LocationsShareOneFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const router = "[fe80::1%7]:1900"
		const location = "http://[fe80::1]:5000/root.xml?device=1"
		socket := &ssdpFixture{
			target: netip.MustParseAddrPort("[ff02::c%7]:1900"),
			replies: []ssdpReply{
				{source: router, location: "http://[fe80::1%257]:5000/root.xml?device=1"},
				{source: router, location: location},
			},
		}
		var gets atomic.Int32
		err := searchSSDP(t.Context(), socket, firewallRoute(), func(req *http.Request) (*http.Response, error) {
			gets.Add(1)
			if req.URL.String() != location {
				t.Errorf("unexpected GET %s", req.URL)
			}
			return ssdpDescription(), nil
		}, func([]serviceCandidate) bool { return false }, nil)
		if !errors.Is(err, errDiscoveryEmpty) || gets.Load() != 1 {
			t.Fatalf("discovery = %v, GETs = %d", err, gets.Load())
		}
	})
}

func TestSSDPDescriptionRecoveryOnLoopback(t *testing.T) {
	var missing atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/missing":
			missing.Add(1)
			// A valid-looking body cannot turn a failed GET into a candidate.
			w.WriteHeader(http.StatusNotFound)
		case "/broken":
			_, _ = io.WriteString(w, "<root>")
			return
		}
		body := ssdpDescription(WANIPv2, WANIPv6Firewall).Body
		defer body.Close()
		_, _ = io.Copy(w, body)
	}))
	defer server.Close()

	source := server.Listener.Addr().String()
	socket := &ssdpFixture{replies: []ssdpReply{
		{source: source, location: server.URL + "/missing"},
		{source: source, location: server.URL + "/missing"},
		{source: source, location: server.URL + "/broken"},
		{source: source, location: server.URL + "/igd2"},
	}}
	loopback := netip.MustParseAddrPort(source).Addr().Unmap()
	route := upnpRoute{local: loopback, gateway: loopback, egress: "7"}
	client, transport := gatewayHTTP(loopback, loopback)
	defer transport.CloseIdleConnections()
	var services []serviceCandidate
	// Drain the scan as shared discovery does. A quick valid description
	// must not hide a later invalid publication.
	err := searchSSDP(t.Context(), socket, route, client.Do, func(batch []serviceCandidate) bool {
		services = append(services, batch...)
		return false
	}, nil)
	if !errors.Is(err, r.ErrInvalidResponse) || !errors.Is(err, r.ErrUnavailable) {
		t.Fatalf("incomplete discovery diagnostics: %v", err)
	}
	if missing.Load() != 1 || len(services) != 2 || services[0].Type != WANIPv2 || services[1].Type != WANIPv6Firewall {
		t.Fatalf("missing hits=%d services=%v scan=%v", missing.Load(), services, err)
	}
}

func TestSSDPDescriptionTransportErrorOmitsURL(t *testing.T) {
	const location = "http://192.168.1.1/device.xml?token=private"
	failure := &url.Error{Op: "Get", URL: location, Err: io.ErrUnexpectedEOF}
	_, err := testUPnPRoute().description(t.Context(), location, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != location {
			t.Fatal("changed description request", req.URL)
		}
		return nil, failure
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, failure) || !strings.Contains(err.Error(), "unexpected EOF") {
		t.Fatal(err)
	}
	assertPrivateRequest(t, err, "device.xml", "private")
}

func TestSSDPDescriptionDecisions(t *testing.T) {
	const duplicateBase = "<URLBase>http://192.168.1.1:5431/?private</URLBase><URLBase/>"
	for _, tc := range []struct {
		name   string
		body   string
		want   error
		events []string
	}{
		{"no WAN despite ambiguous base", duplicateBase + serviceXML("unsupported", "<metadata/>"), errDiscoveryEmpty, nil},
		{"no valid WAN", serviceXML(WANIPv1, ""), r.ErrInvalidResponse, []string{"upnp-services-skipped"}},
		{"only unrelated family rejected", serviceXML(WANIPv6Firewall, ""), errDiscoveryEmpty, []string{"upnp-services-skipped"}},
		{"damaged type could hide a WAN", serviceXML("broken<x/>", "/ctl"), r.ErrInvalidResponse, []string{"upnp-services-skipped"}},
		{"only unrelated family valid", serviceXML(WANIPv1, "") + serviceXML(WANIPv6Firewall, "/v6"), r.ErrInvalidResponse,
			[]string{"upnp-services-skipped"}},
		{"usable sibling", duplicateBase + serviceXML(WANIPv1, "/ctl") + serviceXML(WANPPP, "%private"), nil,
			[]string{"upnp-urlbase-fallback", "upnp-services-skipped"}},
		{"valid base", "<URLBase>http://192.168.1.1:5431/</URLBase>" + serviceXML(WANIPv1, "/ctl"), nil,
			[]string{"upnp-urlbase-selected"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := testUPnPRoute()
				socket := &ssdpFixture{replies: []ssdpReply{{source: "192.168.1.1:1900", location: testDescriptionLocation}}}
				var events []string
				err := searchSSDP(t.Context(), socket, route, func(*http.Request) (*http.Response, error) {
					body := io.NopCloser(strings.NewReader("<root>" + tc.body + "</root>"))
					return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
				}, func(services []serviceCandidate) bool {
					if len(services) != 1 || services[0].Type != WANIPv1 {
						t.Fatalf("unexpected publication: %+v", services)
					}
					return true
				}, func(e r.Event) {
					events = append(events, e.Kind)
					if e.Endpoint.Generation != route.generation || e.Endpoint.Egress != route.egress || e.GatewayID != route.gateway.String() ||
						(e.Error != nil && strings.Contains(e.Error.Error(), "private")) {
						t.Errorf("unexpected route diagnostic: %+v", e)
					}
				})
				if !errors.Is(err, tc.want) || !slices.Equal(events, tc.events) {
					t.Fatalf("discovery = %v, %v, want %v, %v", err, events, tc.want, tc.events)
				}
			})
		})
	}
}

func TestSSDPDiscoveryBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget time.Duration
		want   time.Duration
		sends  int
	}{
		{"single window", r.DefaultOperationTimeout, ssdpWindow, 4},
		{"short demand", ssdpRetryDelay / 2, ssdpRetryDelay / 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				socket := &ssdpFixture{}
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				err := searchSSDP(ctx, socket, testUPnPRoute(), nil, nil, nil)
				if err == nil || len(socket.searches) != tc.sends || time.Since(start) != tc.want {
					t.Fatal(err, socket.searches, time.Since(start))
				}
				if wantEmpty := tc.name == "single window"; errors.Is(err, errDiscoveryEmpty) != wantEmpty {
					t.Fatalf("errors.Is(%v, errDiscoveryEmpty) = %v, want %v", err, !wantEmpty, wantEmpty)
				}
			})
		})
	}
}

func TestSSDPEarlySuccessAndBoundedReplies(t *testing.T) {
	const gateway = "192.168.1.1:1900"
	const base = "http://192.168.1.1/"
	for _, tc := range []struct {
		name     string
		replies  []ssdpReply
		wantGets int
		success  bool
	}{
		{"first usable", []ssdpReply{{source: gateway, location: base + "good"}}, 1, true},
		{"limit descriptions", []ssdpReply{{source: gateway, location: base + "a"}, {source: gateway, location: base + "b"}, {source: gateway, location: base + "c"}, {source: gateway, location: base + "good"}}, maxDescriptionURLs, false},
		{"limit packets", append(slices.Repeat([]ssdpReply{{source: "192.168.1.3:1900", location: base + "bad"}}, maxDiscoveryReplies), ssdpReply{source: gateway, location: base + "good"}), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := &ssdpFixture{replies: tc.replies}
			var gets atomic.Int32
			err := searchSSDP(t.Context(), socket, testUPnPRoute(), func(req *http.Request) (*http.Response, error) {
				gets.Add(1)
				if req.URL.Path == "/good" {
					return ssdpDescription(WANIPv2, WANIPv6Firewall), nil
				}
				return ssdpDescription("unsupported"), nil
			}, func([]serviceCandidate) bool { return true }, nil)
			if (err == nil) != tc.success || int(gets.Load()) != tc.wantGets || !slices.Equal(socket.searches, []string{"1", "2"}) {
				t.Fatal(err, gets.Load(), socket.searches)
			}
		})
	}
}

func TestSSDPFastDescriptionCancelsSlowSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const source = "192.168.1.1:1900"
		const base = "http://192.168.1.1/"
		socket := &ssdpFixture{replies: []ssdpReply{{source: source, location: base + "slow-v2"}, {source: source, location: base + "v1"}}}
		slow := make(chan struct{})
		stopped := make(chan struct{})
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), r.DefaultOperationTimeout)
		defer cancel()
		err := searchSSDP(ctx, socket, testUPnPRoute(), func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/slow-v2" {
				close(slow)
				<-req.Context().Done()
				close(stopped)
				return nil, req.Context().Err()
			}
			<-slow
			return ssdpDescription(WANIPv1), nil
		}, func(services []serviceCandidate) bool { return services[0].Type == WANIPv1 }, nil)
		if err != nil || time.Since(start) != 0 {
			t.Fatal(err, time.Since(start))
		}
		select {
		case <-stopped:
		default:
			t.Fatal("description request survived search")
		}
	})
}

func TestDescriptionFailuresRemainObservableAfterProbeRejection(t *testing.T) {
	route := testUPnPRoute()
	const source = "192.168.1.1:1900"
	const base = "http://192.168.1.1/"
	var report error
	auto := &Auto{Gateway: route.gateway, Egress: route.egress,
		discover: func(ctx context.Context, route upnpRoute, publish publishServices) error {
			socket := &ssdpFixture{replies: []ssdpReply{{source: source, location: base + "missing"}, {source: source, location: base + "broken"}, {source: source, location: base + "igd"}}}
			return searchSSDP(ctx, socket, route, func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/missing":
					return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
				case "/broken":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<root>"))}, nil
				default:
					return ssdpDescription(WANIPv1), nil
				}
			}, publish, nil)
		},
		HTTP: func(*http.Request) (*http.Response, error) { return soapFailure("501"), nil },
		Observe: func(event r.Event) {
			if event.Kind == "upnp-description-failures" {
				report = event.Error
			}
		},
	}
	err := auto.Create(t.Context(), request()).Err
	if !isSOAPFault(err, soapActionFailed) || errors.Is(err, r.ErrInvalidResponse) {
		t.Fatal("incorrect probe classification", err)
	}
	if !errors.Is(report, r.ErrInvalidResponse) || !errors.Is(report, r.ErrUnavailable) {
		t.Fatal("missing description failures", report)
	}
}

func TestSSDPEmptyDiscoveryClassification(t *testing.T) {
	const v4Router = "192.168.1.1:1900"
	const v4Base = "http://192.168.1.1/"
	const v6Router = "[fe80::1%7]:1900"
	const v6Base = "http://[fe80::1]:5000/"
	for _, tc := range []struct {
		name      string
		route     upnpRoute
		socket    func() *ssdpFixture
		do        HTTPDo
		wantEmpty bool
	}{
		{
			name:      "ipv4 clean zero replies",
			route:     testUPnPRoute(),
			socket:    func() *ssdpFixture { return &ssdpFixture{} },
			wantEmpty: true,
		},
		{
			name:      "ipv6 clean zero replies",
			route:     firewallRoute(),
			socket:    func() *ssdpFixture { return &ssdpFixture{target: netip.MustParseAddrPort("[ff02::c%7]:1900")} },
			wantEmpty: true,
		},
		{
			name:  "ipv6 only mismatched family service",
			route: firewallRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{
					target:  netip.MustParseAddrPort("[ff02::c%7]:1900"),
					replies: []ssdpReply{{source: v6Router, location: v6Base + "root.xml"}},
				}
			},
			do:        func(*http.Request) (*http.Response, error) { return ssdpDescription(WANIPv1), nil },
			wantEmpty: true,
		},
		{
			name:  "matching service published but publish returned false",
			route: testUPnPRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{replies: []ssdpReply{{source: v4Router, location: v4Base + "root.xml"}}}
			},
			do:        func(*http.Request) (*http.Response, error) { return ssdpDescription(WANIPv1), nil },
			wantEmpty: false,
		},
		{
			name:  "truncated by maxDiscoveryReplies noise",
			route: testUPnPRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{replies: slices.Repeat([]ssdpReply{{source: "192.168.1.9:1900", location: v4Base + "noise"}}, maxDiscoveryReplies)}
			},
			wantEmpty: false,
		},
		{
			name:  "truncated by maxDescriptionURLs",
			route: testUPnPRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{replies: []ssdpReply{
					{source: v4Router, location: v4Base + "a"},
					{source: v4Router, location: v4Base + "b"},
					{source: v4Router, location: v4Base + "c"},
				}}
			},
			do:        func(*http.Request) (*http.Response, error) { return ssdpDescription("unsupported"), nil },
			wantEmpty: false,
		},
		{
			name:  "partial udp send failure",
			route: firewallRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{
					target: netip.MustParseAddrPort("[ff02::c%7]:1900"),
					writeErr: func(version string) error {
						if version == "2" {
							return errors.New("send igd2 failed")
						}
						return nil
					},
				}
			},
			wantEmpty: false,
		},
		{
			name:  "udp read error",
			route: testUPnPRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{readErr: errors.New("udp read failed")}
			},
			wantEmpty: false,
		},
		{
			name:  "description http non-200",
			route: testUPnPRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{replies: []ssdpReply{{source: v4Router, location: v4Base + "root.xml"}}}
			},
			do: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}, nil
			},
			wantEmpty: false,
		},
		{
			name:  "description malformed xml",
			route: testUPnPRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{replies: []ssdpReply{{source: v4Router, location: v4Base + "root.xml"}}}
			},
			do: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<root>"))}, nil
			},
			wantEmpty: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), r.DefaultOperationTimeout)
				defer cancel()
				err := searchSSDP(ctx, tc.socket(), tc.route, tc.do, func([]serviceCandidate) bool { return false }, nil)
				if err == nil {
					t.Fatal("expected error")
				}
				if errors.Is(err, errDiscoveryEmpty) != tc.wantEmpty {
					t.Fatalf("searchSSDP err = %v, wantEmpty = %v", err, tc.wantEmpty)
				}
				if tc.wantEmpty && !errors.Is(err, r.ErrUnavailable) {
					t.Fatalf("errDiscoveryEmpty did not wrap ErrUnavailable: %v", err)
				}
			})
		})
	}
}

func TestSSDPRejectedLocationFilteringAndTruncation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := firewallRoute()
		const router = "[fe80::1%7]:1900"
		// Place a 3-byte UTF-8 rune across the maxTracedLocationBytes boundary.
		prefix := "http://[2001:4860::1]/"
		longBase := prefix + strings.Repeat("a", maxTracedLocationBytes-len(prefix)-1) + "中"
		socket := &ssdpFixture{
			target: netip.MustParseAddrPort("[ff02::c%7]:1900"),
			replies: []ssdpReply{
				{source: router, raw: "HTTP/1.1 500 Internal Server Error\r\nLocation: http://[2001:4860::1]/err\r\n\r\n"},
				{source: router, raw: "HTTP/1.1 200 OK\r\nLocation: \r\n\r\n"},
				{source: router, raw: "HTTP/1.1 200 OK\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:2\r\n\r\n"},
				{source: router, location: longBase + "/one"},
				{source: router, location: longBase + "/two"},
				{},
				{source: router, location: "http://[2001:4860::1]:5000/rootDesc.xml"},
				{source: router, location: "http://[2001:4860::1]:5000/rootDesc.xml"},
			},
		}
		var gets atomic.Int32
		var events []r.Event
		err := searchSSDP(t.Context(), socket, route, func(*http.Request) (*http.Response, error) {
			gets.Add(1)
			return ssdpDescription(WANIPv6Firewall), nil
		}, func([]serviceCandidate) bool { return true }, func(e r.Event) { events = append(events, e) })
		if !errors.Is(err, errDiscoveryEmpty) || !errors.Is(err, r.ErrUnavailable) || gets.Load() != 0 {
			t.Fatalf("err=%v gets=%d, want errDiscoveryEmpty and 0 GETs", err, gets.Load())
		}
		if len(events) != 2 {
			t.Fatalf("events = %+v, want 2 deduplicated events", events)
		}
		wantTruncated := strings.TrimSuffix(longBase, "中") + "..."
		if !utf8.ValidString(events[0].Error.Error()) || !strings.Contains(events[0].Error.Error(), wantTruncated) {
			t.Fatalf("truncated event = %+v, want %q", events[0], wantTruncated)
		}
		if !strings.Contains(events[1].Error.Error(), "http://[2001:4860::1]:5000/rootDesc.xml") {
			t.Fatalf("second event = %+v", events[1])
		}
	})
}

func TestAutoUPnPRejectedLocationEntersCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := firewallRoute()
		const router = "[fe80::1%7]:1900"
		const rejectedURL = "http://[2001:4860::1]:5000/rootDesc.xml"
		var scans atomic.Int32
		var events []r.Event
		observe := func(e r.Event) { events = append(events, e) }
		auto := &Auto{
			Gateway:        route.gateway,
			Egress:         route.egress,
			DiscoveryLocal: route.local,
			Observe:        observe,
			discover: func(ctx context.Context, key upnpRoute, publish publishServices) error {
				scans.Add(1)
				socket := &ssdpFixture{
					target: netip.MustParseAddrPort("[ff02::c%7]:1900"),
					replies: []ssdpReply{
						{source: router, location: rejectedURL},
						{source: router, location: rejectedURL},
					},
				}
				return searchSSDP(ctx, socket, key, func(*http.Request) (*http.Response, error) {
					t.Errorf("unexpected description GET for rejected location")
					return nil, errors.New("unexpected GET")
				}, publish, observe)
			},
		}
		req := request()
		req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4502")
		if err := auto.Create(t.Context(), req).Err; !errors.Is(err, errDiscoveryEmpty) {
			t.Fatalf("first Create err = %v, want errDiscoveryEmpty", err)
		}
		start := time.Now()
		tcpReq := req
		tcpReq.Endpoint.Protocol = r.TCP
		if err := auto.Create(t.Context(), tcpReq).Err; !errors.Is(err, errRouteCooldown) || !errors.Is(err, errDiscoveryEmpty) {
			t.Fatalf("second Create err = %v, want errRouteCooldown+errDiscoveryEmpty", err)
		}
		if elapsed := time.Since(start); elapsed != 0 || scans.Load() != 1 {
			t.Fatalf("second Create elapsed=%v scans=%d, want 0/1", elapsed, scans.Load())
		}
		rejectedCount := 0
		cooldownSkipped := false
		for _, e := range events {
			switch e.Kind {
			case "upnp-location-rejected":
				rejectedCount++
			case "upnp-route-cooldown-skipped":
				cooldownSkipped = true
			}
		}
		if rejectedCount != 1 || !cooldownSkipped {
			t.Fatalf("rejectedCount=%d cooldownSkipped=%v events=%+v", rejectedCount, cooldownSkipped, events)
		}
	})
}
