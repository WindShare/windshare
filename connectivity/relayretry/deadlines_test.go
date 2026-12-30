package relayretry

import (
	"sync"
	"testing"
	"time"
)

func TestConcurrentDeadlinesAreIndependentAndNeverShortened(t *testing.T) {
	now := time.Now()
	var d Deadlines
	const a, b = "wss://relay.example/a/v2/ws", "wss://relay.example/b/v2/ws"
	if d.Extend("", now, now.Add(time.Hour)) || d.Extend(a, now, now) {
		t.Fatal("missing identity or expired deadline accepted")
	}
	var workers sync.WaitGroup
	for i := range 8 {
		workers.Go(func() {
			d.Extend(a, now, now.Add(time.Hour-time.Duration(i)))
			d.Snapshot(now)
		})
	}
	workers.Wait()
	if d.Extend(a, now, now.Add(time.Minute)) || !d.Extend(b, now, now.Add(time.Minute)) {
		t.Fatal("overlapping deadlines merged incorrectly")
	}
	snapshot := d.Snapshot(now)
	delete(snapshot, a)
	if !d.Until(a, now).Equal(now.Add(time.Hour)) || !d.Until(b, now.Add(time.Minute)).IsZero() {
		t.Fatal("plan changed runtime state or expired deadline survived")
	}
	if len(d.Snapshot(now.Add(time.Minute))) != 1 || len(d.Snapshot(now.Add(time.Hour))) != 0 || len(d.active) != 0 {
		t.Fatal("deadlines did not expire independently")
	}
}
