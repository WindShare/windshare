package networkstate_test

import (
	"testing"

	"github.com/windshare/windshare/connectivity/networkstate"
)

func TestDarwinDirectFollowsSelectedHalf(t *testing.T) {
	const (
		a     = "192.168.1.1"
		b     = "192.168.1.2"
		c     = "192.168.1.3"
		lower = "8.8.8.8"
		upper = "203.0.113.5"
	)
	for _, tc := range []struct {
		name, remote, nextLower, fallback string
		keep                              bool
	}{
		{"gateway replaced", lower, c, "", false},
		{"gateway withdrawn", lower, "", "", false},
		{"other half withdrawn", upper, "", "", true},
		{"other half falls back to default", upper, "", c, true},
		{"selected half falls back to default", lower, "", c, false},
		{"selected half returns to same hop", lower, "", a, true},
		{"local neighbor", "192.168.1.10", c, "", true},
		{"unknown destination", "host.local", c, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectFixture(t, networkstate.DarwinSplitRoutes(a, b, tc.fallback))
			f.selectPeer(tc.remote)
			f.checkRedirect(t, networkstate.DarwinSplitRoutes(tc.nextLower, b, tc.fallback), tc.keep)
		})
	}
}
