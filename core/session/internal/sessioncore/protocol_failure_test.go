package sessioncore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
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

func TestIsPureShutdownError(t *testing.T) {
	t.Run("accepts shutdown sentinels, MarkNotSent, and nested joins", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"runtime closed", session.ErrRuntimeClosed},
			{"operation missing", session.ErrOperationMissing},
			{"session terminated", protocolsession.ErrSessionTerminated},
			{"writer stopped", protocolsession.ErrWriterStopped},
			{"writer terminal", protocolsession.ErrWriterTerminal},
			{"marked not sent", protocolsession.MarkNotSent(protocolsession.ErrWriterStopped)},
			{"join with nil", errors.Join(session.ErrRuntimeClosed, nil)},
			{"nested join", errors.Join(errors.Join(session.ErrOperationMissing, protocolsession.MarkNotSent(protocolsession.ErrSessionTerminated)), session.ErrRuntimeClosed)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if !IsPureShutdownError(tc.err) {
					t.Fatalf("IsPureShutdownError(%v) = false, want true", tc.err)
				}
			})
		}
	})

	t.Run("fails closed on semantic boundaries, unknown wrappers, and unrelated causes", func(t *testing.T) {
		sessionFault, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol)
		if err != nil {
			t.Fatal(err)
		}
		boundaryErr := transferfault.Wrap(sessionFault, session.ErrRuntimeClosed)
		customWrapped := fmt.Errorf("custom wrapper must not be stripped: %w", session.ErrRuntimeClosed)
		laneErr := protocolsession.MarkNotSent(&laneDeliveryError{err: errors.New("write failed")})
		unrelatedJoin := errors.Join(session.ErrRuntimeClosed, errors.New("other error"))

		for _, tc := range []struct {
			name string
			err  error
		}{
			{"nil", nil},
			{"bare ErrNotSent", protocolsession.ErrNotSent},
			{"boundary error", boundaryErr},
			{"marked boundary error", protocolsession.MarkNotSent(boundaryErr)},
			{"arbitrary single wrapper", customWrapped},
			{"lane delivery error", laneErr},
			{"unrelated sibling", unrelatedJoin},
			{"empty multi-error", emptyErrorTree{}},
			{"context canceled", context.Canceled},
			{"marked context canceled", protocolsession.MarkNotSent(context.Canceled)},
			{"rpc delivery wrapper", &rpcDeliveryWrapper{sentinel: errRequestNotDelivered, cause: session.ErrRuntimeClosed}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if IsPureShutdownError(tc.err) {
					t.Fatalf("IsPureShutdownError(%v) = true, want false", tc.err)
				}
			})
		}

		deep := error(session.ErrRuntimeClosed)
		for range maxPeerStoppingErrorDepth + 4 {
			deep = errors.Join(deep, session.ErrRuntimeClosed)
		}
		if IsPureShutdownError(deep) {
			t.Fatal("IsPureShutdownError accepted error exceeding depth limit")
		}
	})
}

