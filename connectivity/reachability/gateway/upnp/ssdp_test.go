package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func testUPnPRoute() upnpRoute {
	return upnpRoute{generation: 1, egress: "7", local: netip.MustParseAddr("192.168.1.2"), gateway: netip.MustParseAddr("192.168.1.1")}
}

type ssdpReply struct {
	source   string
	location string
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
	body := "HTTP/1.1 200 OK\r\nLocation: " + reply.location + "\r\n\r\n"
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
			{"192.168.1.3:1900", base + "spoof"},
			{gateway, "http://192.168.1.3/wrong"},
			{gateway, base + "broken"},
			{gateway, base + "broken"},
			{gateway, base + "v1"},
			{gateway, base + "v1"},
			{gateway, base + "v2"},
		}}
		var mu sync.Mutex
		var gets, published []string
		start := time.Now()
		err := searchSSDP(t.Context(), socket, testUPnPRoute(), func(req *http.Request) (*http.Response, error) {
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
		}, func(services []Service) bool {
			for _, service := range services {
				published = append(published, service.Type)
			}
			return len(published) == 3
		})
		if err != nil || !slices.Equal(socket.searches, []string{"1", "2", "1", "2"}) || time.Since(start) != ssdpRetryDelay {
			t.Fatal(err, socket.searches, time.Since(start))
		}
		slices.Sort(gets)
		slices.Sort(published)
		if !slices.Equal(gets, []string{"/broken", "/v1", "/v2"}) || !slices.Equal(published, []string{WANIPv1, WANIPv2, WANIPv6Firewall}) {
			t.Fatal(gets, published)
		}
	})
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
				err := searchSSDP(ctx, socket, testUPnPRoute(), nil, nil)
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
		{"first usable", []ssdpReply{{gateway, base + "good"}}, 1, true},
		{"limit descriptions", []ssdpReply{{gateway, base + "a"}, {gateway, base + "b"}, {gateway, base + "c"}, {gateway, base + "good"}}, maxDescriptionURLs, false},
		{"limit packets", append(slices.Repeat([]ssdpReply{{"192.168.1.3:1900", base + "bad"}}, maxDiscoveryReplies), ssdpReply{gateway, base + "good"}), 0, false},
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
			}, func([]Service) bool { return true })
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
		socket := &ssdpFixture{replies: []ssdpReply{{source, base + "slow-v2"}, {source, base + "v1"}}}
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
		}, func(services []Service) bool { return services[0].Type == WANIPv1 })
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
					replies: []ssdpReply{{v6Router, v6Base + "root.xml"}},
				}
			},
			do:        func(*http.Request) (*http.Response, error) { return ssdpDescription(WANIPv1), nil },
			wantEmpty: true,
		},
		{
			name:  "matching service published but publish returned false",
			route: testUPnPRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{replies: []ssdpReply{{v4Router, v4Base + "root.xml"}}}
			},
			do:        func(*http.Request) (*http.Response, error) { return ssdpDescription(WANIPv1), nil },
			wantEmpty: false,
		},
		{
			name:  "truncated by maxDiscoveryReplies noise",
			route: testUPnPRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{replies: slices.Repeat([]ssdpReply{{"192.168.1.9:1900", v4Base + "noise"}}, maxDiscoveryReplies)}
			},
			wantEmpty: false,
		},
		{
			name:  "truncated by maxDescriptionURLs",
			route: testUPnPRoute(),
			socket: func() *ssdpFixture {
				return &ssdpFixture{replies: []ssdpReply{
					{v4Router, v4Base + "a"},
					{v4Router, v4Base + "b"},
					{v4Router, v4Base + "c"},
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
				return &ssdpFixture{replies: []ssdpReply{{v4Router, v4Base + "root.xml"}}}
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
				return &ssdpFixture{replies: []ssdpReply{{v4Router, v4Base + "root.xml"}}}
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
				err := searchSSDP(ctx, tc.socket(), tc.route, tc.do, func([]Service) bool { return false })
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
