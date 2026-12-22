package peerset

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/iceconfig"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
	diag "github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

func assertNoZeroHoldDemand(t *testing.T, sent <-chan []byte) {
	t.Helper()
	for len(sent) > 0 {
		control, err := protocolsession.DecodePeerPathControl(<-sent)
		if err != nil {
			t.Fatal(err)
		}
		if control.Kind == protocolsession.PeerPathDemand && control.HoldFor == 0 {
			t.Fatalf("unexpected zero-hold PeerPathDemand: %+v", control)
		}
	}
}

func TestLocalWaveRotationRegressions(t *testing.T) {
	t.Run("Prepare ErrWaveExhausted during local switch rotates without demand drop and clears prior hints", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			sessionID := protocolsession.ProtocolSessionID{61}
			pathID := v2signal.PeerPathID{61}
			stream, err := diag.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          clock.Now,
				Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			})
			defer native.Close(context.Background())
			controls := &fakePathControls{sent: make(chan []byte, 32)}
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}

			prepareBlocked := make(chan struct{})
			releasePrepare := make(chan struct{})
			attempts := make(chan *fakeAttempt, 4)
			prepareCalls := 0
			var hintsBeforeWave2Start hintFlags
			var path *Path
			path, err = owner.Open(t.Context(), PathConfig{
				Trace:      stream.Sink(),
				SessionID:  sessionID,
				PeerPathID: pathID,
				Demand:     ContentDemand,
				Native:     native,
				Controls:   controls,
				Content:    newTestLaneOwner(),
				Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
					prepareCalls++
					if prepareCalls == AttemptsPerWave {
						close(prepareBlocked)
						<-releasePrepare
						// Exhaust remaining wave time so prepareProvider wraps the error with ErrWaveExhausted.
						clock.advance(WaveBudget)
						return PreparedStarter{}, context.Canceled
					}
					gen := uint64(1)
					if prepareCalls > AttemptsPerWave {
						gen = 2
						hintsBeforeWave2Start = pendingHints(path)
					}
					return PreparedStarter{
						Close:               func() {},
						NetworkGenerationID: gen,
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

			// Spend Attempts 1 and 2 so Attempt 3 consumes p.deferred before Prepare blocks.
			_ = receive(t, attempts).Close()
			nextPathTimer(t, clock, DefaultAttemptBudget)
			b1 := nextPathTimer(t, clock, time.Second)
			clock.advance(time.Second)
			b1.fire(clock.Now())

			_ = receive(t, attempts).Close()
			nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
			b2 := nextPathTimer(t, clock, 2*time.Second, nativepeer.ControlRefresh-time.Second)
			clock.advance(2 * time.Second)
			b2.fire(clock.Now())

			mw := nextPathTimer(t, clock, MappingOpportunityDelay-3*time.Second,
				nativepeer.ControlRefresh-time.Second, nativepeer.ControlRefresh-3*time.Second)
			clock.advance(MappingOpportunityDelay - 3*time.Second)
			mw.fire(clock.Now())

			<-prepareBlocked
			synctest.Wait()
			for len(controls.sent) > 0 {
				<-controls.sent
			}

			// Switch local networks with an orthogonal remote hint while Attempt 3's
			// Prepare exhausts the old wave; Prepare failure must rotate directly
			// without dropping demand and clear prior-wave hints uniformly with nextWave.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged:  true,
				NetworkGenerationID:  2,
				RemoteNetworkChanged: true,
			})
			close(releasePrepare)
			synctest.Wait()

			wave2 := receive(t, attempts)
			if hintsBeforeWave2Start.any() {
				t.Fatalf("Wave 2 pre-start hints = %+v, want all prior-wave hints cleared on rotation", hintsBeforeWave2Start)
			}
			if hints := pendingHints(path); hints.any() {
				t.Fatalf("wave 2 attempt left unsettled hints: %+v", hints)
			}
			_ = wave2.Close()
			_ = path.Close()

			assertNoZeroHoldDemand(t, controls.sent)
			records := collectWaveRestartRecords(stream)
			if len(records) != 1 ||
				records[0].Payload().Get("reason").Text() != directReasonNetworkChanged ||
				records[0].Payload().Get("network_generation_id").Uint() != 2 ||
				records[0].Payload().Get("attempts").Present() {
				t.Fatalf("wave restart records = %+v, want 1 record (gen=2, no attempts field)", records)
			}
		})
	})

	t.Run("admitted lane local switch rotates without zero-hold demand", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			admittedOutcome := runStubReceiverAttemptOutcome(t, false)
			clock := newClock()
			sessionID := protocolsession.ProtocolSessionID{62}
			pathID := v2signal.PeerPathID{62}
			lanes := newSupervisionLaneOwner(t, sessionID)
			stream, err := diag.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          clock.Now,
				Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			})
			defer native.Close(context.Background())
			controls := &fakePathControls{sent: make(chan []byte, 32)}
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}

			attempts := make(chan *fakeAttempt, 4)
			starts := 0
			lane := session.LaneIdentity{ID: 71, Epoch: 1}
			path, err := owner.Open(t.Context(), PathConfig{
				Trace:      stream.Sink(),
				SessionID:  sessionID,
				PeerPathID: pathID,
				Demand:     ContentDemand,
				Native:     native,
				Controls:   controls,
				Content:    lanes,
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					starts++
					if starts == 1 {
						lanes.attach(lane)
						a := newSelfExitingAttempt(lane, admittedOutcome)
						_ = a.Close()
						return a, nil
					}
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			<-path.Ready()
			synctest.Wait()
			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()
			for len(controls.sent) > 0 {
				<-controls.sent
			}

			path.handleNativeChange(t.Context(), nativepeer.Change{
				RemoteMappingReady:   true,
				RemoteNetworkChanged: true,
			})
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			_ = receive(t, attempts)
			if hints := pendingHints(path); hints.any() {
				t.Fatalf("admitted switch retained stale lane hints: %+v", hints)
			}
			_ = path.Close()

			assertNoZeroHoldDemand(t, controls.sent)
			records := collectWaveRestartRecords(stream)
			if len(records) != 1 ||
				records[0].Payload().Get("reason").Text() != directReasonNetworkChanged ||
				records[0].Payload().Get("network_generation_id").Uint() != 2 ||
				records[0].Payload().Get("attempts").Present() {
				t.Fatalf("admitted switch wave restart records = %+v, want 1 record (gen=2, no attempts field)", records)
			}
		})
	})

	t.Run("admitted lane on replacement generation exits for lane_lost or content_stalled without bogus network_changed restart", func(t *testing.T) {
		admittedOutcome := runStubReceiverAttemptOutcome(t, false)
		for _, tc := range []struct {
			name           string
			admitOnAttempt int
			closeReason    string
		}{
			{name: "Attempt 2 Prepare switch then lane_lost", admitOnAttempt: 2, closeReason: directReasonLaneLost},
			{name: "Attempt 1 Prepare switch then content_stalled", admitOnAttempt: 1, closeReason: directReasonContentStalled},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					sessionID := protocolsession.ProtocolSessionID{65, byte(tc.admitOnAttempt)}
					pathID := v2signal.PeerPathID{65, byte(tc.admitOnAttempt)}
					lanes := newSupervisionLaneOwner(t, sessionID)
					stream, err := diag.NewStream(16, nil)
					if err != nil {
						t.Fatal(err)
					}
					native := newTestNative(t, nativepeer.Config{
						Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
						Now:          time.Now,
						Reachability: reachability.New(reachability.Config{Now: time.Now}),
					})
					defer native.Close(context.Background())
					owner, err := newTestPeerSet(t, Config{})
					if err != nil {
						t.Fatal(err)
					}

					prepareEntered := make(chan struct{})
					releasePrepare := make(chan struct{})
					firstAttempt := make(chan *fakeAttempt, 1)
					recoveryAttempts := make(chan *fakeAttempt, 2)
					recoveryHints := make(chan hintFlags, 1)
					lane := session.LaneIdentity{ID: 81 + uint32(tc.admitOnAttempt), Epoch: 1}
					prepareCalls := 0
					var path *Path
					path, err = owner.Open(t.Context(), PathConfig{
						Trace:      stream.Sink(),
						SessionID:  sessionID,
						PeerPathID: pathID,
						Demand:     ContentDemand,
						Native:     native,
						Content:    lanes,
						Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
							prepareCalls++
							call := prepareCalls
							if call == tc.admitOnAttempt {
								close(prepareEntered)
								<-releasePrepare
								return PreparedStarter{
									Close:               func() {},
									NetworkGenerationID: 2,
									Start: func(context.Context, v2signal.Binding) (Attempt, error) {
										lanes.attach(lane)
										a := newSelfExitingAttempt(lane, admittedOutcome)
										_ = a.Close()
										return a, nil
									},
								}, nil
							}
							if call > tc.admitOnAttempt {
								recoveryHints <- pendingHints(path)
								return PreparedStarter{
									Close:               func() {},
									NetworkGenerationID: 2,
									Start: func(context.Context, v2signal.Binding) (Attempt, error) {
										a := newAttempt()
										recoveryAttempts <- a
										return a, nil
									},
								}, nil
							}
							return PreparedStarter{
								Close:               func() {},
								NetworkGenerationID: 1,
								Start: func(context.Context, v2signal.Binding) (Attempt, error) {
									a := newAttempt()
									firstAttempt <- a
									return a, nil
								},
							}, nil
						},
					})
					if err != nil {
						t.Fatal(err)
					}

					if tc.admitOnAttempt == 2 {
						a1 := receive(t, firstAttempt)
						_ = a1.Close()
						time.Sleep(time.Second)
						synctest.Wait()
					}

					// Switch to gen 2 while the eventually admitted attempt is in Prepare,
					// so the lane runs on gen 2 while wave.replacedWatermark is still 0.
					<-prepareEntered
					path.mu.Lock()
					path.networkGeneration = 1
					path.mu.Unlock()
					path.handleNativeChange(t.Context(), nativepeer.Change{
						LocalNetworkChanged: true,
						NetworkGenerationID: 2,
					})
					close(releasePrepare)

					<-path.Ready()
					synctest.Wait()

					// Accumulate remote hints while the gen-2 lane is stably admitted.
					time.Sleep(30 * time.Minute)
					path.handleNativeChange(t.Context(), nativepeer.Change{
						RemoteMappingReady:   true,
						RemoteNetworkChanged: true,
					})
					synctest.Wait()

					if tc.closeReason == directReasonLaneLost {
						lanes.lose(lane)
					} else if !path.recoverContentGeneration(transferlanes.Identity(lane)) {
						t.Fatal("recoverContentGeneration did not trigger content_stalled recovery")
					}
					synctest.Wait()

					if hints := receive(t, recoveryHints); hints.any() {
						t.Fatalf("afterAdmittedAttempt(%s) leaked hints from admitted lane: %+v", tc.closeReason, hints)
					}
					_ = receive(t, recoveryAttempts)
					_ = path.Close()

					stream.Close()
					var closedReasons []string
					var restarts []diag.Record
					for record := range stream.Records() {
						switch record.Name() {
						case directEventClosed:
							closedReasons = append(closedReasons, record.Payload().Get("reason").Text())
						case directEventWaveRestarted:
							restarts = append(restarts, record)
						}
					}
					if len(restarts) != 0 {
						t.Fatalf("non-network exit (%s) emitted bogus direct_wave_restarted: %+v", tc.closeReason, restarts)
					}
					if !slices.Contains(closedReasons, tc.closeReason) {
						t.Fatalf("direct_path_closed reasons = %v, want %q", closedReasons, tc.closeReason)
					}
				})
			})
		}
	})

	t.Run("Prepare failure on Attempt 1 with RemoteMappingReady preserves deferred mapping window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Reachability: reachability.New(reachability.Config{Now: time.Now}),
			})
			defer native.Close(t.Context())

			attempts := make(chan *fakeAttempt, 6)
			prepareCalls := 0
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Native:  native,
				Content: newTestLaneOwner(),
				Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
					prepareCalls++
					// Fail the very first Prepare after the network switch (call 2).
					if prepareCalls == 2 {
						return PreparedStarter{}, nativepeer.ErrAdmission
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

			synctest.Wait()
			_ = receive(t, attempts)

			// Coalesce RemoteMappingReady with LocalNetworkChanged; Attempt 1 of gen 2
			// fails Prepare, settling pre-Prepare hints so Attempt 2 obeys the 1s
			// backoff and still leaves p.deferred intact for the local router's window.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
				RemoteMappingReady:  true,
			})
			synctest.Wait()
			select {
			case <-attempts:
				t.Fatal("failed gen-2 Attempt 1 Prepare bypassed 1s retry backoff")
			default:
			}
			time.Sleep(time.Second)
			synctest.Wait()
			firstGen2 := receive(t, attempts)
			_ = firstGen2.Close()

			// The final attempt of gen 2 must still wait MappingOpportunityDelay from
			// wave start (1s already elapsed before Attempt 2) for the local router.
			synctest.Wait()
			time.Sleep(MappingOpportunityDelay - time.Second - time.Nanosecond)
			synctest.Wait()
			if !path.mappingDemand() || len(attempts) != 0 {
				t.Fatal("gen 2 lost late mapping wait after Attempt 1 Prepare failure")
			}
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalMappingReady:   true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()
			select {
			case <-attempts:
			default:
				t.Fatal("LocalMappingReady did not release gen 2 final attempt")
			}
		})
	})

	t.Run("pre-wave and Attempt 1 Prepare switches emit no bogus restart and preserve STUN rotation", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{63}
		pathID := v2signal.PeerPathID{63}
		stream, err := diag.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Sub-check A: a brand-new wave superseded before any attempt launches
		// rotates silently to gen 2 without emitting direct_wave_restarted.
		ownerA, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		prePath := &Path{
			owner:           ownerA,
			key:             pathKey{session: sessionID, path: pathID},
			ctx:             t.Context(),
			demand:          ContentDemand,
			config:          PathConfig{Trace: stream.Sink(), Demand: ContentDemand},
			wake:            make(chan struct{}, 1),
			resourceChanges: make(chan struct{}, 1),
		}
		preWave := prePath.beginWave(false)
		prePath.handleNativeChange(t.Context(), nativepeer.Change{
			LocalNetworkChanged: true,
			NetworkGenerationID: 2,
		})
		if outcome := prePath.runWave(preWave); outcome.kind != waveNetworkChanged || outcome.emitRestart {
			t.Fatalf("pre-wave runWave outcome = %+v, want waveNetworkChanged without restart trace", outcome)
		}
		nextPreWave := prePath.beginWave(false)
		if nextPreWave.generation != 2 {
			t.Fatalf("pre-wave replacement generation = %d, want 2", nextPreWave.generation)
		}

		// Sub-check B: Attempt 1 switching to gen 2 during Prepare must neither
		// emit direct_wave_restarted nor reset BeginWave back to Primary STUN.
		var endpoints []icepolicy.Endpoint
		for i := range 4 {
			id := fmt.Sprint(i)
			endpoints = append(endpoints, icepolicy.Endpoint{
				ID: id, URL: "stun:stun" + id + ".example:3478",
				Family: "any", Trust: "local", Enabled: true, FailureDomain: id,
			})
		}
		pool, err := icepolicy.NewICEEndpointPool(endpoints)
		if err != nil {
			t.Fatal(err)
		}
		source := &mutableNetworkSource{
			state: networkstate.State{
				Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
			},
		}
		var capturedMu sync.Mutex
		var captured [][]iceconfig.STUNServer
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(source, time.Nanosecond),
			Now:          clock.Now,
			Pool:         func() icepolicy.ICEEndpointPool { return pool },
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			Connect: func(_ pion.Configuration, cfg pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				capturedMu.Lock()
				captured = append(captured, cfg.ICE.DiscoveryServers())
				capturedMu.Unlock()
				return nil, errors.New("capture")
			},
		})
		defer native.Close(context.Background())
		// Seed native at generation 1 before opening the path.
		native.Maintain(t.Context())
		clock.advance(time.Millisecond)

		ownerB, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, 4)
		path, err := ownerB.Open(t.Context(), PathConfig{
			Trace:      stream.Sink(),
			SessionID:  sessionID,
			PeerPathID: pathID,
			Demand:     ContentDemand,
			Native:     native,
			Content:    newTestLaneOwner(),
			Prepare: func(ctx context.Context, binding v2signal.Binding, queueWait time.Duration) (PreparedStarter, error) {
				if binding.AttemptSequence == 1 {
					source.mu.Lock()
					source.state.ResumeSequence++
					source.mu.Unlock()
					native.Maintain(ctx)
					clock.advance(time.Millisecond)
				}
				prepared, prepErr := native.PrepareAttemptWithin(ctx, nativepeer.AttemptRequest{
					ProtocolSessionID: [16]byte(sessionID), Binding: binding,
				}, queueWait)
				if prepErr != nil {
					return PreparedStarter{}, prepErr
				}
				if got := prepared.NetworkGenerationID(); got != 2 {
					t.Errorf("prepared.NetworkGenerationID() = %d, want 2", got)
				}
				return PreparedStarter{
					Close:               prepared.Close,
					NetworkGenerationID: prepared.NetworkGenerationID(),
					Start: func(ctx context.Context, _ v2signal.Binding) (Attempt, error) {
						_, _ = prepared.Start(ctx)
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

		first := receive(t, attempts)
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Millisecond)
		_ = first.Close()
		b1 := nextPathTimer(t, clock, time.Second, nativepeer.ControlRefresh-time.Millisecond)
		clock.advance(time.Second)
		b1.fire(clock.Now())

		second := receive(t, attempts)
		nextPathTimer(t, clock, DefaultAttemptBudget,
			nativepeer.ControlRefresh-time.Millisecond,
			nativepeer.ControlRefresh-time.Second,
			nativepeer.ControlRefresh-time.Second-time.Millisecond)
		_ = second.Close()
		_ = path.Close()

		capturedMu.Lock()
		got := slices.Clone(captured)
		capturedMu.Unlock()
		if len(got) < 2 {
			t.Fatalf("captured %d profiles, want at least 2", len(got))
		}
		if slices.Equal(got[0], got[1]) {
			t.Fatalf("Attempt 1 Prepare switch reset BeginWave and repeated Primary STUN: attempt1=%v attempt2=%v", got[0], got[1])
		}
		if records := collectWaveRestartRecords(stream); len(records) != 0 {
			t.Fatalf("pre-wave and Attempt 1 Prepare switches emitted bogus wave restart traces: %+v", records)
		}
	})

	t.Run("WaveSinglePerNetwork respects shared budget exhaustion without blocking", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			path, attempts := openNetworkWavePath(t, WaveSinglePerNetwork)

			for i := range AttemptsPerWindow {
				synctest.Wait()
				if len(attempts) != i+1 {
					t.Fatalf("after %d switches: %d starts, want %d", i, len(attempts), i+1)
				}
				path.handleNativeChange(t.Context(), nativepeer.Change{
					LocalNetworkChanged: true, NetworkGenerationID: uint64(i + 2),
				})
			}
			synctest.Wait()
			if !signalled(path.Done()) || !errors.Is(path.Err(), ErrWaveExhausted) {
				t.Fatalf("WaveSinglePerNetwork did not stop cleanly on budget exhaustion: %+v", path.Result())
			}
		})
	})

	t.Run("Open rejects invalid WavePolicy and nil PreparedAttempt reports zero generation", func(t *testing.T) {
		var nilPrepared *nativepeer.PreparedAttempt
		if got := nilPrepared.NetworkGenerationID(); got != 0 {
			t.Fatalf("nil PreparedAttempt.NetworkGenerationID() = %d, want 0", got)
		}
		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = owner.Open(t.Context(), PathConfig{
			Demand:     ContentDemand,
			WavePolicy: WaveSinglePerNetwork + 1,
			Content:    newTestLaneOwner(),
			Start: func(context.Context, v2signal.Binding) (Attempt, error) {
				return newAttempt(), nil
			},
		})
		if !errors.Is(err, ErrConfig) {
			t.Fatalf("Open(invalid WavePolicy) err = %v, want ErrConfig", err)
		}
	})

	t.Run("Attempt 1 Prepare failure during switch emits no bogus restart and stale-gen Start failure rotates immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stream, err := diag.NewStream(8, nil)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			prepareBlocked := make(chan struct{})
			releasePrepare := make(chan struct{})
			attempts := make(chan *fakeAttempt, 4)
			calls := 0
			var path *Path
			path, err = owner.Open(t.Context(), PathConfig{
				Trace:   stream.Sink(),
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
					calls++
					if calls == 1 {
						close(prepareBlocked)
						<-releasePrepare
						return PreparedStarter{}, nativepeer.ErrAdmission
					}
					if calls == 2 {
						// Gen 3 arrives right after gen-2 Prepare completes and before
						// executeStart samples networkGeneration; Start rejects stale gen 2.
						path.handleNativeChange(t.Context(), nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 3})
						return PreparedStarter{
							Close:               func() {},
							NetworkGenerationID: 2,
							Start: func(context.Context, v2signal.Binding) (Attempt, error) {
								return nil, nativepeer.ErrAdmission
							},
						}, nil
					}
					return PreparedStarter{
						Close:               func() {},
						NetworkGenerationID: 3,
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

			<-prepareBlocked
			path.handleNativeChange(t.Context(), nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2})
			close(releasePrepare)
			synctest.Wait()

			select {
			case a := <-attempts:
				_ = a.Close()
			default:
				t.Fatal("gen-3 switch before stale-gen Start failure did not launch immediately")
			}
			_ = path.Close()

			// Only gen 3 (not gen 2, where Attempt 1 never launched ICE) should emit restart.
			records := collectWaveRestartRecords(stream)
			if len(records) != 1 || records[0].Payload().Get("network_generation_id").Uint() != 3 {
				t.Fatalf("wave restart records = %+v, want single gen-3 restart", records)
			}
		})
	})
}

