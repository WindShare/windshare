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
		name, duration           string
		renew, lostReply, resume bool
	}{
		{name: "acknowledged creation", duration: "1"},
		{name: "lost reply", duration: "0", lostReply: true},
		{name: "resumed transfer", duration: "3600", lostReply: true, resume: true},
		{name: "renewal", duration: "invalid", renew: true},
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

// A renewal only addresses the live grant. Recovery happens during a later
// creation pass, under the same demand and retry limits as an initial mapping.
func TestRenewalConflictRecovery(t *testing.T) {
	for _, mode := range []string{"active", "resume", "close", "prior timeout", "same port required"} {
		t.Run(mode, func(t *testing.T) {
			var grants, reads, probes, deletes int
			var lost, vacant, confirmed, timedOut bool
			var alternate, installed string
			g := conflictGateway(func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				port := args["NewExternalPort"]
				switch action {
				case "GetExternalIPAddress":
					probes++
				case "GetSpecificPortMappingEntry":
					if port == installed {
						return successfulMapping(req), nil
					}
					if port == "4000" {
						reads++
						if !vacant {
							return foreignMapping(), nil
						}
						confirmed = true
					} else {
						alternate = port
					}
					return soapFailure("714"), nil
				case "AddPortMapping":
					if port == "4000" {
						if installed == port {
							if mode == "prior timeout" && !timedOut {
								timedOut = true
								return nil, io.ErrUnexpectedEOF
							}
							lost, installed = true, ""
							return soapFailure("718"), nil
						}
						if lost && !confirmed {
							t.Error("retried occupied port without confirming vacancy")
						}
					} else {
						if port != alternate {
							t.Error("alternate was not checked", port)
						}
						if mode == "same port required" {
							return soapFailure("724"), nil
						}
					}
					grants++
					installed = port
				case "DeletePortMapping":
					if port != installed || (port == "4000" && !confirmed) {
						t.Errorf("removed unowned mapping %s", port)
					}
					deletes++
				}
				return successfulMapping(req), nil
			}, service(WANIPv1))
			d := newConflictDownload(t, g)
			d.step(r.DefaultLeaseTTL / 2)
			firstRenewal := d.now
			if mode == "prior timeout" {
				if !timedOut || len(d.a.Facts()) != 1 {
					t.Fatal("lost a live grant on timeout")
				}
				d.step(r.DefaultOperationTimeout)
			}
			if !lost || len(d.a.Facts()) != 0 || alternate != "" || deletes != 0 || probes != 1 {
				t.Fatal("renewal advertised, replaced or removed a lost grant", d.a.Facts(), alternate, deletes, probes)
			}
			switch mode {
			case "close":
				d.a.Close(t.Context())
				if deletes != 0 || reads != 0 || probes != 1 {
					t.Fatal("shutdown touched a disputed mapping")
				}
				return
			case "resume":
				d.resume()
			case "prior timeout":
				d.resume()
				d.step(firstRenewal.Add(r.DefaultLeaseTTL - time.Nanosecond).Sub(d.now))
				if probes != 1 || reads != 0 || grants != 1 {
					t.Fatal("a later refusal erased an earlier possible write", probes, reads, grants)
				}
				d.step(time.Nanosecond)
			default:
				d.step(0)
			}
			if alternate == "" || reads != 0 || probes != 2 || deletes != 0 {
				t.Fatal("expected a single fresh reservation without touching the old port", alternate, reads, probes, deletes)
			}
			if mode == "same port required" {
				vacant = true
				if len(d.a.Facts()) != 0 || !d.step(r.DefaultLeaseTTL) || !confirmed || grants != 1 {
					t.Fatal("expected a vacancy check before returning to the preferred port")
				}
				d.step(0)
			}
			if facts := d.a.Facts(); grants != 2 || len(facts) != 1 || (facts[0].External.Port() == 4000) != confirmed {
				t.Fatal("wrong recovered mapping", grants, facts)
			}
		})
	}
}

func TestRenewalConflictExcludesAssignedPort(t *testing.T) {
	const assigned = "53535"
	var allocations, renewals int
	g := conflictGateway(func(req *http.Request) (*http.Response, error) {
		action, args := readSOAPRequest(t, req)
		port := args["NewExternalPort"]
		switch action {
		case "AddAnyPortMapping":
			allocations++
			// The IGD can ignore the suggestion and return the same port again.
			return soapReply(req, "<NewReservedPort>"+assigned+"</NewReservedPort>"), nil
		case "AddPortMapping":
			if port == assigned {
				renewals++
				return soapFailure("718"), nil
			}
		case "DeletePortMapping":
			if port == assigned {
				t.Error("deleted the port lost at renewal")
			}
		}
		return successfulMapping(req), nil
	}, service(WANIPv2))
	d := newConflictDownload(t, g)
	d.step(r.DefaultLeaseTTL / 2)
	d.resume()
	if facts := d.a.Facts(); len(facts) != 1 || facts[0].External.Port() != d.demand.Endpoint.Local.Port() || allocations != 1 || renewals != 1 {
		t.Fatal("expected the unaffected preferred port", facts, allocations, renewals)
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
			auto := &Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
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
