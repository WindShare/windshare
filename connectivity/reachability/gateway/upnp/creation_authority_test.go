package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestUPnPCreationCancellationWithSurvivingDemand(t *testing.T) {
	for _, tc := range []struct {
		name, serviceType, interrupt string
		rollbackErr                  error
		wantWrites, wantDeletes      int
		wantReady                    bool
	}{
		{"probe", WANIPv1, "GetExternalIPAddress", nil, 1, 0, true},
		{"fixed port", WANIPv1, "AddPortMapping", nil, 1, 0, false},
		{"automatic port", WANIPv2, "AddAnyPortMapping", nil, 1, 0, false},
		{"pinhole", WANIPv6Firewall, "AddPinhole", nil, 1, 0, false},
		{"verified rollback", WANIPv1, "GetSpecificPortMappingEntry", nil, 2, 1, true},
		{"unconfirmed rollback", WANIPv1, "GetSpecificPortMappingEntry", io.ErrUnexpectedEOF, 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := testUPnPRoute()
				var a *r.Authority
				var interrupted bool
				var writes, deletes int
				var ready bool
				var failure error
				auto := &Auto{
					Gateway: route.gateway, Egress: route.egress, ControlLocal: route.local,
					discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
						publish([]Service{service(tc.serviceType)})
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						action, _ := readSOAPRequest(t, req)
						switch action {
						case "AddPortMapping", "AddAnyPortMapping", "AddPinhole":
							writes++
						case "DeletePortMapping":
							deletes++
							if tc.rollbackErr != nil {
								return nil, tc.rollbackErr
							}
						}
						if action == tc.interrupt && !interrupted {
							interrupted = true
							a.Withdraw("leader")
							if !errors.Is(req.Context().Err(), context.Canceled) {
								t.Error("withdrawal did not shorten the operation")
							}
							return nil, req.Context().Err()
						}
						return successfulMapping(req), nil
					},
				}
				a = r.New(r.Config{
					Gateways: []r.Gateway{auto},
					Observe: func(event r.Event) {
						if event.Kind == "gateway-unavailable" {
							failure = event.Error
						}
					},
				})
				defer a.Close(t.Context())
				d := r.Demand{ID: "leader", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}
				if tc.serviceType == WANIPv6Firewall {
					d.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
				}
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				d.ID, d.Until = "survivor", time.Now().Add(r.DefaultHeadStart+r.DefaultOperationTimeout/2)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				reconcile := func() {
					a.Reconcile(t.Context(), func(r.Fact) { ready = true })
				}
				reconcile()
				time.Sleep(r.DefaultHeadStart)
				reconcile()
				reconcile()
				if !errors.Is(failure, context.Canceled) || errors.Is(failure, r.ErrCreationUnconfirmed) != !tc.wantReady {
					t.Fatalf("unexpected cancellation classification: %v", failure)
				}
				if !interrupted || writes != tc.wantWrites || deletes != tc.wantDeletes || ready != tc.wantReady {
					t.Fatalf("interrupted=%t writes=%d deletes=%d ready=%t", interrupted, writes, deletes, ready)
				}
			})
		})
	}
}

