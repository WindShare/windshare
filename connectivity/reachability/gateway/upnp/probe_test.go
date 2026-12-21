package upnp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func waitForGateway(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

func TestAutoUPnPCachedProbeBudget(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name               string
		probe, rediscovery time.Duration
		missed             bool
		wantScans          int32
	}{
		{"fast hit", 50 * ms, 950 * ms, false, 1},
		{"slow discovery and slow probe", 600 * ms, 950 * ms, false, 2},
		{"same service already being probed", 600 * ms, 10 * ms, false, 2},
		{"discovery failed before reply", 600 * ms, 10 * ms, true, 2},
		{"slow read survives rediscovery", 1650 * ms, 10 * ms, false, 2},
		{"no retry without rediscovery", 1700 * ms, 10 * ms, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := testUPnPRoute()
				var scans, probes, writes, verifications atomic.Int32
				auto := Auto{Gateway: route.gateway, Egress: route.egress,
					discover: func(ctx context.Context, _ upnpRoute, publish func([]Service) bool) error {
						delay := tc.rediscovery
						if scans.Add(1) == 1 {
							delay = 950 * ms
						}
						if err := waitForGateway(ctx, delay); err != nil {
							return err
						}
						if tc.missed && scans.Load() > 1 {
							return r.ErrUnavailable
						}
						publish([]Service{service(WANIPv1)})
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						delay := 25 * ms
						switch action := req.Header.Get("SOAPAction"); {
						case strings.Contains(action, "GetExternalIPAddress"):
							delay = tc.probe
							if probes.Add(1) == 1 {
								delay = 600 * ms
							}
						case strings.Contains(action, "AddPortMapping"):
							writes.Add(1)
						case strings.Contains(action, "GetSpecificPortMappingEntry"):
							verifications.Add(1)
						default:
							t.Errorf("unexpected SOAP request %s", action)
						}
						if err := waitForGateway(req.Context(), delay); err != nil {
							return nil, err
						}
						return successfulMapping(req), nil
					},
				}
				for i, protocol := range []r.Protocol{r.UDP, r.TCP} {
					req := request()
					req.Endpoint.Protocol = protocol
					start := time.Now()
					ctx, cancel := context.WithTimeout(t.Context(), r.DefaultOperationTimeout)
					err := auto.Create(ctx, req).Err
					cancel()
					want := tc.probe + 50*ms
					if protocol == r.UDP {
						want = 1600 * ms
					}
					if elapsed := time.Since(start); err != nil || elapsed != want {
						t.Fatalf("protocol=%v after %v (want %v): %v", protocol, elapsed, want, err)
					}
					completed := int32(i + 1)
					if probes.Load() != completed || writes.Load() != completed || verifications.Load() != completed {
						t.Fatalf("after %d mappings: probes=%d writes=%d verifications=%d", completed, probes.Load(), writes.Load(), verifications.Load())
					}
				}
				if scans.Load() != tc.wantScans {
					t.Fatalf("scans=%d want %d", scans.Load(), tc.wantScans)
				}
			})
		})
	}
}

// Prime the confirmed service through a normal installation. Each test can
// then control the warm request without timing the cache setup.
func primedUPnP(t *testing.T) *Auto {
	t.Helper()
	route := testUPnPRoute()
	auto := &Auto{Gateway: route.gateway, Egress: route.egress,
		discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
			publish([]Service{service(WANIPv1)})
			return nil
		},
		HTTP: func(req *http.Request) (*http.Response, error) { return successfulMapping(req), nil },
	}
	if err := auto.Create(t.Context(), request()).Err; err != nil {
		t.Fatal(err)
	}
	return auto
}

func TestAutoUPnPStalledCachedRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget time.Duration
	}{
		{"default deadline", r.DefaultOperationTimeout},
		{"shorter caller deadline", 400 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auto := primedUPnP(t)
				var active, reads, writes atomic.Int32
				auto.HTTP = func(req *http.Request) (*http.Response, error) {
					switch action := req.Header.Get("SOAPAction"); {
					case strings.Contains(action, "GetExternalIPAddress"):
						if active.Add(1) != 1 {
							t.Error("concurrent probes of one service")
						}
						defer active.Add(-1)
						if reads.Add(1) == 1 {
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
					case strings.Contains(action, "AddPortMapping"):
						writes.Add(1)
					}
					return successfulMapping(req), nil
				}
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				err := auto.Create(ctx, request()).Err
				synctest.Wait()
				if active.Load() != 0 || reads.Load() != 1 {
					t.Fatal(active.Load(), reads.Load())
				}
				elapsed := time.Since(start)
				if !errors.Is(err, context.DeadlineExceeded) || elapsed != tc.budget || writes.Load() != 0 {
					t.Fatal(elapsed, writes.Load(), err)
				}
			})
		})
	}
}

