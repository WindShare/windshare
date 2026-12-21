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

func TestFiniteMappingRecoveryAfterLostRollback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		healthyAfter time.Duration
		wantWrites   []int
	}{
		{"persistent", time.Hour, []int{0, 5, 15, 35, 75}},
		{"temporary", 30 * time.Second, []int{0, 5, 15, 35}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			first := now.Add(r.DefaultHeadStart)
			var writes []int
			var deletes, renewals, ready int
			route := testUPnPRoute()
			auto := &Auto{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(WANIPv1)})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					switch action {
					case "AddPortMapping":
						if ready == 0 {
							writes = append(writes, int(now.Sub(first)/time.Second))
						} else {
							renewals++
						}
					case "GetSpecificPortMappingEntry":
						if now.Sub(first) >= tc.healthyAfter {
							return installedMapping("5"), nil
						}
						return soapReply(req, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>0</NewEnabled><NewLeaseDuration>5</NewLeaseDuration>"), nil
					case "DeletePortMapping":
						deletes++
						return nil, io.ErrUnexpectedEOF
					}
					return successfulMapping(req), nil
				},
			}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{auto}})
			defer a.Close(t.Context())
			d := r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true}
			step := func() {
				t.Helper()
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				if a.Reconcile(t.Context(), func(r.Fact) { ready++ }).FallbackPending {
					t.Fatal("a held router requested an immediate retry")
				}
			}
			step()
			for elapsed := time.Duration(0); elapsed < 10*time.Minute; elapsed += time.Second {
				now = first.Add(elapsed)
				if elapsed == 12*time.Second || elapsed == 90*time.Second {
					// Ownership can change during backoff and after exhaustion.
					a.Withdraw(d.ID)
					a.Reconcile(t.Context(), nil)
					d.ID += "-next"
					continue
				}
				a.RefreshUnavailable([]r.GatewayNetwork{d.Endpoint.GatewayNetwork()})
				step()
				if ready != 0 {
					break
				}
			}
			if !slices.Equal(writes, tc.wantWrites) || deletes != len(writes)-ready {
				t.Fatalf("creates at %v seconds, deletes=%d ready=%d", writes, deletes, ready)
			}
			if tc.healthyAfter < time.Hour {
				if ready != 1 || len(a.Facts()) != 1 {
					t.Fatal("live demand did not recover")
				}
				now = now.Add(2500 * time.Millisecond)
				step()
				if renewals != 1 || ready != 1 || len(a.Facts()) != 1 {
					t.Fatal("valid short lease did not renew normally")
				}
				return
			}
			if ready != 0 || len(a.Facts()) != 0 {
				t.Fatal("disabled mapping published")
			}
			a.Withdraw(d.ID)
			a.Reconcile(t.Context(), nil)
			now = now.Add(r.DefaultGrace)
			a.Reconcile(t.Context(), nil)
			now = first.Add(tc.healthyAfter)
			step()
			now = now.Add(r.DefaultHeadStart)
			step()
			if ready != 1 || len(a.Facts()) != 1 {
				t.Fatal("released resource blocked later demand")
			}
		})
	}
}
