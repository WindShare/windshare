package upnp

import (
	"context"
	"net/http"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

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
			auto := &Auto{Gateway: route.gateway, Egress: route.egress, ControlLocal: route.local,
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
