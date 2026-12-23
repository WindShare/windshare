package networkruntime

import (
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestSharePlanningSpreadsColdStartsAndReusesAdmission(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	directory, revisions := aliasRevisions(t, now)
	directory.Embedded = revisions[2]
	directory.RefreshMode = networkdirectory.RefreshManual
	clock := func() time.Time { return now }
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: &monitorSource{}, Now: clock})
	t.Cleanup(watcher.Close)
	r, err := New(&networkconfig.Config{Directory: directory, DisableCommunity: true},
		clock, "engine-a", diagnostics.Sink{}, watcher)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)

	// Race shares at a fixed time before any handshake completes.
	var plans [32]relayplan.Plan
	var workers sync.WaitGroup
	for i := range plans {
		workers.Go(func() {
			s, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
			if err != nil {
				t.Error(err)
				return
			}
			defer s.ReleaseAuthorization()
			plans[i] = s.Plan
		})
	}
	workers.Wait()
	seen := make(map[string]bool)
	sequences := make(map[uint64]bool)
	for _, p := range plans {
		seq := p.Decision.ShareSequence
		if seq == 0 || sequences[seq] || len(p.Network) == 0 {
			t.Fatalf("missing or duplicate share plan: %+v", p.Decision)
		}
		sequences[seq] = true
		seen[p.Network[0].Alias] = true
	}
	if len(seen) != 2 {
		t.Fatalf("one engine pinned cold shares to %v", seen)
	}
	winner := plans[0].Network[0]
	gen := r.generation()
	r.health.RecordAttempt(winner.Identity, gen, gen, now, relayset.Attempt{
		State: relayset.AttemptSucceeded, HandshakeDuration: time.Millisecond,
	})
	for range 8 {
		s, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
		if err != nil {
			t.Fatal(err)
		}
		s.ReleaseAuthorization()
		if got := s.Plan.Network[0]; got.Alias != winner.Alias || got.HistoryState() != "admitted" {
			t.Fatalf("lost recent admission for %q: %+v", winner.Alias, got)
		}
	}
}