func TestAutoUPnPColdProbeScheduling(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second string
		stalled       bool
		wantSOAP      int32
	}{
		{"fast IPv4", WANIPv2, WANIPv1, false, 3},
		{"fast IPv6", WANIPv6Firewall, WANIPv6Firewall, false, 2},
		{"stalled IPv4", WANIPv2, WANIPv1, true, 4},
		{"stalled IPv6", WANIPv6Firewall, WANIPv6Firewall, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := testUPnPRoute()
				req := request()
				first, second := service(tc.first), service(tc.second)
				if tc.first == WANIPv6Firewall {
					route = firewallRoute()
					req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
					first, second = ipv6Service(tc.first), ipv6Service(tc.second)
					second.URL += "/backup"
				}
				var calls, stopped atomic.Int32
				auto := Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
					discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
						publish([]Service{first, first, second})
						return nil
					},
					HTTP: func(q *http.Request) (*http.Response, error) {
						calls.Add(1)
						action := q.Header.Get("SOAPAction")
						if tc.stalled && q.URL.String() == first.URL && strings.Contains(action, first.Type) {
							<-q.Context().Done()
							stopped.Add(1)
							return nil, q.Context().Err()
						}
						time.Sleep(25 * time.Millisecond)
						if strings.Contains(action, "AddAnyPortMapping") {
							return soapReply(q, "<NewReservedPort>4000</NewReservedPort>"), nil
						}
						return successfulMapping(q), nil
					},
				}
				start := time.Now()
				leaseResult := auto.Create(t.Context(), req)
				lease, err := leaseResult.Lease, leaseResult.Err
				synctest.Wait()
				if err != nil || calls.Load() != tc.wantSOAP || (stopped.Load() == 1) != tc.stalled {
					t.Fatal(lease, err, calls.Load(), stopped.Load())
				}
				if elapsed := time.Since(start); !tc.stalled && elapsed != time.Duration(tc.wantSOAP)*25*time.Millisecond {
					t.Fatalf("fast path waited %v", elapsed)
				}
			})
		})
	}
}

func TestAutoUPnPReusesFreedProbeSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		var active, reads atomic.Int32
		auto := Auto{Gateway: route.gateway, Egress: route.egress,
			discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
				publish([]Service{service(WANIPv2), service(WANIPv1), service(WANPPP)})
				return nil
			},
			HTTP: func(q *http.Request) (*http.Response, error) {
				action := q.Header.Get("SOAPAction")
				if strings.Contains(action, "GetExternalIPAddress") {
					reads.Add(1)
					if active.Add(1) > 2 {
						t.Error("more than two simultaneous reads")
					}
					defer active.Add(-1)
					switch {
					case strings.Contains(action, WANIPv2):
						<-q.Context().Done()
						return nil, q.Context().Err()
					case strings.Contains(action, WANIPv1):
						time.Sleep(700 * time.Millisecond)
						return nil, io.EOF
					}
				}
				return successfulMapping(q), nil
			},
		}
		leaseResult := auto.Create(t.Context(), request())
		lease, err := leaseResult.Lease, leaseResult.Err
		synctest.Wait()
		if err != nil || lease.Token.(autoToken).service.Type != WANPPP || active.Load() != 0 || reads.Load() != 3 {
			t.Fatal(lease, err, active.Load(), reads.Load())
		}
	})
}

