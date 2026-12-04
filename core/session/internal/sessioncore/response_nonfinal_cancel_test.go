package sessioncore

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type blockedSenderResponseFixture struct {
	runtime    *Runtime
	outbound   *Responses
	laneID     session.LaneIdentity
	lane       *RuntimeLane
	blocker    *blockingRuntimeLaneChannel
	peer       *memoryChannel
	opener     *protocolsession.EnvelopeOpener
	stopWriter context.CancelFunc
	writerDone chan error
	released   bool
}

func newBlockedSenderResponseFixture(
	t *testing.T,
	continuations protocolsession.OperationContinuationClassifier,
) *blockedSenderResponseFixture {
	t.Helper()
	runtime, _ := newUnstartedRuntimeWithContinuations(
		t, protocolsession.RoleSender, protocolsession.OperationLimits{}, nil, continuations,
	)

	base, peer := newMemoryChannelPair()
	blocker := &blockingRuntimeLaneChannel{
		memoryChannel: base,
		started:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	laneID := session.LaneIdentity{ID: runtime.initial.ID + 1, Epoch: 1}
	lane, err := runtime.lanes.add(laneID, blocker, permissiveInboundAuthenticator(), false)
	if err != nil {
		_ = peer.Close()
		runtime.AbortBeforeStart()
		t.Fatal(err)
	}
	runtime.lanes.detach(runtime.initial)
	_, opener := makePeerLaneCrypto(t, runtime, laneID)

	writerCtx, stopWriter := context.WithCancel(context.Background())
	writerDone := make(chan error, 1)
	go func() { writerDone <- lane.writer.Run(writerCtx) }()

	// Park the lane writer on an unrelated in-flight session-control frame so
	// subsequent response sends deterministically queue in writeQueued state.
	seed, err := protocolsession.NewMessage(protocolsession.MessagePeerPathControl, nil, []byte{0xf6})
	if err != nil {
		stopWriter()
		<-writerDone
		_ = peer.Close()
		runtime.AbortBeforeStart()
		t.Fatal(err)
	}
	if err := lane.writer.EnqueueControl(seed, nil); err != nil {
		stopWriter()
		<-writerDone
		_ = peer.Close()
		runtime.AbortBeforeStart()
		t.Fatal(err)
	}
	<-blocker.started

	return &blockedSenderResponseFixture{
		runtime:    runtime,
		outbound:   NewResponses(runtime, ResponseConfig{}),
		laneID:     laneID,
		lane:       lane,
		blocker:    blocker,
		peer:       peer,
		opener:     opener,
		stopWriter: stopWriter,
		writerDone: writerDone,
	}
}

func (f *blockedSenderResponseFixture) release(t *testing.T) {
	t.Helper()
	if f.released {
		return
	}
	f.released = true
	close(f.blocker.release)
	if got := recvSealedPeerMessage(t, f.peer, f.opener); got.Kind() != protocolsession.MessagePeerPathControl {
		t.Fatalf("seed blocker frame kind = %d, want MessagePeerPathControl", got.Kind())
	}
}

func (f *blockedSenderResponseFixture) close(t *testing.T) {
	t.Helper()
	if !f.released {
		f.released = true
		close(f.blocker.release)
	}
	f.stopWriter()
	<-f.writerDone
	_ = f.peer.Close()
	f.runtime.AbortBeforeStart()
}

func TestQueuedCandidateCancelPreservesPeerOperationForErrorAndCancel(t *testing.T) {
	binding := protocolsession.PeerAttemptBinding{
		PeerSlot:        1,
		PeerPathID:      [16]byte{1, 2, 3, 4},
		AttemptID:       [16]byte{5, 6, 7, 8},
		AttemptSequence: 1,
	}

	t.Run("post-open admission failure still reaches receiver", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newBlockedSenderResponseFixture(t, peerSlotTestClassifier{})
			defer f.close(t)

			opID := protocolsession.OperationID(201)
			bindingBody := encodeTestPeerBindingBody(t, binding)
			offer, err := protocolsession.NewMessage(protocolsession.MessagePeerOffer, &opID, bindingBody)
			if err != nil {
				t.Fatal(err)
			}
			op := admitTestSenderOperation(t, f.runtime, f.laneID, offer)

			// Simulate DataChannel Open canceling a queued local ICE candidate.
			candidateCtx, stopCandidates := context.WithCancel(context.Background())
			type controlResult struct {
				evidence protocolsession.SendEvidence
				err      error
			}
			done := make(chan controlResult, 1)
			go func() {
				evidence, sendErr := f.outbound.SendControl(
					candidateCtx, op, protocolsession.MessagePeerCandidate, bindingBody,
				)
				done <- controlResult{evidence: evidence, err: sendErr}
			}()
			synctest.Wait()
			stopCandidates()

			got := <-done
			if got.evidence != protocolsession.SendNotSent ||
				!protocolsession.IsNotSent(got.err) ||
				!errors.Is(got.err, context.Canceled) {
				t.Fatalf("canceled queued candidate = (%d, %v), want (SendNotSent, NotSent(Canceled))",
					got.evidence, got.err)
			}
			if !op.IsActive() || f.runtime.operations.ActiveCount() != 1 || f.runtime.operations.TombstoneCount() != 0 {
				t.Fatalf("queued candidate cancel retired peer_offer: active=%v count=%d tombstones=%d",
					op.IsActive(), f.runtime.operations.ActiveCount(), f.runtime.operations.TombstoneCount())
			}
			f.runtime.operations.mu.Lock()
			slot := f.runtime.operations.peerSlots[binding.PeerSlot]
			_, slotActive := slot.active[binding.AttemptSequence]
			retiredThrough := slot.retiredThrough
			f.runtime.operations.mu.Unlock()
			if !slotActive || retiredThrough != 0 {
				t.Fatalf("queued candidate cancel retired peer slot: active=%v retiredThrough=%d", slotActive, retiredThrough)
			}

			// Continuation fingerprint must also have been rolled back so unsent
			// candidates do not consume deduplication quota.
			f.release(t)
			if evidence, resendErr := f.outbound.SendControl(
				context.Background(), op, protocolsession.MessagePeerCandidate, bindingBody,
			); evidence != protocolsession.SendDelivered || resendErr != nil {
				t.Fatalf("resend rolled-back candidate = (%d, %v), want (SendDelivered, nil)", evidence, resendErr)
			}
			if gotMsg := recvSealedPeerMessage(t, f.peer, f.opener); gotMsg.Kind() != protocolsession.MessagePeerCandidate {
				t.Fatalf("resent candidate kind = %d, want MessagePeerCandidate", gotMsg.Kind())
			}

			// Follow-up FailPeerOperation must deliver OperationError rather than
			// being suppressed by a premature tombstone.
			err = f.outbound.SendOperationError(context.Background(), op, protocolsession.OperationFailure{
				Scope:       protocolsession.OperationScopePeer,
				Code:        protocolsession.PeerOperationCodeAdmission,
				Message:     "Peer channel admission failed",
				PeerAttempt: &binding,
			})
			if err != nil {
				t.Fatalf("follow-up FailPeerOperation failed: %v", err)
			}
			errMsg := recvSealedPeerMessage(t, f.peer, f.opener)
			if errMsg.Kind() != protocolsession.MessageOperationError {
				t.Fatalf("delivered failure kind = %d, want MessageOperationError", errMsg.Kind())
			}
			if op.IsActive() || f.runtime.operations.ActiveCount() != 0 || f.runtime.operations.TombstoneCount() != 1 {
				t.Fatalf("post-failure operation state: active=%v count=%d tombstones=%d",
					op.IsActive(), f.runtime.operations.ActiveCount(), f.runtime.operations.TombstoneCount())
			}
		})
	})

	t.Run("inbound receiver cancel still dispatches to sender handler", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newBlockedSenderResponseFixture(t, peerSlotTestClassifier{})
			defer f.close(t)

			opID := protocolsession.OperationID(202)
			bindingBody := encodeTestPeerBindingBody(t, binding)
			offer, err := protocolsession.NewMessage(protocolsession.MessagePeerOffer, &opID, bindingBody)
			if err != nil {
				t.Fatal(err)
			}
			op := admitTestSenderOperation(t, f.runtime, f.laneID, offer)

			candidateCtx, stopCandidates := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				_, sendErr := f.outbound.SendControl(
					candidateCtx, op, protocolsession.MessagePeerCandidate, bindingBody,
				)
				done <- sendErr
			}()
			synctest.Wait()
			stopCandidates()
			if err := <-done; !protocolsession.IsNotSent(err) || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled queued candidate err = %v, want NotSent(Canceled)", err)
			}
			if !op.IsActive() {
				t.Fatal("queued candidate cancel tombstoned peer_offer before inbound cancel")
			}

			cancelBody, err := protocolsession.EncodeCancelReason(protocolsession.CancelReasonSuperseded)
			if err != nil {
				t.Fatal(err)
			}
			cancelMsg, err := protocolsession.NewMessage(protocolsession.MessageCancel, &opID, cancelBody)
			if err != nil {
				t.Fatal(err)
			}
			disposition, err := f.runtime.inbound.RouteInbound(f.laneID, cancelMsg)
			if err != nil || disposition != protocolsession.OperationDeliver {
				t.Fatalf("inbound cancel after candidate stop = (%d, %v), want (OperationDeliver, nil)",
					disposition, err)
			}
			event, err := f.runtime.inbound.Next(context.Background())
			if err != nil || event.message.Kind() != protocolsession.MessageCancel || event.op.ID() != opID {
				t.Fatalf("dispatched cancel event = (kind=%d, op=%d, err=%v), want (MessageCancel, %d, nil)",
					event.message.Kind(), event.op.ID(), err, opID)
			}
			if op.IsActive() || f.runtime.operations.ActiveCount() != 0 || f.runtime.operations.TombstoneCount() != 1 {
				t.Fatalf("post-cancel operation state: active=%v count=%d tombstones=%d",
					op.IsActive(), f.runtime.operations.ActiveCount(), f.runtime.operations.TombstoneCount())
			}
		})
	})
}

