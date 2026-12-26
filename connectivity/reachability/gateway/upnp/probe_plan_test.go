package upnp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const otherLocationEndpoint = "http://192.168.1.1:1900/other/ctl"

func TestURLBaseAlternatesAcrossDescriptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const otherDescription = "http://192.168.1.1:1900/other/igd.xml"
		body := "<root><URLBase>http://192.168.1.1:5431/upnp/</URLBase>" + serviceXML(WANIPv1, "ctl") + "</root>"
		var probes []string
		auto := urlBaseAuto(func(req *http.Request) (*http.Response, error) {
			endpoint := req.URL.String()
			if strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
				probes = append(probes, endpoint)
				if endpoint != otherLocationEndpoint {
					return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
				}
			}
			if endpoint != otherLocationEndpoint {
				t.Errorf("unexpected mapping operation at %s", endpoint)
			}
			return successfulMapping(req), nil
		})
		auto.discover = func(ctx context.Context, route upnpRoute, publish publishServices) error {
			for _, location := range []string{testDescriptionLocation, otherDescription} {
				// The second description arrives after both earlier reads failed.
				if location == otherDescription {
					if err := waitForGateway(ctx, time.Millisecond); err != nil {
						return err
					}
				}
				doc, err := route.resolveDescription(strings.NewReader(body), location)
				if err != nil {
					return err
				}
				if publish(doc.services) {
					return nil
				}
			}
			// A new alternate must wake the reader even while SSDP is still open.
			<-ctx.Done()
			return ctx.Err()
		}
		req := request()
		for range 2 {
			result := auto.Create(t.Context(), req)
			if result.Status != r.LeaseGranted {
				t.Fatalf("create = %+v, probes = %v", result, probes)
			}
			if err := auto.Delete(t.Context(), req, result.Lease); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(probes, []string{baseEndpoint, locationEndpoint, otherLocationEndpoint, otherLocationEndpoint}) {
			t.Fatal(probes)
		}
	})
}

func sharedBaseCandidates() []serviceCandidate {
	primary := service(WANIPv1)
	primary.URL = baseEndpoint
	return []serviceCandidate{
		{Service: primary, locationURL: locationEndpoint},
		{Service: primary, locationURL: otherLocationEndpoint},
	}
}

func TestURLBasePrioritizesDiscoveredServices(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		url  string
		want []string
	}{
		{"another WAN", WANPPP, service(WANPPP).URL, []string{baseEndpoint, service(WANPPP).URL}},
		{"same URL different service", WANPPP, baseEndpoint, []string{baseEndpoint, baseEndpoint}},
		{"alternate also primary", WANIPv1, locationEndpoint, []string{baseEndpoint, locationEndpoint, otherLocationEndpoint}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var probes []string
				auto := urlBaseAuto(func(req *http.Request) (*http.Response, error) {
					action := req.Header.Get("SOAPAction")
					if strings.Contains(action, "GetExternalIPAddress") {
						probes = append(probes, req.URL.String())
						if !strings.Contains(action, WANPPP) && req.URL.String() != otherLocationEndpoint {
							return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
						}
					}
					return successfulMapping(req), nil
				})
				auto.discover = func(_ context.Context, _ upnpRoute, publish publishServices) error {
					other := service(tc.kind)
					other.URL = tc.url
					candidates := sharedBaseCandidates()
					publish(append(candidates, candidates[0], serviceCandidate{Service: other}))
					return nil
				}
				if result := auto.Create(t.Context(), request()); result.Status != r.LeaseGranted || !slices.Equal(probes, tc.want) {
					t.Fatalf("create = %+v, probes = %v", result, probes)
				}
			})
		})
	}
}

