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
