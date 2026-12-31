package community

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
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
		if got := pool.Discover(t.Context(), scope, nil, allRelays); len(got) != 0 || !time.Now().Equal(start) {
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
		got := pool.Discover(t.Context(), scope, nil, allRelays)
		if len(got) != 1 || got[0].Identity != "ready" || time.Since(start) != time.Millisecond {
			t.Fatalf("verified snapshot: %v after %v", got, time.Since(start))
		}
	})
}
