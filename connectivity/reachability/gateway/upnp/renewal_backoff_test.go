package upnp

import (
	"context"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestUPnPUnconfirmedPinholeExpiry(t *testing.T) {
	for _, mode := range []string{"active", "retain-only"} {
		t.Run(mode, func(t *testing.T) {
			route := firewallRoute()
			now := time.Unix(100, 0)
			createdAt := now.Add(r.DefaultHeadStart)
			expires := createdAt.Add(r.DefaultLeaseTTL)
			var updates []int
			var creates, deletes int
			auto := &Auto{
				Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{ipv6Service(WANIPv6Firewall)})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					switch action {
					case "AddPinhole":
						creates++
					case "UpdatePinhole":
						updates = append(updates, int(now.Sub(createdAt)/time.Second))
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					case "DeletePinhole":
						deletes++
					}
					return successfulMapping(req), nil
				},
			}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{auto}})
			d := r.Demand{ID: "live", Endpoint: request().Endpoint, Content: true}
			d.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
			reconcile := func() time.Time {
				t.Helper()
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				for _, f := range a.Facts() {
					if f.Kind == "ipv6-pinhole" {
						return f.ExpiresAt
					}
				}
				return time.Time{}
			}
			reconcile()
			now = createdAt
			if got := reconcile(); got != expires {
				t.Fatal("initial pinhole expiry", got)
			}
			d.Direct, d.RetainLease = mode == "retain-only", mode == "retain-only"
			for second := 1; second <= 600; second++ {
				now = createdAt.Add(time.Duration(second) * time.Second)
				var want time.Time
				if now.Before(expires) {
					want = expires
				}
				if got := reconcile(); got != want {
					t.Fatalf("second %d: pinhole expires at %v, want %v", second, got, want)
				}
			}
			if creates != 1 || deletes != 0 || !slices.Equal(updates, []int{60, 62, 66, 74, 90, 110}) {
				t.Fatalf("creates=%d deletes=%d update times=%v", creates, deletes, updates)
			}
			// A real catalog change can authorize fresh discovery. Repeated
			// demand heartbeats and a retained direct path cannot.
			a.RefreshUnavailable([]r.GatewayNetwork{d.Endpoint.GatewayNetwork()})
			got := reconcile()
			a.Close(t.Context())
			if d.Direct {
				if !got.IsZero() || creates != 1 || deletes != 0 {
					t.Fatal("retain-only demand reused an expired token or created a new rule", got, creates, deletes)
				}
			} else if got != now.Add(r.DefaultLeaseTTL) || creates != 2 || deletes != 1 {
				t.Fatal("did not recover and clean up a fresh pinhole", got, creates, deletes)
			}
		})
	}
}
