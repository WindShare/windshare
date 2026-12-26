package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const (
	baseEndpoint     = "http://192.168.1.1:5431/upnp/ctl"
	locationEndpoint = "http://192.168.1.1:1900/desc/ctl"
)

func urlBaseAuto(do HTTPDo) *Auto {
	route := testUPnPRoute()
	body := "<root><URLBase>http://192.168.1.1:5431/upnp/</URLBase><device><serviceList>" +
		serviceXML(WANIPv6Firewall, "") + serviceXML(WANIPv1, "ctl") + "</serviceList></device></root>"
	return &Auto{Gateway: route.gateway, Egress: route.egress, HTTP: do,
		discover: func(ctx context.Context, key upnpRoute, publish publishServices) error {
			socket := &ssdpFixture{replies: []ssdpReply{{source: "192.168.1.1:1900", location: testDescriptionLocation}}}
			return searchSSDP(ctx, socket, key, func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.String() != testDescriptionLocation {
					return nil, r.ErrInvalid
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			}, publish, nil)
		},
	}
}

func TestAutoCreateUsesDescriptionURLBase(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var probes []string
				var fallbacks atomic.Int32
				working := baseEndpoint
				if status != http.StatusOK {
					working = locationEndpoint
				}
				auto := urlBaseAuto(func(req *http.Request) (*http.Response, error) {
					endpoint := req.URL.String()
					if strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
						probes = append(probes, endpoint)
						if endpoint == baseEndpoint && status != http.StatusOK {
							return &http.Response{StatusCode: status, Body: http.NoBody}, nil
						}
					}
					if req.Method != http.MethodPost || endpoint != working {
						t.Errorf("unexpected SOAP target %v", req.URL)
						return nil, r.ErrInvalid
					}
					return successfulMapping(req), nil
				})
				auto.Observe = func(e r.Event) {
					if e.Kind == "upnp-location-probe-started" {
						fallbacks.Add(1)
					}
				}
				req := request()
				// A new lease must reuse the endpoint confirmed by the first install.
				for range 2 {
					result := auto.Create(t.Context(), req)
					if result.Status != r.LeaseGranted || result.Err != nil || result.Lease.External != netip.MustParseAddrPort("8.8.8.8:4000") {
						t.Fatalf("create = %+v, probes = %v", result, probes)
					}
					renewed := auto.Renew(t.Context(), req, result.Lease)
					if renewed.Status != r.LeaseGranted || renewed.Err != nil {
						t.Fatalf("renew = %+v", renewed)
					}
					if err := auto.Delete(t.Context(), req, renewed.Lease); err != nil {
						t.Fatal(err)
					}
				}
				want := []string{baseEndpoint, baseEndpoint}
				var wantFallbacks int32
				if status != http.StatusOK {
					want = []string{baseEndpoint, locationEndpoint, locationEndpoint}
					wantFallbacks = 1
				}
				if !slices.Equal(probes, want) || fallbacks.Load() != wantFallbacks {
					t.Fatalf("probes = %v, fallbacks = %d", probes, fallbacks.Load())
				}
			})
		})
	}
}

func TestStalledURLBaseUsesOriginalBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		auto := urlBaseAuto(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			if req.URL.String() != baseEndpoint || !strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
				t.Errorf("unexpected request %s to %s", req.Header.Get("SOAPAction"), req.URL)
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		start := time.Now()
		result := auto.Create(t.Context(), request())
		synctest.Wait()
		if !errors.Is(result.Err, context.DeadlineExceeded) || calls.Load() != 1 || time.Since(start) != r.DefaultOperationTimeout {
			t.Fatalf("create = %+v, calls = %d after %v", result, calls.Load(), time.Since(start))
		}
	})
}

func TestURLBaseDoesNotReplayFailedWritesOrDeniedProbes(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		status       int
		err          error
	}{
		{"denied", "GetExternalIPAddress", http.StatusForbidden, nil},
		{"unauthorized", "GetExternalIPAddress", http.StatusUnauthorized, nil},
		{"busy", "GetExternalIPAddress", http.StatusServiceUnavailable, nil},
		{"timeout", "GetExternalIPAddress", 0, context.DeadlineExceeded},
		{"rejected write", "AddPortMapping", http.StatusNotFound, nil},
		{"uncertain write", "AddPortMapping", 0, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var failures atomic.Int32
				auto := urlBaseAuto(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() != baseEndpoint {
						t.Errorf("unexpected fallback to %s", req.URL)
					}
					if strings.Contains(req.Header.Get("SOAPAction"), tc.action) {
						failures.Add(1)
						if tc.err != nil {
							return nil, tc.err
						}
						return &http.Response{StatusCode: tc.status, Body: http.NoBody}, nil
					}
					return successfulMapping(req), nil
				})
				if result := auto.Create(t.Context(), request()); failures.Load() != 1 || result.Status == r.LeaseGranted {
					t.Fatalf("result = %+v, failures = %d", result, failures.Load())
				}
			})
		})
	}
}

func TestCachedIPv6ProbeRecoversOnRediscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := firewallRoute()
		body := "<root><URLBase>http://[fe80::1%257]:5431/</URLBase>" + serviceXML(WANIPv6Firewall, "pin") + "</root>"
		var probes []string
		var stale atomic.Bool
		auto := firewallAuto(route, func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
				probes = append(probes, req.URL.Port())
				if stale.Load() && req.URL.Port() == "5431" {
					return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
				}
			}
			if stale.Load() && req.URL.Port() != "1900" {
				t.Errorf("pinhole operation on stale endpoint %v", req.URL)
			}
			return successfulMapping(req), nil
		})
		auto.discover = func(_ context.Context, key upnpRoute, publish publishServices) error {
			// Only the second description offers a distinct endpoint after the cached 404.
			for _, location := range []string{"http://[fe80::1]:5431/igd.xml", "http://[fe80::1]:1900/igd.xml"} {
				doc, err := key.resolveDescription(strings.NewReader(body), location)
				if err != nil {
					return err
				}
				if publish(doc.services) {
					break
				}
			}
			return nil
		}
		req := request()
		req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4100")
		for range 2 {
			result := auto.Create(t.Context(), req)
			if result.Status != r.LeaseGranted {
				t.Fatalf("create = %+v", result)
			}
			if err := auto.Delete(t.Context(), req, result.Lease); err != nil {
				t.Fatal(err)
			}
			stale.Store(true)
		}
		if !slices.Equal(probes, []string{"5431", "5431", "1900"}) {
			t.Fatalf("probes = %v", probes)
		}
	})
}
