package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestUnownedMappingDefersOnlyRecreation(t *testing.T) {
	for _, tc := range []struct {
		name, duration  string
		renewal, resume bool
		wait            time.Duration
	}{
		{"create", "180", false, false, 180 * time.Second},
		{"resume after grace", "180", false, true, 180 * time.Second},
		{"renew", "180", true, false, 180 * time.Second},
		{"permanent create", "0", false, false, 0},
		{"permanent renewal", "0", true, false, 0},
		{"ambiguous shorter entry", "30", false, false, r.DefaultLeaseTTL},
		{"unreadable duration", "bad", true, false, r.DefaultLeaseTTL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var writes, deletes int
			var uncertain bool
			client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "AddPortMapping":
					writes++
					if uncertain {
						if tc.renewal {
							return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
						}
						return nil, io.ErrUnexpectedEOF
					}
				case "GetSpecificPortMappingEntry":
					if uncertain {
						return describedMapping(tc.duration, "router"), nil
					}
				case "DeletePortMapping":
					deletes++
				}
				return successfulMapping(req), nil
			}}
			var held r.Event
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}, Observe: func(e r.Event) {
				if e.Kind == "lease-write-unconfirmed" || e.Kind == "lease-permanent-unconfirmed" {
					held = e
				}
			}})
			defer a.Close(t.Context())
			d := r.Demand{ID: "one", Endpoint: request().Endpoint, Content: true}
			step := func(at time.Time) {
				t.Helper()
				now = at
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}
			step(now)
			uncertain = !tc.renewal
			step(now.Add(r.DefaultHeadStart))
			if tc.renewal {
				if len(a.Facts()) != 1 {
					t.Fatal("missing original lease")
				}
				uncertain = true
				step(now.Add(r.DefaultLeaseTTL / 2))
			}
			issued, initial := now, writes
			if len(a.Facts()) != 0 || deletes != 0 || held.Kind == "" || held.CreationHold != tc.wait ||
				errors.Is(held.Error, r.ErrLeaseLost) != tc.renewal || (!tc.renewal && !errors.Is(held.Error, io.ErrUnexpectedEOF)) {
				t.Fatalf("wrong disposition or missing evidence: %+v deletes=%d facts=%v", held, deletes, a.Facts())
			}
			if tc.resume {
				a.Withdraw(d.ID)
				a.Reconcile(t.Context(), nil)
				now = now.Add(r.DefaultGrace)
				a.Reconcile(t.Context(), nil)
				d.ID = "two"
				step(issued.Add(130 * time.Second))
				step(now.Add(r.DefaultHeadStart))
			} else {
				step(now.Add(time.Second))
			}
			a.RefreshUnavailable([]r.GatewayNetwork{d.Endpoint.GatewayNetwork()})
			if tc.wait == 0 {
				step(issued.Add(r.DefaultLeaseTTL))
				step(issued.Add(24 * time.Hour))
			} else {
				step(issued.Add(tc.wait - time.Nanosecond))
			}
			if writes != initial || deletes != 0 || len(a.Facts()) != 0 {
				t.Fatal("touched or published an unowned mapping", writes, deletes, a.Facts())
			}
			if tc.wait > 0 {
				uncertain = false
				step(issued.Add(tc.wait))
				if writes != initial+1 || len(a.Facts()) != 1 {
					t.Fatal("did not recover", writes, a.Facts())
				}
			}
		})
	}
}

func TestMappingLifetimeRequiresRelatedTarget(t *testing.T) {
	write := mappingWrite{endpoint: request().Endpoint, issuedMarker: "fresh", err: io.ErrUnexpectedEOF}
	for _, tc := range []struct {
		name, client, port, description string
		want                            lifetimeKind
	}{
		{"conflicting marker target", "192.168.1.3", "4000", "fresh", lifetimeUnknown},
		{"foreign listener", "192.168.1.2", "6000", "other", lifetimeUnknown},
		{"incomplete target", "", "4000", "other", lifetimeUnknown},
		{"fresh marker", "", "4000", "fresh", lifetimePermanent},
		{"matching listener", "192.168.1.2", "4000", "other", lifetimePermanent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := map[string]string{"NewInternalClient": tc.client, "NewInternalPort": tc.port,
				"NewPortMappingDescription": tc.description, "NewLeaseDuration": "0", "NewEnabled": "1"}
			result := write.assess(mappingToken{}, false, r.DefaultLeaseTTL, entry)
			if result.lifetime.kind != tc.want {
				t.Fatal(result)
			}
		})
	}
}

