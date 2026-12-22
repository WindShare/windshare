package peerset

import (
	"context"
	"encoding/base64"
	"errors"
	"net/netip"
	"sync/atomic"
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
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

func collectDirectTraceRecords(stream *diag.Stream) []diag.Record {
	stream.Close()
	var records []diag.Record
	for record := range stream.Records() {
		if record.Name() == directEventAdmitted || record.Name() == directEventClosed {
			records = append(records, record)
		}
	}
	return records
}

func assertDirectTraceCorrelation(
	t *testing.T,
	record diag.Record,
	sessionID protocolsession.ProtocolSessionID,
	binding v2signal.Binding,
	lane session.LaneIdentity,
) {
	t.Helper()
	corr := record.Correlation()
	wantSession := base64.RawURLEncoding.EncodeToString(sessionID[:])
	wantPath := base64.RawURLEncoding.EncodeToString(binding.PeerPathID[:])
	wantAttempt := base64.RawURLEncoding.EncodeToString(binding.AttemptID[:])
	if got := corr.Get("protocol_session_id").Text(); got != wantSession {
		t.Fatalf("%s protocol_session_id = %q, want %q", record.Name(), got, wantSession)
	}
	if got := corr.Get("peer_path_id").Text(); got != wantPath {
		t.Fatalf("%s peer_path_id = %q, want %q", record.Name(), got, wantPath)
	}
	if got := corr.Get("peer_attempt_id").Text(); got != wantAttempt {
		t.Fatalf("%s peer_attempt_id = %q, want %q", record.Name(), got, wantAttempt)
	}
	if got := corr.Get("lane_id").Text(); got != diag.Number(float64(lane.ID)).Text() {
		t.Fatalf("%s lane_id = %q, want %d", record.Name(), got, lane.ID)
	}
	if got := corr.Get("lane_epoch").Text(); got != diag.Number(float64(lane.Epoch)).Text() {
		t.Fatalf("%s lane_epoch = %q, want %d", record.Name(), got, lane.Epoch)
	}
}

func TestDirectPathTraceCorrelatesAdmissionAndLaneLoss(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	synctest.Test(t, func(t *testing.T) {
		sessionID := protocolsession.ProtocolSessionID{41}
		pathID := v2signal.PeerPathID{7}
		lanes := newSupervisionLaneOwner(t, sessionID)
		stream, err := diag.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}

		bindings := make(chan v2signal.Binding, 2)
		secondReady := make(chan struct{})
		lane1 := session.LaneIdentity{ID: 11, Epoch: 1}
		lane2 := session.LaneIdentity{ID: 12, Epoch: 2}
		var starts atomic.Int32

		path, err := owner.Open(t.Context(), PathConfig{
			Trace:      stream.Sink(),
			SessionID:  sessionID,
			PeerPathID: pathID,
			Demand:     ContentDemand,
			Content:    lanes,
			Start: func(_ context.Context, binding v2signal.Binding) (Attempt, error) {
				bindings <- binding
				n := starts.Add(1)
				lane := lane1
				if n > 1 {
					lane = lane2
				}
				lanes.attach(lane)
				attempt := newSelfExitingAttempt(lane, admittedOutcome)
				_ = attempt.Close()
				if n == 2 {
					close(secondReady)
				}
				return attempt, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		<-path.Ready()
		b1 := <-bindings
		lanes.lose(lane1)
		<-secondReady
		synctest.Wait()
		b2 := <-bindings
		_ = path.Close()

		records := collectDirectTraceRecords(stream)
		if len(records) != 4 {
			t.Fatalf("direct trace count = %d, want 4", len(records))
		}

		if records[0].Name() != directEventAdmitted ||
			records[0].Payload().Get("purpose").Text() != "initial" ||
			records[0].Payload().Get("attempt_sequence").Uint() != 1 ||
			records[0].Payload().Get("reason").Present() {
			t.Fatalf("record[0] = %s %+v", records[0].Name(), records[0].Payload())
		}
		assertDirectTraceCorrelation(t, records[0], sessionID, b1, lane1)

		if records[1].Name() != directEventClosed ||
			records[1].Payload().Get("purpose").Text() != "initial" ||
			records[1].Payload().Get("attempt_sequence").Uint() != 1 ||
			records[1].Payload().Get("reason").Text() != directReasonLaneLost {
			t.Fatalf("record[1] = %s %+v", records[1].Name(), records[1].Payload())
		}
		assertDirectTraceCorrelation(t, records[1], sessionID, b1, lane1)

		if records[2].Name() != directEventAdmitted ||
			records[2].Payload().Get("purpose").Text() != "recovery" ||
			records[2].Payload().Get("attempt_sequence").Uint() != 2 {
			t.Fatalf("record[2] = %s %+v", records[2].Name(), records[2].Payload())
		}
		assertDirectTraceCorrelation(t, records[2], sessionID, b2, lane2)

		if records[3].Name() != directEventClosed ||
			records[3].Payload().Get("purpose").Text() != "recovery" ||
			records[3].Payload().Get("attempt_sequence").Uint() != 2 ||
			records[3].Payload().Get("reason").Text() != directReasonOwnerClosed {
			t.Fatalf("record[3] = %s %+v", records[3].Name(), records[3].Payload())
		}
		assertDirectTraceCorrelation(t, records[3], sessionID, b2, lane2)
	})
}

func TestDirectPathTraceRecordsSupervisionCloseReasons(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	unsafeOutcome := runStubReceiverAttemptOutcome(t, true)

	t.Run("content stalled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessionID := protocolsession.ProtocolSessionID{42}
			lanes := newSupervisionLaneOwner(t, sessionID)
			stream, err := diag.NewStream(8, nil)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			lane := session.LaneIdentity{ID: 21, Epoch: 1}
			path, err := owner.Open(t.Context(), PathConfig{
				Trace:     stream.Sink(),
				SessionID: sessionID,
				Purpose:   v2signal.ThroughputExploration,
				Demand:    ContentDemand,
				Content:   lanes,
				Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
					lanes.attach(lane)
					attempt := newSelfExitingAttempt(lane, admittedOutcome)
					_ = attempt.Close()
					return attempt, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			<-path.Ready()
			if !path.recoverContentGeneration(transferlanes.Identity(lane)) {
				t.Fatal("recoverContentGeneration did not trigger restart")
			}
			<-path.Done()

			records := collectDirectTraceRecords(stream)
			if len(records) != 2 ||
				records[0].Name() != directEventAdmitted ||
				records[0].Payload().Get("purpose").Text() != "throughput" ||
				records[1].Name() != directEventClosed ||
				records[1].Payload().Get("reason").Text() != directReasonContentStalled {
				t.Fatalf("content_stalled traces = %+v", records)
			}
		})
	})

	t.Run("prewarm expired", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessionID := protocolsession.ProtocolSessionID{43}
			lanes := newSupervisionLaneOwner(t, sessionID)
			stream, err := diag.NewStream(8, nil)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			lane := session.LaneIdentity{ID: 22, Epoch: 1}
			path, err := owner.Open(t.Context(), PathConfig{
				Trace:     stream.Sink(),
				SessionID: sessionID,
				Demand:    BrowseDemand,
				Content:   lanes,
				Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
					lanes.attach(lane)
					attempt := newSelfExitingAttempt(lane, admittedOutcome)
					_ = attempt.Close()
					return attempt, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			<-path.Ready()
			time.Sleep(PrewarmRetention)
			synctest.Wait()
			_ = path.Close()

			records := collectDirectTraceRecords(stream)
			if len(records) != 2 ||
				records[0].Name() != directEventAdmitted ||
				records[1].Name() != directEventClosed ||
				records[1].Payload().Get("reason").Text() != directReasonPrewarmExpired {
				t.Fatalf("prewarm_expired traces = %+v", records)
			}
		})
	})

	t.Run("network changed and path retired", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			change    nativepeer.Change
			want      string
			wantScope protocolsession.PeerFailureRecoveryScope
			wantCause error
		}{
			{
				name:      "network generation replaced",
				change:    nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
				want:      directReasonNetworkChanged,
				wantCause: errNetworkGenerationReplaced,
			},
			{
				name:      "path retired",
				change:    nativepeer.Change{Retired: true},
				want:      directReasonPathRetired,
				wantScope: protocolsession.PeerFailurePathTerminal,
				wantCause: ErrPathTerminal,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					sessionID := protocolsession.ProtocolSessionID{44}
					lanes := newSupervisionLaneOwner(t, sessionID)
					stream, err := diag.NewStream(8, nil)
					if err != nil {
						t.Fatal(err)
					}
					owner, err := newTestPeerSet(t, Config{})
					if err != nil {
						t.Fatal(err)
					}
					lane := session.LaneIdentity{ID: 23, Epoch: 1}
					path, err := owner.Open(t.Context(), PathConfig{
						Trace:     stream.Sink(),
						SessionID: sessionID,
						Purpose:   v2signal.ThroughputExploration,
						Demand:    ContentDemand,
						Content:   lanes,
						Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
							lanes.attach(lane)
							attempt := newSelfExitingAttempt(lane, admittedOutcome)
							_ = attempt.Close()
							return attempt, nil
						},
					})
					if err != nil {
						t.Fatal(err)
					}
					<-path.Ready()
					path.mu.Lock()
					path.networkGeneration = 1
					path.mu.Unlock()
					path.handleNativeChange(t.Context(), tc.change)
					<-path.Done()

					result := path.Result()
					if result.Stopped || result.Scope != tc.wantScope || !errors.Is(result.Cause, tc.wantCause) {
						t.Fatalf("%s result = %+v, want stopped=false scope=%q cause=%v", tc.name, result, tc.wantScope, tc.wantCause)
					}
					records := collectDirectTraceRecords(stream)
					if len(records) != 2 ||
						records[1].Name() != directEventClosed ||
						records[1].Payload().Get("reason").Text() != tc.want {
						t.Fatalf("%s traces = %+v, want close reason %q", tc.name, records, tc.want)
					}
				})
			})
		}
	})

	t.Run("owner demand clear takes precedence over supervision restart and retirement", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			change nativepeer.Change
		}{
			{
				name:   "network generation replaced",
				change: nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
			},
			{
				name:   "path retired",
				change: nativepeer.Change{Retired: true},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				path := &Path{
					ctx:               ctx,
					cancel:            cancel,
					demand:            ContentDemand,
					networkGeneration: 1,
					wake:              make(chan struct{}, 1),
				}
				path.handleNativeChange(ctx, tc.change)
				if err := path.SetDemand(NoDemand); err != nil {
					t.Fatal(err)
				}
				var retention Timer
				var retainUntil <-chan time.Time
				result, reason, done := path.handleSupervisionWake(&retention, &retainUntil)
				if !done || !result.Stopped || result.Scope != "" || result.Cause != nil || reason != directReasonOwnerClosed {
					t.Fatalf("handleSupervisionWake = (%+v, %q, %v), want (Stopped, %q, true)",
						result, reason, done, directReasonOwnerClosed)
				}
			})
		}
	})

	t.Run("early lane loss pairs admitted and closed without publishing ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessionID := protocolsession.ProtocolSessionID{48}
			lanes := newSupervisionLaneOwner(t, sessionID)
			stream, err := diag.NewStream(8, nil)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			lane := session.LaneIdentity{ID: 25, Epoch: 1}
			bindings := make(chan v2signal.Binding, 1)
			path, err := owner.Open(t.Context(), PathConfig{
				Trace:     stream.Sink(),
				SessionID: sessionID,
				Purpose:   v2signal.ThroughputExploration,
				Demand:    ContentDemand,
				Content:   lanes,
				Start: func(_ context.Context, binding v2signal.Binding) (Attempt, error) {
					bindings <- binding
					// Lane retired before beginLaneSupervision checks UsableLaneDone.
					attempt := newSelfExitingAttempt(lane, admittedOutcome)
					_ = attempt.Close()
					return attempt, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			<-path.Done()
			binding := <-bindings

			if signalled(path.Ready()) {
				t.Fatal("early lane loss closed path.Ready() for a dead lane")
			}

			records := collectDirectTraceRecords(stream)
			if len(records) != 2 ||
				records[0].Name() != directEventAdmitted ||
				records[0].Payload().Get("purpose").Text() != "throughput" ||
				records[0].Payload().Get("attempt_sequence").Uint() != 1 ||
				records[0].Payload().Get("reason").Present() ||
				records[1].Name() != directEventClosed ||
				records[1].Payload().Get("reason").Text() != directReasonLaneLost {
				t.Fatalf("early lane_lost traces = %+v", records)
			}
			assertDirectTraceCorrelation(t, records[0], sessionID, binding, lane)
			assertDirectTraceCorrelation(t, records[1], sessionID, binding, lane)
		})
	})

	t.Run("session unsafe attempt emits no direct path traces", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessionID := protocolsession.ProtocolSessionID{45}
			lanes := newSupervisionLaneOwner(t, sessionID)
			stream, err := diag.NewStream(8, nil)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			path, err := owner.Open(t.Context(), PathConfig{
				Trace:     stream.Sink(),
				SessionID: sessionID,
				Demand:    ContentDemand,
				Content:   lanes,
				Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
					attempt := newSelfExitingAttempt(session.LaneIdentity{}, unsafeOutcome)
					_ = attempt.Close()
					return attempt, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			<-path.Done()

			if signalled(path.Ready()) {
				t.Fatal("session unsafe attempt closed path.Ready()")
			}

			result := path.Result()
			outcome, hasOutcome := result.AttemptOutcome()
			if result.Scope != protocolsession.PeerFailureSessionTerminal || !hasOutcome || !outcome.RequiresSessionClose() {
				t.Fatalf("session_unsafe path result = %+v outcome=%+v (has=%v)", result, outcome, hasOutcome)
			}
			if records := collectDirectTraceRecords(stream); len(records) != 0 {
				t.Fatalf("unadmitted session_unsafe path emitted traces: %+v", records)
			}
		})
	})
}

func TestDirectPathTraceSilentWhenUnadmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessionID := protocolsession.ProtocolSessionID{46}
		lanes := newSupervisionLaneOwner(t, sessionID)
		stream, err := diag.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}
		path, err := owner.Open(t.Context(), PathConfig{
			Trace:     stream.Sink(),
			SessionID: sessionID,
			Purpose:   v2signal.ThroughputExploration,
			Demand:    ContentDemand,
			Content:   lanes,
			Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
				return nil, errors.New("negotiation failed")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		<-path.Done()

		if records := collectDirectTraceRecords(stream); len(records) != 0 {
			t.Fatalf("unadmitted path emitted traces: %+v", records)
		}
	})
}

type directTraceReceiverLanes struct {
	*supervisionLaneOwner
	supervisionStubLanes
	sessionID protocolsession.ProtocolSessionID
}

func (l *directTraceReceiverLanes) ProtocolSessionID() protocolsession.ProtocolSessionID {
	return l.sessionID
}

func (l *directTraceReceiverLanes) DetachLane(lane session.LaneIdentity) bool {
	return l.supervisionLaneOwner.DetachLane(lane)
}

func TestOpenReceiverSessionForwardsTraceToDirectPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessionID := protocolsession.ProtocolSessionID{47}
		lanes := newSupervisionLaneOwner(t, sessionID)
		stream, err := diag.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}
		factory := newSupervisionStubReceiverFactory(t)
		lane := session.LaneIdentity{ID: 31, Epoch: 1}
		runtimeStub := &directTraceReceiverLanes{
			supervisionLaneOwner: lanes,
			lane:                 lane,
			onAttach: func(id session.LaneIdentity, _ protocolsession.FrameChannel) {
				lanes.attach(id)
			},
			sessionID: sessionID,
		}
		receiverSession, err := OpenReceiverSession(t.Context(), Config{}, ReceiverConfig{
			Trace:     stream.Sink(),
			Factory:   factory,
			Signaling: supervisionStubSignaling{},
			Lanes:     runtimeStub,
			Demand:    ContentDemand,
		})
		if err != nil {
			t.Fatal(err)
		}
		<-receiverSession.Ready()
		_ = receiverSession.Close()

		records := collectDirectTraceRecords(stream)
		if len(records) != 2 ||
			records[0].Name() != directEventAdmitted ||
			records[1].Name() != directEventClosed ||
			records[1].Payload().Get("reason").Text() != directReasonOwnerClosed {
			t.Fatalf("receiver session direct traces = %+v", records)
		}
		if got := records[0].Correlation().Get("lane_id").Text(); got != "31" {
			t.Fatalf("direct_path_admitted lane_id = %q, want 31", got)
		}
	})
}

