package upnp

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func successfulMapping(req *http.Request) *http.Response {
	switch action := req.Header.Get("SOAPAction"); {
	case strings.Contains(action, "GetExternalIPAddress"):
		return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>")
	case strings.Contains(action, "GetSpecificPortMappingEntry"):
		return installedMapping("120")
	case strings.Contains(action, "GetFirewallStatus"):
		return soapReply(req, "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>1</InboundPinholeAllowed>")
	case strings.Contains(action, "AddPinhole"):
		return soapReply(req, "<UniqueID>77</UniqueID>")
	default:
		return soapReply(req, "")
	}
}

func TestAutoUPnPKeepsListeningUntilUsableMapping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		var scans atomic.Int32
		var probes []string
		const source = "192.168.1.1:1900"
		const base = "http://192.168.1.1/"
		firstProbe := make(chan struct{})
		auto := Auto{Gateway: route.gateway, Egress: route.egress,
			discover: func(ctx context.Context, key upnpRoute, publish func([]Service) bool) error {
				scans.Add(1)
				socket := &ssdpFixture{replies: []ssdpReply{{source: source, location: base + "v2"}, {source: source, location: base + "duplicate"}, {source: source, location: base + "v1"}}}
				return searchSSDP(ctx, socket, key, func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1" {
						select {
						case <-firstProbe:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						return ssdpDescription(WANIPv1), nil
					}
					return ssdpDescription(WANIPv2, WANIPv6Firewall), nil
				}, publish, nil)
			},
			HTTP: func(req *http.Request) (*http.Response, error) {
				action := req.Header.Get("SOAPAction")
				if strings.Contains(action, "GetExternalIPAddress") {
					if len(probes) == 0 {
						close(firstProbe)
					}
					probes = append(probes, action)
					if strings.Contains(action, WANIPv2) {
						return soapReply(req, "<NewExternalIPAddress>0.0.0.0</NewExternalIPAddress>"), nil
					}
				}
				return successfulMapping(req), nil
			},
		}
		for _, protocol := range []r.Protocol{r.UDP, r.TCP} {
			req := request()
			req.Endpoint.Protocol = protocol
			if err := auto.Create(t.Context(), req).Err; err != nil {
				t.Fatal(err)
			}
		}
		if scans.Load() != 1 || len(probes) != 3 || !strings.Contains(probes[0], WANIPv2) ||
			!strings.Contains(probes[1], WANIPv1) || !strings.Contains(probes[2], WANIPv1) {
			t.Fatal(scans.Load(), probes)
		}
	})
}

func TestAutoUPnPFastSuccessStopsSearch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		stopped := make(chan struct{})
		auto := Auto{Gateway: route.gateway, Egress: route.egress,
			discover: func(ctx context.Context, _ upnpRoute, publish func([]Service) bool) error {
				defer close(stopped)
				publish([]Service{service(WANIPv1)})
				<-ctx.Done()
				return ctx.Err()
			},
			HTTP: func(req *http.Request) (*http.Response, error) { return successfulMapping(req), nil },
		}
		start := time.Now()
		if err := auto.Create(t.Context(), request()).Err; err != nil {
			t.Fatal(err)
		}
		<-stopped
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("waited %s for unrelated descriptions", elapsed)
		}
	})
}

