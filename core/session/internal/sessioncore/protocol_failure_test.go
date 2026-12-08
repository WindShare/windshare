package sessioncore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestProtocolErrorTracingLeavesDisabledInboundHotPathUnbound(t *testing.T) {
	runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
	id := protocolsession.OperationID(0x51)
	message, _ := protocolsession.NewMessage(protocolsession.MessageOperationError, &id, []byte{0xf6})
	call := newOperationCall(id, protocolsession.MessageOpenRevisions, time.Time{}, 0, false, false)
	if err := call.enqueue(operationResponse{message: message}); err != nil {
		t.Fatal(err)
	}
	if call.traceCause != sessionobs.ProtocolOperationCauseNone {
		t.Fatal("disabled trace retained failure")
	}
	if runtime.protocolOperationTracingEnabled() {
		t.Fatal("disabled trace unexpectedly enabled")
	}
}

func TestRuntimeStoppingUnifiesOperationTerminationAndFatalPump(t *testing.T) {
	t.Run("TerminateLocal immediately marks runtime stopping and closes lane selection", func(t *testing.T) {
		runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
		if runtime.Stopping() {
			t.Fatal("fresh runtime reported stopping")
		}
		if err := runtime.operations.TerminateLocal(); err != nil {
			t.Fatal(err)
		}
		if !runtime.Stopping() {
			t.Fatal("runtime did not report stopping immediately after TerminateLocal")
		}
		if _, err := runtime.lanes.selectLane(nil); !errors.Is(err, session.ErrRuntimeClosed) {
			t.Fatalf("selectLane after TerminateLocal = %v, want ErrRuntimeClosed", err)
		}
	})

	t.Run("fatal pump cancels runtime lifetime before blocked lane writer unwinds", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		t.Cleanup(func() {
			_ = base.Close()
			_ = peer.Close()
		})
		blocking := &blockingRuntimeLaneChannel{
			memoryChannel: base, started: make(chan struct{}), release: make(chan struct{}),
		}
		share, keys := newTestSenderSessionKeys(t, 41)
		t.Cleanup(keys.Destroy)
		runtime, err := New(Config{
			Share: share, Role: protocolsession.RoleReceiver, Keys: keys,
			LaneID: 1, Channel: blocking, Random: &deterministicReader{next: 43},
			Validator: permissiveInboundAuthenticator(),
		})
		if err != nil {
			t.Fatal(err)
		}
		runtime.Start()
		t.Cleanup(func() {
			close(blocking.release)
			runtime.Close()
		})

		lane := runtime.lanes.active[runtime.initial.ID]
		id := protocolsession.OperationID(1)
		parkMsg, err := protocolsession.NewMessage(protocolsession.MessageListChildren, &id, []byte{0xa0})
		if err != nil {
			t.Fatal(err)
		}
		if err := lane.writer.EnqueueControl(parkMsg, nil); err != nil {
			t.Fatal(err)
		}
		select {
		case <-blocking.started:
		case <-time.After(2 * time.Second):
			t.Fatal("lane writer did not park on blocked transport send")
		}

		// Deliver an authenticated MessageSessionTerminal while the lane writer is
		// still blocked inside Send; runtime lifetime must cancel immediately.
		sealer, err := protocolsession.NewEnvelopeSealer(
			keys.SenderToReceiver(),
			protocolsession.EnvelopeBinding{
				ShareInstance: runtime.share, ProtocolSessionID: runtime.sessionID,
				LaneID: runtime.initial.ID, LaneEpoch: runtime.initial.Epoch,
				Direction: protocolsession.DirectionSenderToReceiver,
			},
			&deterministicReader{next: 44},
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sealer.Destroy)
		termBody, err := protocolsession.EncodeSessionTerminal(protocolsession.SessionTerminal{
			Code: session.SessionStoppedCode, Message: "stop",
		})
		if err != nil {
			t.Fatal(err)
		}
		termMsg, err := protocolsession.NewMessage(protocolsession.MessageSessionTerminal, nil, termBody)
		if err != nil {
			t.Fatal(err)
		}
		pt, err := protocolsession.EncodeMessage(termMsg)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := sealer.Seal(pt)
		if err != nil {
			t.Fatal(err)
		}
		if err := peer.Send(context.Background(), sealed.Frame); err != nil {
			t.Fatal(err)
		}

		select {
		case <-runtime.Lifetime().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("runtime lifetime remained open while lane writer was blocked")
		}
		if !runtime.Stopping() || !errors.Is(runtime.Err(), protocolsession.ErrPeerSessionTerminal) {
			t.Fatalf("stopping=%v err=%v, want stopping=true ErrPeerSessionTerminal", runtime.Stopping(), runtime.Err())
		}
	})
}

