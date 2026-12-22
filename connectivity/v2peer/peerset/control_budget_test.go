package peerset

import (
	"context"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
)

func TestRepeatedMappingAndRemoteNetworkNoticesSpendOnlyCurrentWave(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	native := newTestNative(t, nativepeer.Config{Monitor: networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond), Now: clock.Now, Reachability: reachability.New(reachability.Config{Now: clock.Now})})
	defer native.Close(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := &Path{owner: owner, slot: testPeerSlot(t), config: PathConfig{Native: native, WavePolicy: WaveSinglePerNetwork}, key: pathKey{path: v2signal.PeerPathID{3}}, ctx: ctx, cancel: cancel, demand: ContentDemand, wake: make(chan struct{}, 1), resourceChanges: make(chan struct{}, 1)}
	wave := &peerWave{path: path, started: clock.Now()}
	started := wave.started
	for attempt := range AttemptsPerWave {
		if attempt > 0 {
			for range 12 {
				path.handleNativeChange(ctx, nativepeer.Change{RemoteMappingReady: true, RemoteNetworkChanged: true})
			}
			if result, _, _, interrupted := path.activeInterruption(); interrupted {
				t.Fatalf("remote notice interrupted live ICE: %+v", result)
			}
		}
		opportunity, outcome := wave.prepareOpportunity()
		if outcome != nil || opportunity == nil {
			t.Fatal(opportunity, outcome)
		}
		wave.attempts++
		wave.opportunities++
		wave.hasStarted = true
		opportunity.refund(0)
		if wave.started != started {
			t.Fatal("control reset original wave")
		}
		clock.advance(time.Second)
	}
	if !wave.exhausted(clock.Now(), path.minimumOpportunity()) {
		t.Fatal("notices enlarged attempt allowance")
	}
	if _, stop := path.waitNextWave(wave); stop == nil || stop.Cause != ErrWaveExhausted {
		t.Fatal("p2p-only control created a second wave", stop)
	}
	owner.config.Budget.mu.Lock()
	remaining := owner.config.Budget.attempts
	owner.config.Budget.mu.Unlock()
	if remaining >= 6 || remaining < 5 {
		t.Fatal("mapping opportunity escaped intent accounting", remaining)
	}
}
func TestExpiredPrewarmDormantOwnerTakesContentWithoutAnotherSpeculativeAttempt(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	lanes := newTestLaneOwner()
	attempts := make(chan *fakeAttempt, 3)
	path, err := owner.Open(context.Background(), PathConfig{Demand: BrowseDemand, Content: lanes, Start: func(context.Context, v2signal.Binding) (Attempt, error) {
		a := newAttempt()
		attempts <- a
		return a, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer path.Close()
	first := receive(t, attempts)
	nextTimer(t, clock, DefaultAttemptBudget)
	first.admit()
	receive(t, path.Ready())
	lane, ok := path.Lane()
	if !ok {
		t.Fatal("prewarm lane unavailable")
	}
	laneDone, _ := lanes.UsableLaneDone(lane)
	retention := nextTimer(t, clock, PrewarmRetention)
	clock.advance(PrewarmRetention)
	retention.fire(clock.Now())
	receive(t, laneDone)
	select {
	case <-attempts:
		t.Fatal("browse retried")
	default:
	}
	if err := path.SetDemand(ContentDemand); err != nil {
		t.Fatal(err)
	}
	second := receive(t, attempts)
	if second == first {
		t.Fatal("expired provider reused")
	}
	nextTimer(t, clock, DefaultAttemptBudget)
	owner.config.Budget.mu.Lock()
	remaining := owner.config.Budget.attempts
	owner.config.Budget.mu.Unlock()
	if remaining >= 7 {
		t.Fatal("content takeover replenished intent attempt budget", remaining)
	}
}
