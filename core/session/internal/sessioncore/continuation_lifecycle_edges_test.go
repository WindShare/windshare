package sessioncore

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/internal/lanewriter"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type secondObservationCanceledContext struct {
	context.Context
	done  chan struct{}
	calls atomic.Int32
}

func newSecondObservationCanceledContext() *secondObservationCanceledContext {
	done := make(chan struct{})
	close(done)
	return &secondObservationCanceledContext{Context: context.Background(), done: done}
}

func (ctx *secondObservationCanceledContext) Done() <-chan struct{} {
	if ctx.calls.Add(1) == 1 {
		return nil
	}
	return ctx.done
}

func (ctx *secondObservationCanceledContext) Err() error {
	if ctx.calls.Load() > 1 {
		return context.Canceled
	}
	return nil
}

func TestOperationCandidateGateRechecksCancellationAfterOwnershipTransfer(t *testing.T) {
	t.Run("caller cancellation", func(t *testing.T) {
		call := &Call{}
		ctx := newSecondObservationCanceledContext()
		if _, err := call.acquireCandidateSend(ctx, context.Background()); !errors.Is(err, context.Canceled) {
			t.Fatalf("post-acquisition caller cancellation error=%v", err)
		}
		assertCandidateGateReusable(t, call)
	})

	t.Run("runtime cancellation", func(t *testing.T) {
		call := &Call{}
		lifetime := newSecondObservationCanceledContext()
		if _, err := call.acquireCandidateSend(context.Background(), lifetime); !errors.Is(err, session.ErrRuntimeClosed) {
			t.Fatalf("post-acquisition runtime cancellation error=%v", err)
		}
		assertCandidateGateReusable(t, call)
	})
}

func assertCandidateGateReusable(t *testing.T, call *Call) {
	t.Helper()
	release, err := call.acquireCandidateSend(context.Background(), context.Background())
	if err != nil {
		t.Fatalf("candidate gate token leaked: %v", err)
	}
	release()
}

func TestOperationCallClosedStateRejectsEveryAuthorityMutation(t *testing.T) {
	if _, err := (*Call)(nil).acquireCandidateSend(context.Background(), context.Background()); !errors.Is(err, session.ErrOperationMissing) {
		t.Fatalf("nil candidate call error=%v", err)
	}
	// A named nil value keeps this deliberate invalid-input contract distinct from
	// production call sites, which must always propagate an owned context.
	var missingContext context.Context
	if _, err := (&Call{}).acquireCandidateSend(missingContext, context.Background()); !errors.Is(err, session.ErrOperationMissing) {
		t.Fatalf("nil candidate context error=%v", err)
	}

	call := &Call{closed: true}
	if _, err := call.acquireCandidateSend(context.Background(), context.Background()); !errors.Is(err, session.ErrOperationMissing) {
		t.Fatalf("closed candidate call error=%v", err)
	}
	done := call.doneChannel()
	select {
	case <-done:
	default:
		t.Fatal("closed call created a live completion channel")
	}
	if err := call.enqueue(operationResponse{}); err != nil {
		t.Fatalf("late response to a closed sink error=%v", err)
	}
	if call.setAuthority(protocolsession.Operation{}, 0, false) {
		t.Fatal("closed call accepted generation authority")
	}
	call.setRequestReplay(protocolsession.Message{})
	if call.hasReplay {
		t.Fatal("closed call accepted replay authority")
	}
	if err := call.queueRequestReplay(nil); !errors.Is(err, session.ErrOperationMissing) {
		t.Fatalf("closed replay queue error=%v", err)
	}
}

func TestOperationRequestReplayRetainsAuthorityWhenReplacementWriterRejects(t *testing.T) {
	fixture := newContinuationReplayFixture(t, 138)
	if err := fixture.call.queueRequestReplay(nil); !errors.Is(err, ErrLaneUnavailable) {
		t.Fatalf("nil replacement writer error=%v", err)
	}
	stopWriterBeforeAdmission(t, fixture.replacement.writer)
	if err := fixture.call.queueRequestReplay(fixture.replacement.writer); !errors.Is(err, protocolsession.ErrWriterStopped) {
		t.Fatalf("stopped replacement writer error=%v", err)
	}
	fixture.call.stateMu.Lock()
	replayRetained := fixture.call.hasReplay
	fixture.call.stateMu.Unlock()
	if !replayRetained {
		t.Fatal("failed replacement consumed exact request replay authority")
	}
}

