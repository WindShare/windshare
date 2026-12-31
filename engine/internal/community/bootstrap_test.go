package community

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

func roundPeer(id string, scope Scope, verified bool) peer {
	now := time.Now()
	until := now.Add(time.Hour)
	var entry peer
	entry.d.NodeKey, entry.d.RelayEndpoint = id, id
	entry.d.ExpiresAt = uint64(until.Unix())
	entry.d.PublicRelay, entry.d.Services.Relay = serviceauthority.RelayAnonymous, true
	if verified {
		entry.host = hostObservation{generation: scope.Generation, until: until}
		entry.verifyOrigin(scope.Origin, until, now)
	}
	return entry
}

func allRelays(peers []relayplan.Candidate) []relayplan.Candidate { return peers }

func TestStandbyReadsVerifiedCacheForCurrentScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scope := Scope{Origin: "https://front.example", Generation: 3}
		other := Scope{Origin: scope.Origin, Generation: 2}
		pool := &Pool{ctx: t.Context(), now: time.Now, seedPullBudget: defaultSeedPullBudget,
			peers:    map[string]peer{"old": roundPeer("old", other, true), "cold": roundPeer("cold", scope, false)},
			inflight: map[probeKey]*verification{{scope: other, relay: true}: {}, {scope: scope, relay: false}: {}}}
		start := time.Now()
		if got := pool.BeginDiscovery(scope).Lookup(t.Context(), nil, allRelays); len(got) != 0 || !time.Now().Equal(start) {
			t.Fatalf("unrelated work delayed standby lookup: %v after %v", got, time.Since(start))
		}
		pool.cycle = &refreshCycle{scope: scope}
		go func() {
			time.Sleep(time.Millisecond)
			pool.mu.Lock()
			defer pool.mu.Unlock()
			pool.peers["ready"] = roundPeer("ready", scope, true)
			pool.notifyDiscoveryLocked()
		}()
		got := pool.BeginDiscovery(scope).Lookup(t.Context(), nil, allRelays)
		if len(got) != 1 || got[0].Identity != "ready" || time.Since(start) != time.Millisecond {
			t.Fatalf("verified snapshot: %v after %v", got, time.Since(start))
		}
	})
}

type stalledProbeClient struct{ *publicdial.CommunityClient }

func (stalledProbeClient) DoObserved(req *http.Request) (*http.Response, publicdial.Peer, error) {
	<-req.Context().Done()
	return nil, publicdial.Peer{}, req.Context().Err()
}

func TestDiscoveryWaitsOnlyForEligibleRunningChecks(t *testing.T) {
	const budget = time.Second
	for _, tc := range []struct {
		name string
		want time.Duration
	}{
		{"original timeout", requestTimeout},
		{"queued", budget},
		{"ineligible", 0},
		{"caller canceled", 2 * budget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				scope := Scope{Origin: "https://front.example", Generation: 1}
				p := New("", stalledProbeClient{publicdial.Policy{}.CommunityClient()}, time.Now, diagnostics.Sink{})
				defer p.Close()
				p.seedPullBudget = budget
				const first, later = "wss://first.example/v2/ws", "wss://later.example/v2/ws"
				for _, id := range []string{first, later} {
					p.peers[id] = roundPeer(id, scope, false)
				}
				if tc.name == "queued" {
					for range cap(p.verifyProbes) {
						p.verifyProbes <- struct{}{}
					}
				}
				check, err := p.beginCheck(t.Context(), scope, first, 0, probeLaneForeground)
				if err != nil || check == nil {
					t.Fatalf("initial check: %v", err)
				}
				synctest.Wait()
				discovery := p.BeginDiscovery(scope)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				eligible := allRelays
				switch tc.name {
				case "original timeout":
					// This check starts before the cutoff and shares the same
					// scope, but a different share requested it after planning.
					go func() {
						time.Sleep(budget / 2)
						_, _ = p.beginCheck(t.Context(), scope, later, 0, probeLaneForeground)
					}()
				case "caller canceled":
					time.AfterFunc(2*budget, cancel)
				case "ineligible":
					eligible = func([]relayplan.Candidate) []relayplan.Candidate { return nil }
				}
				start := time.Now()
				got := discovery.Lookup(ctx, nil, eligible)
				if len(got) > 0 || time.Since(start) != tc.want {
					t.Fatalf("got=%v elapsed=%v want=%v", got, time.Since(start), tc.want)
				}
				if tc.name == "caller canceled" {
					select {
					case <-check.done:
						t.Fatal("canceling one share canceled the shared verification")
					default:
					}
				}
			})
		})
	}
}
