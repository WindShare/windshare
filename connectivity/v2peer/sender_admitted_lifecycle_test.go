package v2peer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/framechannel"
	coreSession "github.com/windshare/windshare/core/session"
	p "github.com/windshare/windshare/core/session/protocolsession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	transportwebrtc "github.com/windshare/windshare/transport/webrtc"
)

func TestSenderDirectPathRecoveryAcceptedWhilePreviousLaneStillOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collector := &senderObservationCollector{}
		peers := make(chan *testPeerConnection, 2)
		channels := make(chan *testPeerChannel, 2)
		factory := mustTestFactoryWithSenderCollector(t, collector, Config{
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				peer := newTestPeerConnection()
				peers <- peer
				return peer, nil
			}),
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				ch := newTestPeerChannel()
				channels <- ch
				return ch, nil
			}),
		})
		session := newTestPeerSession(51)
		handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
		stopRuntime := sync.OnceFunc(func() { stopSenderTestRuntime(t, cancel, runDone) })
		defer stopRuntime()

		firstOp, firstBinding := sendSenderTestOffer(t, handler, ctx, 52)
		peer1 := receiveTest(t, peers)
		receiveTest(t, peer1.remote)
		receiveTest(t, session.controls)

		peer1.emitDataChannel(&pion.DataChannel{})
		ch1 := receiveTest(t, channels)
		receiveTest(t, session.admissions)
		owner1 := receiveTest(t, session.ownedAdmissions)
		defer owner1.Close()

		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			_, retired := handler.retiredOperations[firstOp.ID()]
			return handler.attempts[firstOp.ID()] == nil && len(handler.inFlight) == 0 && retired
		})
		if ch1.State() != framechannel.Open || peer1.closeCalls.Load() != 0 {
			t.Fatal("first admitted direct lane closed when attempt exited")
		}

		// Simulate receiver-side direct recovery on the same PeerPathID while
		// the sender's previous direct transport is still half-open.
		recoveryBinding := firstBinding
		recoveryBinding.Purpose = v2signal.Recovery
		recoveryBinding.AttemptID[0]++
		recoveryBinding.AttemptSequence++
		recoveryBody, err := v2signal.EncodeOffer(v2signal.Offer{Binding: recoveryBinding, SDP: "v=0\r\n"})
		if err != nil {
			t.Fatal(err)
		}
		recoveryOp := testPeerOperation(testOperationID(55))
		session.lane = coreSession.LaneIdentity{ID: session.lane.ID + 1, Epoch: 1}
		if err := handler.HandleMessage(
			ctx, recoveryOp,
			testMessage(t, p.MessagePeerOffer, recoveryOp.ID(), recoveryBody),
		); err != nil {
			t.Fatalf("send recovery offer: %v", err)
		}

		peer2 := receiveTest(t, peers)
		receiveTest(t, peer2.remote)
		answer := receiveTest(t, session.controls)
		if answer.kind != p.MessagePeerAnswer || answer.operation != recoveryOp.ID() {
			t.Fatalf("recovery answer = %+v, want answer for %v", answer, recoveryOp.ID())
		}
		select {
		case failure := <-session.failures:
			t.Fatalf("recovery offer on same PeerPathID failed while old direct lane open: %+v", failure)
		default:
		}

		peer2.emitDataChannel(&pion.DataChannel{})
		ch2 := receiveTest(t, channels)
		receiveTest(t, session.admissions)
		owner2 := receiveTest(t, session.ownedAdmissions)
		defer owner2.Close()

		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			return handler.attempts[recoveryOp.ID()] == nil && len(handler.inFlight) == 0
		})
		if !senderAttemptReachedTerminal(collector.forAttempt(recoveryBinding.AttemptID), SenderAttemptAdmitted) {
			t.Fatalf("recovery attempt did not reach admitted: %+v", collector.forAttempt(recoveryBinding.AttemptID))
		}
		if ch1.State() != framechannel.Open || ch2.State() != framechannel.Open {
			t.Fatal("admitted direct lanes closed prematurely")
		}

		// Stopping Run returns immediately without blocking on core-owned lanes.
		stopRuntime()
		if peer1.closeCalls.Load() != 0 || peer2.closeCalls.Load() != 0 {
			t.Fatalf("handler stop closed core-owned peers: peer1=%d peer2=%d",
				peer1.closeCalls.Load(), peer2.closeCalls.Load())
		}
		handler.Close()
		handler.Close()
	})
}

