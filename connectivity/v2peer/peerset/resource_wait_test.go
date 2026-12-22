package peerset

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
	diag "github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestResourceDeferralsPreserveNegotiationAllowanceButNotWaveDeadline(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	path := &Path{owner: owner, slot: testPeerSlot(t), ctx: t.Context(), key: pathKey{path: v2signal.PeerPathID{1}}, config: PathConfig{WavePolicy: WaveSinglePerNetwork}, demand: ContentDemand, wake: make(chan struct{}, 1), resourceChanges: make(chan struct{}, 1)}
	wave := &peerWave{path: path, started: clock.Now()}
	started := wave.started
	for range AttemptsPerWave + 1 {
		opportunity, outcome := wave.prepareOpportunity()
		if outcome != nil || opportunity == nil {
			t.Fatal("busy peer exhausted negotiation allowance", outcome)
		}
		wave.attempts++
		wave.opportunities++
		opportunity.refund(0)
		settled := make(chan *waveOutcome, 1)
		go func() {
			settled <- wave.afterAttempt(attemptExecution{
				result:   Result{Scope: protocolsession.PeerFailureResourceDeferred},
				progress: attemptStarted,
			})
		}()
		timer := nextTimer(t, clock, ResourceRetryDelay)
		clock.advance(ResourceRetryDelay)
		timer.fire(clock.Now())
		if outcome := receive(t, settled); outcome != nil {
			t.Fatal(outcome)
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
	if _, stop := path.waitNextWave(wave); stop == nil || stop.Cause != ErrWaveExhausted {
		t.Fatal(stop)
	}
}

func TestResourceRetryRemainsCancelable(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	ctx, cancel := context.WithCancel(t.Context())
	path := &Path{owner: owner, slot: testPeerSlot(t), ctx: ctx, demand: ContentDemand, wake: make(chan struct{}, 1), resourceChanges: make(chan struct{}, 1)}
	wave := &peerWave{path: path, started: clock.Now(), attempts: 1, opportunities: 1}
	done := make(chan *waveOutcome, 1)
	go func() {
		done <- wave.afterAttempt(attemptExecution{
			result:   Result{Scope: protocolsession.PeerFailureResourceDeferred},
			progress: attemptStarted,
		})
	}()
	nextTimer(t, clock, time.Second)
	cancel()
	if outcome := receive(t, done); outcome == nil || outcome.kind != waveStopped || !outcome.result.Stopped {
		t.Fatal(outcome)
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
		notice := nativepeer.Change{RemoteMappingReady: true}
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
		if !receive(t, done) {
			t.Fatal("budget wait did not complete")
		}
		if hints := takePendingHints(path); !hints.mappingReady() || hints.networkChanged() {
			t.Fatalf("budget wait hint state = %+v, want mapping only", hints)
		}
		go func() { done <- path.wait(MappingOpportunityDelay, waitForConnectivity) }()
		nextTimer(t, clock, MappingOpportunityDelay)
		path.handleNativeChange(t.Context(), notice)
		if !receive(t, done) {
			t.Fatal("late mapping did not wake the reserved opportunity")
		}
		if hints := takePendingHints(path); !hints.mappingReady() || hints.networkChanged() {
			t.Fatalf("connectivity wait hint state = %+v, want mapping only", hints)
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
		wave := &peerWave{path: path, started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
		done := make(chan *Result, 1)
		go func() {
			_, stop := path.waitNextWave(wave)
			done <- stop
		}()
		refill := nextTimer(t, clock, RefillWindow)
		path.handleNativeChange(t.Context(), nativepeer.Change{RemoteMappingReady: true})
		synctest.Wait()
		clock.advance(RefillWindow)
		refill.fire(clock.Now())
		if stop := receive(t, done); stop != nil {
			t.Fatalf("waitNextWave stopped unexpectedly: %+v", stop)
		}
		if hints := pendingHints(path); hints.any() {
			t.Fatalf("stale hints survived RefillWindow into fresh wave: %+v", hints)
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
		remoteChange := nativepeer.Change{RemoteNetworkChanged: true}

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
		if !receive(t, waitDone) {
			t.Fatal("budget wait did not complete")
		}
		if hints := takePendingHints(path); !hints.remoteNetwork || hints.mappingReady() || hints.localNetwork {
			t.Fatalf("budget wait hint state = %+v, want remoteNetwork only", hints)
		}

		// MappingReady still cannot break waitNextWave, while RemoteNetworkChanged wakes it
		// and clears both pending hints before the fresh wave starts.
		wave := &peerWave{path: path, started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
		type nextResult struct {
			wave *peerWave
			stop *Result
		}
		nextDone := make(chan nextResult, 1)
		go func() {
			next, stop := path.waitNextWave(wave)
			nextDone <- nextResult{wave: next, stop: stop}
		}()
		nextTimer(t, clock, RefillWindow)
		path.handleNativeChange(t.Context(), nativepeer.Change{RemoteMappingReady: true})
		synctest.Wait()
		select {
		case got := <-nextDone:
			t.Fatalf("mapping notice broke waitNextWave sleep: %+v", got.stop)
		default:
		}
		clock.advance(5 * time.Second)
		path.handleNativeChange(t.Context(), remoteChange)
		gotNext := receive(t, nextDone)
		if gotNext.stop != nil {
			t.Fatalf("waitNextWave stopped unexpectedly: %+v", gotNext.stop)
		}
		if path.hasConnectivityHint() {
			t.Fatal("waitNextWave wake leaked stale connectivity hint")
		}
		if result, _, _, interrupted := path.activeInterruption(); interrupted {
			t.Fatalf("waitNextWave wake left unexpected active interruption: %+v", result)
		}
		if gotNext.wave == nil || gotNext.wave.attempts != 0 || gotNext.wave.started != clock.Now() {
			t.Fatalf("waitNextWave did not start a fresh wave: %+v", gotNext.wave)
		}

		// A RemoteNetworkChanged received during the final attempt or backoff drains
		// p.wake before waitNextWave; entering waitNextWave must consume it instead of sleeping RefillWindow.
		path.handleNativeChange(t.Context(), nativepeer.Change{RemoteMappingReady: true})
		path.handleNativeChange(t.Context(), remoteChange)
		<-path.wake
		wave = &peerWave{path: path, started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
		clock.advance(time.Second)
		if _, stop := path.waitNextWave(wave); stop != nil {
			t.Fatalf("pre-pending remote network change did not wake waitNextWave: %+v", stop)
		}
		select {
		case timer := <-clock.timers:
			t.Fatalf("waitNextWave armed %s timer despite pending remote network change", timer.duration)
		default:
		}
		if path.hasConnectivityHint() {
			t.Fatal("waitNextWave leaked stale hints after immediate remote-network wake")
		}

		// Within a wave, RemoteNetworkChanged still shortens connectivity waits.
		go func() { waitDone <- path.wait(MappingOpportunityDelay, waitForConnectivity) }()
		nextTimer(t, clock, MappingOpportunityDelay)
		path.handleNativeChange(t.Context(), remoteChange)
		if !receive(t, waitDone) || !takePendingHints(path).remoteNetwork {
			t.Fatal("remote network change did not wake connectivity wait")
		}
	})
}

type stubMappedGateway struct{}

func (stubMappedGateway) Create(_ context.Context, _ reachability.Request) reachability.LeaseResult {
	return reachability.Granted(reachability.Lease{
		External:   netip.MustParseAddrPort("8.8.8.8:4242"),
		Lifetime:   time.Minute,
		GatewayID:  "stub",
		ResourceID: "mapping",
		Kind:       "pcp",
	})
}

func (g stubMappedGateway) Renew(ctx context.Context, req reachability.Request, _ reachability.Lease) reachability.LeaseResult {
	return g.Create(ctx, req)
}

func (stubMappedGateway) Delete(context.Context, reachability.Request, reachability.Lease) error {
	return nil
}

type mutableNetworkSource struct {
	mu    sync.Mutex
	state networkstate.State
}

func (m *mutableNetworkSource) Snapshot(context.Context) (networkstate.State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, nil
}

func encodePathControl(t *testing.T, pathID v2signal.PeerPathID, seq uint64, kind protocolsession.PeerPathControlKind) []byte {
	t.Helper()
	body, err := protocolsession.EncodePeerPathControl(protocolsession.PeerPathControl{
		PeerPathID:          [16]byte(pathID),
		NetworkGenerationID: [16]byte{2},
		ControlSequence:     seq,
		Kind:                kind,
		ValidFor:            time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCoalescedNativeChangesPreserveRemoteAndLocalNetworkTransitions(t *testing.T) {
	sessionID := protocolsession.ProtocolSessionID{11}
	pathID := v2signal.PeerPathID{22}

	t.Run("remote network change survives remote mapping ready without echo", func(t *testing.T) {
		clock := newClock()
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
		})
		defer native.Close(context.Background())

		controls := &fakePathControls{sent: make(chan []byte, 4)}
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		changes, err := native.SetDemand([16]byte(sessionID), pathID, true, false)
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{
			owner:           owner,
			key:             pathKey{session: sessionID, path: pathID},
			ctx:             t.Context(),
			demand:          ContentDemand,
			resourceActive:  true,
			config:          PathConfig{Native: native, Controls: controls},
			wake:            make(chan struct{}, 1),
			resourceChanges: make(chan struct{}, 1),
		}

		// Queue both remote notices into the single-slot mailbox before draining.
		if _, ok := native.ApplyControl([16]byte(sessionID), encodePathControl(t, pathID, 1, protocolsession.PeerPathNetworkChanged)); !ok {
			t.Fatal("PeerPathNetworkChanged rejected")
		}
		if _, ok := native.ApplyControl([16]byte(sessionID), encodePathControl(t, pathID, 2, protocolsession.PeerPathMappingReady)); !ok {
			t.Fatal("PeerPathMappingReady rejected")
		}
		path.handleNativeChange(t.Context(), <-changes)
		<-path.wake

		wave := &peerWave{path: path, started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
		clock.advance(time.Second)
		if _, stop := path.waitNextWave(wave); stop != nil {
			t.Fatalf("coalesced remote network change did not wake waitNextWave: %+v", stop)
		}
		select {
		case timer := <-clock.timers:
			t.Fatalf("waitNextWave armed %s timer after coalesced remote network change", timer.duration)
		default:
		}
		select {
		case body := <-controls.sent:
			t.Fatalf("remote mapping notice was echoed back: %x", body)
		default:
		}
	})

	t.Run("remote network change survives local mapping ready and emits local mapping", func(t *testing.T) {
		clock := newClock()
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now, Gateways: []reachability.Gateway{stubMappedGateway{}}}),
			Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				return nil, errors.New("capture")
			},
		})
		defer native.Close(context.Background())

		controls := &fakePathControls{sent: make(chan []byte, 4)}
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		changes, err := native.SetDemand([16]byte(sessionID), pathID, true, false)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
			ProtocolSessionID: [16]byte(sessionID),
			Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
		})
		native.Maintain(t.Context())
		clock.advance(reachability.DefaultHeadStart)

		path := &Path{
			owner:             owner,
			key:               pathKey{session: sessionID, path: pathID},
			ctx:               t.Context(),
			demand:            ContentDemand,
			resourceActive:    true,
			networkGeneration: 1,
			activeGeneration:  1,
			config:            PathConfig{Native: native, Controls: controls},
			wake:              make(chan struct{}, 1),
			resourceChanges:   make(chan struct{}, 1),
		}

		// RemoteNetworkChanged arrives first, then local mapping finishes before drain.
		if _, ok := native.ApplyControl([16]byte(sessionID), encodePathControl(t, pathID, 1, protocolsession.PeerPathNetworkChanged)); !ok {
			t.Fatal("PeerPathNetworkChanged rejected")
		}
		native.Maintain(t.Context())

		path.handleNativeChange(t.Context(), <-changes)
		<-path.wake

		wave := &peerWave{path: path, started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
		clock.advance(time.Second)
		if _, stop := path.waitNextWave(wave); stop != nil {
			t.Fatalf("coalesced remote network change + local mapping did not wake waitNextWave: %+v", stop)
		}
		select {
		case timer := <-clock.timers:
			t.Fatalf("waitNextWave armed %s timer despite pending remote network change", timer.duration)
		default:
		}
		control, err := protocolsession.DecodePeerPathControl(receive(t, controls.sent))
		if err != nil || control.Kind != protocolsession.PeerPathMappingReady {
			t.Fatalf("local mapping notice = (%+v, %v), want PeerPathMappingReady", control, err)
		}
	})

	t.Run("local network change survives remote mapping ready without echo", func(t *testing.T) {
		clock := newClock()
		source := &mutableNetworkSource{
			state: networkstate.State{
				Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
			},
		}
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(source, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				return nil, errors.New("capture")
			},
		})
		defer native.Close(context.Background())

		controls := &fakePathControls{sent: make(chan []byte, 4)}
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		changes, err := native.SetDemand([16]byte(sessionID), pathID, true, false)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
			ProtocolSessionID: [16]byte(sessionID),
			Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
		})
		path := &Path{
			owner:             owner,
			key:               pathKey{session: sessionID, path: pathID},
			ctx:               t.Context(),
			demand:            ContentDemand,
			resourceActive:    true,
			networkGeneration: 1,
			activeGeneration:  1,
			config:            PathConfig{Native: native, Controls: controls},
			wake:              make(chan struct{}, 1),
			resourceChanges:   make(chan struct{}, 1),
		}

		// Local network transitions to generation 2, then remote mapping collides before drain.
		source.mu.Lock()
		source.state.ResumeSequence++
		source.mu.Unlock()
		native.Maintain(t.Context())
		clock.advance(time.Millisecond)
		native.Maintain(t.Context())
		if got := native.NetworkGeneration(); got != 2 {
			t.Fatalf("native.NetworkGeneration() = %d, want 2 before collision", got)
		}
		if _, ok := native.ApplyControl([16]byte(sessionID), encodePathControl(t, pathID, 1, protocolsession.PeerPathMappingReady)); !ok {
			t.Fatal("PeerPathMappingReady rejected")
		}

		path.handleNativeChange(t.Context(), <-changes)
		result, reason, _, interrupted := path.activeInterruption()
		if !interrupted || !errors.Is(result.Cause, errNetworkGenerationReplaced) || reason != directReasonNetworkChanged {
			t.Fatalf("activeInterruption = (%+v, %q, %v), want errNetworkGenerationReplaced/%q",
				result, reason, interrupted, directReasonNetworkChanged)
		}
		path.mu.Lock()
		gotGen := path.networkGeneration
		path.mu.Unlock()
		if gotGen != 2 {
			t.Fatalf("path.networkGeneration = %d, want 2", gotGen)
		}
		select {
		case body := <-controls.sent:
			t.Fatalf("remote mapping notice was echoed after local network change: %x", body)
		default:
		}
	})
}

