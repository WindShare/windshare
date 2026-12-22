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
					cancel()
					if admitted {
						t.Fatalf("iter %d: awaitAttemptAdmission admitted interrupted path: result=%+v", iter, result)
					}
					if result.Stopped != tc.wantStopped || result.Scope != tc.wantScope || !errors.Is(result.Cause, tc.wantCause) {
						t.Fatalf("iter %d: result = %+v, want stopped=%v scope=%v cause=%v",
							iter, result, tc.wantStopped, tc.wantScope, tc.wantCause)
					}
					if !tc.wantStopped && takePendingRestart(path) != nil {
						t.Fatalf("iter %d: interruption left stale restartCause behind", iter)
					}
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