func TestSenderDataChannelClosedBeforeOpenFailsFast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collector := &senderObservationCollector{}
		peer := newTestPeerConnection()
		channel := &testPeerChannel{
			receive: make(chan framechannel.Frame),
			opened:  make(chan struct{}),
			done:    make(chan struct{}),
		}
		channel.state.Store(uint32(framechannel.Open))
		factory := mustTestFactoryWithSenderCollector(t, collector, Config{
			NegotiationBudget: time.Minute,
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				return peer, nil
			}),
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				return channel, nil
			}),
		})
		session := newTestPeerSession(61)
		handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
		defer stopSenderTestRuntime(t, cancel, runDone)

		op, binding := sendSenderTestOffer(t, handler, ctx, 62)
		receiveTest(t, peer.remote)
		receiveTest(t, session.controls)

		peer.emitDataChannel(&pion.DataChannel{})
		synctest.Wait()

		// Close the DataChannel before Opened fires; the attempt must fail
		// immediately instead of waiting for NegotiationBudget.
		channel.Fail(transportwebrtc.ErrRemoteClosed)
		failure := receiveTest(t, session.failures)
		if failure.operation != op.ID() || failure.code != p.PeerOperationCodeAdmission {
			t.Fatalf("pre-open close failure = %+v, want admission failure for %v", failure, op.ID())
		}
		receiveTest(t, peer.closed)
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			return handler.attempts[op.ID()] == nil && len(handler.inFlight) == 0
		})
		observed := collector.forAttempt(binding.AttemptID)
		if len(observed) == 0 {
			t.Fatal("missing sender attempt observations")
		}
		last := observed[len(observed)-1]
		if last.Stage != SenderAttemptFailed || last.Failure == nil ||
			last.Failure.Termination.Cause != "remote_closed" {
			t.Fatalf("terminal observation = %+v, want remote_closed failure", last)
		}
	})
}

