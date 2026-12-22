package peerset

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

// nextPathTimer drains expected background nativepeer.ControlRefresh timers
// from the shared test clock while still failing on unexpected backoff timers.
func nextPathTimer(t *testing.T, c *testClock, want time.Duration, ignore ...time.Duration) *testTimer {
	t.Helper()
	for {
		timer := receive(t, c.timers)
		if (timer.duration == nativepeer.ControlRefresh || slices.Contains(ignore, timer.duration)) && timer.duration != want {
			continue
		}
		if timer.duration != want {
			t.Fatalf("timer %s, want %s", timer.duration, want)
		}
		return timer
	}
}

func openNetworkWavePath(t *testing.T, policy WavePolicy) (*Path, <-chan *fakeAttempt) {
	t.Helper()
	owner, err := newTestPeerSet(t, Config{})
	if err != nil {
		t.Fatal(err)
	}
	native := newTestNative(t, nativepeer.Config{
		Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
		Reachability: reachability.New(reachability.Config{Now: time.Now}),
	})
	attempts := make(chan *fakeAttempt, AttemptsPerWindow+1)
	path, err := owner.Open(t.Context(), PathConfig{
		Demand: ContentDemand, Native: native, Content: newTestLaneOwner(),
		WavePolicy: policy,
		Start: func(context.Context, v2signal.Binding) (Attempt, error) {
			a := newAttempt()
			attempts <- a
			return a, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = path.Close() })
	return path, attempts
}

func TestLocalNetworkChangesShareAttemptBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path, attempts := openNetworkWavePath(t, WaveRetryContinuous)

		for i := range AttemptsPerWindow + 2 {
			synctest.Wait()
			if want := min(i+1, AttemptsPerWindow); len(attempts) != want {
				t.Fatalf("after %d switches: %d starts, want %d", i, len(attempts), want)
			}
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true, NetworkGenerationID: uint64(i + 2),
			})
		}
		synctest.Wait()
		time.Sleep(RefillWindow/AttemptsPerWindow - time.Nanosecond)
		synctest.Wait()
		if len(attempts) != AttemptsPerWindow {
			t.Fatalf("switch bypassed the shared budget: %d starts", len(attempts))
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if len(attempts) != AttemptsPerWindow+1 || path.hasConnectivityHint() {
			t.Fatalf("refill did not resume on the latest network: starts=%d hints=%+v", len(attempts), pendingHints(path))
		}
	})
}