func TestContinuationAdmissionRetiresOnlyTheStoppedAttemptedLane(t *testing.T) {
	fixture := newContinuationReplayFixture(t, 139)
	fixture.runtime.lanes.markSelectedClosing(fixture.preferred)
	fixture.runtime.lanes.mu.Lock()
	preferredClosing := fixture.runtime.lanes.active[fixture.preferred.identity.ID].closing
	fixture.runtime.lanes.mu.Unlock()
	if !preferredClosing {
		t.Fatal("failed continuation lane remained selectable")
	}
	selected, err := fixture.rpc.continuationLane(fixture.call)
	if err != nil || selected.identity != fixture.replacement.identity {
		t.Fatalf("replacement continuation lane=%+v error=%v", selected.identity, err)
	}
}

func TestContinuationControlQueueFullPreservesSoleLaneAndInstallLane(t *testing.T) {
	cases := []struct {
		name       string
		fillerKind protocolsession.MessageKind
		fillCount  int
	}{
		{
			name:       "background sub-cap",
			fillerKind: protocolsession.MessagePeerCandidate,
			fillCount:  protocolsession.BackgroundControlQueueFrameLimit,
		},
		{
			name:       "shared regular pool",
			fillerKind: protocolsession.MessageListChildren,
			fillCount:  protocolsession.RegularControlQueueFrameLimit,
		},
	}

	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runtime, initialChannel := newUnstartedRuntimeWithContinuations(
				t, protocolsession.RoleReceiver, protocolsession.OperationLimits{}, nil, continuationReplayClassifier{},
			)
			sendEntered := make(chan struct{})
			releaseSend := make(chan struct{})
			var enteredOnce, releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseSend) }) }
			initialChannel.onSend = func(framechannel.Frame) {
				enteredOnce.Do(func() { close(sendEntered) })
				<-releaseSend
			}

			rpc := NewRequests(runtime)
			if err := rpc.Register(); err != nil {
				t.Fatal(err)
			}
			runtime.Start()
			defer func() {
				release()
				runtime.Close()
			}()

			// Park the initial lane's writer on one in-flight frame so queued
			// fillers remain in the writer's control queue while lanes.run is live.
			parkID := protocolsession.OperationID(200 + index)
			parkMsg, err := protocolsession.NewMessage(protocolsession.MessageListChildren, &parkID, []byte{0xa0})
			if err != nil {
				t.Fatal(err)
			}
			initialLane, err := runtime.lanes.selectLane(&runtime.initial)
			if err != nil {
				t.Fatal(err)
			}
			if err := initialLane.writer.EnqueueControl(parkMsg, nil); err != nil {
				t.Fatalf("park initial lane writer: %v", err)
			}
			<-sendEntered

			// Seed an active PeerOffer call bound to the sole initial lane.
			offerID := protocolsession.OperationID(220 + index)
			offer, err := protocolsession.NewMessage(protocolsession.MessagePeerOffer, &offerID, []byte{0xf6})
			if err != nil {
				t.Fatal(err)
			}
			op, maxCont, hasLimit, releaseOp, err := runtime.operations.AdmitOutboundRequest(offer, nil)
			if err != nil {
				t.Fatal(err)
			}
			releaseOp(false)
			call := &Call{
				id: offerID, messages: make(chan operationResponse, 1), done: make(chan struct{}),
				lane: runtime.initial, requestKind: protocolsession.MessagePeerOffer,
			}
			if !call.setAuthority(op, maxCont, hasLimit) {
				t.Fatal("seed peer offer call authority")
			}
			rpc.calls[offerID] = call
			defer rpc.End(call)

			fillerID := protocolsession.OperationID(240 + index)
			filler, err := protocolsession.NewMessage(tc.fillerKind, &fillerID, []byte{0xa0})
			if err != nil {
				t.Fatal(err)
			}
			lastDrained := make(chan struct{})
			for i := range tc.fillCount {
				var onDone func(bool)
				if i == tc.fillCount-1 {
					onDone = func(bool) { close(lastDrained) }
				}
				if err := initialLane.writer.EnqueueControl(filler, onDone); err != nil {
					t.Fatalf("fill control queue frame %d/%d: %v", i, tc.fillCount, err)
				}
			}

			disposition, sendErr := rpc.SendContinuation(
				context.Background(), call, protocolsession.MessagePeerCandidate, []byte{0xf6},
			)
			if disposition != protocolsession.OperationDrop ||
				!errors.Is(sendErr, protocolsession.ErrControlQueueFull) ||
				!protocolsession.IsNotSent(sendErr) ||
				errors.Is(sendErr, ErrLaneUnavailable) {
				t.Fatalf("queue-full continuation = (disp=%d, err=%v, notSent=%v), want OperationDrop + NotSent(ErrControlQueueFull) without ErrLaneUnavailable",
					disposition, sendErr, protocolsession.IsNotSent(sendErr))
			}

			if !runtime.HasUsableLanes() {
				t.Fatal("HasUsableLanes() = false after ErrControlQueueFull; sole healthy lane was poisoned")
			}
			runtime.lanes.mu.Lock()
			initialClosing := runtime.lanes.active[runtime.initial.ID].closing
			runtime.lanes.mu.Unlock()
			if initialClosing {
				t.Fatal("initial lane marked closing=true on ErrControlQueueFull")
			}

			// Installing a new P2P lane must remain allowed while the sole lane is healthy.
			p2pIdentity := session.LaneIdentity{ID: runtime.initial.ID + 1, Epoch: 1}
			if err := runtime.InstallLane(p2pIdentity, newMemoryChannel(t), permissiveInboundAuthenticator(), nil, nil); err != nil {
				t.Fatalf("InstallLane rejected after ErrControlQueueFull: %v", err)
			}

			// Unblocking the initial lane drains queued frames and allows the exact
			// rolled-back candidate to be delivered on the still-healthy lane.
			release()
			<-lastDrained
			disposition, sendErr = rpc.SendContinuation(
				context.Background(), call, protocolsession.MessagePeerCandidate, []byte{0xf6},
			)
			if disposition != protocolsession.OperationDeliver || sendErr != nil {
				t.Fatalf("retry candidate after queue drain = (disp=%d, err=%v), want (OperationDeliver, nil)", disposition, sendErr)
			}

			// DetachLane must succeed (not short-circuit on a poisoned closing flag).
			if !runtime.DetachLane(runtime.initial) {
				t.Fatal("DetachLane(initial) = false; lane remained poisoned")
			}
		})
	}
}

