package gateway

import (
	"context"
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestDatagramRenewalExplicitLossAndTransientRetention(t *testing.T) {
	for _, protocol := range []string{"PCP", "NAT-PMP"} {
		for _, mode := range []string{"zero-lifetime", "invalid-lifetime", "timeout"} {
			t.Run(protocol+"/"+mode, func(t *testing.T) {
				renewing, deletes := false, 0
				exchange := func(ctx context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					if len(body) == 2 {
						return pmpResponse(body), nil
					}
					response := pcpResponse
					requestOffset, responseOffset := 4, 4
					if protocol == "NAT-PMP" {
						response = pmpResponse
						requestOffset, responseOffset = 8, 12
					}
					reply := response(body)
					if binary.BigEndian.Uint32(body[requestOffset:requestOffset+4]) == 0 {
						deletes++
						if ctx.Err() != nil {
							t.Error("cleanup inherited canceled context")
						}
						return reply, nil
					}
					if renewing {
						switch mode {
						case "timeout":
							return nil, context.DeadlineExceeded
						case "zero-lifetime":
							binary.BigEndian.PutUint32(reply[responseOffset:responseOffset+4], 0)
						case "invalid-lifetime":
							binary.BigEndian.PutUint32(reply[responseOffset:responseOffset+4], 121)
						}
					}
					return reply, nil
				}
				var client r.Gateway = &PCP{Egress: "7", Server: netip.MustParseAddrPort("192.168.1.1:5351"), Exchange: exchange}
				if protocol == "NAT-PMP" {
					client = &NATPMP{Egress: "7", Server: netip.MustParseAddrPort("192.168.1.1:5351"), Exchange: exchange}
				}
				now := time.Unix(100, 0)
				a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
				defer a.Close(context.Background())
				d := r.Demand{ID: "path", Endpoint: request().Endpoint, Until: now.Add(time.Minute), Content: true}
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(context.Background(), nil)
				now = now.Add(r.DefaultHeadStart)
				a.Reconcile(context.Background(), nil)
				if len(a.Facts()) != 1 {
					t.Fatal("initial mapping not published")
				}
				now = now.Add(time.Minute)
				d.Until = now.Add(time.Minute)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				renewing = true
				a.Reconcile(context.Background(), nil)
				wantFacts, wantDeletes := 0, 0
				if mode == "timeout" {
					wantFacts = 1
				}
				if mode == "invalid-lifetime" {
					wantDeletes = 1
				}
				if len(a.Facts()) != wantFacts || deletes != wantDeletes {
					t.Fatalf("facts=%d deletes=%d", len(a.Facts()), deletes)
				}
				if mode == "timeout" {
					// A later MAP can recover even after the original term lapses.
					now = now.Add(r.DefaultLeaseTTL / 2)
					d.Until = now.Add(r.DefaultDemandTTL)
					if err := a.SetDemand(d); err != nil {
						t.Fatal(err)
					}
					renewing = false
					a.Reconcile(t.Context(), nil)
					if facts := a.Facts(); len(facts) != 1 || facts[0].ExpiresAt != now.Add(r.DefaultLeaseTTL) {
						t.Fatal("transient failure blocked datagram recovery", facts)
					}
				}
			})
		}
	}
}