func collectWaveRestartRecords(stream *diag.Stream) []diag.Record {
	stream.Close()
	var records []diag.Record
	for record := range stream.Records() {
		if record.Name() == directEventWaveRestarted {
			records = append(records, record)
		}
	}
	return records
}

func TestDirectWaveRestartedTrace(t *testing.T) {
	unsafeOutcome := runStubReceiverAttemptOutcome(t, true)

	t.Run("mid-wave switch after low remaining wave budget rotates without demand drop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			sessionID := protocolsession.ProtocolSessionID{51}
			pathID := v2signal.PeerPathID{51}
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
			attempts := make(chan *fakeAttempt, 6)
			path, err := owner.Open(t.Context(), PathConfig{
				Trace:      stream.Sink(),
				SessionID:  sessionID,
				PeerPathID: pathID,
				Demand:     ContentDemand,
				Native:     native,
				Controls:   controls,
				Content:    newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			// Reach Attempt 3 with < MinimumAttemptOpportunity left in WaveBudget.
			first := receive(t, attempts)
			nextPathTimer(t, clock, DefaultAttemptBudget)
			_ = first.Close()
			b1 := nextPathTimer(t, clock, time.Second)
			clock.advance(time.Second)
			b1.fire(clock.Now())

			second := receive(t, attempts)
			nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
			_ = second.Close()
			b2 := nextPathTimer(t, clock, 2*time.Second, nativepeer.ControlRefresh-time.Second)
			clock.advance(2 * time.Second)
			b2.fire(clock.Now())

			mappingWait := nextPathTimer(t, clock, MappingOpportunityDelay-3*time.Second,
				nativepeer.ControlRefresh-time.Second, nativepeer.ControlRefresh-3*time.Second)
			clock.advance(MappingOpportunityDelay - 3*time.Second)
			mappingWait.fire(clock.Now())

			_ = receive(t, attempts) // Attempt 3 (consumes p.deferred)
			nextPathTimer(t, clock, DefaultAttemptBudget,
				nativepeer.ControlRefresh-time.Second, nativepeer.ControlRefresh-3*time.Second,
				nativepeer.ControlRefresh-MappingOpportunityDelay)
			// Push elapsed time past WaveBudget - MinimumAttemptOpportunity, then
			// drain pre-switch startup controls so we only inspect post-switch traffic.
			clock.advance(WaveBudget - MinimumAttemptOpportunity)
			synctest.Wait()
			for len(controls.sent) > 0 {
				<-controls.sent
			}

			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			select {
			case <-attempts:
			default:
				t.Fatal("switch with low remaining wave budget did not launch replacement wave immediately")
			}
			_ = path.Close()

			// No PeerPathDemand(HoldFor=0) should be emitted across the mid-wave switch.
			for len(controls.sent) > 0 {
				body := <-controls.sent
				control, err := protocolsession.DecodePeerPathControl(body)
				if err != nil {
					t.Fatal(err)
				}
				if control.Kind == protocolsession.PeerPathDemand && control.HoldFor == 0 {
					t.Fatalf("mid-wave local switch sent spurious zero-hold demand: %+v", control)
				}
			}

			records := collectWaveRestartRecords(stream)
			if len(records) != 1 {
				t.Fatalf("wave restart trace count = %d, want 1 (%+v)", len(records), records)
			}
			rec := records[0]
			if rec.Payload().Get("reason").Text() != directReasonNetworkChanged ||
				rec.Payload().Get("network_generation_id").Uint() != 2 ||
				rec.Payload().Get("attempts").Present() {
				t.Fatalf("wave restart payload = %+v", rec.Payload())
			}
			wantSession := base64.RawURLEncoding.EncodeToString(sessionID[:])
			wantPath := base64.RawURLEncoding.EncodeToString(pathID[:])
			if rec.Correlation().Get("protocol_session_id").Text() != wantSession ||
				rec.Correlation().Get("peer_path_id").Text() != wantPath {
				t.Fatalf("wave restart correlation = %+v", rec.Correlation())
			}
		})
	})

	t.Run("inter-wave nextWave wakeup emits only for local network changes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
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
				owner:           owner,
				key:             pathKey{session: protocolsession.ProtocolSessionID{52}, path: v2signal.PeerPathID{52}},
				ctx:             t.Context(),
				demand:          ContentDemand,
				config:          PathConfig{Trace: stream.Sink(), Demand: ContentDemand},
				wake:            make(chan struct{}, 1),
				resourceChanges: make(chan struct{}, 1),
			}

			// RemoteNetworkChanged wakes waitNextWave without emitting a local wave restart.
			wave := &peerWave{path: path, started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
			path.handleNativeChange(t.Context(), nativepeer.Change{RemoteNetworkChanged: true})
			if _, stop := path.waitNextWave(wave); stop != nil {
				t.Fatalf("remote waitNextWave stop = %+v", stop)
			}

			// LocalNetworkChanged wakes waitNextWave and emits direct_wave_restarted(gen=2).
			wave = &peerWave{path: path, started: clock.Now(), attempts: AttemptsPerWave, opportunities: AttemptsPerWave}
			path.handleNativeChange(t.Context(), nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2})
			if _, stop := path.waitNextWave(wave); stop != nil {
				t.Fatalf("local waitNextWave stop = %+v", stop)
			}

			records := collectWaveRestartRecords(stream)
			if len(records) != 1 ||
				records[0].Payload().Get("reason").Text() != directReasonNetworkChanged ||
				records[0].Payload().Get("network_generation_id").Uint() != 2 ||
				records[0].Payload().Get("attempts").Present() {
				t.Fatalf("inter-wave restart records = %+v", records)
			}
		})
	})

	t.Run("session-terminal attempt on replacement lease emits no wave restart", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{53}
		pathID := v2signal.PeerPathID{53}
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

		stream, err := diag.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, 2)
		path, err := owner.Open(t.Context(), PathConfig{
			Trace:      stream.Sink(),
			SessionID:  sessionID,
			PeerPathID: pathID,
			Demand:     ContentDemand,
			Native:     native,
			Content:    newTestLaneOwner(),
			Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
				if binding.AttemptSequence == 2 {
					// Advance generation inside Start so sequence 2 installs the gen-2
					// lease directly and immediately settles SessionTerminal.
					source.mu.Lock()
					source.state.ResumeSequence++
					source.mu.Unlock()
					native.Maintain(ctx)
					clock.advance(time.Millisecond)
				}
				_, _ = native.NewPeerConnection(ctx, nativepeer.AttemptRequest{
					ProtocolSessionID: [16]byte(sessionID), Binding: binding,
				})
				if binding.AttemptSequence == 2 && native.Generation([16]byte(sessionID), pathID) != 2 {
					t.Errorf("sequence 2 generation = %d, want 2", native.Generation([16]byte(sessionID), pathID))
				}
				if binding.AttemptSequence == 2 {
					a := newSelfExitingAttempt(session.LaneIdentity{}, unsafeOutcome)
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

		first := receive(t, attempts)
		nextPathTimer(t, clock, DefaultAttemptBudget)
		_ = first.Close()
		b1 := nextPathTimer(t, clock, time.Second)
		clock.advance(time.Second)
		b1.fire(clock.Now())

		<-path.Done()
		if path.Result().Scope != protocolsession.PeerFailureSessionTerminal {
			t.Fatalf("path result = %+v, want SessionTerminal", path.Result())
		}
		if records := collectWaveRestartRecords(stream); len(records) != 0 {
			t.Fatalf("session-terminal replacement emitted wave restart traces: %+v", records)
		}
	})

	t.Run("replacement lease before notification rotates to a fresh wave and emits wave restart", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{54}
		pathID := v2signal.PeerPathID{54}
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

		stream, err := diag.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, 4)
		path, err := owner.Open(t.Context(), PathConfig{
			Trace:      stream.Sink(),
			SessionID:  sessionID,
			PeerPathID: pathID,
			Demand:     ContentDemand,
			Native:     native,
			Content:    newTestLaneOwner(),
			Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
				if binding.AttemptSequence == 2 {
					source.mu.Lock()
					source.state.ResumeSequence++
					source.mu.Unlock()
					native.Maintain(ctx)
					clock.advance(time.Millisecond)
				}
				_, _ = native.NewPeerConnection(ctx, nativepeer.AttemptRequest{
					ProtocolSessionID: [16]byte(sessionID), Binding: binding,
				})
				if binding.AttemptSequence == 2 && native.Generation([16]byte(sessionID), pathID) != 2 {
					t.Errorf("sequence 2 generation = %d, want 2", native.Generation([16]byte(sessionID), pathID))
				}
				a := newAttempt()
				attempts <- a
				return a, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		_ = receive(t, attempts).Close()
		nextPathTimer(t, clock, DefaultAttemptBudget)
		b1 := nextPathTimer(t, clock, time.Second)
		clock.advance(time.Second)
		b1.fire(clock.Now())

		// Sequence 2 installs gen-2 lease and fails; Wave 1 rotates cleanly to a fresh gen-2 wave.
		_ = receive(t, attempts).Close()
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
		_ = receive(t, attempts).Close()
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second, nativepeer.ControlRefresh-time.Second-time.Millisecond)
		nextPathTimer(t, clock, time.Second, nativepeer.ControlRefresh-time.Second, nativepeer.ControlRefresh-time.Second-time.Millisecond)
		_ = path.Close()

		records := collectWaveRestartRecords(stream)
		if len(records) != 1 ||
			records[0].Payload().Get("reason").Text() != directReasonNetworkChanged ||
			records[0].Payload().Get("network_generation_id").Uint() != 2 ||
			records[0].Payload().Get("attempts").Present() {
			t.Fatalf("replacement wave restart records = %+v", records)
		}
	})

	t.Run("zero session and path identities are omitted from correlation", func(t *testing.T) {
		stream, err := diag.NewStream(4, nil)
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{config: PathConfig{Trace: stream.Sink()}}
		path.traceDirectWaveRestarted(3)
		records := collectWaveRestartRecords(stream)
		if len(records) != 1 {
			t.Fatalf("record count = %d, want 1", len(records))
		}
		if records[0].Correlation().Get("protocol_session_id").Present() ||
			records[0].Correlation().Get("peer_path_id").Present() {
			t.Fatalf("zero identities leaked into correlation: %+v", records[0].Correlation())
		}
	})
}