func TestSenderTURNRenewalNewLaneClosesBeforeOldLaneDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var elapsed atomic.Int64
		now := func() time.Time { return time.Unix(elapsed.Load(), 0) }
		factory := mustTestFactory(t, Config{
			TURNProvider: renewalTestProvider{now: now}, Now: now,
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				return newTestPeerChannel(), nil
			}),
		})
		opened := make(chan *testTURNPeer, 2)
		factory.turnPeers = func(context.Context, nativepeer.AttemptRequest, p.TURNGrant) (turnPeerConnection, error) {
			peer := &testTURNPeer{newReceiverTestPeerConnection()}
			opened <- peer
			return peer, nil
		}
		session := newTestPeerSession(71)
		oldLane := session.lane
		newLane := coreSession.LaneIdentity{ID: oldLane.ID + 1, Epoch: 1}
		drain := make(chan struct{})
		finishDrain := sync.OnceFunc(func() { close(drain) })
		retireStarted := make(chan struct{}, 1)
		session.retireReplacement = func(old, successor coreSession.LaneIdentity) bool {
			retireStarted <- struct{}{}
			<-drain
			return true
		}

		handler, ctx, stop, finished := startSenderTestRuntime(t, factory, session)
		defer stopSenderTestRuntime(t, stop, finished)
		defer finishDrain()
		synctest.Wait()

		grants := func(target ...string) []p.TURNGrant {
			t.Helper()
			return requestTestTURNGrants(t, ctx, session, uint64(elapsed.Add(60)), target...)
		}
		var opSeq byte
		sendOffer := func(binding v2signal.Binding, grant p.TURNGrantID, wantAnswer bool) {
			t.Helper()
			opSeq++
			op := sendTestTURNOffer(t, ctx, handler, opSeq, binding, grant)
			select {
			case c := <-session.controls:
				if !wantAnswer || c.kind != p.MessagePeerAnswer || c.operation != op.ID() {
					t.Fatalf("unexpected control %+v for %+v", c, binding)
				}
			case f := <-session.failures:
				if wantAnswer || f.operation != op.ID() {
					t.Fatalf("unexpected failure %+v for %+v", f, binding)
				}
			case <-time.After(peerTestTimeout):
				t.Fatal("missing TURN offer response")
			}
		}
		admit := func(peer *testTURNPeer) p.FrameChannel {
			t.Helper()
			peer.emitUnexpectedDataChannel(&pion.DataChannel{})
			receiveTest(t, session.admissions)
			owner := receiveTest(t, session.ownedAdmissions)
			synctest.Wait()
			return owner
		}

		initial := grants()
		binding := testBinding(75)
		binding.Purpose = v2signal.TURNRelay
		sendOffer(binding, initial[0].GrantID, true)
		oldOwner := admit(receiveTest(t, opened))
		defer oldOwner.Close()

		refreshed := grants("home")[0]
		session.lane = newLane
		binding.AttemptID[0]++
		binding.AttemptSequence++
		sendOffer(binding, refreshed.GrantID, true)
		newOwner := admit(receiveTest(t, opened))
		receiveTest(t, retireStarted)

		// Closing the replacement lane before the predecessor finishes draining
		// promotes the still-open predecessor back to current so overlap rules
		// remain consistent until both lanes close.
		if err := newOwner.Close(); err != nil {
			t.Fatal(err)
		}
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			tp := handler.turnPaths[binding.PeerPathID]
			return tp.current != nil && tp.current.lane == oldLane && tp.draining == nil
		})

		finishDrain()
		if err := oldOwner.Close(); err != nil {
			t.Fatal(err)
		}
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			_, exists := handler.turnPaths[binding.PeerPathID]
			return !exists
		})

		// Once both TURN lanes have closed, a fresh offer on the same path succeeds.
		third := grants("home")[0]
		binding.AttemptID[0]++
		binding.AttemptSequence++
		sendOffer(binding, third.GrantID, true)
		_ = receiveTest(t, opened)
	})
}