func TestURLBaseRequiresExplicitRejectionBetweenAlternates(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reject  HTTPDo
		wantErr error
	}{
		{"refused", func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}, nil},
		{"invalid action", func(*http.Request) (*http.Response, error) { return soapFailure("401"), nil }, nil},
		{"optional action", func(*http.Request) (*http.Response, error) { return soapFailure("602"), nil }, nil},
		{"denial", func(*http.Request) (*http.Response, error) { return soapFailure("606"), nil }, errUnauthorized},
		{"action failed", func(*http.Request) (*http.Response, error) { return soapFailure("501"), nil }, r.ErrUnavailable},
		{"ambiguous", func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }, io.ErrUnexpectedEOF},
		{"stalled", func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reads atomic.Int32
				auto := urlBaseAuto(func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
						reads.Add(1)
						switch req.URL.String() {
						case baseEndpoint:
							return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
						case locationEndpoint:
							return tc.reject(req)
						}
					}
					return successfulMapping(req), nil
				})
				auto.discover = func(_ context.Context, _ upnpRoute, publish publishServices) error {
					publish(sharedBaseCandidates())
					return nil
				}
				start := time.Now()
				result := auto.Create(t.Context(), request())
				synctest.Wait()
				wantReads := int32(2)
				if tc.wantErr == nil {
					wantReads++
				}
				if !errors.Is(result.Err, tc.wantErr) || (result.Status == r.LeaseGranted) != (tc.wantErr == nil) ||
					reads.Load() != wantReads || time.Since(start) > r.DefaultOperationTimeout {
					t.Fatalf("create = %+v, reads = %d after %v", result, reads.Load(), time.Since(start))
				}
			})
		})
	}
}

func TestURLBaseRefusedCacheWaitsForAlternate(t *testing.T) {
	cached := service(WANIPv1)
	primary := cached
	primary.URL = baseEndpoint
	single := []serviceCandidate{{Service: cached, locationURL: locationEndpoint}}
	multiple := []serviceCandidate{
		{Service: cached, locationURL: locationEndpoint},
		{Service: cached, locationURL: otherLocationEndpoint},
	}
	overlap := []serviceCandidate{
		{Service: primary, locationURL: cached.URL},
		{Service: primary, locationURL: locationEndpoint},
		{Service: cached},
	}
	for _, tc := range []struct {
		name            string
		candidates      []serviceCandidate
		alternate       HTTPDo
		wantCachedReads int32
		wantErr         error
	}{
		{"alternate succeeds", single, nil, 1, nil},
		{"cache also listed as alternate", overlap, nil, 1, nil},
		{"retry rediscovered cache once", single, func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}, 2, nil},
		{"broken reply permits cache retry only", multiple, func(*http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		}, 2, nil},
		{"denial stops cache retry", multiple, func(*http.Request) (*http.Response, error) {
			return soapFailure("606"), nil
		}, 1, errUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auto := primedUPnP(t)
				auto.discover = func(_ context.Context, _ upnpRoute, publish publishServices) error {
					publish(tc.candidates)
					return nil
				}
				const delay = 750 * time.Millisecond
				var cachedReads, alternateReads atomic.Int32
				auto.HTTP = func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
						switch req.URL.String() {
						case baseEndpoint:
							return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
						case cached.URL:
							if cachedReads.Add(1) == 1 {
								return nil, syscall.ECONNREFUSED
							}
						case locationEndpoint:
							alternateReads.Add(1)
							if err := waitForGateway(req.Context(), delay); err != nil {
								return nil, err
							}
							if tc.alternate != nil {
								return tc.alternate(req)
							}
						default:
							t.Errorf("unexpected probe of %s", req.URL)
						}
					}
					return successfulMapping(req), nil
				}
				start := time.Now()
				result := auto.Create(t.Context(), request())
				synctest.Wait()
				if !errors.Is(result.Err, tc.wantErr) || (result.Status == r.LeaseGranted) != (tc.wantErr == nil) ||
					cachedReads.Load() != tc.wantCachedReads ||
					alternateReads.Load() != 1 || time.Since(start) != delay {
					t.Fatalf("create = %+v, cache reads = %d, alternates = %d after %v",
						result, cachedReads.Load(), alternateReads.Load(), time.Since(start))
				}
			})
		})
	}
}