func TestPermanentMappingReadbackIsBoundedByDemand(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func() (*http.Response, error)
	}{
		{"present", func() (*http.Response, error) { return installedMapping("0"), nil }},
		{"transport error", func() (*http.Response, error) { return nil, io.ErrUnexpectedEOF }},
		{"contradictory absence", func() (*http.Response, error) {
			f := soapFailure("714")
			f.StatusCode = http.StatusOK
			return f, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var writes, reads, deletes int
			route := testUPnPRoute()
			original := service(WANIPv2)
			const reserved = "53001"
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
					case "GetSpecificPortMappingEntry":
						reads++
						if req.URL.String() != original.URL || args["NewExternalPort"] != reserved || args["NewProtocol"] != "UDP" {
							t.Errorf("wrong verification target %v %v", req.URL, args)
						}
						switch reads {
						case 1:
							return installedMapping("0"), nil
						case 2:
							return tc.first()
						case 3:
							return soapFailure("714"), nil
						}
					case "DeletePortMapping":
						deletes++
						return nil, io.ErrUnexpectedEOF
					}
					return successfulMapping(req), nil
				},
			}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{auto}})
			defer a.Close(t.Context())
			d := r.Demand{ID: "first", Endpoint: request().Endpoint, Content: true}
			active := func(delta time.Duration) bool {
				t.Helper()
				now = now.Add(delta)
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				return a.Reconcile(t.Context(), nil).FallbackPending
			}
			active(0)
			active(r.DefaultHeadStart)
			a.Withdraw(d.ID)
			a.Reconcile(t.Context(), nil)
			now = now.Add(r.DefaultLeaseTTL)
			a.Reconcile(t.Context(), nil)
			if reads != 1 || writes != 1 || deletes != 1 {
				t.Fatal("unexpected idle I/O", reads, writes, deletes)
			}
			d.ID = "second"
			active(0)
			active(r.DefaultHeadStart)
			for range 3 {
				a.RefreshUnavailable([]r.GatewayNetwork{d.Endpoint.GatewayNetwork()})
				active(r.DefaultLeaseTTL)
			}
			if reads != 2 || writes != 1 || deletes != 1 || len(a.Facts()) != 0 {
				t.Fatal("polled or replayed without evidence", reads, writes, deletes, a.Facts())
			}
			a.Withdraw(d.ID)
			a.Reconcile(t.Context(), nil)
			now = now.Add(r.DefaultGrace)
			a.Reconcile(t.Context(), nil)
			d.ID = "third"
			active(0)
			if !active(r.DefaultHeadStart) || reads != 3 || writes != 1 || deletes != 1 {
				t.Fatal("absence must wake a separate creation pass", reads, writes, deletes)
			}
			active(0)
			if writes != 2 || reads != 4 || deletes != 1 || len(a.Facts()) != 1 {
				t.Fatal("did not recover after verified absence", writes, reads, deletes, a.Facts())
			}
		})
	}
}

func TestPermanentMappingRecoveryStopsAfterRepeatedLostRollback(t *testing.T) {
	now := time.Unix(1000, 0)
	var installed, healthy bool
	var writes, deletes, checks int
	client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
		action, _ := readSOAPRequest(t, req)
		switch action {
		case "AddPortMapping":
			writes++
			installed = true
		case "GetSpecificPortMappingEntry":
			if !installed {
				checks++
				return soapFailure("714"), nil
			}
			if !healthy {
				return installedMapping("0"), nil
			}
		case "DeletePortMapping":
			deletes++
			installed = false
			if !healthy {
				// The gateway applies every rollback but loses its response.
				return nil, io.ErrUnexpectedEOF
			}
		}
		return successfulMapping(req), nil
	}}
	a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
	defer a.Close(t.Context())
	d := r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true}
	step := func(elapsed time.Duration) {
		t.Helper()
		now = now.Add(elapsed)
		d.Until = now.Add(r.DefaultDemandTTL)
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		if a.Reconcile(t.Context(), nil).FallbackPending {
			a.Reconcile(t.Context(), nil)
		}
	}
	step(0)
	step(r.DefaultHeadStart)
	const heartbeat = r.DefaultDemandTTL / 2
	for elapsed := time.Duration(0); elapsed < 20*time.Minute; elapsed += heartbeat {
		a.RefreshUnavailable([]r.GatewayNetwork{d.Endpoint.GatewayNetwork()})
		step(heartbeat)
	}
	if writes != 2 || deletes != 2 || checks != 1 || len(a.Facts()) != 0 {
		t.Fatalf("continuous demand replayed failed recovery: writes=%d deletes=%d checks=%d", writes, deletes, checks)
	}

	// A new owner during grace still shares the old resource and budget.
	a.Withdraw(d.ID)
	a.Reconcile(t.Context(), nil)
	d.ID = "replacement"
	step(time.Second)
	if checks != 1 || writes != 2 {
		t.Fatal("grace handoff replenished recovery", checks, writes)
	}
	a.Withdraw(d.ID)
	a.Reconcile(t.Context(), nil)
	now = now.Add(r.DefaultGrace)
	a.Reconcile(t.Context(), nil)
	healthy = true
	d.ID = "later"
	step(0)
	step(r.DefaultHeadStart)
	if checks != 2 || writes != 3 || len(a.Facts()) != 1 {
		t.Fatal("later demand failed to verify absence and recover", checks, writes, a.Facts())
	}
}