func TestQueuedPeerAnswerTimeoutPreservesOperationForFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBlockedSenderResponseFixture(t, peerSlotTestClassifier{})
		defer f.close(t)

		binding := protocolsession.PeerAttemptBinding{
			PeerSlot:        2,
			PeerPathID:      [16]byte{9, 10, 11, 12},
			AttemptID:       [16]byte{13, 14, 15, 16},
			AttemptSequence: 1,
		}
		opID := protocolsession.OperationID(203)
		bindingBody := encodeTestPeerBindingBody(t, binding)
		offer, err := protocolsession.NewMessage(protocolsession.MessagePeerOffer, &opID, bindingBody)
		if err != nil {
			t.Fatal(err)
		}
		op := admitTestSenderOperation(t, f.runtime, f.laneID, offer)

		phaseCtx, cancelPhase := context.WithCancelCause(context.Background())
		done := make(chan error, 1)
		go func() {
			_, sendErr := f.outbound.SendControl(
				phaseCtx, op, protocolsession.MessagePeerAnswer, bindingBody,
			)
			done <- sendErr
		}()
		synctest.Wait()
		cancelPhase(context.DeadlineExceeded)
		if err := <-done; !protocolsession.IsNotSent(err) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled queued answer err = %v, want NotSent(Canceled)", err)
		}
		if !op.IsActive() || f.runtime.operations.ActiveCount() != 1 || f.runtime.operations.TombstoneCount() != 0 {
			t.Fatalf("queued answer cancel retired peer_offer: active=%v count=%d tombstones=%d",
				op.IsActive(), f.runtime.operations.ActiveCount(), f.runtime.operations.TombstoneCount())
		}
		f.runtime.operations.mu.Lock()
		rec := f.runtime.operations.active[opID]
		answerSeen := rec != nil && rec.answerSeen
		f.runtime.operations.mu.Unlock()
		if rec == nil || answerSeen {
			t.Fatalf("queued answer cancel did not roll back answerSeen: rec=%v answerSeen=%v", rec, answerSeen)
		}

		f.release(t)
		err = f.outbound.SendOperationError(context.Background(), op, protocolsession.OperationFailure{
			Scope:       protocolsession.OperationScopePeer,
			Code:        protocolsession.PeerOperationCodeTimeout,
			Message:     "Peer negotiation timed out",
			PeerAttempt: &binding,
		})
		if err != nil {
			t.Fatalf("follow-up timeout failure suppressed: %v", err)
		}
		if gotMsg := recvSealedPeerMessage(t, f.peer, f.opener); gotMsg.Kind() != protocolsession.MessageOperationError {
			t.Fatalf("delivered failure kind = %d, want MessageOperationError", gotMsg.Kind())
		}
		if op.IsActive() || f.runtime.operations.ActiveCount() != 0 || f.runtime.operations.TombstoneCount() != 1 {
			t.Fatalf("post-failure operation state: active=%v count=%d tombstones=%d",
				op.IsActive(), f.runtime.operations.ActiveCount(), f.runtime.operations.TombstoneCount())
		}
	})
}

