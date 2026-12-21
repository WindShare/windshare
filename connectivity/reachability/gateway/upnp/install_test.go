package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestAutoUPnPPinholeFallbackPreservesCachedService(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
		fallback   bool
	}{
		{"action failed", "501", http.StatusInternalServerError, true},
		{"argument out of range", "601", http.StatusInternalServerError, true},
		{"capacity exhausted", "701", http.StatusInternalServerError, true},
		{"protocol unsupported", "705", http.StatusInternalServerError, true},
		{"wildcard src ip", "708", http.StatusInternalServerError, true},
		{"authorization denied", "606", http.StatusInternalServerError, false},
		{"contradictory status", "701", http.StatusOK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := firewallRoute()
				primary, backup := ipv6Service(WANIPv6Firewall), ipv6Service(WANIPv6Firewall)
				backup.URL = "http://[fe80::1]/backup"
				var writes []string
				var scans atomic.Int32
				auto := Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
					discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
						scans.Add(1)
						publish([]Service{primary, backup})
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						if action, args := readSOAPRequest(t, req); action == "AddPinhole" {
							writes = append(writes, req.URL.String())
							if req.URL.String() == primary.URL && args["Protocol"] == strconv.Itoa(int(r.TCP)) {
								response := soapFailure(tc.code)
								response.StatusCode = tc.status
								return response, nil
							}
						}
						return successfulMapping(req), nil
					},
				}
				req := request()
				req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
				if err := auto.Create(t.Context(), req).Err; err != nil {
					t.Fatal(err)
				}
				if scans.Load() != 1 {
					t.Fatal("unexpected initial discovery count", scans.Load())
				}
				req.Endpoint.Protocol = r.TCP
				leaseResult := auto.Create(t.Context(), req)
				lease, err := leaseResult.Lease, leaseResult.Err
				want := []string{primary.URL, primary.URL}
				if tc.fallback {
					want = append(want, backup.URL)
					if err != nil || lease.Token.(autoToken).service.URL != backup.URL {
						t.Fatal(lease, err)
					}
				} else if err == nil || lease.External.IsValid() {
					t.Fatal(lease, err)
				}
				req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4001")
				if tc.fallback {
					if err := auto.Create(t.Context(), req).Err; err != nil {
						t.Fatal(err)
					}
					want = append(want, backup.URL)
				}
				req.Endpoint.Protocol = r.UDP
				if err := auto.Create(t.Context(), req).Err; err != nil || !slices.Equal(writes, append(want, primary.URL)) {
					t.Fatal("unexpected service selection", writes, err)
				}
				if tc.fallback && scans.Load() != 2 {
					t.Fatal("expected one discovery and one fallback search", scans.Load())
				}
			})
		})
	}
}

func TestAutoUPnPVerifiedCreationFallback(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		readback                 func() *http.Response
		deleteErr                error
		deleteDelay              time.Duration
		wantDelete, wantFallback bool
	}{
		{"absent", func() *http.Response { return soapFailure("714") }, nil, 0, false, true},
		{"ambiguous absence", func() *http.Response {
			response := soapFailure("714")
			response.StatusCode = http.StatusOK
			return response
		}, nil, 0, false, false},
		{"foreign target", foreignMapping, nil, 0, false, false},
		{"read denied", func() *http.Response { return soapFailure("606") }, nil, 0, true, false},
		{"permanent mapping removed", func() *http.Response { return installedMapping("0") }, nil, 0, true, true},
		{"permanent rewritten mapping removed", func() *http.Response { return describedMapping("0", "router") }, nil, 0, true, true},
		{"cleanup unconfirmed", func() *http.Response { return installedMapping("0") }, io.ErrUnexpectedEOF, 0, true, false},
		{"cleanup outlives creation", func() *http.Response { return installedMapping("0") }, nil, time.Second, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := testUPnPRoute()
				backup := service(WANPPP)
				backup.URL = "http://192.168.1.1/backup"
				const reserved = "54321"
				var writes []string
				auto := Auto{Gateway: route.gateway, Egress: route.egress,
					discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
						publish([]Service{service(WANIPv2), backup})
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						action, args := readSOAPRequest(t, req)
						switch action {
						case "AddAnyPortMapping":
							writes = append(writes, action)
							return soapReply(req, "<NewReservedPort>"+reserved+"</NewReservedPort>"), nil
						case "AddPortMapping":
							writes = append(writes, action)
						case "GetSpecificPortMappingEntry", "DeletePortMapping":
							if req.URL.String() == backup.URL {
								break
							}
							if args["NewExternalPort"] != reserved {
								t.Fatal("wrong port", args)
							}
							if action == "GetSpecificPortMappingEntry" {
								return tc.readback(), nil
							}
							writes = append(writes, action)
							if tc.deleteDelay != 0 {
								time.Sleep(tc.deleteDelay)
								if err := req.Context().Err(); err != nil {
									t.Fatal("cleanup inherited creation timeout", err)
								}
							}
							if tc.deleteErr != nil {
								return nil, tc.deleteErr
							}
						}
						return successfulMapping(req), nil
					},
				}
				ctx, cancel := context.WithTimeout(t.Context(), r.DefaultOperationTimeout/4)
				defer cancel()
				leaseResult := auto.Create(ctx, request())
				lease, err := leaseResult.Lease, leaseResult.Err
				want := []string{"AddAnyPortMapping"}
				if tc.wantDelete {
					want = append(want, "DeletePortMapping")
				}
				if tc.wantFallback {
					want = append(want, "AddPortMapping")
					if err != nil || lease.Token.(autoToken).service.URL != backup.URL {
						t.Fatal(lease, err)
					}
				} else if err == nil || lease.External.IsValid() {
					t.Fatal(lease, err)
				}
				if !slices.Equal(writes, want) || (tc.deleteErr != nil && !errors.Is(err, tc.deleteErr)) {
					t.Fatal(writes, err)
				}
			})
		})
	}
}