func sealTestInboundFrame(
	t *testing.T,
	runtime *Runtime,
	lane *RuntimeLane,
	message protocolsession.Message,
) framechannel.Frame {
	t.Helper()
	direction, err := runtime.role.InboundDirection()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := protocolsession.NewEnvelopeSealer(
		trafficKey(runtime.keys, direction),
		protocolsession.EnvelopeBinding{
			ShareInstance:     runtime.share,
			ProtocolSessionID: runtime.sessionID,
			LaneID:            lane.identity.ID,
			LaneEpoch:         lane.identity.Epoch,
			Direction:         direction,
		},
		&deterministicReader{next: 71},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sealer.Destroy)
	plaintext, err := protocolsession.EncodeMessage(message)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := sealer.Seal(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	return sealed.Frame
}

func newTestSessionStoppedMessage(t *testing.T) protocolsession.Message {
	t.Helper()
	body, err := protocolsession.EncodeSessionTerminal(protocolsession.SessionTerminal{
		Code: session.SessionStoppedCode, Message: "stop",
	})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := protocolsession.NewMessage(protocolsession.MessageSessionTerminal, nil, body)
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestAcceptFrameCommitsTerminationBeforeSealingOperations(t *testing.T) {
	t.Run("inbound MessageSessionTerminal commits PeerStopped before ForcedClose can race", func(t *testing.T) {
		runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
		t.Cleanup(runtime.AbortBeforeStart)
		observed := make(chan Termination, 1)
		runtime.terminationObserver = TerminationObserverFunc(func(event Termination) { observed <- event })
		lane := runtime.lanes.active[runtime.initial.ID]
		frame := sealTestInboundFrame(t, runtime, lane, newTestSessionStoppedMessage(t))

		err := runtime.lanes.acceptFrame(lane, frame)
		if !session.PeerStopped(err) {
			t.Fatalf("acceptFrame err = %v, want PeerStopped", err)
		}
		if !runtime.Stopping() || !errors.Is(runtime.Lifetime().Err(), context.Canceled) || !runtime.operations.Terminated() {
			t.Fatalf("post-acceptFrame state: stopping=%v lifetime=%v terminated=%v",
				runtime.Stopping(), runtime.Lifetime().Err(), runtime.operations.Terminated())
		}
		if !session.PeerStopped(runtime.Err()) {
			t.Fatalf("runtime.Err() = %v, want PeerStopped", runtime.Err())
		}
		// A concurrent caller unwinding into BeginClose must not overwrite the cause.
		runtime.BeginClose()
		if !session.PeerStopped(runtime.Err()) {
			t.Fatalf("runtime.Err() after BeginClose = %v, want PeerStopped", runtime.Err())
		}
		event := awaitTermination(t, observed)
		assertTermination(t, event, runtime.sessionID, TerminationPeerTerminal)
		nodes := event.Failure.Nodes()
		if event.Failure.Source() != string(runtimeFailureSourceLanePump) || len(nodes) == 0 ||
			nodes[len(nodes)-1].Message != protocolsession.ErrPeerSessionTerminal.Error() {
			t.Fatalf("unexpected terminal snapshot: %#v", event.Failure)
		}
		requests := NewRequests(runtime)
		if _, rpcErr := requests.Begin(context.Background(), protocolsession.MessageListChildren, []byte{0xa0}); !session.PeerStopped(rpcErr) || !errors.Is(rpcErr, session.ErrRuntimeClosed) {
			t.Fatalf("RPC after inbound SessionTerminal = %v, want ErrRuntimeClosed + PeerStopped", rpcErr)
		}
	})

	t.Run("inbound protocol fault commits TerminationFailed synchronously before ForcedClose", func(t *testing.T) {
		runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
		t.Cleanup(runtime.AbortBeforeStart)
		observed := make(chan Termination, 1)
		runtime.terminationObserver = TerminationObserverFunc(func(event Termination) { observed <- event })
		lane := runtime.lanes.active[runtime.initial.ID]

		err := runtime.lanes.acceptFrame(lane, framechannel.Frame{0xff})
		if !errors.Is(err, protocolsession.ErrEnvelopeRejected) {
			t.Fatalf("acceptFrame err = %v, want ErrEnvelopeRejected", err)
		}
		if !runtime.Stopping() || !errors.Is(runtime.Lifetime().Err(), context.Canceled) || !runtime.operations.Terminated() {
			t.Fatalf("post-fault state: stopping=%v lifetime=%v terminated=%v",
				runtime.Stopping(), runtime.Lifetime().Err(), runtime.operations.Terminated())
		}
		if !errors.Is(runtime.Err(), protocolsession.ErrEnvelopeRejected) {
			t.Fatalf("runtime.Err() = %v, want ErrEnvelopeRejected", runtime.Err())
		}
		runtime.BeginClose()
		if !errors.Is(runtime.Err(), protocolsession.ErrEnvelopeRejected) {
			t.Fatalf("runtime.Err() after BeginClose = %v, want ErrEnvelopeRejected", runtime.Err())
		}
		event := awaitTermination(t, observed)
		assertTermination(t, event, runtime.sessionID, TerminationFailed)
	})

	t.Run("capacity waiter woken by MessageSessionTerminal always observes PeerStopped", func(t *testing.T) {
		runtime, _ := newUnstartedRuntimeWithPolicy(
			t, protocolsession.RoleReceiver, protocolsession.OperationLimits{MaxActive: 1, MaxRecentTombstones: 8}, nil,
		)
		t.Cleanup(runtime.AbortBeforeStart)
		requests := NewRequests(runtime)
		id := protocolsession.OperationID(1)
		occupying, err := protocolsession.NewMessage(protocolsession.MessageListChildren, &id, []byte{0xa0})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, release, err := runtime.operations.AdmitOutboundRequest(occupying, nil); err != nil {
			t.Fatal(err)
		} else {
			release(true)
		}

		waiting := make(chan struct{})
		rpcDone := make(chan error, 1)
		go func() {
			err := runtime.operations.WaitForCapacity(context.Background(), func() { close(waiting) })
			// Immediately mimic an unwinding receiver observing Stopping/Err/BeginClose.
			if !runtime.Stopping() || runtime.Lifetime().Err() == nil || !session.PeerStopped(runtime.Err()) {
				rpcDone <- errors.New("capacity waiter observed Stopping/ErrSessionTerminated before PeerStopped committed")
				return
			}
			runtime.BeginClose()
			if err != nil && !errors.Is(err, protocolsession.ErrSessionTerminated) {
				rpcDone <- err
				return
			}
			rpcDone <- nil
		}()
		<-waiting

		lane := runtime.lanes.active[runtime.initial.ID]
		frame := sealTestInboundFrame(t, runtime, lane, newTestSessionStoppedMessage(t))
		if err := runtime.lanes.acceptFrame(lane, frame); !session.PeerStopped(err) {
			t.Fatalf("acceptFrame err = %v, want PeerStopped", err)
		}
		if err := <-rpcDone; err != nil {
			t.Fatal(err)
		}
		if _, rpcErr := requests.Begin(context.Background(), protocolsession.MessageListChildren, []byte{0xa0}); !session.PeerStopped(rpcErr) {
			t.Fatalf("subsequent RPC err = %v, want PeerStopped", rpcErr)
		}
	})

	t.Run("sender rejects inbound MessageSessionTerminal when live and drops it during terminal fanout", func(t *testing.T) {
		liveSender, _ := newUnstartedRuntime(t, protocolsession.RoleSender)
		t.Cleanup(liveSender.AbortBeforeStart)
		observed := make(chan Termination, 1)
		liveSender.terminationObserver = TerminationObserverFunc(func(event Termination) { observed <- event })
		liveLane := liveSender.lanes.active[liveSender.initial.ID]
		liveFrame := sealTestInboundFrame(t, liveSender, liveLane, newTestSessionStoppedMessage(t))

		err := liveSender.lanes.acceptFrame(liveLane, liveFrame)
		if !errors.Is(err, protocolsession.ErrInvalidDirection) {
			t.Fatalf("live sender acceptFrame(SessionTerminal) = %v, want ErrInvalidDirection", err)
		}
		if !errors.Is(liveSender.Err(), protocolsession.ErrInvalidDirection) || liveSender.Lifetime().Err() == nil {
			t.Fatalf("live sender state: err=%v lifetime=%v", liveSender.Err(), liveSender.Lifetime().Err())
		}
		assertTermination(t, awaitTermination(t, observed), liveSender.sessionID, TerminationFailed)

		stoppingSender, _ := newUnstartedRuntime(t, protocolsession.RoleSender)
		t.Cleanup(stoppingSender.AbortBeforeStart)
		if err := stoppingSender.lanes.acceptTerminal(); err != nil {
			t.Fatal(err)
		}
		stoppingLane := stoppingSender.lanes.active[stoppingSender.initial.ID]
		stoppingFrame := sealTestInboundFrame(t, stoppingSender, stoppingLane, newTestSessionStoppedMessage(t))
		if err := stoppingSender.lanes.acceptFrame(stoppingLane, stoppingFrame); err != nil {
			t.Fatalf("stopping sender acceptFrame(SessionTerminal) = %v, want nil drop", err)
		}
		if stoppingSender.Lifetime().Err() != nil || stoppingSender.Err() != nil {
			t.Fatalf("stopping sender terminal fanout disturbed: lifetime=%v err=%v",
				stoppingSender.Lifetime().Err(), stoppingSender.Err())
		}
	})

	t.Run("late inbound fault or terminal after BeginClose does not pollute runtime error", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			frame func(t *testing.T, runtime *Runtime, lane *RuntimeLane) framechannel.Frame
		}{
			{
				name: "corrupt frame",
				frame: func(*testing.T, *Runtime, *RuntimeLane) framechannel.Frame {
					return framechannel.Frame{0xff}
				},
			},
			{
				name: "MessageSessionTerminal",
				frame: func(t *testing.T, runtime *Runtime, lane *RuntimeLane) framechannel.Frame {
					return sealTestInboundFrame(t, runtime, lane, newTestSessionStoppedMessage(t))
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
				t.Cleanup(runtime.AbortBeforeStart)
				runtime.BeginClose()
				lane := runtime.lanes.active[runtime.initial.ID]
				_ = runtime.lanes.acceptFrame(lane, tc.frame(t, runtime, lane))
				if runtime.Err() != nil {
					t.Fatalf("runtime.Err() after ForcedClose + late %s = %v, want nil", tc.name, runtime.Err())
				}
				if !runtime.operations.Terminated() {
					t.Fatal("operation table was not sealed after late frame")
				}
			})
		}
	})
}