func makeValidTestOfferSDP(t *testing.T) string {
	t.Helper()
	pc, err := pion.NewPeerConnection(pion.Configuration{})
	if err != nil {
		t.Fatalf("create offerer PeerConnection: %v", err)
	}
	defer pc.Close()
	if _, err := pc.CreateDataChannel(transportwebrtc.ChannelLabel, transportwebrtc.DefaultDataChannelInit()); err != nil {
		t.Fatalf("create offerer DataChannel: %v", err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("create valid SDP offer: %v", err)
	}
	return offer.SDP
}

func TestSenderDirectPathRecoveryProductionNativeWiringWhilePreviousLaneStillOpen(t *testing.T) {
	pool, err := icepolicy.NewICEEndpointPool(nil)
	if err != nil {
		t.Fatal(err)
	}
	leases := make(chan *socketauthority.Lease, 4)
	native := newTestNative(t, nativepeer.Config{
		Pool:         func() icepolicy.ICEEndpointPool { return pool },
		Monitor:      networkstate.NewMonitor(processPhaseNetwork{}, time.Nanosecond),
		Reachability: reachability.New(reachability.Config{}),
		Connect: func(config pion.Configuration, request pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
			conn, connectErr := pionpeer.NewPeerConnection(config, request)
			if connectErr == nil {
				leases <- request.SocketLease
			}
			return conn, connectErr
		},
	})
	collector := &senderObservationCollector{}
	channels := make(chan *testPeerChannel, 2)
	// Leave PeerConnections nil to exercise the production nativepeer ->
	// socketauthority -> pionpeer.NewPeerConnection wiring.
	factory := mustTestFactoryWithSenderCollector(t, collector, Config{
		Native: native,
		DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
			ch := newTestPeerChannel()
			channels <- ch
			return ch, nil
		}),
	})
	session := newTestPeerSession(81)
	handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
	stopRuntime := sync.OnceFunc(func() { stopSenderTestRuntime(t, cancel, runDone) })
	defer stopRuntime()

	offerSDP := makeValidTestOfferSDP(t)
	sendOffer := func(opSeed byte, binding v2signal.Binding) p.Operation {
		t.Helper()
		body, encodeErr := v2signal.EncodeOffer(v2signal.Offer{Binding: binding, SDP: offerSDP})
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		op := testPeerOperation(testOperationID(opSeed))
		if handleErr := handler.HandleMessage(
			ctx, op, testMessage(t, p.MessagePeerOffer, op.ID(), body),
		); handleErr != nil {
			t.Fatalf("send offer seq=%d: %v", binding.AttemptSequence, handleErr)
		}
		return op
	}

	firstBinding := testBinding(82)
	firstOp := sendOffer(83, firstBinding)
	answer1 := receiveTest(t, session.controls)
	if answer1.kind != p.MessagePeerAnswer || answer1.operation != firstOp.ID() {
		t.Fatalf("first answer = %+v, want answer for %v", answer1, firstOp.ID())
	}
	lease1 := receiveTest(t, leases)
	attempt1 := handler.lookupAttempt(firstOp.ID())
	if attempt1 == nil {
		t.Fatal("first attempt missing before DataChannel delivery")
	}
	attempt1.receiveDataChannel(&pion.DataChannel{})
	ch1 := receiveTest(t, channels)
	receiveTest(t, session.admissions)
	owner1 := receiveTest(t, session.ownedAdmissions)
	defer owner1.Close()

	receiveTest(t, attempt1.done)
	handler.mu.Lock()
	if handler.attempts[firstOp.ID()] != nil || len(handler.inFlight) != 0 {
		handler.mu.Unlock()
		t.Fatal("first admitted attempt did not leave handler.inFlight")
	}
	handler.mu.Unlock()

	// Send same-PeerPathID direct recovery while the real pionpeer.Connection
	// backing owner1 is still open and holding its socketauthority Claim.
	recoveryBinding := firstBinding
	recoveryBinding.Purpose = v2signal.Recovery
	recoveryBinding.AttemptID[0]++
	recoveryBinding.AttemptSequence++
	session.lane = coreSession.LaneIdentity{ID: session.lane.ID + 1, Epoch: 1}
	recoveryOp := sendOffer(84, recoveryBinding)

	// Real Pion ICE gathering on firstOp can enqueue host candidates before
	// attempt1 stops local candidate emission on DataChannel open.
	deadline := time.NewTimer(peerTestTimeout)
	defer deadline.Stop()
	for {
		select {
		case control := <-session.controls:
			if control.kind == p.MessagePeerCandidate && control.operation == firstOp.ID() {
				continue
			}
			if control.kind != p.MessagePeerAnswer || control.operation != recoveryOp.ID() {
				t.Fatalf("recovery control = %+v, want answer for %v", control, recoveryOp.ID())
			}
		case failure := <-session.failures:
			t.Fatalf("production-wired recovery on same PeerPathID failed while prior lane open: %+v", failure)
		case <-deadline.C:
			t.Fatal("timed out waiting for production-wired recovery answer")
		}
		break
	}
	lease2 := receiveTest(t, leases)
	if lease1.SameAllocation(lease2) {
		t.Fatal("recovery attempt did not allocate an isolated socket lease")
	}
	attempt2 := handler.lookupAttempt(recoveryOp.ID())
	if attempt2 == nil {
		t.Fatal("recovery attempt missing before DataChannel delivery")
	}
	attempt2.receiveDataChannel(&pion.DataChannel{})
	ch2 := receiveTest(t, channels)
	receiveTest(t, session.admissions)
	owner2 := receiveTest(t, session.ownedAdmissions)
	defer owner2.Close()

	receiveTest(t, attempt2.done)
	handler.mu.Lock()
	if handler.attempts[recoveryOp.ID()] != nil || len(handler.inFlight) != 0 {
		handler.mu.Unlock()
		t.Fatal("recovery admitted attempt did not leave handler.inFlight")
	}
	handler.mu.Unlock()
	if !senderAttemptReachedTerminal(collector.forAttempt(recoveryBinding.AttemptID), SenderAttemptAdmitted) {
		t.Fatalf("recovery attempt did not reach admitted: %+v", collector.forAttempt(recoveryBinding.AttemptID))
	}
	if ch1.State() != framechannel.Open || ch2.State() != framechannel.Open {
		t.Fatal("admitted direct lanes closed prematurely")
	}

	stopRuntime()
	if err := owner1.Close(); err != nil {
		t.Fatalf("close first admitted direct lane: %v", err)
	}
	if err := owner2.Close(); err != nil {
		t.Fatalf("close recovery admitted direct lane: %v", err)
	}
	handler.Close()
}