func TestAutoUPnPNewDemandCanRecoverWithinCacheLifetime(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		missed, changed, timeout, slow bool
		wantScans                      int32
		wantProbes                     []string
	}{
		{name: "missed discovery", missed: true, wantScans: 2, wantProbes: []string{"/restarted"}},
		{name: "changed control URL", changed: true, wantScans: 2, wantProbes: []string{"/control", "/control", "/restarted"}},
		{name: "unresponsive control URL", timeout: true, wantScans: 2, wantProbes: []string{"/control", "/control", "/restarted"}},
		{name: "stalled read on unchanged URL", slow: true, wantScans: 2, wantProbes: []string{"/control", "/control"}},
		{name: "same control URL", wantScans: 1, wantProbes: []string{"/control", "/control"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := testUPnPRoute()
				var scans atomic.Int32
				var probes []string
				var probeMu sync.Mutex
				auto := Auto{Gateway: route.gateway, Egress: route.egress,
					discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
						if scans.Add(1) == 1 && tc.missed {
							return r.ErrUnavailable
						}
						candidate := service(WANIPv1)
						if scans.Load() > 1 && !tc.slow {
							candidate.URL = "http://192.168.1.1/restarted"
						}
						publish([]Service{candidate})
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						if strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
							probeMu.Lock()
							probes = append(probes, req.URL.Path)
							number := len(probes)
							probeMu.Unlock()
							if (tc.timeout || tc.slow) && number == 2 {
								<-req.Context().Done()
								return nil, req.Context().Err()
							}
							if tc.changed && number > 1 && req.URL.Path == "/control" {
								return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
							}
						}
						return successfulMapping(req), nil
					},
				}
				authority := r.New(r.Config{Gateways: []r.Gateway{&auto}})
				defer authority.Close(t.Context())
				for _, proto := range []r.Protocol{r.UDP, r.TCP} {
					endpoint := request().Endpoint
					endpoint.Protocol = proto
					id := "udp"
					if proto == r.TCP {
						id = "tcp"
					}
					if err := authority.SetDemand(r.Demand{ID: id, Endpoint: endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
						t.Fatal(err)
					}
					authority.Reconcile(t.Context(), nil)
					time.Sleep(r.DefaultHeadStart)
					authority.Reconcile(t.Context(), nil)
				}
				synctest.Wait()
				gotTCP := slices.ContainsFunc(authority.Facts(), func(f r.Fact) bool { return f.Endpoint.Protocol == r.TCP })
				wantTCP := !tc.slow
				if gotTCP != wantTCP {
					t.Fatal(authority.Facts(), probes)
				}
				if scans.Load() != tc.wantScans || !slices.Equal(probes, tc.wantProbes) {
					t.Fatal(scans.Load(), probes)
				}
			})
		})
	}
}

func TestAutoUPnPRejectedCachedMappingIsNotReplayed(t *testing.T) {
	for _, tc := range []struct {
		serviceType string
		code        uint16
		wantActions []string
	}{
		{WANIPv1, 501, []string{"AddPortMapping"}},
		{WANIPv2, 501, []string{"AddAnyPortMapping", "AddPortMapping"}},
		{WANIPv1, 601, []string{"AddPortMapping"}},
		{WANIPv2, 601, []string{"AddAnyPortMapping"}},
		{WANIPv1, 718, []string{"AddPortMapping", "AddPortMapping"}},
		{WANIPv1, 729, []string{"AddPortMapping"}},
		{WANIPv2, 729, []string{"AddAnyPortMapping"}},
	} {
		code := strconv.Itoa(int(tc.code))
		t.Run(tc.serviceType+"/"+code, func(t *testing.T) {
			route := testUPnPRoute()
			var scans atomic.Int32
			var actions, ports []string
			auto := Auto{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					scans.Add(1)
					publish([]Service{service(tc.serviceType), service(tc.serviceType)})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, args := readSOAPRequest(t, req)
					if args["NewProtocol"] == "TCP" {
						switch action {
						case "GetSpecificPortMappingEntry":
							return soapFailure("714"), nil
						case "AddPortMapping", "AddAnyPortMapping":
							actions = append(actions, action)
							ports = append(ports, args["NewExternalPort"])
							return soapFailure(code), nil
						}
					}
					if action == "AddAnyPortMapping" {
						return soapReply(req, "<NewReservedPort>4000</NewReservedPort>"), nil
					}
					return successfulMapping(req), nil
				},
			}
			req := request()
			if err := auto.Create(t.Context(), req).Err; err != nil {
				t.Fatal(err)
			}
			req.Endpoint.Protocol = r.TCP
			err := auto.Create(t.Context(), req).Err
			if !errors.Is(err, r.ErrUnavailable) || !isSOAPFault(err, tc.code) || scans.Load() != 2 ||
				!slices.Equal(actions, tc.wantActions) || (tc.code == soapConflict && ports[0] == ports[1]) {
				t.Fatal(err, scans.Load(), actions, ports)
			}
			if err := auto.Create(t.Context(), request()).Err; err != nil || scans.Load() != 2 {
				t.Fatal("TCP rejection discarded a usable UDP service", err, scans.Load())
			}
		})
	}
}