func TestOperationTableAndInboundQueueRejectSessionTerminal(t *testing.T) {
	runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
	t.Cleanup(runtime.AbortBeforeStart)

	activeID := protocolsession.OperationID(1)
	activeReq, err := protocolsession.NewMessage(protocolsession.MessageListChildren, &activeID, []byte{0xa0})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, release, admitErr := runtime.operations.AdmitOutboundRequest(activeReq, nil); admitErr != nil {
		t.Fatal(admitErr)
	} else {
		release(true)
	}

	retiredID := protocolsession.OperationID(2)
	retiredReq, err := protocolsession.NewMessage(protocolsession.MessageListChildren, &retiredID, []byte{0xa0})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, release, admitErr := runtime.operations.AdmitOutboundRequest(retiredReq, nil); admitErr != nil {
		t.Fatal(admitErr)
	} else {
		release(true)
	}
	if _, cancelErr := runtime.operations.CancelOperation(retiredID); cancelErr != nil {
		t.Fatal(cancelErr)
	}

	terminal := newTestSessionStoppedMessage(t)

	adm, err := runtime.operations.ObserveInbound(protocolsession.DirectionSenderToReceiver, runtime.initial, terminal)
	if !errors.Is(err, protocolsession.ErrUnexpectedOperation) || adm.disposition != protocolsession.OperationDrop {
		t.Fatalf("ObserveInbound(SessionTerminal) = (disp=%d, err=%v), want (OperationDrop, ErrUnexpectedOperation)", adm.disposition, err)
	}
	if runtime.operations.Terminated() || runtime.Stopping() || runtime.Lifetime().Err() != nil {
		t.Fatalf("ObserveInbound(SessionTerminal) mutated lifecycle: terminated=%v stopping=%v lifetime=%v",
			runtime.operations.Terminated(), runtime.Stopping(), runtime.Lifetime().Err())
	}
	if runtime.operations.ActiveCount() != 1 || runtime.operations.TombstoneCount() != 1 {
		t.Fatalf("ObserveInbound(SessionTerminal) cleared operation state: active=%d tombstones=%d",
			runtime.operations.ActiveCount(), runtime.operations.TombstoneCount())
	}

	disposition, err := runtime.inbound.RouteInbound(runtime.initial, terminal)
	if !errors.Is(err, protocolsession.ErrUnexpectedOperation) || disposition != protocolsession.OperationDrop {
		t.Fatalf("RouteInbound(SessionTerminal) = (disp=%d, err=%v), want (OperationDrop, ErrUnexpectedOperation)", disposition, err)
	}
	if runtime.operations.Terminated() || runtime.operations.ActiveCount() != 1 ||
		len(runtime.inbound.control) != 0 || len(runtime.inbound.data) != 0 {
		t.Fatalf("RouteInbound(SessionTerminal) altered state: terminated=%v active=%d control=%d data=%d",
			runtime.operations.Terminated(), runtime.operations.ActiveCount(),
			len(runtime.inbound.control), len(runtime.inbound.data))
	}

	adm, err = runtime.operations.ObserveInbound(protocolsession.DirectionReceiverToSender, runtime.initial, terminal)
	if !errors.Is(err, protocolsession.ErrInvalidDirection) || adm.disposition != protocolsession.OperationDrop {
		t.Fatalf("ObserveInbound(reverse SessionTerminal) = (disp=%d, err=%v), want (OperationDrop, ErrInvalidDirection)", adm.disposition, err)
	}

	if err := runtime.operations.TerminateLocal(); err != nil {
		t.Fatal(err)
	}
	adm, err = runtime.operations.ObserveInbound(protocolsession.DirectionSenderToReceiver, runtime.initial, terminal)
	if err != nil || adm.disposition != protocolsession.OperationDrop {
		t.Fatalf("post-terminal ObserveInbound(SessionTerminal) = (disp=%d, err=%v), want (OperationDrop, nil)", adm.disposition, err)
	}
}
