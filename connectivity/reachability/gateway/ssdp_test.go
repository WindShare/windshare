package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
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
	deadline time.Time
	searches []string
	replies  []ssdpReply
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
		time.Sleep(time.Until(s.deadline))
		return 0, netip.AddrPort{}, context.DeadlineExceeded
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
		var gets, published []string
		start := time.Now()
		err := searchSSDP(t.Context(), socket, testUPnPRoute(), func(req *http.Request) (*http.Response, error) {
			gets = append(gets, req.URL.Path)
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
			return slices.Contains(published, WANIPv6Firewall)
		})
		if err != nil || !slices.Equal(socket.searches, []string{"1", "2", "1", "2"}) || time.Since(start) != ssdpRetryDelay {
			t.Fatal(err, socket.searches, time.Since(start))
		}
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
			gets := 0
			err := searchSSDP(t.Context(), socket, testUPnPRoute(), func(req *http.Request) (*http.Response, error) {
				gets++
				if req.URL.Path == "/good" {
					return ssdpDescription(WANIPv2, WANIPv6Firewall), nil
				}
				return ssdpDescription("unsupported"), nil
			}, func([]Service) bool { return true })
			if (err == nil) != tc.success || gets != tc.wantGets || !slices.Equal(socket.searches, []string{"1", "2"}) {
				t.Fatal(err, gets, socket.searches)
			}
		})
	}
}