type rejectedSettlementPeerSession struct {
	*testPeerSession
}

func (session *rejectedSettlementPeerSession) AdmitPeerChannel(
	_ context.Context,
	channel p.FrameChannel,
	control sendersession.PeerAdmissionControl,
) (sendersession.PeerAdmissionResult, error) {
	observed := channel
	if owner, ok := channel.(*ownedPeerDataChannel); ok {
		observed = owner.PeerDataChannel
	}
	session.admissions <- observed
	session.ownedAdmissions <- channel
	grantOperation := testOperationID(253)
	if !control.BeginAuthenticatedSettlement(grantOperation, session.lane) {
		_ = channel.Close()
		return sendersession.PeerAdmissionResult{
			Disposition:      sendersession.PeerAdmissionSilentClose,
			ResponseDelivery: sendersession.PeerResponseNotAttempted,
			LaneAttachment:   sendersession.PeerLaneAttachmentNotAttempted,
		}, context.Canceled
	}
	rejection := p.LaneRejection{Code: p.LaneRejectAdmissionLimited}
	_ = channel.Close()
	return sendersession.PeerAdmissionResult{
		SettlementBegan:  true,
		GrantOperationID: grantOperation,
		Lane:             session.lane,
		Disposition:      sendersession.PeerAdmissionRejected,
		Rejection:        rejection,
		ResponseDelivery: sendersession.PeerResponseDelivered,
		LaneAttachment:   sendersession.PeerLaneAttachmentNotAttempted,
	}, &coreSession.LaneRejectedError{Rejection: rejection}
}

type orderedFailRetirePeerSession struct {
	*testPeerSession
	mu     sync.Mutex
	events []string
}

func (session *orderedFailRetirePeerSession) FailPeerOperation(
	ctx context.Context,
	op p.Operation,
	code uint16,
	message string,
) error {
	session.mu.Lock()
	session.events = append(session.events, "fail")
	session.mu.Unlock()
	return session.testPeerSession.FailPeerOperation(ctx, op, code, message)
}

func (session *orderedFailRetirePeerSession) RetirePeerOperation(op p.Operation) bool {
	session.mu.Lock()
	session.events = append(session.events, "retire")
	session.mu.Unlock()
	return session.testPeerSession.RetirePeerOperation(op)
}

