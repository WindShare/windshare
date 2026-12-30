package community

import (
	"context"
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

func TestRelayRoundEndsWithCapturedRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scope := Scope{Origin: "https://front.example", Generation: 3}
		cycle := &refreshCycle{scope: scope}
		pool := &Pool{ctx: t.Context(), now: time.Now, cycle: cycle, peers: make(map[string]peer)}
		round := pool.BeginRelayRound(scope)
		add := func(cycle *refreshCycle, id string) {
			job := &verification{key: probeKey{scope: scope, identity: id, nodeKey: id, relay: true},
				probe: probe{done: make(chan struct{})}, cached: true}
			close(job.done)
			pool.peers[id] = roundPeer(id, scope, true)
			cycle.relays = append(cycle.relays, job)
		}
		const delay = 300 * time.Millisecond
		start := time.Now()
		go func() {
			time.Sleep(delay)
			pool.mu.Lock()
			defer pool.mu.Unlock()
			add(cycle, "second seed")
			// A new refresh can start before a woken sender gets the lock.
			pool.cycle = &refreshCycle{scope: scope}
			add(pool.cycle, "next refresh")
			pool.notifyDiscoveryLocked()
		}()
		var batches int
		for peers := range round.Standbys(t.Context(), allRelays) {
			batches++
			if batches == 1 && (len(peers) != 0 || time.Since(start) != 0) {
				t.Fatalf("snapshot waited for a seed: %v", peers)
			}
			if batches == 2 && (len(peers) != 1 || peers[0].Identity != "second seed") {
				t.Fatalf("wrong refresh: %v", peers)
			}
		}
		if batches != 2 || time.Since(start) != delay {
			t.Fatalf("batches=%d elapsed=%s", batches, time.Since(start))
		}
	})
}

func TestPendingRelaysOnlyWaitForOriginalScopedChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scope := Scope{Origin: "https://front.example", Generation: 3}
		pool := &Pool{ctx: t.Context(), now: time.Now, inflight: make(map[probeKey]*verification), peers: make(map[string]peer)}
		check := func(identity string, scope Scope, relay bool) *verification {
			key := probeKey{identity: identity, scope: scope, relay: relay, nodeKey: identity}
			job := &verification{key: key, probe: probe{done: make(chan struct{})}}
			pool.inflight[key] = job
			pool.peers[identity] = roundPeer(identity, scope, false)
			return job
		}
		slow := check("slow", scope, true)
		late := check("late", scope, true)
		check("other-origin", Scope{Origin: "https://other.example", Generation: 3}, true)
		check("old-network", Scope{Origin: scope.Origin, Generation: 2}, true)
		check("stun", scope, false)
		check("evicted", scope, true)
		delete(pool.peers, "evicted")
		round := pool.BeginRelayRound(scope)
		unrelated := check("future", scope, true)
		finish := func(job *verification) {
			pool.mu.Lock()
			defer pool.mu.Unlock()
			job.cached = true
			pool.peers[job.key.identity] = roundPeer(job.key.identity, scope, true)
			close(job.done)
			pool.notifyDiscoveryLocked()
		}
		results := make(chan string, 1)
		run := func(ctx context.Context) {
			for peers := range round.Standbys(ctx, allRelays) {
				for _, peer := range peers {
					results <- peer.Identity
				}
			}
			results <- "done"
		}
		ctx, cancel := context.WithCancel(t.Context())
		go run(ctx)
		synctest.Wait()
		finish(unrelated)
		synctest.Wait()
		select {
		case <-results:
			t.Fatal("unrelated proof advanced startup")
		default:
		}
		finish(late)
		if got := <-results; got != "late" {
			t.Fatal(got)
		}
		synctest.Wait()
		cancel()
		if got := <-results; got != "done" {
			t.Fatal(got)
		}
		close(slow.done)
		run(t.Context())
		if got := <-results; got != "done" || round.Pending() {
			t.Fatalf("failed check did not exhaust the race: %v, %+v", got, round)
		}
	})
}