func TestInFlightConnectivityHintWakesAfterAttemptWithoutBackoff(t *testing.T) {
	t.Run("mapping ready during attempt skips afterAttempt backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan *fakeAttempt, 4)
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			first := receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()

			// Deliver RemoteMappingReady while attempt 1 is inside awaitAttemptAdmission
			// so p.wake is drained before attempt 1 settles.
			path.handleNativeChange(t.Context(), nativepeer.Change{RemoteMappingReady: true})
			synctest.Wait()
			if len(path.wake) != 0 {
				t.Fatal("expected awaitAttemptAdmission to drain p.wake")
			}
			select {
			case <-attempts:
				t.Fatal("mapping ready interrupted active attempt")
			default:
			}

			_ = first.Close()
			second := receive(t, attempts)
			// The next timer must be attempt 2's cap, not afterAttempt's 1s backoff.
			nextTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()
			if path.hasConnectivityHint() {
				t.Fatal("attempt 2 did not consume pending mapping hint")
			}

			// Without another hint, attempt 2 failure still honors its 2s backoff.
			_ = second.Close()
			nextTimer(t, clock, 2*time.Second)
		})
	})

	t.Run("remote network change during final wave attempt skips backoff and waitNextWave sleep", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan *fakeAttempt, 6)
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			for i := 1; i < AttemptsPerWave; i++ {
				attempt := receive(t, attempts)
				nextTimer(t, clock, DefaultAttemptBudget)
				_ = attempt.Close()
				backoff := time.Duration(i) * time.Second
				timer := nextTimer(t, clock, backoff)
				clock.advance(backoff)
				timer.fire(clock.Now())
			}

			finalAttempt := receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()

			path.handleNativeChange(t.Context(), nativepeer.Change{RemoteNetworkChanged: true})
			synctest.Wait()
			if len(path.wake) != 0 {
				t.Fatal("expected awaitAttemptAdmission to drain p.wake")
			}

			_ = finalAttempt.Close()
			// Must skip both the 3s afterAttempt backoff and the 600s RefillWindow sleep.
			receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			if path.hasConnectivityHint() {
				t.Fatal("fresh wave leaked stale remote network hint")
			}
		})
	})

	t.Run("pre-pending hints do not bypass waitForBudget", func(t *testing.T) {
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
			path.handleNativeChange(t.Context(), nativepeer.Change{RemoteMappingReady: true, RemoteNetworkChanged: true})
			<-path.wake

			waitDone := make(chan bool, 1)
			go func() { waitDone <- path.wait(RefillWindow, waitForBudget) }()
			budgetTimer := nextTimer(t, clock, RefillWindow)
			synctest.Wait()
			select {
			case <-waitDone:
				t.Fatal("pre-pending connectivity hints bypassed waitForBudget")
			default:
			}
			clock.advance(RefillWindow)
			budgetTimer.fire(clock.Now())
			if !receive(t, waitDone) {
				t.Fatal("budget wait did not complete")
			}
			if hints := pendingHints(path); !hints.remoteMapping || !hints.remoteNetwork || hints.localNetwork {
				t.Fatalf("waitForBudget lost pre-pending connectivity hints: %+v", hints)
			}
		})
	})
}