func TestMissingMappingOnRollbackAllowsImmediateRefresh(t *testing.T) {
	now := time.Unix(1000, 0)
	var writes, deletes int
	client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
		action, _, err := readSOAPRequestBody(req.Body)
		if err != nil {
			return nil, err
		}
		switch action {
		case "AddPortMapping":
			writes++
		case "GetSpecificPortMappingEntry":
			if writes == 1 {
				return describedMapping("0", "router"), nil
			}
		case "DeletePortMapping":
			deletes++
			if deletes == 1 {
				return soapFailure("714"), nil
			}
		}
		return successfulMapping(req), nil
	}}
	a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
	defer a.Close(t.Context())
	d := r.Demand{ID: "live", Endpoint: request().Endpoint, Content: true, Until: now.Add(r.DefaultDemandTTL)}
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	var ready []r.Fact
	onReady := func(f r.Fact) { ready = append(ready, f) }
	a.Reconcile(t.Context(), onReady)
	now = now.Add(r.DefaultHeadStart)
	a.Reconcile(t.Context(), onReady)
	if facts := a.Facts(); writes != 1 || deletes != 1 || len(ready) != 0 || len(facts) != 0 {
		t.Fatalf("invalid permanent mapping: writes=%d deletes=%d ready=%v facts=%v", writes, deletes, ready, facts)
	}

	// A confirmed absence lets the same demand recover without waiting for a lease timeout.
	a.RefreshUnavailable()
	a.Reconcile(t.Context(), onReady)
	facts := a.Facts()
	if writes != 2 || deletes != 1 || len(facts) != 1 || facts[0].Endpoint != d.Endpoint {
		t.Fatalf("after refresh: writes=%d deletes=%d facts=%v", writes, deletes, facts)
	}
	if len(ready) != 1 || ready[0] != facts[0] {
		t.Fatalf("ready notifications %v, want %v", ready, facts)
	}
}

func TestFailedRollbackUsesReportedMappingLifetime(t *testing.T) {
	for _, tc := range []struct {
		name, duration string
		hold           time.Duration
		renewal        bool
	}{
		{"permanent", "0", 0, false},
		{"short disabled lease", "5", 5 * time.Second, false},
		{"longer than requested", "180", 180 * time.Second, false},
		{"renewed as permanent", "0", 0, true},
		{"unreadable renewal duration", "", r.DefaultLeaseTTL, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var writes, deletes int
			invalid := !tc.renewal
			client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "AddPortMapping":
					writes++
				case "GetSpecificPortMappingEntry":
					if invalid {
						if tc.duration == "5" {
							return soapReply(req, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>0</NewEnabled><NewLeaseDuration>5</NewLeaseDuration>"), nil
						}
						return installedMapping(tc.duration), nil
					}
				case "DeletePortMapping":
					deletes++
					if invalid {
						return nil, io.ErrUnexpectedEOF
					}
				}
				return successfulMapping(req), nil
			}}
			var failure r.Event
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client},
				Observe: func(e r.Event) {
					if e.Kind == "lease-permanent-rollback-failed" || e.Kind == "lease-creation-unconfirmed" {
						failure = e
					}
				},
			})
			defer a.Close(t.Context())
			d := r.Demand{ID: "live", Endpoint: request().Endpoint, Content: true}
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
			if tc.renewal {
				invalid = true
				step(r.DefaultLeaseTTL / 2)
			}
			if len(a.Facts()) != 0 || deletes != 1 || failure.CreationHold != tc.hold || failure.RetryAfter != 0 ||
				!errors.Is(failure.Error, io.ErrUnexpectedEOF) || !errors.Is(failure.Error, r.ErrCreationUnconfirmed) {
				t.Fatal("lost cleanup evidence", failure, deletes, a.Facts())
			}
			initialWrites := writes
			invalid = false
			a.Withdraw(d.ID)
			a.Reconcile(t.Context(), nil)
			now = now.Add(r.DefaultGrace)
			a.Reconcile(t.Context(), nil)
			step(0)
			a.RefreshUnavailable()
			boundary := r.DefaultLeaseTTL
			if tc.hold > 0 {
				boundary = min(boundary, tc.hold)
			}
			step(boundary - r.DefaultGrace - time.Nanosecond)
			if writes != initialWrites || len(a.Facts()) != 0 {
				t.Fatal("requested term overrode actual term")
			}
			if tc.hold == 0 {
				step(24 * time.Hour)
				if writes != initialWrites || len(a.Facts()) != 0 {
					t.Fatal("permanent mapping was replayed")
				}
				a.Retire(d.Endpoint.Generation)
				d.Endpoint.Generation++
				step(0)
				step(r.DefaultHeadStart)
			} else {
				step(tc.hold - boundary + time.Nanosecond)
			}
			if writes != initialWrites+1 || len(a.Facts()) != 1 {
				t.Fatal("mapping did not recover", writes, a.Facts())
			}
		})
	}
}
