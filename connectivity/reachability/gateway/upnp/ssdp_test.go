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
	searches []string
	replies  []ssdpReply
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
	if target.String() != ssdpAddress || !strings.HasPrefix(string(packet), "M-SEARCH * HTTP/1.1\r\n") {
		return 0, errors.New("invalid multicast search")
	}
	_, version, _ := strings.Cut(string(packet), "\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:")
	s.searches = append(s.searches, strings.TrimSuffix(version, "\r\n\r\n"))
	return len(packet), nil
}

func (s *ssdpFixture) ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error) {
	reply := ssdpReply{}
	if len(s.replies) > 0 {
		reply, s.replies = s.replies[0], s.replies[1:]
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
		{source, server.URL + "/missing"},
		{source, server.URL + "/missing"},
		{source, server.URL + "/broken"},
		{source, server.URL + "/igd2"},
	}}
	loopback := netip.MustParseAddrPort(source).Addr().Unmap()
	route := upnpRoute{local: loopback, gateway: loopback, egress: "7"}
	client, transport := gatewayHTTP(loopback)
	defer transport.CloseIdleConnections()
	var services []Service
	// Drain the scan as shared discovery does. A quick valid description
	// must not hide a later invalid publication.
	err := searchSSDP(t.Context(), socket, route, client.Do, func(batch []Service) bool {
		services = append(services, batch...)
		return false
	})
	if !errors.Is(err, r.ErrInvalidResponse) || !errors.Is(err, r.ErrUnavailable) {
		t.Fatalf("incomplete discovery diagnostics: %v", err)
	}
	if missing.Load() != 1 || len(services) != 2 || services[0].Type != WANIPv2 || services[1].Type != WANIPv6Firewall {
		t.Fatalf("missing hits=%d services=%v scan=%v", missing.Load(), services, err)
	}
}

func TestSSDPDescriptionTransportErrorOmitsURL(t *testing.T) {
	const location = "http://192.168.1.1/device.xml?token=private"
	_, err := testUPnPRoute().description(t.Context(), location, func(req *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Get", URL: req.URL.String(), Err: io.ErrUnexpectedEOF}
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "private") {
		t.Fatal(err)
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
				err := searchSSDP(ctx, socket, testUPnPRoute(), nil, nil)
				if err == nil || len(socket.searches) != tc.sends || time.Since(start) != tc.want {
					t.Fatal(err, socket.searches, time.Since(start))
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

func TestDescriptionFailuresRemainObservableAfterProbeRejection(t *testing.T) {
	route := testUPnPRoute()
	const source = "192.168.1.1:1900"
	const base = "http://192.168.1.1/"
	var report error
	auto := &Auto{Gateway: route.gateway, Egress: route.egress,
		discover: func(ctx context.Context, route upnpRoute, publish func([]Service) bool) error {
			socket := &ssdpFixture{replies: []ssdpReply{{source, base + "missing"}, {source, base + "broken"}, {source, base + "igd"}}}
			return searchSSDP(ctx, socket, route, func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/missing":
					return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
				case "/broken":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<root>"))}, nil
				default:
					return ssdpDescription(WANIPv1), nil
				}
			}, publish)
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