func TestWaitNextWaveLocalNetworkCommitPoint(t *testing.T) {
	t.Run("WaveSinglePerNetwork restarts on local network change arriving before commit lock", func(t *testing.T) {
		clock := newClock()
		stream, err := diag.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{
			owner:             owner,
			key:               pathKey{session: protocolsession.ProtocolSessionID{91}, path: v2signal.PeerPathID{91}},
			ctx:               t.Context(),
			demand:            ContentDemand,
			networkGeneration: 1,
			config: PathConfig{
				Trace:      stream.Sink(),
				Demand:     ContentDemand,
				WavePolicy: WaveSinglePerNetwork,
			},
			wake:            make(chan struct{}, 1),
			resourceChanges: make(chan struct{}, 1),
		}
		wave := &peerWave{path: path, started: clock.Now(), generation: 1, attempts: AttemptsPerWave, opportunities: AttemptsPerWave, hasStarted: true}
		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalNetworkChanged: true,
			NetworkGenerationID: 2,
			RemoteMappingReady:  true,
		})

		next, stop := path.waitNextWave(wave)
		if stop != nil || next == nil {
			t.Fatalf("waitNextWave = (%+v, %+v), want fresh wave without stop", next, stop)
		}
		if next.generation != 2 || next.attempts != 0 || next.opportunities != 0 {
			t.Fatalf("next wave = %+v, want fresh gen-2 wave", next)
		}
		if hints := pendingHints(path); hints.any() {
			t.Fatalf("fresh wave retained prior-wave hints: %+v", hints)
		}
		records := collectWaveRestartRecords(stream)
		if len(records) != 1 || records[0].Payload().Get("network_generation_id").Uint() != 2 {
			t.Fatalf("wave restart records = %+v, want single gen-2 restart", records)
		}
	})

	for _, tc := range []struct {
		name      string
		demand    Demand
		purpose   v2signal.ConnectionPurpose
		policy    WavePolicy
		changes   []nativepeer.Change
		wantScope protocolsession.PeerFailureRecoveryScope
		wantCause error
	}{
		{
			name:      "WaveSinglePerNetwork still stops on RemoteNetworkChanged only",
			demand:    ContentDemand,
			policy:    WaveSinglePerNetwork,
			changes:   []nativepeer.Change{{RemoteNetworkChanged: true}},
			wantCause: ErrWaveExhausted,
		},
		{
			name:      "BrowseDemand never restarts on LocalNetworkChanged",
			demand:    BrowseDemand,
			policy:    WaveRetryContinuous,
			changes:   []nativepeer.Change{{LocalNetworkChanged: true, NetworkGenerationID: 2}},
			wantCause: ErrWaveExhausted,
		},
		{
			name:      "ThroughputExploration never restarts on LocalNetworkChanged",
			demand:    ContentDemand,
			purpose:   v2signal.ThroughputExploration,
			policy:    WaveRetryContinuous,
			changes:   []nativepeer.Change{{LocalNetworkChanged: true, NetworkGenerationID: 2}},
			wantCause: ErrWaveExhausted,
		},
		{
			name:   "Retired outranks prior LocalNetworkChanged",
			demand: ContentDemand,
			policy: WaveSinglePerNetwork,
			changes: []nativepeer.Change{
				{LocalNetworkChanged: true, NetworkGenerationID: 2},
				{Retired: true},
			},
			wantScope: protocolsession.PeerFailurePathTerminal,
			wantCause: ErrPathTerminal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			path := &Path{
				owner:             owner,
				ctx:               t.Context(),
				demand:            tc.demand,
				networkGeneration: 1,
				config: PathConfig{
					Demand:     tc.demand,
					Purpose:    tc.purpose,
					WavePolicy: tc.policy,
				},
				wake:            make(chan struct{}, 1),
				resourceChanges: make(chan struct{}, 1),
			}
			wave := &peerWave{path: path, started: clock.Now(), generation: 1, attempts: AttemptsPerWave, opportunities: AttemptsPerWave, hasStarted: true}
			for _, change := range tc.changes {
				path.handleNativeChange(t.Context(), change)
			}

			next, stop := path.waitNextWave(wave)
			if next != nil || stop == nil {
				t.Fatalf("waitNextWave = (%+v, %+v), want stop", next, stop)
			}
			if stop.Stopped || stop.Scope != tc.wantScope || !errors.Is(stop.Cause, tc.wantCause) {
				t.Fatalf("stop = %+v, want {Stopped:false Scope:%v Cause:%v}", *stop, tc.wantScope, tc.wantCause)
			}
		})
	}
}