func TestQueuedBlockFragmentCancelPreservesOperationForDriftError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBlockedSenderResponseFixture(t, nil)
		defer f.close(t)

		opID := protocolsession.OperationID(204)
		req, err := protocolsession.NewMessage(protocolsession.MessageRequestBlocks, &opID, []byte{0xa0})
		if err != nil {
			t.Fatal(err)
		}
		op := admitTestSenderOperation(t, f.runtime, f.laneID, req)
		fragments, err := contentflow.FragmentRecord(opID, []byte("block-record"))
		if err != nil {
			t.Fatal(err)
		}

		workCtx, cancelWork := context.WithCancelCause(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- f.outbound.SendFragment(workCtx, op, fragments[0])
		}()
		synctest.Wait()
		cancelWork(content.ErrRevisionDrift)
		if err := <-done; !protocolsession.IsNotSent(err) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled queued fragment err = %v, want NotSent(Canceled)", err)
		}
		if !op.IsActive() || f.runtime.operations.ActiveCount() != 1 || f.runtime.operations.TombstoneCount() != 0 {
			t.Fatalf("queued fragment cancel retired block op: active=%v count=%d tombstones=%d",
				op.IsActive(), f.runtime.operations.ActiveCount(), f.runtime.operations.TombstoneCount())
		}

		f.release(t)
		err = f.outbound.SendOperationError(context.Background(), op, contentflow.OperationFailure{
			Scope:   contentflow.RevisionErrorScope,
			Code:    contentflow.RevisionCodeDrift,
			Message: "Revision operation failed",
		})
		if err != nil {
			t.Fatalf("follow-up drift error suppressed: %v", err)
		}
		if gotMsg := recvSealedPeerMessage(t, f.peer, f.opener); gotMsg.Kind() != protocolsession.MessageOperationError {
			t.Fatalf("delivered drift error kind = %d, want MessageOperationError", gotMsg.Kind())
		}
		if op.IsActive() || f.runtime.operations.ActiveCount() != 0 || f.runtime.operations.TombstoneCount() != 1 {
			t.Fatalf("post-drift operation state: active=%v count=%d tombstones=%d",
				op.IsActive(), f.runtime.operations.ActiveCount(), f.runtime.operations.TombstoneCount())
		}
	})
}