func TestSenderAttemptRetiresPeerOperationAcrossTerminalOutcomes(t *testing.T) {
	t.Run("admitted without receiver cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			peer := newTestPeerConnection()
			channel := newTestPeerChannel()
			factory := mustTestFactory(t, Config{
				PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
					return peer, nil
				}),
				DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
					return channel, nil
				}),
			})
			session := newTestPeerSession(91)
			handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
			defer stopSenderTestRuntime(t, cancel, runDone)

			op, _ := sendSenderTestOffer(t, handler, ctx, 92)
			receiveTest(t, peer.remote)
			receiveTest(t, session.controls)

			peer.emitDataChannel(&pion.DataChannel{})
			receiveTest(t, session.admissions)
			owner := receiveTest(t, session.ownedAdmissions)
			defer owner.Close()

			assertPeerState(t, func() bool {
				handler.mu.Lock()
				defer handler.mu.Unlock()
				return handler.attempts[op.ID()] == nil && len(handler.inFlight) == 0
			})
			select {
			case failure := <-session.failures:
				t.Fatalf("admitted attempt sent FailPeerOperation: %+v", failure)
			default:
			}
			session.retiredMu.Lock()
			retired := append([]p.OperationID(nil), session.retiredOps...)
			session.retiredMu.Unlock()
			if len(retired) != 1 || retired[0] != op.ID() {
				t.Fatalf("retired peer operations = %v, want [%v]", retired, op.ID())
			}
		})
	})

	t.Run("post-settlement lane rejection skips wire error and retires slot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			peer := newTestPeerConnection()
			channel := newTestPeerChannel()
			factory := mustTestFactory(t, Config{
				PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
					return peer, nil
				}),
				DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
					return channel, nil
				}),
			})
			base := newTestPeerSession(93)
			session := &rejectedSettlementPeerSession{testPeerSession: base}
			handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
			defer stopSenderTestRuntime(t, cancel, runDone)

			op, _ := sendSenderTestOffer(t, handler, ctx, 94)
			receiveTest(t, peer.remote)
			receiveTest(t, base.controls)

			peer.emitDataChannel(&pion.DataChannel{})
			receiveTest(t, base.admissions)
			receiveTest(t, base.ownedAdmissions)

			assertPeerState(t, func() bool {
				handler.mu.Lock()
				defer handler.mu.Unlock()
				return handler.attempts[op.ID()] == nil && len(handler.inFlight) == 0
			})
			select {
			case failure := <-base.failures:
				t.Fatalf("post-settlement rejection sent FailPeerOperation: %+v", failure)
			default:
			}
			base.retiredMu.Lock()
			retired := append([]p.OperationID(nil), base.retiredOps...)
			base.retiredMu.Unlock()
			if len(retired) != 1 || retired[0] != op.ID() {
				t.Fatalf("retired peer operations = %v, want [%v]", retired, op.ID())
			}
		})
	})

	t.Run("pre-settlement failure delivers FailPeerOperation strictly before RetirePeerOperation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			peer := newTestPeerConnection()
			channel := &testPeerChannel{
				receive: make(chan framechannel.Frame),
				opened:  make(chan struct{}),
				done:    make(chan struct{}),
			}
			channel.state.Store(uint32(framechannel.Open))
			factory := mustTestFactory(t, Config{
				NegotiationBudget: time.Minute,
				PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
					return peer, nil
				}),
				DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
					return channel, nil
				}),
			})
			base := newTestPeerSession(95)
			session := &orderedFailRetirePeerSession{testPeerSession: base}
			handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
			defer stopSenderTestRuntime(t, cancel, runDone)

			op, _ := sendSenderTestOffer(t, handler, ctx, 96)
			receiveTest(t, peer.remote)
			receiveTest(t, base.controls)

			peer.emitDataChannel(&pion.DataChannel{})
			synctest.Wait()
			channel.Fail(transportwebrtc.ErrRemoteClosed)

			failure := receiveTest(t, base.failures)
			if failure.operation != op.ID() {
				t.Fatalf("failure operation = %v, want %v", failure.operation, op.ID())
			}
			assertPeerState(t, func() bool {
				handler.mu.Lock()
				defer handler.mu.Unlock()
				return handler.attempts[op.ID()] == nil && len(handler.inFlight) == 0
			})
			session.mu.Lock()
			got := append([]string(nil), session.events...)
			session.mu.Unlock()
			if len(got) != 2 || got[0] != "fail" || got[1] != "retire" {
				t.Fatalf("terminal order = %v, want [fail retire]", got)
			}
		})
	})

	t.Run("rejected unstarted offer fails strictly before retiring", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			factory := mustTestFactory(t, Config{})
			base := newTestPeerSession(97)
			session := &orderedFailRetirePeerSession{testPeerSession: base}
			handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
			defer stopSenderTestRuntime(t, cancel, runDone)

			op := testPeerOperation(testOperationID(98))
			if err := handler.HandleMessage(
				ctx, op, testMessage(t, p.MessagePeerOffer, op.ID(), []byte{0xa0}),
			); err != nil {
				t.Fatalf("handle malformed peer offer: %v", err)
			}
			failure := receiveTest(t, base.failures)
			if failure.operation != op.ID() {
				t.Fatalf("failure operation = %v, want %v", failure.operation, op.ID())
			}
			synctest.Wait()
			session.mu.Lock()
			got := append([]string(nil), session.events...)
			session.mu.Unlock()
			if len(got) != 2 || got[0] != "fail" || got[1] != "retire" {
				t.Fatalf("rejectOperation order = %v, want [fail retire]", got)
			}
		})
	})
}