func TestContinuationControlQueueFullDoesNotMigrateAcrossLiveLane(t *testing.T) {
	fixture := newTrackedContinuationReplayFixture(t, 141)
	// Confirm PeerOffer had no replay retained (the normal confirmed-send case
	// where migrating a PeerCandidate to a faster lane could overtake PeerOffer).
	fixture.call.stateMu.Lock()
	fixture.call.hasReplay = false
	fixture.call.stateMu.Unlock()
	startContinuationReplayWriter(t, fixture.replacement.writer)

	fillerID := protocolsession.OperationID(300)
	filler, err := protocolsession.NewMessage(protocolsession.MessagePeerCandidate, &fillerID, []byte{0xa0})
	if err != nil {
		t.Fatal(err)
	}
	for i := range protocolsession.BackgroundControlQueueFrameLimit {
		if err := fixture.preferred.writer.EnqueueControl(filler, nil); err != nil {
			t.Fatalf("fill preferred background queue %d: %v", i, err)
		}
	}

	disposition, sendErr := fixture.rpc.SendContinuation(
		context.Background(), fixture.call, protocolsession.MessagePeerCandidate, []byte{0xf6},
	)
	if disposition != protocolsession.OperationDrop ||
		!errors.Is(sendErr, protocolsession.ErrControlQueueFull) ||
		!protocolsession.IsNotSent(sendErr) {
		t.Fatalf("queue-full continuation = (disp=%d, err=%v), want OperationDrop + NotSent(ErrControlQueueFull)", disposition, sendErr)
	}

	fixture.runtime.lanes.mu.Lock()
	preferredClosing := fixture.runtime.lanes.active[fixture.preferred.identity.ID].closing
	fixture.runtime.lanes.mu.Unlock()
	if preferredClosing {
		t.Fatal("preferred lane marked closing=true on ErrControlQueueFull")
	}
	if sends := fixture.replacementChannel.sends.Load(); sends != 0 {
		t.Fatalf("replacement lane sent %d frames; must not migrate continuation off a live congested lane", sends)
	}
	if lane := fixture.call.currentLane(); lane != fixture.preferred.identity {
		t.Fatalf("call.lane = %+v, want %+v", lane, fixture.preferred.identity)
	}
}