func TestRPCPeerStoppingErrorsNormalizeAtProducer(t *testing.T) {
	runtimeErr := fmt.Errorf("pump failed: %w", errors.New("peer stopped"))
	runtime := &Runtime{err: runtimeErr}

	notSent := rpcNotSentError(runtime, protocolsession.MessagePeerOffer, errRequestNotDelivered, protocolsession.MarkNotSent(protocolsession.ErrWriterStopped), true)
	if !errors.Is(notSent, session.ErrRuntimeClosed) || !protocolsession.IsNotSent(notSent) || errors.Unwrap(notSent) != session.ErrRuntimeClosed {
		t.Fatalf("peer not-sent stopping error = %v (unwrap=%v notSent=%v), want MarkNotSent(ErrRuntimeClosed)",
			notSent, errors.Unwrap(notSent), protocolsession.IsNotSent(notSent))
	}

	uncertain := rpcUncertainError(runtime, protocolsession.MessagePeerCandidate, errContinuationNotDelivered, protocolsession.ErrWriterTerminal, true)
	if !errors.Is(uncertain, session.ErrRuntimeClosed) || protocolsession.IsNotSent(uncertain) || errors.Unwrap(uncertain) != session.ErrRuntimeClosed {
		t.Fatalf("peer uncertain stopping error = %v (unwrap=%v notSent=%v), want MarkSendUncertain(ErrRuntimeClosed)",
			uncertain, errors.Unwrap(uncertain), protocolsession.IsNotSent(uncertain))
	}

	nonPeer := rpcNotSentError(runtime, protocolsession.MessageListChildren, errRequestNotDelivered, protocolsession.MarkNotSent(protocolsession.ErrWriterStopped), true)
	if !errors.Is(nonPeer, errRequestNotDelivered) || !errors.Is(nonPeer, runtimeErr) {
		t.Fatalf("non-peer stopping error lost delivery/runtime context: %v", nonPeer)
	}

	laneFailure := rpcNotSentError(runtime, protocolsession.MessagePeerCandidate, errContinuationNotDelivered, protocolsession.MarkNotSent(&laneDeliveryError{err: errors.New("write failed")}), true)
	if !errors.Is(laneFailure, errContinuationNotDelivered) {
		t.Fatalf("peer lane delivery failure was stripped: %v", laneFailure)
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

type scriptedLaneSendChannel struct {
	*memoryChannel
	started chan struct{}
	onSend  func(ctx context.Context) error
}

func (c *scriptedLaneSendChannel) Send(ctx context.Context, _ framechannel.Frame) error {
	select {
	case <-c.started:
	default:
		close(c.started)
	}
	return c.onSend(ctx)
}

func TestLaneWriterStopOmitsBareLaneCancellationFromDrainedEntries(t *testing.T) {
	t.Run("bare lane cancel cleans both in-flight and drained entries", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		t.Cleanup(func() {
			_ = base.Close()
			_ = peer.Close()
		})
		blocking := &blockingRuntimeLaneChannel{
			memoryChannel: base, started: make(chan struct{}), release: make(chan struct{}),
		}
		writer, err := newLaneWriter(blocking, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		laneCtx, cancelLane := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- writer.Run(laneCtx) }()

		firstErr := make(chan error, 1)
		go func() {
			firstErr <- writer.SendControl(context.Background(), newTestLaneWriterMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil)
		}()
		<-blocking.started
		queuedErr := make(chan error, 1)
		go func() {
			queuedErr <- writer.SendControl(context.Background(), newTestLaneWriterMessage(t, protocolsession.MessagePeerOffer, 2, []byte{0xa0}), nil)
		}()
		for {
			writer.mu.Lock()
			queued := len(writer.control)
			writer.mu.Unlock()
			if queued == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		cancelLane()
		close(blocking.release)
		if err := <-runDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("writer.Run err = %v, want context.Canceled", err)
		}
		gotFirst := <-firstErr
		if !errors.Is(gotFirst, protocolsession.ErrWriterStopped) || protocolsession.IsNotSent(gotFirst) ||
			errors.Is(gotFirst, context.Canceled) || !IsPureShutdownError(gotFirst) {
			t.Fatalf("in-flight send on lane cancel = %v (notSent=%v pure=%v), want unmarked ErrWriterStopped",
				gotFirst, protocolsession.IsNotSent(gotFirst), IsPureShutdownError(gotFirst))
		}
		gotQueued := <-queuedErr
		if !errors.Is(gotQueued, protocolsession.ErrWriterStopped) || !protocolsession.IsNotSent(gotQueued) ||
			errors.Is(gotQueued, context.Canceled) || !IsPureShutdownError(gotQueued) {
			t.Fatalf("drained queued send on lane cancel = %v (notSent=%v pure=%v), want MarkNotSent(ErrWriterStopped) without context.Canceled",
				gotQueued, protocolsession.IsNotSent(gotQueued), IsPureShutdownError(gotQueued))
		}
	})

	t.Run("SendRetired during lane shutdown yields MarkNotSent ErrWriterStopped", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		t.Cleanup(func() {
			_ = base.Close()
			_ = peer.Close()
		})
		ch := &scriptedLaneSendChannel{
			memoryChannel: base,
			started:       make(chan struct{}),
			onSend: func(ctx context.Context) error {
				<-ctx.Done()
				return framechannel.RetireSend(io.ErrClosedPipe)
			},
		}
		writer, err := newLaneWriter(ch, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		laneCtx, cancelLane := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- writer.Run(laneCtx) }()

		firstErr := make(chan error, 1)
		go func() {
			firstErr <- writer.SendControl(context.Background(), newTestLaneWriterMessage(t, protocolsession.MessagePeerOffer, 1, []byte{0xa0}), nil)
		}()
		<-ch.started
		cancelLane()
		if err := <-runDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("writer.Run err = %v, want context.Canceled", err)
		}
		got := <-firstErr
		if !errors.Is(got, protocolsession.ErrWriterStopped) || !protocolsession.IsNotSent(got) || !IsPureShutdownError(got) {
			t.Fatalf("SendRetired during lane shutdown = %v (notSent=%v pure=%v), want MarkNotSent(ErrWriterStopped)",
				got, protocolsession.IsNotSent(got), IsPureShutdownError(got))
		}
	})

	t.Run("real transport failure is preserved on in-flight and drained entries", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		t.Cleanup(func() {
			_ = base.Close()
			_ = peer.Close()
		})
		release := make(chan struct{})
		ch := &scriptedLaneSendChannel{
			memoryChannel: base,
			started:       make(chan struct{}),
			onSend: func(context.Context) error {
				<-release
				return io.ErrClosedPipe
			},
		}
		writer, err := newLaneWriter(ch, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		runDone := make(chan error, 1)
		go func() { runDone <- writer.Run(context.Background()) }()

		firstErr := make(chan error, 1)
		go func() {
			firstErr <- writer.SendControl(context.Background(), newTestLaneWriterMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil)
		}()
		<-ch.started
		queuedErr := make(chan error, 1)
		go func() {
			queuedErr <- writer.SendControl(context.Background(), newTestLaneWriterMessage(t, protocolsession.MessagePeerOffer, 2, []byte{0xa0}), nil)
		}()
		for {
			writer.mu.Lock()
			queued := len(writer.control)
			writer.mu.Unlock()
			if queued == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(release)
		<-runDone
		gotFirst := <-firstErr
		gotQueued := <-queuedErr
		if !errors.Is(gotFirst, io.ErrClosedPipe) || IsPureShutdownError(gotFirst) {
			t.Fatalf("in-flight real transport failure = %v, want io.ErrClosedPipe", gotFirst)
		}
		if !errors.Is(gotQueued, io.ErrClosedPipe) || !protocolsession.IsNotSent(gotQueued) || IsPureShutdownError(gotQueued) {
			t.Fatalf("drained real transport failure = %v, want MarkNotSent with io.ErrClosedPipe", gotQueued)
		}
	})
}