func TestNoIPTransitionDecouplesWakeupFromBackoff(t *testing.T) {
	openNativePreparedPath := func(
		t *testing.T,
		policy WavePolicy,
		sessionID protocolsession.ProtocolSessionID,
		pathID v2signal.PeerPathID,
	) (*Path, *nativepeer.NativePeerConnectivity, *mutableNetworkSource, <-chan *fakeAttempt, func() int) {
		t.Helper()
		source := &mutableNetworkSource{
			state: networkstate.State{
				Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
			},
		}
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(source, time.Nanosecond),
			Now:          time.Now,
			Reachability: reachability.New(reachability.Config{Now: time.Now}),
		})
		t.Cleanup(func() { _ = native.Close(context.Background()) })

		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, AttemptsPerWindow+2)
		var prepareErrMu sync.Mutex
		prepareErrors := 0
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID:  sessionID,
			PeerPathID: pathID,
			Demand:     ContentDemand,
			WavePolicy: policy,
			Native:     native,
			Content:    newTestLaneOwner(),
			Prepare: func(ctx context.Context, binding v2signal.Binding, queueWait time.Duration) (PreparedStarter, error) {
				prepared, prepErr := native.PrepareAttemptWithin(ctx, nativepeer.AttemptRequest{
					ProtocolSessionID: [16]byte(sessionID),
					Binding:           binding,
				}, queueWait)
				if prepErr != nil {
					prepareErrMu.Lock()
					prepareErrors++
					prepareErrMu.Unlock()
					return PreparedStarter{}, prepErr
				}
				return PreparedStarter{
					Close:               prepared.Close,
					NetworkGenerationID: prepared.NetworkGenerationID(),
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
		t.Cleanup(func() { _ = path.Close() })
		return path, native, source, attempts, func() int {
			prepareErrMu.Lock()
			defer prepareErrMu.Unlock()
			return prepareErrors
		}
	}

	transitionNetwork := func(t *testing.T, native *nativepeer.NativePeerConnectivity, source *mutableNetworkSource, addrs []networkstate.Address) {
		t.Helper()
		source.mu.Lock()
		source.state.Addresses = addrs
		source.mu.Unlock()
		native.Maintain(t.Context())
		time.Sleep(time.Millisecond)
		native.Maintain(t.Context())
	}

	for _, withRemoteHints := range []bool{false, true} {
		name := "p2p-only survives DHCP no-IP transition and wakes immediately on new IP"
		if withRemoteHints {
			name += " with coalesced remote hints"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sessionID := protocolsession.ProtocolSessionID{71}
				pathID := v2signal.PeerPathID{71}
				path, native, source, attempts, prepareErrors := openNativePreparedPath(t, WaveSinglePerNetwork, sessionID, pathID)

				synctest.Wait()
				gen1Attempt := receive(t, attempts)

				// Pre-seed orthogonal remote hints while gen 1 is active so they are
				// still pending when the empty-IP gen 2 snapshot rotates the wave.
				if withRemoteHints {
					path.handleNativeChange(t.Context(), nativepeer.Change{
						RemoteMappingReady:   true,
						RemoteNetworkChanged: true,
					})
				}
				// Simulate Wi-Fi disconnect: empty address snapshot advances native to gen 2.
				transitionNetwork(t, native, source, nil)
				synctest.Wait()

				if !signalled(gen1Attempt.Done()) {
					t.Fatal("no-IP transition did not interrupt prior-generation attempt immediately")
				}
				if signalled(path.Done()) {
					t.Fatalf("p2p-only died immediately during no-IP transition: %+v", path.Result())
				}
				if got := prepareErrors(); got != 1 {
					t.Fatalf("gen-2 immediate Prepare failures = %d, want 1 (hints bypassed Attempt 1 backoff)", got)
				}

				// Wait 2s through DHCP grace period: gen-2 Prepare fails with ErrInvalid
				// under normal backoff without spending shared attempts or killing p2p-only.
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if signalled(path.Done()) {
					t.Fatalf("p2p-only exhausted wave during 2s DHCP transition: %+v", path.Result())
				}

				// DHCP assigns a new IP (gen 3); path must wake at 0ms and grant a full wave.
				transitionNetwork(t, native, source, []networkstate.Address{
					{IP: netip.MustParseAddr("192.0.2.2"), InterfaceIndex: 2},
				})
				synctest.Wait()

				select {
				case gen3First := <-attempts:
					_ = gen3First.Close()
				default:
					t.Fatal("new IP after DHCP transition did not launch gen-3 Attempt 1 immediately")
				}
				// Verify gen 3 still owns a complete wave (Attempt 2 after 1s, Attempt 3 after mapping window).
				time.Sleep(time.Second)
				synctest.Wait()
				gen3Second := receive(t, attempts)
				_ = gen3Second.Close()

				time.Sleep(MappingOpportunityDelay - time.Second - time.Nanosecond)
				synctest.Wait()
				if len(attempts) != 0 {
					t.Fatal("gen 3 lost its late mapping opportunity after DHCP recovery")
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				gen3Third := receive(t, attempts)
				_ = gen3Third.Close()

				time.Sleep(3 * time.Second)
				synctest.Wait()
				if !signalled(path.Done()) || !errors.Is(path.Err(), ErrWaveExhausted) {
					t.Fatalf("p2p-only did not stop cleanly after gen-3 wave exhausted: %+v", path.Result())
				}
			})
		})
	}

	t.Run("p2p-only converges to ErrWaveExhausted in sustained offline mode without hanging", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessionID := protocolsession.ProtocolSessionID{72}
			pathID := v2signal.PeerPathID{72}
			path, native, source, attempts, _ := openNativePreparedPath(t, WaveSinglePerNetwork, sessionID, pathID)

			synctest.Wait()
			_ = receive(t, attempts)

			// Permanent offline (airplane mode): empty snapshot gen 2.
			transitionNetwork(t, native, source, nil)
			synctest.Wait()
			if signalled(path.Done()) {
				t.Fatalf("p2p-only terminated in <1ms on offline transition: %+v", path.Result())
			}

			// 1s + 2s + 7s (MappingOpportunityDelay to 10s) + 3s = 13s total.
			time.Sleep(MappingOpportunityDelay + 3*time.Second - time.Nanosecond)
			synctest.Wait()
			if signalled(path.Done()) {
				t.Fatalf("p2p-only exited before bounded offline backoff window completed: %+v", path.Result())
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if !signalled(path.Done()) || !errors.Is(path.Err(), ErrWaveExhausted) {
				t.Fatalf("p2p-only did not converge to ErrWaveExhausted after offline backoff: %+v", path.Result())
			}
		})
	})

	for _, withRemoteNetwork := range []bool{false, true} {
		name := "auto does not bypass RefillWindow to spin a second wave on empty gen"
		if withRemoteNetwork {
			name += " with coalesced RemoteNetworkChanged"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sessionID := protocolsession.ProtocolSessionID{73}
				pathID := v2signal.PeerPathID{73}
				path, native, source, attempts, prepareErrors := openNativePreparedPath(t, WaveRetryContinuous, sessionID, pathID)

				synctest.Wait()
				_ = receive(t, attempts)

				if withRemoteNetwork {
					path.handleNativeChange(t.Context(), nativepeer.Change{RemoteNetworkChanged: true})
				}
				transitionNetwork(t, native, source, nil)
				synctest.Wait()
				if got := prepareErrors(); got != 1 {
					t.Fatalf("gen-2 immediate Prepare failures = %d, want 1 (hints bypassed Attempt 1 backoff)", got)
				}

				// Exhaust the single empty-IP wave over its 13s backoff + mapping window.
				time.Sleep(MappingOpportunityDelay + 3*time.Second)
				synctest.Wait()

				// Stay offline for another 30s inside RefillWindow; auto must NOT spin
				// a second wave on the same empty generation (only 3 Prepare errors total).
				time.Sleep(30 * time.Second)
				synctest.Wait()
				if got := prepareErrors(); got != AttemptsPerWave {
					t.Fatalf("empty-IP Prepare failures = %d, want exactly %d (bypassed RefillWindow)", got, AttemptsPerWave)
				}

				// Once a usable IP arrives later, RefillWindow wakes immediately at 0ms.
				transitionNetwork(t, native, source, []networkstate.Address{
					{IP: netip.MustParseAddr("192.0.2.3"), InterfaceIndex: 3},
				})
				synctest.Wait()
				select {
				case <-attempts:
				default:
					t.Fatal("usable IP arriving during RefillWindow did not wake auto immediately")
				}
			})
		})
	}

	t.Run("Start-only offline path with pending RemoteNetworkChanged honors backoff and RefillWindow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			var starts sync.Mutex
			startCalls := 0
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					starts.Lock()
					startCalls++
					starts.Unlock()
					return nil, errors.New("no route to host")
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			synctest.Wait()
			// Deliver RemoteNetworkChanged during Attempt 1's 1s backoff; Attempt 2
			// wakes immediately, fails synchronously, and settles the hint so Attempt 3
			// obeys its 2s backoff and RefillWindow is not bypassed.
			path.handleNativeChange(t.Context(), nativepeer.Change{RemoteNetworkChanged: true})
			synctest.Wait()

			starts.Lock()
			afterWake := startCalls
			starts.Unlock()
			if afterWake != 2 {
				t.Fatalf("start calls after RemoteNetworkChanged wake = %d, want 2 (0ms spin past backoff)", afterWake)
			}

			// Attempt 3 must wait the full 2s backoff, and Wave 1 must enter RefillWindow after 3s.
			time.Sleep(2*time.Second - time.Nanosecond)
			synctest.Wait()
			starts.Lock()
			beforeThird := startCalls
			starts.Unlock()
			if beforeThird != 2 {
				t.Fatalf("start calls before 2s backoff elapsed = %d, want 2", beforeThird)
			}
			time.Sleep(time.Nanosecond + 3*time.Second + 10*time.Second)
			synctest.Wait()
			starts.Lock()
			afterRefillSleep := startCalls
			starts.Unlock()
			if afterRefillSleep != AttemptsPerWave {
				t.Fatalf("start calls during RefillWindow = %d, want %d (hint bypassed RefillWindow)", afterRefillSleep, AttemptsPerWave)
			}
		})
	})
}