func TestAutoUPnPCachedProbeRetry(t *testing.T) {
	for _, tc := range []struct {
		name               string
		failure            error
		missed, persistent bool
		wantReads          int32
		wantErr            error
	}{
		{"lost response", io.EOF, false, false, 2, nil},
		{"reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, false, false, 2, nil},
		{"persistent failure", io.ErrUnexpectedEOF, false, true, 2, io.ErrUnexpectedEOF},
		{"not rediscovered", io.EOF, true, false, 1, io.EOF},
		{"malformed reply", r.ErrInvalidResponse, false, false, 1, r.ErrInvalidResponse},
		{"unsupported action", &SOAPFault{Code: soapInvalidAction}, false, false, 1, r.ErrUnavailable},
		{"authorization denied", errUnauthorized, false, false, 1, errUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auto := primedUPnP(t)
				var scans, reads, writes atomic.Int32
				auto.discover = func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					scans.Add(1)
					if !tc.missed {
						publish([]Service{service(WANIPv1), service(WANIPv1)})
					}
					return nil
				}
				auto.HTTP = func(req *http.Request) (*http.Response, error) {
					action := req.Header.Get("SOAPAction")
					if strings.Contains(action, "GetExternalIPAddress") && (reads.Add(1) == 1 || tc.persistent) {
						return nil, tc.failure
					}
					if strings.Contains(action, "AddPortMapping") {
						writes.Add(1)
					}
					return successfulMapping(req), nil
				}
				err := auto.Create(t.Context(), request()).Err
				var wantWrites int32
				if tc.wantErr == nil {
					wantWrites = 1
				}
				if !errors.Is(err, tc.wantErr) || reads.Load() != tc.wantReads || writes.Load() != wantWrites {
					t.Fatal(err, reads.Load(), writes.Load())
				}
				if tc.wantErr == nil {
					if err := auto.Create(t.Context(), request()).Err; err != nil || scans.Load() != 1 {
						t.Fatal("did not reuse recovered service", err, scans.Load())
					}
				}
			})
		})
	}
}

func TestAutoUPnPProbeDenialKeepsOnlyPendingReads(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name, denied string
		replyAt      time.Duration
		readErr      error
		wantWrites   []string
		wantErr      error
	}{
		{"backup denied", "/backup", 600 * ms, nil, []string{"/control"}, nil},
		{"cached denied", "/control", 600 * ms, nil, []string{"/backup"}, nil},
		{"no cached retry after denial", "/backup", 600 * ms, io.EOF, nil, errUnauthorized},
		{"stalled cached read", "/backup", 3 * time.Second, nil, nil, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auto := primedUPnP(t)
				backup, third := service(WANPPP), service(WANIPv1)
				backup.URL = "http://192.168.1.1/backup"
				third.URL = "http://192.168.1.1/third"
				auto.discover = func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					// Rediscovery makes the cached read eligible for a retry on EOF.
					publish([]Service{service(WANIPv1), backup})
					if tc.readErr == nil {
						publish([]Service{third})
					}
					return nil
				}
				var reads atomic.Int32
				var writes []string
				start := time.Now()
				auto.HTTP = func(req *http.Request) (*http.Response, error) {
					switch action := req.Header.Get("SOAPAction"); {
					case strings.Contains(action, "GetExternalIPAddress"):
						reads.Add(1)
						if req.URL.Path == tc.denied {
							if req.URL.Path == "/backup" {
								return soapFailure("606"), nil
							}
							// Let the alternate start before the cached service refuses.
							time.Sleep(550 * ms)
							resp := soapEnvelope("")
							resp.StatusCode = http.StatusForbidden
							return resp, nil
						}
						if err := waitForGateway(req.Context(), time.Until(start.Add(tc.replyAt))); err != nil {
							return nil, err
						}
						if tc.readErr != nil {
							return nil, tc.readErr
						}
					case strings.Contains(action, "AddPortMapping"):
						writes = append(writes, req.URL.Path)
					}
					return successfulMapping(req), nil
				}
				err := auto.Create(t.Context(), request()).Err
				synctest.Wait()
				wantElapsed := min(tc.replyAt, r.DefaultOperationTimeout)
				if !errors.Is(err, tc.wantErr) || time.Since(start) != wantElapsed || reads.Load() != 2 || !slices.Equal(writes, tc.wantWrites) {
					t.Fatalf("elapsed=%v reads=%d writes=%v err=%v", time.Since(start), reads.Load(), writes, err)
				}
			})
		})
	}
}