func TestQueuedFinalResponseCancelStillAbandonsOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBlockedSenderResponseFixture(t, nil)
		defer f.close(t)

		opID := protocolsession.OperationID(205)
		req, err := protocolsession.NewMessage(protocolsession.MessageRequestBlocks, &opID, []byte{0xa0})
		if err != nil {
			t.Fatal(err)
		}
		op := admitTestSenderOperation(t, f.runtime, f.laneID, req)
		completeBody, err := contentflow.EncodeOperationComplete(1)
		if err != nil {
			t.Fatal(err)
		}

		sendCtx, cancelSend := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, sendErr := f.outbound.SendControl(
				sendCtx, op, protocolsession.MessageOperationComplete, completeBody,
			)
			done <- sendErr
		}()
		synctest.Wait()
		cancelSend()
		if err := <-done; !protocolsession.IsNotSent(err) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled queued final err = %v, want NotSent(Canceled)", err)
		}
		if op.IsActive() || f.runtime.operations.ActiveCount() != 0 || f.runtime.operations.TombstoneCount() != 1 {
			t.Fatalf("canceled queued final leaked active op: active=%v count=%d tombstones=%d",
				op.IsActive(), f.runtime.operations.ActiveCount(), f.runtime.operations.TombstoneCount())
		}
	})
}
