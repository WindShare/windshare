package community

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

func TestOriginRetryAfterBindsForegroundAndBackground(t *testing.T) {
	now := time.Now()
	var calls, descriptors atomic.Int32
	var live atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/ws" {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "3600")
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		descriptors.Add(1)
		_, _ = w.Write(live.Load().([]byte))
	}))
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	id := "wss://example.com:" + port + "/v2/ws"
	gossip := envelopeWithSeed(t, 8, id, serviceauthority.GossipDomain, now, 24*time.Hour, serviceauthority.RelayAnonymous)
	refresh := func() {
		live.Store([]byte(envelopeWithSeed(t, 8, id, serviceauthority.DescriptorDomain, now, 5*time.Minute, serviceauthority.RelayAnonymous)))
	}
	refresh()
	p := New("", insecureLocalPolicy(server).CommunityClient(), func() time.Time { return now }, diagnostics.Sink{})
	defer p.Close()
	if !p.accept(gossip, "seed") {
		t.Fatal("invalid gossip")
	}
	scope := Scope{Origin: "https://front.example", Generation: 1}
	if err := p.check(context.Background(), scope, id, 0, probeLaneBackground); err == nil {
		t.Fatal("expected HTTP throttle")
	}
	register := func() {
		t.Helper()
		if _, err := p.Registration(t.Context(), scope.Origin, id, func() uint64 { return scope.Generation }); err == nil {
			t.Fatal("unexpected registration")
		}
	}
	register()
	if attempted := p.warm(t.Context(), scope, 0, fanout, nil); len(attempted) != 0 || descriptors.Load() != 1 {
		t.Fatalf("an already fresh STUN proof consumed another warm slot: %v, descriptors = %d", attempted, descriptors.Load())
	}
	scope = Scope{Origin: "https://other.example", Generation: 2}
	now = now.Add(time.Hour - time.Nanosecond)
	refresh()
	register()
	p.warm(t.Context(), scope, 0, fanout, nil)
	if calls.Load() != 1 || descriptors.Load() != 2 {
		t.Fatalf("only STUN should refresh before the deadline, upgrades = %d, descriptors = %d", calls.Load(), descriptors.Load())
	}
	now = now.Add(time.Nanosecond)
	register()
	register()
	if calls.Load() != 3 {
		t.Fatalf("expired deadline or unhinted 429 blocked last-resort probes, upgrades = %d", calls.Load())
	}
}