func TestAutoUPnPOverlappingProbesSerializeInstall(t *testing.T) {
	for _, tc := range []struct {
		name       string
		freshDelay time.Duration
		firstFault string
		want       []string
	}{
		{"cached wins", 120 * time.Millisecond, "", []string{"/control"}},
		{"fresh wins", 20 * time.Millisecond, "", []string{"/fresh"}},
		{"cached rejected", 120 * time.Millisecond, "401", []string{"/control", "/fresh"}},
		{"fresh rejected", 20 * time.Millisecond, "401", []string{"/fresh", "/control"}},
		{"authorization denied", 20 * time.Millisecond, "606", []string{"/fresh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auto := primedUPnP(t)
				fresh := service(WANPPP)
				fresh.URL = "http://192.168.1.1/fresh"
				auto.discover = func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(WANIPv1), fresh})
					return nil
				}
				var reads, active atomic.Int32
				var writes []string
				auto.HTTP = func(req *http.Request) (*http.Response, error) {
					switch action := req.Header.Get("SOAPAction"); {
					case strings.Contains(action, "GetExternalIPAddress"):
						reads.Add(1)
						delay := 600 * time.Millisecond
						if req.URL.String() == fresh.URL {
							delay = tc.freshDelay
						}
						if err := waitForGateway(req.Context(), delay); err != nil {
							return nil, err
						}
					case strings.Contains(action, "AddPortMapping"):
						if active.Add(1) != 1 {
							t.Error("parallel installation")
						}
						defer active.Add(-1)
						writes = append(writes, req.URL.Path)
						// The other service becomes ready during the first write.
						if len(writes) == 1 {
							time.Sleep(150 * time.Millisecond)
							if tc.firstFault != "" {
								return soapFailure(tc.firstFault), nil
							}
						}
					}
					return successfulMapping(req), nil
				}
				err := auto.Create(t.Context(), request()).Err
				if tc.firstFault == "606" {
					if !errors.Is(err, errUnauthorized) {
						t.Fatal(err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if reads.Load() != 2 || !slices.Equal(writes, tc.want) {
					t.Fatal(reads.Load(), writes)
				}
			})
		})
	}
}

func TestAutoUPnPSharedRediscoverySurvivesCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		auto := primedUPnP(t)
		var scans, stopped, writes atomic.Int32
		release := make(chan struct{})
		auto.discover = func(ctx context.Context, _ upnpRoute, publish func([]Service) bool) error {
			scans.Add(1)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				fresh := service(WANIPv1)
				fresh.URL = "http://192.168.1.1/fresh"
				publish([]Service{fresh})
				return nil
			}
		}
		auto.HTTP = func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/control" {
				<-req.Context().Done()
				stopped.Add(1)
				return nil, req.Context().Err()
			}
			if strings.Contains(req.Header.Get("SOAPAction"), "AddPortMapping") {
				writes.Add(1)
			}
			return successfulMapping(req), nil
		}
		run := func(ctx context.Context, protocol r.Protocol) <-chan error {
			done := make(chan error, 1)
			go func() {
				req := request()
				req.Endpoint.Protocol = protocol
				err := auto.Create(ctx, req).Err
				done <- err
			}()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := run(ctx, r.UDP)
		second := run(t.Context(), r.TCP)
		time.Sleep(600 * time.Millisecond)
		synctest.Wait()
		if scans.Load() != 1 {
			t.Fatalf("shared scans=%d", scans.Load())
		}
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(release)
		if err := <-second; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if scans.Load() != 1 || stopped.Load() != 2 || writes.Load() != 1 {
			t.Fatal(scans.Load(), stopped.Load(), writes.Load())
		}
	})
}

func TestAutoUPnPRediscoveredServiceBehindStalledAlternative(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failAfter time.Duration
		wantReads int32
		wantErr   error
	}{
		{"failure before rediscovery", 0, 2, nil},
		{"failure after rediscovery", 600 * time.Millisecond, 2, nil},
		{"both stalled", 3 * time.Second, 1, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auto := primedUPnP(t)
				auto.discover = func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					other := service(WANPPP)
					other.URL = "http://192.168.1.1/other"
					publish([]Service{other, service(WANIPv1)})
					return nil
				}
				var cachedReads, otherReads atomic.Int32
				auto.HTTP = func(req *http.Request) (*http.Response, error) {
					if !strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
						return successfulMapping(req), nil
					}
					if req.URL.Path == "/other" {
						otherReads.Add(1)
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					if cachedReads.Add(1) == 1 {
						if err := waitForGateway(req.Context(), tc.failAfter); err != nil {
							return nil, err
						}
						return nil, io.ErrUnexpectedEOF
					}
					return successfulMapping(req), nil
				}
				err := auto.Create(t.Context(), request()).Err
				synctest.Wait()
				if !errors.Is(err, tc.wantErr) || cachedReads.Load() != tc.wantReads || otherReads.Load() != 1 {
					t.Fatal(cachedReads.Load(), otherReads.Load(), err)
				}
			})
		})
	}
}
