package peerset

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
	diag "github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestAwaitAttemptAdmissionRejectsNativeInterruptionsWhenDoneWins(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	t.Run("retired and network replacement via handleNativeChange", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			interrupt   func(context.Context, context.CancelFunc, *Path)
			wantStopped bool
			wantScope   protocolsession.PeerFailureRecoveryScope
			wantCause   error
		}{
			{
				name: "path retired",
				interrupt: func(ctx context.Context, _ context.CancelFunc, path *Path) {
					path.handleNativeChange(ctx, nativepeer.Change{Retired: true})
				},
				wantScope: protocolsession.PeerFailurePathTerminal,
				wantCause: ErrPathTerminal,
			},
			{
				name: "network generation replaced",
				interrupt: func(ctx context.Context, _ context.CancelFunc, path *Path) {
					path.networkGeneration = 1
					path.handleNativeChange(ctx, nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2})
				},
				wantCause: errNetworkGenerationReplaced,
			},
			{
				name: "owner shutdown via demand clear takes precedence over retirement",
				interrupt: func(ctx context.Context, _ context.CancelFunc, path *Path) {
					path.handleNativeChange(ctx, nativepeer.Change{Retired: true})
					_ = path.SetDemand(NoDemand)
				},
				wantStopped: true,
			},
			{
				name: "owner shutdown via context cancel takes precedence over retirement",
				interrupt: func(ctx context.Context, cancel context.CancelFunc, path *Path) {
					path.handleNativeChange(ctx, nativepeer.Change{Retired: true})
					cancel()
				},
				wantStopped: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for iter := range 64 {
					sessionID := protocolsession.ProtocolSessionID{byte(20 + iter)}
					lanes := newSupervisionLaneOwner(t, sessionID)
					lane := session.LaneIdentity{ID: 17, Epoch: 1}
					lanes.attach(lane)
					attempt := newSelfExitingAttempt(lane, admittedOutcome)
					_ = attempt.Close()

					ctx, cancel := context.WithCancel(t.Context())
					path := &Path{
						ctx:    ctx,
						cancel: cancel,
						demand: ContentDemand,
						config: PathConfig{Demand: ContentDemand, Content: lanes},
						wake:   make(chan struct{}, 1),
						done:   make(chan struct{}),
						ready:  make(chan struct{}),
					}
					tc.interrupt(ctx, cancel, path)

					_, result, admitted := path.awaitAttemptAdmission(attempt, func() {}, nil, func() {}, func() {})
					if admitted {
						cancel()
						t.Fatalf("iter %d: awaitAttemptAdmission admitted interrupted path: result=%+v", iter, result)
					}
					if result.Stopped != tc.wantStopped || result.Scope != tc.wantScope || !errors.Is(result.Cause, tc.wantCause) {
						cancel()
						t.Fatalf("iter %d: result = %+v, want stopped=%v scope=%v cause=%v",
							iter, result, tc.wantStopped, tc.wantScope, tc.wantCause)
					}
					if !tc.wantStopped && tc.wantScope == "" {
						path.mu.Lock()
						path.activeGeneration = path.networkGeneration
						path.mu.Unlock()
						if next, _, _, interrupted := path.activeInterruption(); interrupted {
							cancel()
							t.Fatalf("iter %d: replacement generation remained interrupted: %+v", iter, next)
						}
					}
					cancel()
					path.closeAttempt(attempt)
					if _, usable := lanes.UsableLaneDone(lane); usable {
						t.Fatalf("iter %d: closeAttempt left admitted lane attached", iter)
					}
				}
			})
		}
	})

	t.Run("native retired before handleNativeChange wakes path", func(t *testing.T) {
		clock := newClock()
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
		})
		defer native.Close(context.Background())

		sessionID := protocolsession.ProtocolSessionID{88}
		pathID := v2signal.PeerPathID{9}
		if _, err := native.SetDemand([16]byte(sessionID), pathID, true, false); err != nil {
			t.Fatal(err)
		}
		revokeBody, err := protocolsession.EncodePeerPathControl(protocolsession.PeerPathControl{
			PeerPathID:          [16]byte(pathID),
			NetworkGenerationID: [16]byte{1},
			ControlSequence:     1,
			Kind:                protocolsession.PeerPathRevoke,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := native.ApplyControl([16]byte(sessionID), revokeBody); !ok {
			t.Fatal("ApplyControl(PeerPathRevoke) was rejected")
		}

		lanes := newSupervisionLaneOwner(t, sessionID)
		lane := session.LaneIdentity{ID: 18, Epoch: 1}
		lanes.attach(lane)
		attempt := newSelfExitingAttempt(lane, admittedOutcome)
		_ = attempt.Close()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		path := &Path{
			key:    pathKey{session: sessionID, path: pathID},
			ctx:    ctx,
			cancel: cancel,
			demand: ContentDemand,
			config: PathConfig{Demand: ContentDemand, Native: native, Content: lanes},
			wake:   make(chan struct{}, 1),
			done:   make(chan struct{}),
			ready:  make(chan struct{}),
		}
		_, result, admitted := path.awaitAttemptAdmission(attempt, func() {}, nil, func() {}, func() {})
		if admitted || result.Scope != protocolsession.PeerFailurePathTerminal || !errors.Is(result.Cause, ErrPathTerminal) {
			t.Fatalf("awaitAttemptAdmission = (admitted=%v, result=%+v), want (false, PathTerminal/ErrPathTerminal)", admitted, result)
		}
		path.closeAttempt(attempt)
		if _, usable := lanes.UsableLaneDone(lane); usable {
			t.Fatal("closeAttempt left admitted lane attached")
		}
	})

	t.Run("non-interrupting wake still allows admission", func(t *testing.T) {
		for iter := range 16 {
			sessionID := protocolsession.ProtocolSessionID{byte(200 + iter)}
			lanes := newSupervisionLaneOwner(t, sessionID)
			lane := session.LaneIdentity{ID: 19, Epoch: 1}
			lanes.attach(lane)
			attempt := newSelfExitingAttempt(lane, admittedOutcome)
			_ = attempt.Close()

			ctx, cancel := context.WithCancel(t.Context())
			path := &Path{
				ctx:               ctx,
				cancel:            cancel,
				demand:            ContentDemand,
				networkGeneration: 1,
				config:            PathConfig{Demand: ContentDemand, Content: lanes},
				wake:              make(chan struct{}, 1),
				done:              make(chan struct{}),
				ready:             make(chan struct{}),
			}
			path.handleNativeChange(ctx, nativepeer.Change{LocalMappingReady: true, NetworkGenerationID: 1})

			gotLane, result, admitted := path.awaitAttemptAdmission(attempt, func() {}, nil, func() {}, func() {})
			cancel()
			if !admitted || gotLane != lane || result.Stopped || result.Scope != "" || result.Cause != nil || result.hasOutcome {
				t.Fatalf("iter %d: awaitAttemptAdmission = (lane=%+v, result=%+v, admitted=%v), want (%+v, zero, true)",
					iter, gotLane, result, admitted, lane)
			}
		}
	})
}