func TestReleaseRequiresConfirmedAbsenceBeforeReservingAgain(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deleteResult func(*http.Request) (*http.Response, error)
		wantWrites   int
	}{
		{"deleted", func(req *http.Request) (*http.Response, error) { return soapReply(req, ""), nil }, 2},
		{"absent", func(*http.Request) (*http.Response, error) { return soapFailure("714"), nil }, 2},
		{"timeout", func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }, 1},
		{"contradictory absence", func(*http.Request) (*http.Response, error) {
			response := soapFailure("714")
			response.StatusCode = http.StatusOK
			return response, nil
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			var writes, deletes, checks int
			client := &Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "AddAnyPortMapping":
					writes++
					return soapReply(req, "<NewReservedPort>55001</NewReservedPort>"), nil
				case "DeletePortMapping":
					deletes++
					return tc.deleteResult(req)
				case "GetSpecificPortMappingEntry":
					checks++
				}
				return successfulMapping(req), nil
			}}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
			defer a.Close(t.Context())
			d := r.Demand{ID: "path", Endpoint: request().Endpoint, Until: now.Add(r.DefaultDemandTTL), Content: true}
			resume := func() {
				t.Helper()
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				now = now.Add(r.DefaultHeadStart)
				a.Reconcile(t.Context(), nil)
			}
			resume()
			a.Withdraw(d.ID)
			a.Reconcile(t.Context(), nil)
			resume()
			if deletes != 0 || writes != 1 || len(a.Facts()) != 1 {
				t.Fatal("brief pause lost the live grant")
			}
			a.Withdraw(d.ID)
			a.Reconcile(t.Context(), nil)
			now = now.Add(r.DefaultGrace)
			a.Reconcile(t.Context(), nil)
			resume()
			if deletes != 1 || writes != tc.wantWrites || checks != writes || len(a.Facts()) != tc.wantWrites-1 {
				t.Fatalf("deletes=%d writes=%d checks=%d facts=%v", deletes, writes, checks, a.Facts())
			}
		})
	}
}

func TestRollbackMustProveAbsenceToDiscardLifetime(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
		absent     bool
	}{
		{"removed before rollback", "714", http.StatusInternalServerError, true},
		{"contradictory fault", "714", http.StatusOK, false},
		{"other fault", "501", http.StatusInternalServerError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "GetSpecificPortMappingEntry":
					return installedMapping("0"), nil
				case "DeletePortMapping":
					resp := soapFailure(tc.code)
					resp.StatusCode = tc.status
					return resp, nil
				}
				return successfulMapping(req), nil
			}}
			result, fallback := client.install(t.Context(), &reservationPlan{request: request()}, netip.MustParseAddr("8.8.8.8"))
			if result.Status != r.LeaseLost || !errors.Is(result.Err, r.ErrLeaseLost) ||
				(result.Outstanding == nil) != tc.absent || (fallback == tryNextService) != tc.absent {
				t.Fatal(result, fallback)
			}
			if tc.absent {
				fault, ok := errors.AsType[*SOAPFault](result.Err)
				if !ok || fault.Code != soapNoMapping || fault.Action != "DeletePortMapping" {
					t.Fatal("discarded rollback diagnostic", result.Err)
				}
			}
		})
	}
}