func TestLocalNetworkChangeRearmsRecovery(t *testing.T) {
	t.Run("during final wave attempt skips backoff and nextWave sleep", func(t *testing.T) {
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

			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()

			for i := 1; i < AttemptsPerWave; i++ {
				attempt := receive(t, attempts)
				nextTimer(t, clock, DefaultAttemptBudget)
				_ = attempt.Close()
				backoff := time.Duration(i) * time.Second
				timer := nextTimer(t, clock, backoff)
				clock.advance(backoff)
				timer.fire(clock.Now())
			}

			receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()

			// Interrupt the final attempt of the wave with a local network switch.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			// Must immediately start Wave 2 without arming the 3s afterAttempt
			// backoff or the 600s RefillWindow nextWave timer.
			select {
			case <-attempts:
			default:
				select {
				case timer := <-clock.timers:
					t.Fatalf("local network change during final attempt armed %s timer instead of starting next wave immediately", timer.duration)
				default:
					t.Fatal("local network change during final attempt did not start next wave immediately")
				}
			}
			nextTimer(t, clock, DefaultAttemptBudget)
			if path.hasConnectivityHint() {
				t.Fatal("fresh wave leaked stale connectivity hint")
			}
			if result, _, _, interrupted := path.activeInterruption(); interrupted {
				t.Fatalf("fresh wave remained interrupted after advancing to gen 2: %+v", result)
			}
		})
	})

	t.Run("during post-final-attempt backoff wakes nextWave", func(t *testing.T) {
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

			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()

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
			_ = finalAttempt.Close()
			nextTimer(t, clock, time.Duration(AttemptsPerWave)*time.Second)
			synctest.Wait()

			// Local network switches while sleeping in the post-final-attempt backoff.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			select {
			case <-attempts:
			default:
				select {
				case timer := <-clock.timers:
					t.Fatalf("local network change during final backoff armed %s timer instead of waking nextWave", timer.duration)
				default:
					t.Fatal("local network change during final backoff did not wake nextWave")
				}
			}
			nextTimer(t, clock, DefaultAttemptBudget)
			if path.hasConnectivityHint() {
				t.Fatal("fresh wave leaked stale connectivity hint")
			}
			if result, _, _, interrupted := path.activeInterruption(); interrupted {
				t.Fatalf("fresh wave remained interrupted after advancing to gen 2: %+v", result)
			}
		})
	})

	for _, tc := range []struct {
		name          string
		switchAt      int
		duringMapping bool
		remoteMapping bool
		policy        WavePolicy
	}{
		{name: "first attempt", switchAt: 1},
		{name: "second attempt", switchAt: 2},
		{name: "second attempt with remote mapping", switchAt: 2, remoteMapping: true},
		{name: "mapping wait", switchAt: 3, duringMapping: true},
		{name: "final attempt", switchAt: 3},
		{name: "P2P only restarts on new network then stops", switchAt: 2, policy: WaveSinglePerNetwork},
		{name: "P2P only final attempt restarts on new network then stops", switchAt: 3, policy: WaveSinglePerNetwork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path, attempts := openNetworkWavePath(t, tc.policy)

				next := func(delay time.Duration) *fakeAttempt {
					t.Helper()
					synctest.Wait()
					time.Sleep(delay)
					synctest.Wait()
					select {
					case a := <-attempts:
						return a
					default:
						t.Fatalf("no attempt after %s", delay)
						return nil
					}
				}
				first := next(0)
				if tc.switchAt > 1 {
					_ = first.Close()
					second := next(time.Second)
					if tc.switchAt == 3 {
						_ = second.Close()
						synctest.Wait()
						time.Sleep(2 * time.Second)
						synctest.Wait()
						if !tc.duringMapping {
							next(MappingOpportunityDelay - 3*time.Second)
						}
					}
				}

				path.handleNativeChange(t.Context(), nativepeer.Change{
					LocalNetworkChanged: true, NetworkGenerationID: 2, RemoteMappingReady: tc.remoteMapping,
				})
				fresh := next(0)
				path.handleNativeChange(t.Context(), nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2})
				_ = fresh.Close()

				_ = next(time.Second).Close()
				synctest.Wait()
				time.Sleep(MappingOpportunityDelay - time.Second - time.Nanosecond)
				synctest.Wait()
				if !path.mappingDemand() || len(attempts) != 0 {
					t.Fatal("new network lost the late mapping window")
				}
				path.handleNativeChange(t.Context(), nativepeer.Change{
					LocalMappingReady: true, NetworkGenerationID: 2,
				})
				_ = next(0).Close()
				synctest.Wait()
				time.Sleep(3 * time.Second)
				synctest.Wait()
				if tc.policy == WaveSinglePerNetwork {
					if !signalled(path.Done()) || !errors.Is(path.Err(), ErrWaveExhausted) {
						t.Fatalf("per-network single-wave path did not stop after new wave exhausted: %+v", path.Result())
					}
					return
				}
				if path.mappingDemand() || len(attempts) != 0 {
					t.Fatal("new wave did not stop after three attempts")
				}
			})
		})
	}

	t.Run("does not bypass waitForBudget or steal deferred mapping while retirement wakes it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          clock.Now,
				Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			})
			defer native.Close(t.Context())
			path := &Path{
				owner:             owner,
				ctx:               t.Context(),
				demand:            ContentDemand,
				config:            PathConfig{Demand: ContentDemand, Native: native},
				networkGeneration: 1,
				wake:              make(chan struct{}, 1),
				resourceChanges:   make(chan struct{}, 1),
			}

			waitDone := make(chan bool, 1)
			go func() { waitDone <- path.wait(RefillWindow, waitForBudget) }()
			budgetTimer := nextTimer(t, clock, RefillWindow)
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()
			select {
			case <-waitDone:
				t.Fatal("local network change bypassed waitForBudget")
			default:
			}
			clock.advance(RefillWindow)
			budgetTimer.fire(clock.Now())
			if !receive(t, waitDone) {
				t.Fatal("waitForBudget did not complete after timer fired")
			}
			if hints := pendingHints(path); !hints.localNetwork || hints.mappingReady() {
				t.Fatalf("waitForBudget hint state = %+v, want localNetwork only", hints)
			}
			path.mu.Lock()
			gotReplaced := path.replacedGeneration
			gotContentLane := path.contentRestartLane
			path.mu.Unlock()
			if gotReplaced != 2 || gotContentLane != (session.LaneIdentity{}) {
				t.Fatalf("waitForBudget state = (replacedGen=%d, contentLane=%+v), want (2, zero)", gotReplaced, gotContentLane)
			}

			// A retained localNetwork hint after waitForBudget must not consume
			// wave.deferred when reserving ordinary Attempt 1 budget.
			wave := &peerWave{
				path:     path,
				started:  clock.Now(),
				deferred: path.budget().reserveDeferred(clock.Now(), DefaultAttemptBudget),
			}
			refund, delay := wave.reserveAttemptBudget(clock.Now(), DefaultAttemptBudget)
			if refund == nil || delay != 0 {
				t.Fatalf("reserveAttemptBudget = (%v, %s), want immediate ordinary reservation", refund != nil, delay)
			}
			if wave.deferred == nil {
				t.Fatal("retained localNetwork hint after waitForBudget stole deferred mapping reservation")
			}
			refund(0)
			wave.releaseDeferred()

			// Retirement must still wake waitForBudget promptly.
			go func() { waitDone <- path.wait(RefillWindow, waitForBudget) }()
			nextTimer(t, clock, RefillWindow)
			path.handleNativeChange(t.Context(), nativepeer.Change{Retired: true})
			if !receive(t, waitDone) {
				t.Fatal("retirement did not wake waitForBudget")
			}
		})
	})

	t.Run("offline pre-lease failure wakes nextWave when local network returns", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan struct{}, 6)
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					attempts <- struct{}{}
					return nil, errors.New("no route to host")
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			// Exhaust Wave 1 while networkGeneration is still 0 (no lease ever installed).
			for i := 1; i <= AttemptsPerWave; i++ {
				receive(t, attempts)
				nextTimer(t, clock, DefaultAttemptBudget)
				backoff := time.Duration(i) * time.Second
				timer := nextTimer(t, clock, backoff)
				clock.advance(backoff)
				timer.fire(clock.Now())
			}
			nextTimer(t, clock, RefillWindow-6*time.Second)
			synctest.Wait()

			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			select {
			case <-attempts:
			default:
				t.Fatal("local network recovery with networkGeneration=0 did not wake nextWave")
			}
			nextTimer(t, clock, DefaultAttemptBudget)
		})
	})

	t.Run("BrowseDemand dormancy local network change does not abort subsequent ContentDemand admission", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			admittedOutcome := runStubReceiverAttemptOutcome(t, false)
			sessionID := protocolsession.ProtocolSessionID{77}
			lanes := newSupervisionLaneOwner(t, sessionID)
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          clock.Now,
				Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			})
			defer native.Close(t.Context())

			lane := session.LaneIdentity{ID: 41, Epoch: 1}
			starts := make(chan int, 4)
			attemptNum := 0
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID: sessionID,
				Demand:    BrowseDemand,
				Native:    native,
				Content:   lanes,
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					attemptNum++
					starts <- attemptNum
					if attemptNum == 1 {
						a := newAttempt()
						_ = a.Close()
						return a, nil
					}
					lanes.attach(lane)
					a := newSelfExitingAttempt(lane, admittedOutcome)
					_ = a.Close()
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			if got := receive(t, starts); got != 1 {
				t.Fatalf("first start = %d, want 1", got)
			}
			nextPathTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()

			// Path is now dormant in awaitContentDemand; switch local networks.
			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			// Activating ContentDemand must admit the fresh generation cleanly
			// without leaking an old-generation interruption or consuming p.deferred.
			if err := path.SetDemand(ContentDemand); err != nil {
				t.Fatal(err)
			}
			if got := receive(t, starts); got != 2 {
				t.Fatalf("content start = %d, want 2", got)
			}
			receive(t, path.Ready())
			synctest.Wait()
			active, ok := path.Lane()
			if !ok || active != lane {
				t.Fatalf("active lane = (%+v, %v), want (%+v, true)", active, ok, lane)
			}
			select {
			case extra := <-starts:
				t.Fatalf("prior local network switch aborted healthy ContentDemand attempt and started attempt %d", extra)
			default:
			}
		})
	})

	t.Run("monotonic networkGeneration prevents lag rewind and spurious mapping restarts", func(t *testing.T) {
		clock := newClock()
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				return nil, errors.New("capture")
			},
		})
		defer native.Close(t.Context())

		sessionID := protocolsession.ProtocolSessionID{78}
		pathID := v2signal.PeerPathID{79}
		if _, err := native.SetDemand([16]byte(sessionID), pathID, true, false); err != nil {
			t.Fatal(err)
		}
		// Install a gen-1 lease so Native.Generation reports 1.
		_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
			ProtocolSessionID: [16]byte(sessionID),
			Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
		})
		if got := native.Generation([16]byte(sessionID), pathID); got != 1 {
			t.Fatalf("native.Generation = %d, want 1", got)
		}

		controls := &fakePathControls{sent: make(chan []byte, 4)}
		path := &Path{
			owner:           owner,
			key:             pathKey{session: sessionID, path: pathID},
			ctx:             t.Context(),
			demand:          ContentDemand,
			resourceActive:  true,
			config:          PathConfig{Demand: ContentDemand, Native: native, Controls: controls},
			wake:            make(chan struct{}, 1),
			resourceChanges: make(chan struct{}, 1),
		}
		path.resourceDemand(false)

		// Advance to generation 2, then run resourceDemand while Native still
		// holds the old gen-1 lease; networkGeneration must not rewind to 1.
		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalMappingReady:   true,
			NetworkGenerationID: 1,
		})
		path.handleNativeChange(t.Context(), nativepeer.Change{
			RemoteMappingReady: true,
		})
		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalNetworkChanged: true,
			NetworkGenerationID: 2,
		})
		if hints := pendingHints(path); hints.localMapping || !hints.remoteMapping || !hints.localNetwork {
			t.Fatalf("local switch did not supersede gen-1 local mapping cleanly: %+v", hints)
		}
		path.resourceDemand(false)
		path.mu.Lock()
		gotGen := path.networkGeneration
		path.activeGeneration = gotGen
		path.mu.Unlock()
		if gotGen != 2 {
			t.Fatalf("resourceDemand rewound path.networkGeneration to %d, want 2", gotGen)
		}

		// Drain the gen-1 PeerPathMappingReady sent earlier, then verify a stale
		// gen-1 LocalMappingReady is ignored and a gen-2 LocalMappingReady never
		// interrupts an active gen-2 attempt.
		receive(t, controls.sent)
		takePendingHints(path)

		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalMappingReady:   true,
			NetworkGenerationID: 1,
		})
		if hints := pendingHints(path); hints.any() {
			t.Fatalf("stale gen-1 LocalMappingReady mutated hints: %+v", hints)
		}
		select {
		case body := <-controls.sent:
			t.Fatalf("stale gen-1 LocalMappingReady emitted control: %x", body)
		default:
		}

		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalMappingReady:   true,
			NetworkGenerationID: 2,
		})
		if hints := pendingHints(path); !hints.localMapping || hints.localNetwork {
			t.Fatalf("gen-2 LocalMappingReady hints = %+v, want localMapping only", hints)
		}
		if result, _, _, interrupted := path.activeInterruption(); interrupted {
			t.Fatalf("gen-2 LocalMappingReady interrupted active attempt: %+v", result)
		}
	})

	t.Run("after admitted lane restart preserves deferred mapping opportunity for fresh wave", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          clock.Now,
				Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			})
			defer native.Close(t.Context())
			attempts := make(chan *fakeAttempt, 4)
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Native:  native,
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
			nextPathTimer(t, clock, DefaultAttemptBudget)
			first.admit()
			receive(t, path.Ready())

			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()

			// Restart the admitted lane via a local network switch.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})

			w2First := receive(t, attempts)
			nextPathTimer(t, clock, DefaultAttemptBudget)
			_ = w2First.Close()
			b1 := nextPathTimer(t, clock, time.Second)
			clock.advance(time.Second)
			b1.fire(clock.Now())

			w2Second := receive(t, attempts)
			nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
			_ = w2Second.Close()
			b2 := nextPathTimer(t, clock, 2*time.Second, nativepeer.ControlRefresh-time.Second)
			clock.advance(2 * time.Second)
			b2.fire(clock.Now())

			// Fresh wave Attempt 3 must still wait MappingOpportunityDelay for the new router.
			mappingWait := nextPathTimer(t, clock, MappingOpportunityDelay-3*time.Second,
				nativepeer.ControlRefresh-time.Second, nativepeer.ControlRefresh-3*time.Second)
			clock.advance(MappingOpportunityDelay - 3*time.Second)
			mappingWait.fire(clock.Now())
			receive(t, attempts)
		})
	})

	t.Run("prepare-phase local network change does not abort fresh attempt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			admittedOutcome := runStubReceiverAttemptOutcome(t, false)
			sessionID := protocolsession.ProtocolSessionID{80}
			lanes := newSupervisionLaneOwner(t, sessionID)
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			lane := session.LaneIdentity{ID: 42, Epoch: 1}
			prepareEntered := make(chan struct{})
			releasePrepare := make(chan struct{})
			starts := make(chan int, 4)
			attemptNum := 0
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID: sessionID,
				Demand:    ContentDemand,
				Content:   lanes,
				Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
					close(prepareEntered)
					<-releasePrepare
					return PreparedStarter{
						Close: func() {},
						Start: func(context.Context, v2signal.Binding) (Attempt, error) {
							attemptNum++
							starts <- attemptNum
							lanes.attach(lane)
							a := newSelfExitingAttempt(lane, admittedOutcome)
							_ = a.Close()
							return a, nil
						},
					}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			receive(t, prepareEntered)
			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			close(releasePrepare)

			if got := receive(t, starts); got != 1 {
				t.Fatalf("start count = %d, want 1", got)
			}
			receive(t, path.Ready())
			synctest.Wait()
			active, ok := path.Lane()
			if !ok || active != lane {
				t.Fatalf("active lane = (%+v, %v), want (%+v, true)", active, ok, lane)
			}
		})
	})

	t.Run("switch during final preparation rotates cleanly to a fresh wave without hint leakage", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			prepareEntered := make(chan struct{})
			releasePrepare := make(chan struct{})
			attempts := make(chan *fakeAttempt, 8)
			attemptNum := 0
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
					attemptNum++
					if attemptNum == AttemptsPerWave {
						close(prepareEntered)
						<-releasePrepare
					}
					return PreparedStarter{
						Close: func() {},
						Start: func(context.Context, v2signal.Binding) (Attempt, error) {
							a := newAttempt()
							attempts <- a
							return a, nil
						},
					}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()

			for i := 1; i < AttemptsPerWave; i++ {
				attempt := receive(t, attempts)
				nextTimer(t, clock, DefaultAttemptBudget)
				_ = attempt.Close()
				backoff := time.Duration(i) * time.Second
				timer := nextTimer(t, clock, backoff)
				clock.advance(backoff)
				timer.fire(clock.Now())
			}

			receive(t, prepareEntered)
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			close(releasePrepare)

			// Wave 1's final attempt runs on gen 2 and settles localNetwork; upon
			// failing, Wave 1 rotates cleanly to Wave 2 without sleeping backoff.
			raced := receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()
			if hints := pendingHints(path); hints.localNetwork {
				t.Fatalf("fresh attempt on gen 2 retained stale localNetwork hint: %+v", hints)
			}
			_ = raced.Close()

			for i := 1; i <= AttemptsPerWave; i++ {
				attempt := receive(t, attempts)
				nextTimer(t, clock, DefaultAttemptBudget)
				synctest.Wait()
				if hints := pendingHints(path); hints.localNetwork {
					t.Fatalf("wave 2 attempt %d retained stale localNetwork hint: %+v", i, hints)
				}
				_ = attempt.Close()
				delay := time.Duration(i) * time.Second
				backoff := nextTimer(t, clock, delay)
				clock.advance(delay)
				backoff.fire(clock.Now())
			}
			synctest.Wait()

			nextTimer(t, clock, RefillWindow-6*time.Second)
			select {
			case <-attempts:
				t.Fatal("stale prepare-phase localNetwork hint bypassed nextWave after fresh attempt failed")
			default:
			}
		})
	})

	t.Run("stale-generation native lease keeps localNetwork hint until replacement starts on new generation", func(t *testing.T) {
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
		defer native.Close(t.Context())

		sessionID := protocolsession.ProtocolSessionID{82}
		pathID := v2signal.PeerPathID{82}
		if _, err := native.SetDemand([16]byte(sessionID), pathID, true, false); err != nil {
			t.Fatal(err)
		}
		// Install gen-1 lease so Native.Generation reports 1.
		_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
			ProtocolSessionID: [16]byte(sessionID),
			Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
		})
		if got := native.Generation([16]byte(sessionID), pathID); got != 1 {
			t.Fatalf("native.Generation = %d, want 1", got)
		}

		// Transition native to gen 2 while path still owns gen-1 lease.
		source.mu.Lock()
		source.state.ResumeSequence++
		source.mu.Unlock()
		native.Maintain(t.Context())
		clock.advance(time.Millisecond)
		native.Maintain(t.Context())
		if got := native.NetworkGeneration(); got != 2 {
			t.Fatalf("native.NetworkGeneration = %d, want 2", got)
		}

		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{
			owner:             owner,
			key:               pathKey{session: sessionID, path: pathID},
			ctx:               t.Context(),
			demand:            ContentDemand,
			resourceActive:    true,
			networkGeneration: 1,
			config:            PathConfig{Demand: ContentDemand, Native: native, Content: newTestLaneOwner()},
			wake:              make(chan struct{}, 1),
			resourceChanges:   make(chan struct{}, 1),
		}
		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalNetworkChanged: true,
			NetworkGenerationID: 2,
		})

		// If Start fails before installing gen-2 lease, localNetwork must stay pending.
		_ = path.executeStart(
			func(context.Context, v2signal.Binding) (Attempt, error) {
				return nil, nativepeer.ErrAdmission
			},
			v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{2}, AttemptSequence: 2},
			DefaultAttemptBudget,
			func(time.Duration) {},
		)
		if hints := pendingHints(path); !hints.localNetwork {
			t.Fatalf("failed stale-generation start cleared localNetwork hint: %+v", hints)
		}

		// Even if Start returns a live attempt while Native still holds the gen-1
		// lease (and p.wake was already drained), executeStart must interrupt it
		// immediately and keep localNetwork pending for the gen-2 replacement.
		select {
		case <-path.wake:
		default:
		}
		stale := path.executeStart(
			func(context.Context, v2signal.Binding) (Attempt, error) {
				return newAttempt(), nil
			},
			v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{2, 1}, AttemptSequence: 2},
			DefaultAttemptBudget,
			func(time.Duration) {},
		)
		if stale.progress != attemptStarted || !errors.Is(stale.result.Cause, errNetworkGenerationReplaced) {
			t.Fatalf("stale-generation live attempt = (%+v, %v), want (errNetworkGenerationReplaced, attemptStarted)", stale.result, stale.progress)
		}
		if hints := pendingHints(path); !hints.localNetwork {
			t.Fatalf("stale-generation live attempt cleared localNetwork hint: %+v", hints)
		}

		// Once Start installs gen-2 lease and returns a live attempt, localNetwork clears.
		_ = path.executeStart(
			func(context.Context, v2signal.Binding) (Attempt, error) {
				_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
					ProtocolSessionID: [16]byte(sessionID),
					Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{3}, AttemptSequence: 3},
				})
				a := newAttempt()
				_ = a.Close()
				return a, nil
			},
			v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{3}, AttemptSequence: 3},
			DefaultAttemptBudget,
			func(time.Duration) {},
		)
		if got := native.Generation([16]byte(sessionID), pathID); got != 2 {
			t.Fatalf("native.Generation = %d, want 2", got)
		}
		if hints := pendingHints(path); hints.localNetwork {
			t.Fatalf("gen-2 attempt retained stale localNetwork hint: %+v", hints)
		}
	})

	t.Run("retirement waking awaitMappingOpportunity stops without preparing or spending deferred budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          clock.Now,
				Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			})
			defer native.Close(t.Context())

			prepareCalls := 0
			startCalls := 0
			path := &Path{
				owner:           owner,
				slot:            testPeerSlot(t),
				key:             pathKey{session: protocolsession.ProtocolSessionID{81}, path: v2signal.PeerPathID{81}},
				ctx:             t.Context(),
				demand:          ContentDemand,
				config:          PathConfig{Demand: ContentDemand, Native: native},
				wake:            make(chan struct{}, 1),
				resourceChanges: make(chan struct{}, 1),
			}
			path.config.Prepare = func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
				prepareCalls++
				return PreparedStarter{
					Close: func() {},
					Start: func(context.Context, v2signal.Binding) (Attempt, error) {
						startCalls++
						return newAttempt(), nil
					},
				}, nil
			}
			wave := &peerWave{
				path:          path,
				started:       clock.Now(),
				attempts:      AttemptsPerWave - 1,
				opportunities: AttemptsPerWave - 1,
				deferred:      path.budget().reserveDeferred(clock.Now(), DefaultAttemptBudget),
			}
			defer wave.releaseDeferred()

			type prepareResult struct {
				opportunity *attemptOpportunity
				outcome     *waveOutcome
			}
			done := make(chan prepareResult, 1)
			go func() {
				opp, outcome := wave.prepareOpportunity()
				done <- prepareResult{opportunity: opp, outcome: outcome}
			}()

			nextTimer(t, clock, MappingOpportunityDelay)
			synctest.Wait()

			path.handleNativeChange(t.Context(), nativepeer.Change{Retired: true})
			got := receive(t, done)
			if got.opportunity != nil || got.outcome == nil || got.outcome.kind != waveStopped ||
				got.outcome.result.Scope != protocolsession.PeerFailurePathTerminal || !errors.Is(got.outcome.result.Cause, ErrPathTerminal) {
				t.Fatalf("prepareOpportunity = (%+v, %+v), want (nil, PathTerminal/ErrPathTerminal)", got.opportunity, got.outcome)
			}
			if prepareCalls != 0 || startCalls != 0 {
				t.Fatalf("retired mapping wait invoked prepare=%d start=%d, want 0/0", prepareCalls, startCalls)
			}
			if wave.deferred == nil {
				t.Fatal("retired mapping wait consumed deferred reservation")
			}
		})
	})
}
