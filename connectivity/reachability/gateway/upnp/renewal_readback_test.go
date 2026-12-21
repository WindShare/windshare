package upnp

import (
	"context"
	"net/http"
	"net/netip"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestRenewalCleanupRequiresConsistentAbsence(t *testing.T) {
	for _, tc := range []struct{ service, missing string }{{WANIPv1, "714"}, {WANIPv6Firewall, "704"}} {
		t.Run(tc.service, func(t *testing.T) {
			req := request()
			svc := service(tc.service)
			if tc.service == WANIPv6Firewall {
				svc = ipv6Service(tc.service)
				req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
			}
			status := http.StatusOK
			client := &Client{Service: svc, HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "DeletePortMapping", "DeletePinhole":
					response := soapFailure(tc.missing)
					response.StatusCode = status
					return response, nil
				}
				return successfulMapping(req), nil
			}}
			result := client.Create(t.Context(), req)
			if result.Status != r.LeaseGranted {
				t.Fatal(result.Err)
			}
			if client.Delete(t.Context(), req, result.Lease) == nil {
				t.Fatal("contradictory fault allowed a new owner to write")
			}
			status = http.StatusInternalServerError
			if err := client.Delete(t.Context(), req, result.Lease); err != nil {
				t.Fatal("confirmed absence left a hold", err)
			}
		})
	}
}

func TestUnverifiedRenewalProtectsTheLastPossibleWrite(t *testing.T) {
	for _, mode := range []string{"write timeout", "read timeout", "empty ack"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Unix(1000, 0)
			start := now.Add(r.DefaultHeadStart)
			var creates, renewals, reads, deletes int
			client := &Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "AddAnyPortMapping":
					creates++
					return soapReply(req, "<NewReservedPort>5001</NewReservedPort>"), nil
				case "AddPortMapping":
					renewals++
					if renewals > 1 {
						// A rejected retry cannot extend or erase the first write.
						return soapFailure("501"), nil
					}
					switch mode {
					case "write timeout":
						return nil, context.DeadlineExceeded
					case "empty ack":
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					}
				case "GetSpecificPortMappingEntry":
					reads++
					if reads == 2 && mode == "read timeout" {
						return nil, context.DeadlineExceeded
					}
				case "DeletePortMapping":
					deletes++
				}
				return successfulMapping(req), nil
			}}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
			defer a.Close(t.Context())
			step := func(age time.Duration) {
				t.Helper()
				now = start.Add(age)
				if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: now.Add(r.DefaultDemandTTL)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}
			step(-r.DefaultHeadStart)
			step(0)
			firstWrite := r.DefaultLeaseTTL / 2
			step(firstWrite)
			step(firstWrite + r.DefaultOperationTimeout)
			if facts := a.Facts(); len(facts) != 1 || facts[0].ExpiresAt != start.Add(r.DefaultLeaseTTL) || renewals != 2 {
				t.Fatal("lost original authority or retry", facts, renewals)
			}
			step(r.DefaultLeaseTTL)
			a.RefreshUnavailable([]r.GatewayNetwork{request().Endpoint.GatewayNetwork()})
			step(firstWrite + r.DefaultLeaseTTL - time.Nanosecond)
			if creates != 1 || renewals != 2 || deletes != 0 || len(a.Facts()) != 0 {
				t.Fatal("replayed a possible write or reused a stale handle", creates, renewals, deletes, a.Facts())
			}
			step(firstWrite + r.DefaultLeaseTTL)
			if creates != 2 || len(a.Facts()) != 1 {
				t.Fatal("rejected retry pushed back recovery")
			}
		})
	}
}

func TestRenewalReadbackSeparatesLeaseLossFromAbsence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		emptyAck bool
		hold     time.Duration
	}{
		{"confirmed absent", http.StatusInternalServerError, false, 0},
		{"contradictory status", http.StatusOK, false, r.DefaultLeaseTTL},
		{"read can race unacknowledged renewal", http.StatusInternalServerError, true, r.DefaultLeaseTTL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var creates, renewals, reads, deletes int
			route := testUPnPRoute()
			auto := &Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(WANIPv2)})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					switch action {
					case "AddAnyPortMapping":
						creates++
						return soapReply(req, "<NewReservedPort>5001</NewReservedPort>"), nil
					case "AddPortMapping":
						renewals++
						if tc.emptyAck {
							return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
						}
					case "GetSpecificPortMappingEntry":
						reads++
						if reads == 2 {
							response := soapFailure("714")
							response.StatusCode = tc.status
							return response, nil
						}
					case "DeletePortMapping":
						deletes++
					}
					return successfulMapping(req), nil
				},
			}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{auto}})
			defer a.Close(t.Context())
			step := func(delta time.Duration) {
				t.Helper()
				now = now.Add(delta)
				if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: now.Add(r.DefaultDemandTTL)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}
			step(0)
			step(r.DefaultHeadStart)
			if len(a.Facts()) != 1 || creates != 1 || reads != 1 {
				t.Fatal("unexpected initial reservation", a.Facts(), creates, reads)
			}
			step(r.DefaultLeaseTTL / 2)
			if len(a.Facts()) != 0 || renewals != 1 || reads != 2 {
				t.Fatal("old lease survived missing entry", a.Facts(), renewals, reads)
			}
			// A catalog refresh can make this router eligible again before its
			// renewed rule expires. Only definitive absence permits that write.
			a.RefreshUnavailable([]r.GatewayNetwork{request().Endpoint.GatewayNetwork()})
			if tc.hold > 0 {
				step(time.Second)
				if creates != 1 {
					t.Fatal("retried immediately after ambiguous readback", creates)
				}
				step(tc.hold - time.Second - time.Nanosecond)
				if creates != 1 || deletes != 0 || reads != 2 || len(a.Facts()) != 0 {
					t.Fatal("reused an unresolved mapping", creates, deletes, reads, a.Facts())
				}
				step(time.Nanosecond)
			} else {
				step(0)
			}
			if creates != 2 || renewals != 1 || reads != 3 || deletes != 0 || len(a.Facts()) != 1 {
				t.Fatal("unexpected recovery", creates, renewals, reads, deletes, a.Facts())
			}
		})
	}
}
