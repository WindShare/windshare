package community

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
)

func TestPendingRelaysOnlyWaitForOriginalScopedChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scope := Scope{Origin: "https://front.example", Generation: 3}
		pool := &Pool{inflight: make(map[probeKey]*verification), peers: make(map[string]peer)}
		check := func(identity string, scope Scope, relay bool) *verification {
			key := probeKey{identity: identity, scope: scope, relay: relay, nodeKey: identity}
			job := &verification{key: key, probe: probe{done: make(chan struct{})}}
			pool.inflight[key] = job
			var entry peer
			entry.d.NodeKey = identity
			pool.peers[identity] = entry
			return job
		}
		slow := check("slow", scope, true)
		late := check("late", scope, true)
		check("other-origin", Scope{Origin: "https://other.example", Generation: 3}, true)
		check("old-network", Scope{Origin: scope.Origin, Generation: 2}, true)
		check("stun", scope, false)
		check("evicted", scope, true)
		delete(pool.peers, "evicted")
		pending := pool.PendingRelays(scope)
		unrelated := check("future", scope, true)
		finish := func(job *verification) {
			pool.mu.Lock()
			defer pool.mu.Unlock()
			job.cached = true
			close(job.done)
			close(pool.relayVerified)
			pool.relayVerified = nil
		}
		results := make(chan []string, 1)
		go func() { results <- pool.NextVerified(t.Context(), pending) }()
		synctest.Wait()
		finish(unrelated)
		synctest.Wait()
		select {
		case <-results:
			t.Fatal("unrelated proof advanced startup")
		default:
		}
		finish(late)
		if got := <-results; !slices.Equal(got, []string{"late"}) {
			t.Fatal(got)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go func() { results <- pool.NextVerified(ctx, pending) }()
		synctest.Wait()
		cancel()
		if got := <-results; len(got) != 0 {
			t.Fatal(got)
		}
		close(slow.done)
		if got := pool.NextVerified(t.Context(), pending); len(got) != 0 || len(pending) != 0 {
			t.Fatalf("failed check did not exhaust the race: %v, %v", got, pending)
		}
	})
}
