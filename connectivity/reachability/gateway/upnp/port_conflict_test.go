package upnp

import (
	"context"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestConflictingPortNeedsConfirmedVacancy(t *testing.T) {
	for _, tc := range []struct {
		name, duration                               string
		renew, lostReply, reject, resume, closeEarly bool
	}{
		{name: "acknowledged creation", duration: "1"},
		{name: "lost reply", duration: "0", lostReply: true},
		{name: "resumed transfer", duration: "3600", lostReply: true, resume: true},
		{name: "renewal", duration: "invalid", renew: true},
		{name: "rejected renewal", renew: true, reject: true},
		{name: "close after rejected renewal", renew: true, reject: true, closeEarly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var actions []string
			conflict, vacant := false, false
			client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				actions = append(actions, action)
				if action != "GetExternalIPAddress" && (args["NewExternalPort"] != "4000" || args["NewProtocol"] != "UDP") {
					t.Errorf("unexpected target %s %v", action, args)
				}
				if conflict {
					switch action {
					case "AddPortMapping":
						if tc.reject {
							return soapFailure("718"), nil
						}
						if tc.lostReply {
							return nil, io.ErrUnexpectedEOF
						}
					case "GetSpecificPortMappingEntry":
						if vacant {
							return soapFailure("714"), nil
						}
						return soapReply(req, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>6000</NewInternalPort><NewLeaseDuration>"+tc.duration+"</NewLeaseDuration><NewEnabled>1</NewEnabled>"), nil
					}
				}
				return successfulMapping(req), nil
			}}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
			defer a.Close(t.Context())
			d := r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true}
			step := func(delta time.Duration) bool {
				t.Helper()
				now = now.Add(delta)
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				return a.Reconcile(t.Context(), nil).FallbackPending
			}
			step(0)
			conflict = !tc.renew
			step(r.DefaultHeadStart)
			if tc.renew {
				if len(a.Facts()) != 1 {
					t.Fatal("initial lease missing")
				}
				conflict = true
				step(r.DefaultLeaseTTL / 2)
			}
			if len(a.Facts()) != 0 || slices.Contains(actions, "DeletePortMapping") {
				t.Fatal("retained or revoked another listener", actions, a.Facts())
			}
			actions = nil
			if tc.closeEarly {
				a.Close(t.Context())
				if len(actions) != 0 {
					t.Fatal("closed a lost mapping", actions)
				}
				return
			}
			observed := now
			if tc.resume {
				a.Withdraw(d.ID)
				a.Reconcile(t.Context(), nil)
				now = now.Add(r.DefaultGrace)
				a.Reconcile(t.Context(), nil)
				d.ID = "resumed"
				step(0)
			}
			a.RefreshUnavailable([]r.GatewayNetwork{d.Endpoint.GatewayNetwork()})
			step(r.DefaultOperationTimeout)
			step(observed.Add(r.DefaultLeaseTTL - time.Nanosecond).Sub(now))
			if len(actions) != 0 {
				t.Fatal("early port access", actions)
			}
			vacant = true
			if !step(time.Nanosecond) || !slices.Equal(actions, []string{"GetSpecificPortMappingEntry"}) || len(a.Facts()) != 0 {
				t.Fatal("expected vacancy check before a separate creation pass", actions, a.Facts())
			}
			conflict = false
			actions = nil
			step(0)
			if len(a.Facts()) != 1 || !slices.Equal(actions, []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}) {
				t.Fatal("unexpected recovery", actions, a.Facts())
			}
		})
	}
}

func TestConflictRechecksOnlyOriginalReservation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check func() (*http.Response, error)
	}{
		{"still present", func() (*http.Response, error) { return foreignMapping(), nil }},
		{"unreachable", func() (*http.Response, error) { return nil, io.ErrUnexpectedEOF }},
		{"contradictory absence", func() (*http.Response, error) {
			resp := soapFailure("714")
			resp.StatusCode = http.StatusOK
			return resp, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			route := testUPnPRoute()
			original := service(WANIPv2)
			const reserved = "53001"
			var writes, reads, deletes int
			auto := &Auto{Gateway: route.gateway, Egress: route.egress, ControlLocal: route.local,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{original})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, args := readSOAPRequest(t, req)
					switch action {
					case "AddAnyPortMapping":
						writes++
						return soapReply(req, "<NewReservedPort>"+reserved+"</NewReservedPort>"), nil
					case "AddPortMapping":
						writes++
					case "DeletePortMapping":
						deletes++
					case "GetSpecificPortMappingEntry":
						reads++
						if req.URL.String() != original.URL || args["NewExternalPort"] != reserved || args["NewProtocol"] != "UDP" {
							t.Errorf("wrong reservation %v %v", req.URL, args)
						}
						if reads == 1 {
							return soapReply(req, "<NewInternalClient>192.168.1.3</NewInternalClient>"), nil
						}
						return tc.check()
					}
					return successfulMapping(req), nil
				},
			}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{auto}})
			d := r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true}
			step := func(delta time.Duration) {
				t.Helper()
				now = now.Add(delta)
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}
			step(0)
			step(r.DefaultHeadStart)
			for range 6 {
				a.RefreshUnavailable([]r.GatewayNetwork{d.Endpoint.GatewayNetwork()})
				step(r.DefaultLeaseTTL)
			}
			a.Close(t.Context())
			if writes != 1 || reads != 2 || deletes != 0 {
				t.Fatalf("writes=%d reads=%d deletes=%d", writes, reads, deletes)
			}
		})
	}
}
