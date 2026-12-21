package gateway

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestInvalidLeaseNeverIssuesDeletion(t *testing.T) {
	server := netip.MustParseAddrPort("192.168.1.1:5351")
	unexpected := func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
		t.Fatalf("invalid lease reached gateway: %x", body)
		return nil, nil
	}
	for _, tc := range []struct {
		gateway r.Gateway
		token   any
	}{
		{&PCP{Egress: "7", Server: server, Exchange: unexpected}, pcpToken{}},
		{&NATPMP{Egress: "7", Server: server, Exchange: unexpected}, pmpToken{}},
	} {
		gateway := tc.gateway
		req := request()
		for _, lifetime := range []time.Duration{-time.Second, 0, time.Second - time.Nanosecond, (math.MaxUint32 + 1) * time.Second} {
			req.Lifetime = lifetime
			if err := gateway.Create(t.Context(), req).Err; !errors.Is(err, r.ErrInvalid) {
				t.Fatalf("%T Create(%v): %v", gateway, lifetime, err)
			}
			if err := gateway.Renew(t.Context(), req, r.Lease{Token: tc.token}).Err; !errors.Is(err, r.ErrInvalid) {
				t.Fatalf("%T Renew(%v): %v", gateway, lifetime, err)
			}
		}
	}
}
