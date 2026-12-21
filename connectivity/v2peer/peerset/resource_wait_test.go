package peerset

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestResourceDeferralsPreserveNegotiationAllowanceButNotWaveDeadline(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	path := &Path{owner: owner, slot: testPeerSlot(t), ctx: t.Context(), key: pathKey{path: v2signal.PeerPathID{1}}, config: PathConfig{StopAfterWave: true}, demand: ContentDemand, wake: make(chan struct{}, 1), resourceChanges: make(chan struct{}, 1)}
	wave := recoveryWave{started: clock.Now()}
	started := wave.started
	for range AttemptsPerWave + 1 {
		opportunity, stop := path.prepareOpportunity(&wave)
		if stop != nil || opportunity == nil {
			t.Fatal("busy peer exhausted negotiation allowance", stop)
		}
		wave.attempts++
		wave.opportunities++
		opportunity.refund(0)
		settled := make(chan *Result, 1)
		go func() {
			settled <- path.afterAttempt(&wave, Result{Scope: protocolsession.PeerFailureResourceDeferred}, attemptStarted)
		}()
		timer := nextTimer(t, clock, ResourceRetryDelay)
		clock.advance(ResourceRetryDelay)
		timer.fire(clock.Now())
		if stop := receive(t, settled); stop != nil {
			t.Fatal(stop)
		}
		if wave.attempts != 0 || wave.started != started {
			t.Fatal("deferral reset wave or spent ICE", wave)
		}
	}
	owner.config.Budget.mu.Lock()
	remaining := owner.config.Budget.attempts
	owner.config.Budget.mu.Unlock()
	if remaining != AttemptsPerWindow {
		t.Fatal("deferral charged receive budget", remaining)
	}
	clock.advance(WaveBudget)
	if !wave.exhausted(clock.Now(), path.minimumOpportunity()) {
		t.Fatal("busy peer removed deadline")
	}
	if stop := path.nextWave(&wave); stop == nil || stop.Cause != ErrWaveExhausted {
		t.Fatal(stop)
	}
}

func TestResourceRetryRemainsCancelable(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	ctx, cancel := context.WithCancel(t.Context())
	path := &Path{owner: owner, slot: testPeerSlot(t), ctx: ctx, demand: ContentDemand, wake: make(chan struct{}, 1), resourceChanges: make(chan struct{}, 1)}
	wave := recoveryWave{started: clock.Now(), attempts: 1, opportunities: 1}
	done := make(chan *Result, 1)
	go func() {
		done <- path.afterAttempt(&wave, Result{Scope: protocolsession.PeerFailureResourceDeferred}, attemptStarted)
	}()
	nextTimer(t, clock, time.Second)
	cancel()
	if stop := receive(t, done); stop == nil || !stop.Stopped {
		t.Fatal(stop)
	}
}

func TestMappingNoticeOnlyShortensConnectivityWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newClock()
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{owner: owner, ctx: t.Context(), demand: ContentDemand, wake: make(chan struct{}, 1)}
		done := make(chan bool, 1)
		notice := nativepeer.Change{Remote: true, MappingReady: true}
		go func() { done <- path.wait(RefillWindow, waitForBudget) }()
		refill := nextTimer(t, clock, RefillWindow)
		path.handleNativeChange(t.Context(), notice)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("mapping notice refilled a spent wave")
		default:
		}
		clock.advance(RefillWindow)
		refill.fire(clock.Now())
		if !receive(t, done) || !path.consumeMapping() {
			t.Fatal("budget wait swallowed mapping notice")
		}
		go func() { done <- path.wait(MappingOpportunityDelay, waitForConnectivity) }()
		nextTimer(t, clock, MappingOpportunityDelay)
		path.handleNativeChange(t.Context(), notice)
		if !receive(t, done) || !path.consumeMapping() {
			t.Fatal("late mapping did not wake the reserved opportunity")
		}
	})
}

func TestNextWaveDiscardsStaleMappingNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newClock()
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{owner: owner, ctx: t.Context(), demand: ContentDemand, wake: make(chan struct{}, 1), resourceChanges: make(chan struct{}, 1)}
		wave := recoveryWave{started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
		done := make(chan *Result, 1)
		go func() { done <- path.nextWave(&wave) }()
		refill := nextTimer(t, clock, RefillWindow)
		path.handleNativeChange(t.Context(), nativepeer.Change{Remote: true, MappingReady: true})
		synctest.Wait()
		clock.advance(RefillWindow)
		refill.fire(clock.Now())
		if stop := receive(t, done); stop != nil {
			t.Fatalf("nextWave stopped unexpectedly: %+v", stop)
		}
		if path.mappingReady() {
			t.Fatal("stale mapping notice survived RefillWindow into fresh wave")
		}
	})
}

func TestRemoteNetworkChangeWakesNextWaveWithoutBypassingBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newClock()
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{
			owner:           owner,
			ctx:             t.Context(),
			demand:          ContentDemand,
			wake:            make(chan struct{}, 1),
			resourceChanges: make(chan struct{}, 1),
		}
		remoteChange := nativepeer.Change{Remote: true, RemoteNetworkChanged: true}

		// RemoteNetworkChanged must not bypass token-bucket refill or resource backpressure.
		waitDone := make(chan bool, 1)
		go func() { waitDone <- path.wait(RefillWindow, waitForBudget) }()
		budgetTimer := nextTimer(t, clock, RefillWindow)
		path.handleNativeChange(t.Context(), remoteChange)
		synctest.Wait()
		select {
		case <-waitDone:
			t.Fatal("remote network change bypassed waitForBudget")
		default:
		}
		clock.advance(RefillWindow)
		budgetTimer.fire(clock.Now())
		if !receive(t, waitDone) || !path.consumeRemoteNetwork() {
			t.Fatal("budget wait swallowed remote network change")
		}

		// MappingReady still cannot break nextWave, while RemoteNetworkChanged wakes it
		// and clears both pending hints before the fresh wave starts.
		wave := recoveryWave{started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
		nextDone := make(chan *Result, 1)
		go func() { nextDone <- path.nextWave(&wave) }()
		nextTimer(t, clock, RefillWindow)
		path.handleNativeChange(t.Context(), nativepeer.Change{Remote: true, MappingReady: true})
		synctest.Wait()
		select {
		case stop := <-nextDone:
			t.Fatalf("mapping notice broke nextWave sleep: %+v", stop)
		default:
		}
		clock.advance(5 * time.Second)
		path.handleNativeChange(t.Context(), remoteChange)
		if stop := receive(t, nextDone); stop != nil {
			t.Fatalf("nextWave stopped unexpectedly: %+v", stop)
		}
		if path.hasConnectivityHint() || path.consumeRestart() != nil {
			t.Fatal("nextWave wake leaked stale connectivity hint or restart cause")
		}
		if wave.attempts != 0 || wave.started != clock.Now() {
			t.Fatalf("nextWave did not start a fresh wave: %+v", wave)
		}

		// A RemoteNetworkChanged received during the final attempt or backoff drains
		// p.wake before nextWave; entering nextWave must consume it instead of sleeping RefillWindow.
		path.handleNativeChange(t.Context(), nativepeer.Change{Remote: true, MappingReady: true})
		path.handleNativeChange(t.Context(), remoteChange)
		<-path.wake
		wave = recoveryWave{started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
		clock.advance(time.Second)
		if stop := path.nextWave(&wave); stop != nil {
			t.Fatalf("pre-pending remote network change did not wake nextWave: %+v", stop)
		}
		select {
		case timer := <-clock.timers:
			t.Fatalf("nextWave armed %s timer despite pending remote network change", timer.duration)
		default:
		}
		if path.hasConnectivityHint() {
			t.Fatal("nextWave leaked stale hints after immediate remote-network wake")
		}

		// Within a wave, RemoteNetworkChanged still shortens connectivity waits.
		go func() { waitDone <- path.wait(MappingOpportunityDelay, waitForConnectivity) }()
		nextTimer(t, clock, MappingOpportunityDelay)
		path.handleNativeChange(t.Context(), remoteChange)
		if !receive(t, waitDone) || !path.consumeConnectivityHint() {
			t.Fatal("remote network change did not wake connectivity wait")
		}
	})
}