func TestPathRunSuppressesReadyAndTraceOnAdmissionInterruptions(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	unsafeOutcome := runStubReceiverAttemptOutcome(t, true)

	t.Run("retired path exits immediately without ready trace or backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for iter := range 16 {
				started := time.Now()
				sessionID := protocolsession.ProtocolSessionID{byte(100 + iter)}
				lanes := newSupervisionLaneOwner(t, sessionID)
				stream, err := diag.NewStream(16, nil)
				if err != nil {
					t.Fatal(err)
				}
				owner, err := newTestPeerSet(t, Config{})
				if err != nil {
					t.Fatal(err)
				}
				lane := session.LaneIdentity{ID: 21, Epoch: 1}
				var pathRef atomic.Pointer[Path]
				readyToStart := make(chan struct{})
				path, err := owner.Open(t.Context(), PathConfig{
					Trace:     stream.Sink(),
					SessionID: sessionID,
					Demand:    ContentDemand,
					Content:   lanes,
					Start: func(ctx context.Context, _ v2signal.Binding) (Attempt, error) {
						<-readyToStart
						lanes.attach(lane)
						attempt := newSelfExitingAttempt(lane, admittedOutcome)
						_ = attempt.Close()
						pathRef.Load().handleNativeChange(ctx, nativepeer.Change{Retired: true})
						return attempt, nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				pathRef.Store(path)
				close(readyToStart)
				<-path.Done()

				if elapsed := time.Since(started); elapsed != 0 {
					t.Fatalf("iter %d: retired path waited %v before terminating, want 0", iter, elapsed)
				}
				if signalled(path.Ready()) {
					t.Fatalf("iter %d: retired path published Ready", iter)
				}
				if _, usable := lanes.UsableLaneDone(lane); usable {
					t.Fatalf("iter %d: retired path left admitted lane attached", iter)
				}
				if result := path.Result(); result.Scope != protocolsession.PeerFailurePathTerminal || !errors.Is(result.Cause, ErrPathTerminal) {
					t.Fatalf("iter %d: retired path result = %+v, want PathTerminal/ErrPathTerminal", iter, result)
				}
				if records := collectDirectTraceRecords(stream); len(records) != 0 {
					t.Fatalf("iter %d: retired path emitted %d direct trace records, want 0", iter, len(records))
				}
			}
		})
	})

	t.Run("network replacement suppresses stale ready and admits replacement cleanly", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for iter := range 16 {
				sessionID := protocolsession.ProtocolSessionID{byte(130 + iter)}
				lanes := newSupervisionLaneOwner(t, sessionID)
				stream, err := diag.NewStream(16, nil)
				if err != nil {
					t.Fatal(err)
				}
				owner, err := newTestPeerSet(t, Config{})
				if err != nil {
					t.Fatal(err)
				}
				lane1 := session.LaneIdentity{ID: 31, Epoch: 1}
				lane2 := session.LaneIdentity{ID: 32, Epoch: 2}
				var starts atomic.Int32
				var pathRef atomic.Pointer[Path]
				readyToStart := make(chan struct{})
				path, err := owner.Open(t.Context(), PathConfig{
					Trace:     stream.Sink(),
					SessionID: sessionID,
					Demand:    ContentDemand,
					Content:   lanes,
					Start: func(ctx context.Context, _ v2signal.Binding) (Attempt, error) {
						<-readyToStart
						seq := starts.Add(1)
						if seq == 1 {
							lanes.attach(lane1)
							attempt := newSelfExitingAttempt(lane1, admittedOutcome)
							_ = attempt.Close()
							p := pathRef.Load()
							p.mu.Lock()
							p.networkGeneration = 1
							p.mu.Unlock()
							p.handleNativeChange(ctx, nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2})
							return attempt, nil
						}
						if signalled(pathRef.Load().Ready()) {
							t.Errorf("iter %d: stale generation published Ready before replacement attempt", iter)
						}
						if _, usable := lanes.UsableLaneDone(lane1); usable {
							t.Errorf("iter %d: stale generation lane remained attached before replacement attempt", iter)
						}
						lanes.attach(lane2)
						attempt := newSelfExitingAttempt(lane2, admittedOutcome)
						_ = attempt.Close()
						return attempt, nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				pathRef.Store(path)
				close(readyToStart)
				<-path.Ready()
				synctest.Wait()

				active, ok := path.Lane()
				if !ok || active != lane2 {
					_ = path.Close()
					t.Fatalf("iter %d: active lane = (%+v, %v), want (%+v, true)", iter, active, ok, lane2)
				}
				_ = path.Close()

				records := collectDirectTraceRecords(stream)
				if len(records) != 2 ||
					records[0].Name() != directEventAdmitted ||
					records[0].Payload().Get("attempt_sequence").Uint() != 2 ||
					records[1].Name() != directEventClosed ||
					records[1].Payload().Get("attempt_sequence").Uint() != 2 ||
					records[1].Payload().Get("reason").Text() != directReasonOwnerClosed {
					t.Fatalf("iter %d: unexpected direct trace records: %+v", iter, records)
				}
			}
		})
	})

	t.Run("raced retirement does not mask SessionUnsafe outcome", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for iter := range 16 {
				sessionID := protocolsession.ProtocolSessionID{byte(160 + iter)}
				lanes := newSupervisionLaneOwner(t, sessionID)
				owner, err := newTestPeerSet(t, Config{})
				if err != nil {
					t.Fatal(err)
				}
				var pathRef atomic.Pointer[Path]
				readyToStart := make(chan struct{})
				path, err := owner.Open(t.Context(), PathConfig{
					SessionID: sessionID,
					Demand:    ContentDemand,
					Content:   lanes,
					Start: func(ctx context.Context, _ v2signal.Binding) (Attempt, error) {
						<-readyToStart
						attempt := newSelfExitingAttempt(session.LaneIdentity{}, unsafeOutcome)
						_ = attempt.Close()
						pathRef.Load().handleNativeChange(ctx, nativepeer.Change{Retired: true})
						return attempt, nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				pathRef.Store(path)
				close(readyToStart)
				<-path.Done()

				result := path.Result()
				outcome, hasOutcome := result.AttemptOutcome()
				if result.Scope != protocolsession.PeerFailureSessionTerminal || !hasOutcome || !outcome.RequiresSessionClose() {
					t.Fatalf("iter %d: result = %+v outcome = %+v (has=%v), want SessionUnsafe",
						iter, result, outcome, hasOutcome)
				}
			}
		})
	})
}