func TestLaneErrorClassificationSeparatesLossFromBackpressure(t *testing.T) {
	failingWriter, err := lanewriter.New(newMemoryChannel(t), continuationFailingSealer{err: errors.New("seal failed")})
	if err != nil {
		t.Fatal(err)
	}
	startContinuationReplayWriter(t, failingWriter)
	probeID := protocolsession.OperationID(301)
	probeMsg, err := protocolsession.NewMessage(protocolsession.MessageListChildren, &probeID, []byte{0xa0})
	if err != nil {
		t.Fatal(err)
	}
	deliveryErr := failingWriter.SendControl(context.Background(), probeMsg, nil)
	if deliveryErr == nil {
		t.Fatal("expected delivery error from failing sealer")
	}

	cases := []struct {
		name          string
		err           error
		wantLoss      bool
		wantBackpress bool
		wantRetryable bool
		wantTransient bool
	}{
		{
			name:          "writer stopped",
			err:           protocolsession.MarkNotSent(protocolsession.ErrWriterStopped),
			wantLoss:      true,
			wantRetryable: true,
			wantTransient: true,
		},
		{
			name:          "delivery error",
			err:           deliveryErr,
			wantLoss:      true,
			wantRetryable: true,
			wantTransient: true,
		},
		{
			name:          "control queue full",
			err:           protocolsession.MarkNotSent(protocolsession.ErrControlQueueFull),
			wantBackpress: true,
			wantRetryable: true,
			wantTransient: true,
		},
		{
			name:          "data queue full",
			err:           protocolsession.MarkNotSent(protocolsession.ErrDataQueueFull),
			wantBackpress: true,
			wantRetryable: true,
			wantTransient: true,
		},
		{
			name:          "lane unavailable",
			err:           ErrLaneUnavailable,
			wantTransient: true,
		},
		{
			name: "writer terminal",
			err:  protocolsession.MarkNotSent(protocolsession.ErrWriterTerminal),
		},
		{
			name: "session terminated",
			err:  protocolsession.ErrSessionTerminated,
		},
		{
			name: "joined control queue full and writer terminal",
			err:  errors.Join(protocolsession.ErrControlQueueFull, protocolsession.ErrWriterTerminal),
		},
		{
			name: "message class contract error",
			err:  protocolsession.MarkNotSent(protocolsession.ErrMessageClass),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := laneLossFailure(tc.err); got != tc.wantLoss {
				t.Fatalf("laneLossFailure(%v) = %t, want %t", tc.err, got, tc.wantLoss)
			}
			if got := laneQueueBackpressure(tc.err); got != tc.wantBackpress {
				t.Fatalf("laneQueueBackpressure(%v) = %t, want %t", tc.err, got, tc.wantBackpress)
			}
			if got := retryableLaneFailure(tc.err); got != tc.wantRetryable {
				t.Fatalf("retryableLaneFailure(%v) = %t, want %t", tc.err, got, tc.wantRetryable)
			}
			if got := IsTransientLaneSendError(tc.err); got != tc.wantTransient {
				t.Fatalf("IsTransientLaneSendError(%v) = %t, want %t", tc.err, got, tc.wantTransient)
			}
		})
	}
}