func TestStopPrecedencePrefersOwnerShutdownOverRetirementAcrossGates(t *testing.T) {
	newNativeRetired := func(t *testing.T, clock *testClock, sessionID protocolsession.ProtocolSessionID, pathID v2signal.PeerPathID) *nativepeer.NativePeerConnectivity {
		t.Helper()
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
		})
		if _, err := native.SetDemand([16]byte(sessionID), pathID, true, false); err != nil {
			t.Fatal(err)
		}
		revokeBody, err := protocolsession.EncodePeerPathControl(protocolsession.PeerPathControl{
			PeerPathID:          [16]byte(pathID),
			NetworkGenerationID: [16]byte{1},
			ControlSequence:     1,
			Kind:                protocolsession.PeerPathRevoke,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := native.ApplyControl([16]byte(sessionID), revokeBody); !ok {
			t.Fatal("ApplyControl(PeerPathRevoke) was rejected")
		}
		return native
	}

	cases := []struct {
		name        string
		withNative  bool
		setup       func(ctx context.Context, cancel context.CancelFunc, path *Path)
		wantStopped bool
		wantScope   protocolsession.PeerFailureRecoveryScope
		wantCause   error
	}{
		{
			name: "retired then demand clear returns Stopped",
			setup: func(ctx context.Context, _ context.CancelFunc, path *Path) {
				path.handleNativeChange(ctx, nativepeer.Change{Retired: true})
				if err := path.SetDemand(NoDemand); err != nil {
					t.Fatalf("SetDemand(NoDemand) err = %v", err)
				}
			},
			wantStopped: true,
		},
		{
			name: "retired then context cancel returns Stopped",
			setup: func(ctx context.Context, cancel context.CancelFunc, path *Path) {
				path.handleNativeChange(ctx, nativepeer.Change{Retired: true})
				cancel()
			},
			wantStopped: true,
		},
		{
			name:       "native retired then demand clear returns Stopped",
			withNative: true,
			setup: func(_ context.Context, _ context.CancelFunc, path *Path) {
				if err := path.SetDemand(NoDemand); err != nil {
					t.Fatalf("SetDemand(NoDemand) err = %v", err)
				}
			},
			wantStopped: true,
		},
		{
			name:       "native retired then context cancel returns Stopped",
			withNative: true,
			setup: func(_ context.Context, cancel context.CancelFunc, _ *Path) {
				cancel()
			},
			wantStopped: true,
		},
		{
			name: "non-retired demand clear returns clean Stopped",
			setup: func(_ context.Context, _ context.CancelFunc, path *Path) {
				if err := path.SetDemand(NoDemand); err != nil {
					t.Fatalf("SetDemand(NoDemand) err = %v", err)
				}
			},
			wantStopped: true,
		},
		{
			name: "non-retired context cancel returns clean Stopped",
			setup: func(_ context.Context, cancel context.CancelFunc, _ *Path) {
				cancel()
			},
			wantStopped: true,
		},
		{
			name: "retired alone returns PathTerminal",
			setup: func(ctx context.Context, _ context.CancelFunc, path *Path) {
				path.handleNativeChange(ctx, nativepeer.Change{Retired: true})
			},
			wantScope: protocolsession.PeerFailurePathTerminal,
			wantCause: ErrPathTerminal,
		},
		{
			name:       "native retired alone returns PathTerminal",
			withNative: true,
			setup:      func(context.Context, context.CancelFunc, *Path) {},
			wantScope:  protocolsession.PeerFailurePathTerminal,
			wantCause:  ErrPathTerminal,
		},
	}

	assertResult := func(t *testing.T, gate string, got Result, wantStopped bool, wantScope protocolsession.PeerFailureRecoveryScope, wantCause error) {
		t.Helper()
		if got.Stopped != wantStopped || got.Scope != wantScope || !errors.Is(got.Cause, wantCause) {
			t.Fatalf("%s result = %+v, want stopped=%v scope=%q cause=%v", gate, got, wantStopped, wantScope, wantCause)
		}
		if wantCause == nil && got.Cause != nil {
			t.Fatalf("%s result.Cause = %v, want nil", gate, got.Cause)
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			sessionID := protocolsession.ProtocolSessionID{91}
			pathID := v2signal.PeerPathID{91}
			var native *nativepeer.NativePeerConnectivity
			if tc.withNative {
				native = newNativeRetired(t, clock, sessionID, pathID)
				defer native.Close(context.Background())
			}

			newPath := func(demand Demand) (*Path, context.CancelFunc) {
				ctx, cancel := context.WithCancel(t.Context())
				return &Path{
					owner:           owner,
					key:             pathKey{session: sessionID, path: pathID},
					ctx:             ctx,
					cancel:          cancel,
					demand:          demand,
					config:          PathConfig{Demand: demand, Native: native, Content: newTestLaneOwner()},
					wake:            make(chan struct{}, 1),
					resourceChanges: make(chan struct{}, 1),
					done:            make(chan struct{}),
					ready:           make(chan struct{}),
				}, cancel
			}

			// 1. stopReason()
			stopPath, stopCancel := newPath(ContentDemand)
			defer stopCancel()
			tc.setup(stopPath.ctx, stopCancel, stopPath)
			stop := stopPath.stopReason()
			if stop == nil {
				t.Fatal("stopReason() = nil, want terminal result")
			}
			assertResult(t, "stopReason", *stop, tc.wantStopped, tc.wantScope, tc.wantCause)

			// 2. executeStart() must return early as attemptUnstarted without invoking start.
			startPath, startCancel := newPath(ContentDemand)
			defer startCancel()
			tc.setup(startPath.ctx, startCancel, startPath)
			startCalled := false
			refunded := false
			gotStart := startPath.executeStart(
				func(context.Context, v2signal.Binding) (Attempt, error) {
					startCalled = true
					return newAttempt(), nil
				},
				v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
				DefaultAttemptBudget,
				func(used time.Duration) {
					refunded = true
					if used != 0 {
						t.Errorf("executeStart early stop charged %v, want 0", used)
					}
				},
			)
			if startCalled {
				t.Fatal("executeStart invoked starter despite terminal stop condition")
			}
			if !refunded {
				t.Fatal("executeStart did not settle attempt budget on early stop")
			}
			if gotStart.progress != attemptUnstarted {
				t.Fatalf("executeStart progress = %v, want attemptUnstarted", gotStart.progress)
			}
			assertResult(t, "executeStart", gotStart.result, tc.wantStopped, tc.wantScope, tc.wantCause)

			// 3. awaitContentDemand() must honor the same precedence while preserving closing atomicity.
			awaitPath, awaitCancel := newPath(BrowseDemand)
			defer awaitCancel()
			tc.setup(awaitPath.ctx, awaitCancel, awaitPath)
			awaitStop := awaitPath.awaitContentDemand()
			if awaitStop == nil {
				t.Fatal("awaitContentDemand() = nil, want terminal result")
			}
			assertResult(t, "awaitContentDemand", *awaitStop, tc.wantStopped, tc.wantScope, tc.wantCause)
			if err := awaitPath.SetDemand(ContentDemand); !errors.Is(err, ErrPathTerminal) {
				t.Fatalf("SetDemand(ContentDemand) after awaitContentDemand exit = %v, want ErrPathTerminal", err)
			}

			// 4. waitNextWave() must honor the same precedence atomically before WavePolicy,
			// BrowseDemand, or RefillWindow sleep.
			for _, mode := range []struct {
				name       string
				demand     Demand
				purpose    v2signal.ConnectionPurpose
				wavePolicy WavePolicy
			}{
				{name: "waitNextWave(WaveSinglePerNetwork)", demand: ContentDemand, wavePolicy: WaveSinglePerNetwork},
				{name: "waitNextWave(ThroughputExploration)", demand: ContentDemand, purpose: v2signal.ThroughputExploration},
				{name: "waitNextWave(BrowseDemand)", demand: BrowseDemand},
				{name: "waitNextWave(ContentDemand)", demand: ContentDemand},
			} {
				wavePath, waveCancel := newPath(mode.demand)
				defer waveCancel()
				wavePath.config.Purpose = mode.purpose
				wavePath.config.WavePolicy = mode.wavePolicy
				tc.setup(wavePath.ctx, waveCancel, wavePath)
				wave := &peerWave{path: wavePath, started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
				_, waveStop := wavePath.waitNextWave(wave)
				if waveStop == nil {
					t.Fatalf("%s = nil, want terminal result", mode.name)
				}
				assertResult(t, mode.name, *waveStop, tc.wantStopped, tc.wantScope, tc.wantCause)
				select {
				case timer := <-clock.timers:
					t.Fatalf("%s armed %v timer instead of terminating immediately", mode.name, timer.duration)
				default:
				}
				if err := wavePath.SetDemand(ContentDemand); !errors.Is(err, ErrPathTerminal) {
					t.Fatalf("SetDemand(ContentDemand) after %s exit = %v, want ErrPathTerminal", mode.name, err)
				}
			}
		})
	}

	t.Run("dormant awaitContentDemand prefers owner shutdown over concurrent retirement", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for _, stopByDemand := range []bool{true, false} {
				for iter := range 32 {
					ctx, cancel := context.WithCancel(t.Context())
					path := &Path{
						ctx:    ctx,
						cancel: cancel,
						demand: BrowseDemand,
						wake:   make(chan struct{}, 1),
					}
					done := make(chan *Result, 1)
					go func() {
						done <- path.awaitContentDemand()
					}()
					synctest.Wait()

					path.mu.Lock()
					path.retired = true
					path.signalWake()
					if stopByDemand {
						path.demand = NoDemand
						path.closing = true
						path.mu.Unlock()
						cancel()
					} else {
						cancel()
						path.mu.Unlock()
					}

					got := receive(t, done)
					cancel()
					if got == nil || !got.Stopped || got.Scope != "" || got.Cause != nil {
						t.Fatalf("stopByDemand=%v iter %d: awaitContentDemand = %+v, want Stopped", stopByDemand, iter, got)
					}
				}
			}
		})
	})

	t.Run("executeStart early stop refunds unstarted attempt budget", func(t *testing.T) {
		clock := newClock()
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		path := &Path{
			owner:           owner,
			key:             pathKey{session: protocolsession.ProtocolSessionID{92}, path: v2signal.PeerPathID{92}},
			ctx:             ctx,
			cancel:          cancel,
			demand:          ContentDemand,
			config:          PathConfig{Demand: ContentDemand, Content: newTestLaneOwner()},
			wake:            make(chan struct{}, 1),
			resourceChanges: make(chan struct{}, 1),
		}
		refund, delay := path.budget().reserve(clock.Now(), DefaultAttemptBudget)
		if refund == nil || delay != 0 {
			t.Fatalf("budget reserve = (%v, %v), want permit", refund != nil, delay)
		}
		cancel()

		wave := &peerWave{path: path, started: clock.Now(), attempts: 1, opportunities: 1}
		exec := path.executeStart(
			func(context.Context, v2signal.Binding) (Attempt, error) {
				t.Fatal("starter invoked after cancel")
				return nil, nil
			},
			v2signal.Binding{PeerPathID: path.key.path, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
			DefaultAttemptBudget,
			refund,
		)
		outcome := wave.afterAttempt(exec)
		if outcome == nil || outcome.kind != waveStopped || !outcome.result.Stopped || outcome.result.Scope != "" || outcome.result.Cause != nil {
			t.Fatalf("afterAttempt = %+v, want clean Stopped", outcome)
		}
		path.budget().mu.Lock()
		attempts, active := path.budget().attempts, path.budget().active
		path.budget().mu.Unlock()
		if attempts != AttemptsPerWindow || active != float64(ActiveTimePerWindow) {
			t.Fatalf("budget after early-stopped executeStart = (attempts=%v, active=%v), want full (%d, %v)",
				attempts, active, AttemptsPerWindow, float64(ActiveTimePerWindow))
		}
	})

	t.Run("WaveSinglePerNetwork Prepare wave exhaustion honors PeerPathRevoke in Path.run", func(t *testing.T) {
		clock := newClock()
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
		})
		defer native.Close(context.Background())

		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		sessionID := protocolsession.ProtocolSessionID{93}
		pathID := v2signal.PeerPathID{93}
		if _, err := native.SetDemand([16]byte(sessionID), pathID, true, false); err != nil {
			t.Fatal(err)
		}
		revokeBody, err := protocolsession.EncodePeerPathControl(protocolsession.PeerPathControl{
			PeerPathID:          [16]byte(pathID),
			NetworkGenerationID: [16]byte{1},
			ControlSequence:     1,
			Kind:                protocolsession.PeerPathRevoke,
		})
		if err != nil {
			t.Fatal(err)
		}

		path, err := owner.Open(t.Context(), PathConfig{
			SessionID:  sessionID,
			PeerPathID: pathID,
			Demand:     ContentDemand,
			Native:     native,
			WavePolicy: WaveSinglePerNetwork,
			Content:    newTestLaneOwner(),
			Prepare: func(_ context.Context, _ v2signal.Binding, _ time.Duration) (PreparedStarter, error) {
				// Simulate PeerPathRevoke landing while Prepare exhausts the remaining wave budget.
				if _, ok := native.ApplyControl([16]byte(sessionID), revokeBody); !ok {
					t.Errorf("ApplyControl(PeerPathRevoke) was rejected")
				}
				clock.advance(WaveBudget)
				return PreparedStarter{}, errors.New("preparation timed out")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		receive(t, path.Done())
		assertResult(t, "Path.run(WaveSinglePerNetwork Prepare+Revoke)", path.Result(), false, protocolsession.PeerFailurePathTerminal, ErrPathTerminal)
	})

	t.Run("waitNextWave inter-wave sleep still terminates when retired mid-wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			path := &Path{
				owner:           owner,
				ctx:             ctx,
				cancel:          cancel,
				demand:          ContentDemand,
				wake:            make(chan struct{}, 1),
				resourceChanges: make(chan struct{}, 1),
			}
			wave := &peerWave{path: path, started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
			done := make(chan *Result, 1)
			go func() {
				_, stop := path.waitNextWave(wave)
				done <- stop
			}()
			nextTimer(t, clock, RefillWindow)
			synctest.Wait()

			path.handleNativeChange(ctx, nativepeer.Change{Retired: true})
			got := receive(t, done)
			if got == nil {
				t.Fatal("waitNextWave = nil after mid-wait retirement, want PathTerminal")
			}
			assertResult(t, "waitNextWave(mid-wait retired)", *got, false, protocolsession.PeerFailurePathTerminal, ErrPathTerminal)
		})
	})
}
