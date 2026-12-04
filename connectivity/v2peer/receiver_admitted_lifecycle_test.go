package v2peer

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/v2signal"
	framechannel "github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transportwebrtc "github.com/windshare/windshare/transport/webrtc"
)

func TestReceiverAttemptPostAdmissionRetirementFailureDoesNotRevokeAdmission(t *testing.T) {
	harness := newReceiverHarness(t, func(config *ReceiverFactoryConfig, signaling *receiverTestSignaling) {
		config.PeerDiagnosticObservationCapacity = DefaultPeerDiagnosticObservationCapacity
		signaling.operation.(*receiverTestOperation).retireAdmittedCause = errors.New("relay cancel queue full")
	})
	harness.answer(t)
	harness.openAndAwaitLane(t)
	defer harness.admittedOwner.Close()

	receiveTest(t, harness.attempt.Done())
	outcome := harness.attempt.Outcome()
	if !outcome.Admitted() || outcome.Disposition() != ReceiverDispositionAdmitted ||
		outcome.TransitionProvenance() != ReceiverProvenanceLocalAdmitted ||
		outcome.RetainedCause() != nil || len(outcome.RetainedCauseClasses()) != 0 ||
		harness.attempt.Err() != nil {
		t.Fatalf("admitted outcome after retirement error = %+v err = %v", outcome, harness.attempt.Err())
	}
	if lane, ok := harness.attempt.Lane(); !ok || lane != harness.lanes.lane {
		t.Fatalf("admitted lane = %+v, %v", lane, ok)
	}
	if detached := harness.lanes.detachedLanes(); len(detached) != 0 {
		t.Fatalf("admitted lane unexpectedly detached: %+v", detached)
	}
	if harness.channel.State() != framechannel.Open {
		t.Fatalf("retirement error closed admitted channel: %v", harness.channel.State())
	}
	harness.attempt.inboxMu.Lock()
	eventsCleared := harness.attempt.events == nil
	harness.attempt.inboxMu.Unlock()
	if !eventsCleared {
		t.Fatal("retired attempt retained its buffered events channel")
	}
	diagnostic := receiveTest(t, harness.factory.PeerDiagnostics())
	if diagnostic.Category != PeerDiagnosticReceiverTermination ||
		diagnostic.Reason != PeerDiagnosticCleanupResidue || diagnostic.Count != 1 {
		t.Fatalf("retirement cleanup diagnostic = %+v, want receiver_termination/cleanup_residue=1", diagnostic)
	}
}

func TestReceiverAttemptPreservesRacedSessionUnsafeDuringAdmittedRetirement(t *testing.T) {
	harness, operation := newReceiverShutdownHarness(t, true)
	operation.remoteDecision = receiverUnsafeConsequence(
		ReceiverProvenanceAuthenticatedContinuationViolation,
	)
	harness.answer(t)

	// Hold an authenticated session-unsafe error inside Receive while admission
	// finishes and RetireAdmitted joins the in-flight Receive.
	operation.remoteError <- errors.New("conflicting authenticated continuation")
	receiveTest(t, operation.remoteTerminal)

	harness.channel.open()
	receiveTest(t, harness.lanes.requested)
	receiveTest(t, harness.lanes.attachments)
	harness.admittedOwner = receiveTest(t, harness.lanes.ownedAttachments)
	defer harness.admittedOwner.Close()

	// Admission must not publish Lane() or close Done() before RetireAdmitted
	// joins Receive and confirms no SessionUnsafe fault raced.
	select {
	case <-harness.attempt.Done():
		t.Fatal("attempt closed Done before RetireAdmitted joined in-flight Receive")
	default:
	}
	if lane, ok := harness.attempt.Lane(); ok {
		t.Fatalf("attempt published Lane()=%+v before RetireAdmitted settled", lane)
	}

	operation.releaseRemoteError()
	receiveTest(t, harness.attempt.Done())

	outcome := harness.attempt.Outcome()
	if outcome.Disposition() != ReceiverDispositionSessionUnsafe ||
		!outcome.RequiresSessionClose() ||
		outcome.Admitted() ||
		outcome.ConsequenceProvenance() != ReceiverProvenanceAuthenticatedContinuationViolation {
		t.Fatalf("raced unsafe outcome = %+v, want SessionUnsafe continuation violation", outcome)
	}
	if lane, ok := harness.attempt.Lane(); ok {
		t.Fatalf("SessionUnsafe attempt exposed Lane()=%+v, want none", lane)
	}
	if detached := harness.lanes.detachedLanes(); !slices.Equal(detached, []session.LaneIdentity{harness.lanes.lane}) {
		t.Fatalf("raced SessionUnsafe detached lanes = %+v, want [%+v]", detached, harness.lanes.lane)
	}
}

func TestReceiverAttemptPostAdmissionPeerFailureAndUnauthorizedDataChannelFailLane(t *testing.T) {
	t.Run("peer connection failed after attempt exit", func(t *testing.T) {
		harness := newReceiverHarness(t, nil)
		harness.answer(t)
		harness.openAndAwaitLane(t)
		defer harness.admittedOwner.Close()

		receiveTest(t, harness.attempt.Done())
		if !harness.attempt.Outcome().Admitted() {
			t.Fatalf("attempt outcome = %+v, want admitted", harness.attempt.Outcome())
		}

		harness.peer.mu.Lock()
		onState := harness.peer.onState
		harness.peer.mu.Unlock()
		onState(pion.PeerConnectionStateFailed)

		receiveTest(t, harness.channel.Done())
		if !errors.Is(harness.channel.Err(), errPeerConnectionFailed) {
			t.Fatalf("post-admission peer failure channel err = %v, want %v", harness.channel.Err(), errPeerConnectionFailed)
		}
	})

	t.Run("unauthorized sender datachannel after attempt exit", func(t *testing.T) {
		harness := newReceiverHarness(t, nil)
		harness.answer(t)
		harness.openAndAwaitLane(t)
		defer harness.admittedOwner.Close()

		receiveTest(t, harness.attempt.Done())
		if !harness.attempt.Outcome().Admitted() {
			t.Fatalf("attempt outcome = %+v, want admitted", harness.attempt.Outcome())
		}

		harness.peer.emitUnexpectedDataChannel(nil)

		receiveTest(t, harness.channel.Done())
		if !errors.Is(harness.channel.Err(), transportwebrtc.ErrPeerProtocol) ||
			!errors.Is(harness.channel.Err(), errChannelAdmission) ||
			!errors.Is(harness.channel.Err(), errUnexpectedSenderDataChannel) {
			t.Fatalf("post-admission unexpected datachannel err = %v", harness.channel.Err())
		}
	})
}

func TestReceiverAttemptCloseAfterAdmittedRetirementUsesNonBlockingRetireAdmitted(t *testing.T) {
	t.Run("requestShutdown observes signalingAdmitted before execution close", func(t *testing.T) {
		harness := newReceiverHarness(t, nil)
		harness.answer(t)

		// Exercise the exact post-beginAdmittedRetirement / pre-execution.close window directly.
		if !harness.attempt.beginAdmittedRetirement() {
			t.Fatal("beginAdmittedRetirement = false, want true")
		}
		harness.attempt.requestShutdown()

		if calls := harness.operation.retireAdmittedCalls.Load(); calls != 1 {
			t.Fatalf("RetireAdmitted calls = %d, want 1", calls)
		}
		if calls := harness.operation.cancelCalls.Load(); calls != 0 {
			t.Fatalf("blocking Terminate calls = %d, want 0", calls)
		}
		receiveTest(t, harness.attempt.Done())
	})

	t.Run("concurrent Close immediately on Done never calls Terminate or detaches lane", func(t *testing.T) {
		for iter := range 16 {
			harness := newReceiverHarness(t, nil)
			harness.answer(t)

			closeErr := make(chan error, 1)
			go func() {
				<-harness.attempt.Done()
				closeErr <- harness.attempt.Close()
			}()

			harness.openAndAwaitLane(t)
			defer harness.admittedOwner.Close()

			if err := receiveTest(t, closeErr); err != nil {
				t.Fatalf("iter %d: Close after Done err = %v", iter, err)
			}
			if calls := harness.operation.retireAdmittedCalls.Load(); calls != 1 {
				t.Fatalf("iter %d: RetireAdmitted calls = %d, want 1", iter, calls)
			}
			if calls := harness.operation.cancelCalls.Load(); calls != 0 {
				t.Fatalf("iter %d: blocking Terminate calls = %d, want 0", iter, calls)
			}
			if !harness.attempt.Outcome().Admitted() {
				t.Fatalf("iter %d: outcome = %+v, want Admitted", iter, harness.attempt.Outcome())
			}
			if detached := harness.lanes.detachedLanes(); len(detached) != 0 {
				t.Fatalf("iter %d: Close after admitted Done detached lane: %+v", iter, detached)
			}
		}
	})
}

func TestReceiverAttemptSessionTerminalDuringAttachLaneRollsBackInstalledLane(t *testing.T) {
	t.Run("v2peer control violation", func(t *testing.T) {
		harness := newReceiverHarness(t, nil)
		attachEntered := make(chan struct{})
		var owned protocolsession.FrameChannel
		harness.lanes.attach = func(
			ctx context.Context,
			grant protocolsession.LaneGrant,
			channel protocolsession.FrameChannel,
		) (receiversession.LaneAdmissionResult, error) {
			owned = channel
			close(attachEntered)
			// Wait until the SessionUnsafe event cancels admission settlement, then
			// report that AttachLane had already installed the lane.
			<-ctx.Done()
			return receiversession.LaneAdmissionResult{
				GrantOperationID: grant.OperationID,
				Lane:             harness.lanes.lane,
				Disposition:      receiversession.LaneAdmissionAccepted,
				LaneInstallation: receiversession.LaneInstalled,
			}, nil
		}
		harness.answer(t)
		harness.channel.open()
		receiveTest(t, harness.lanes.requested)
		receiveTest(t, attachEntered)

		conflict := v2signal.Candidate{
			Binding:   harness.binding,
			Candidate: "candidate:1 1 udp 2122260223 192.0.2.10 5000 typ host",
		}
		conflict.Binding.AttemptID[0] ^= 0xff
		conflictBody, err := v2signal.EncodeCandidate(conflict)
		if err != nil {
			t.Fatal(err)
		}
		harness.operation.controls <- receiverTestControl{
			kind: protocolsession.MessagePeerCandidate,
			body: conflictBody,
		}

		receiveTest(t, harness.attempt.Done())
		if owned != nil {
			defer owned.Close()
		}

		outcome := harness.attempt.Outcome()
		if outcome.Disposition() != ReceiverDispositionSessionUnsafe ||
			!outcome.RequiresSessionClose() ||
			outcome.Admitted() ||
			outcome.ConsequenceProvenance() != ReceiverProvenanceAuthenticatedCandidateBindingMismatch {
			t.Fatalf("unsafe attach outcome = %+v, want SessionUnsafe candidate binding mismatch", outcome)
		}
		if calls := harness.operation.retireAdmittedCalls.Load(); calls != 0 {
			t.Fatalf("RetireAdmitted calls on SessionUnsafe = %d, want 0", calls)
		}
		if calls := harness.operation.cancelCalls.Load(); calls != 1 {
			t.Fatalf("Terminate calls on SessionUnsafe = %d, want 1", calls)
		}
		if lane, ok := harness.attempt.Lane(); ok {
			t.Fatalf("SessionUnsafe attempt exposed Lane()=%+v, want none", lane)
		}
		if detached := harness.lanes.detachedLanes(); !slices.Equal(detached, []session.LaneIdentity{harness.lanes.lane}) {
			t.Fatalf("SessionUnsafe detached lanes = %+v, want [%+v]", detached, harness.lanes.lane)
		}
	})

	t.Run("core signaling SessionUnsafe termination", func(t *testing.T) {
		harness, operation := newReceiverShutdownHarness(t, false)
		operation.remoteDecision = receiverAttemptDecision{
			transitionOwner:       ReceiverTerminalRemote,
			transitionProvenance:  ReceiverProvenanceAuthenticatedContinuationViolation,
			disposition:           ReceiverDispositionSessionUnsafe,
			consequenceProvenance: ReceiverProvenanceAuthenticatedContinuationViolation,
		}
		attachEntered := make(chan struct{})
		var owned protocolsession.FrameChannel
		harness.lanes.attach = func(
			ctx context.Context,
			grant protocolsession.LaneGrant,
			channel protocolsession.FrameChannel,
		) (receiversession.LaneAdmissionResult, error) {
			owned = channel
			close(attachEntered)
			<-ctx.Done()
			return receiversession.LaneAdmissionResult{
				GrantOperationID: grant.OperationID,
				Lane:             harness.lanes.lane,
				Disposition:      receiversession.LaneAdmissionAccepted,
				LaneInstallation: receiversession.LaneInstalled,
			}, nil
		}
		harness.answer(t)
		harness.channel.open()
		receiveTest(t, harness.lanes.requested)
		receiveTest(t, attachEntered)

		operation.remoteError <- errors.New("conflicting authenticated continuation")
		receiveTest(t, harness.attempt.Done())
		if owned != nil {
			defer owned.Close()
		}

		outcome := harness.attempt.Outcome()
		if outcome.Disposition() != ReceiverDispositionSessionUnsafe ||
			!outcome.RequiresSessionClose() ||
			outcome.Admitted() ||
			outcome.TransitionAuthority() != ReceiverTerminalRemote ||
			outcome.TransitionProvenance() != ReceiverProvenanceAuthenticatedContinuationViolation ||
			outcome.ConsequenceProvenance() != ReceiverProvenanceAuthenticatedContinuationViolation {
			t.Fatalf("core unsafe attach outcome = %+v, want remote SessionUnsafe continuation violation", outcome)
		}
		if lane, ok := harness.attempt.Lane(); ok {
			t.Fatalf("core SessionUnsafe attempt exposed Lane()=%+v, want none", lane)
		}
		if detached := harness.lanes.detachedLanes(); !slices.Equal(detached, []session.LaneIdentity{harness.lanes.lane}) {
			t.Fatalf("core SessionUnsafe detached lanes = %+v, want [%+v]", detached, harness.lanes.lane)
		}
	})

	t.Run("core signaling SessionUnavailable termination", func(t *testing.T) {
		harness, operation := newReceiverShutdownHarness(t, false)
		operation.remoteDecision = receiverUnavailableDecision()
		attachEntered := make(chan struct{})
		var owned protocolsession.FrameChannel
		harness.lanes.attach = func(
			ctx context.Context,
			grant protocolsession.LaneGrant,
			channel protocolsession.FrameChannel,
		) (receiversession.LaneAdmissionResult, error) {
			owned = channel
			close(attachEntered)
			<-ctx.Done()
			return receiversession.LaneAdmissionResult{
				GrantOperationID: grant.OperationID,
				Lane:             harness.lanes.lane,
				Disposition:      receiversession.LaneAdmissionAccepted,
				LaneInstallation: receiversession.LaneInstalled,
			}, nil
		}
		harness.answer(t)
		harness.channel.open()
		receiveTest(t, harness.lanes.requested)
		receiveTest(t, attachEntered)

		operation.remoteError <- errors.New("runtime stopping")
		receiveTest(t, harness.attempt.Done())
		if owned != nil {
			defer owned.Close()
		}

		outcome := harness.attempt.Outcome()
		if outcome.Disposition() != ReceiverDispositionSessionUnavailable ||
			outcome.Admitted() ||
			outcome.RequiresSessionClose() {
			t.Fatalf("core unavailable attach outcome = %+v, want SessionUnavailable", outcome)
		}
		if lane, ok := harness.attempt.Lane(); ok {
			t.Fatalf("core SessionUnavailable attempt exposed Lane()=%+v, want none", lane)
		}
		if detached := harness.lanes.detachedLanes(); !slices.Equal(detached, []session.LaneIdentity{harness.lanes.lane}) {
			t.Fatalf("core SessionUnavailable detached lanes = %+v, want [%+v]", detached, harness.lanes.lane)
		}
	})
}

func TestReceiverAttemptCallerCloseDuringAttachLaneRollsBackInstalledLane(t *testing.T) {
	harness := newReceiverHarness(t, nil)
	attachEntered := make(chan struct{})
	var owned protocolsession.FrameChannel
	harness.lanes.attach = func(
		ctx context.Context,
		grant protocolsession.LaneGrant,
		channel protocolsession.FrameChannel,
	) (receiversession.LaneAdmissionResult, error) {
		owned = channel
		close(attachEntered)
		<-ctx.Done()
		return receiversession.LaneAdmissionResult{
			GrantOperationID: grant.OperationID,
			Lane:             harness.lanes.lane,
			Disposition:      receiversession.LaneAdmissionAccepted,
			LaneInstallation: receiversession.LaneInstalled,
		}, nil
	}
	harness.answer(t)
	harness.channel.open()
	receiveTest(t, harness.lanes.requested)
	receiveTest(t, attachEntered)

	if err := harness.attempt.Close(); err != nil {
		t.Fatalf("Close during AttachLane err = %v, want nil", err)
	}
	if owned != nil {
		defer owned.Close()
	}

	outcome := harness.attempt.Outcome()
	if outcome.Admitted() || !outcome.LocallyCanceled() {
		t.Fatalf("canceled attach outcome = %+v, want locally canceled non-admitted", outcome)
	}
	if lane, ok := harness.attempt.Lane(); ok {
		t.Fatalf("canceled attempt exposed Lane()=%+v, want none", lane)
	}
	if calls := harness.operation.retireAdmittedCalls.Load(); calls != 0 {
		t.Fatalf("RetireAdmitted calls on caller close = %d, want 0", calls)
	}
	if detached := harness.lanes.detachedLanes(); !slices.Equal(detached, []session.LaneIdentity{harness.lanes.lane}) {
		t.Fatalf("canceled attach detached lanes = %+v, want [%+v]", detached, harness.lanes.lane)
	}
}

func TestReceiverAttemptAuthenticatedLaneWinsInternalAdmissionTimeout(t *testing.T) {
	timers := newRecordingReceiverPhaseTimerSource()
	harness := newReceiverHarness(t, func(config *ReceiverFactoryConfig, _ *receiverTestSignaling) {
		config.PhaseTimers = timers
	})
	attachEntered := make(chan struct{})
	var owned protocolsession.FrameChannel
	harness.lanes.attach = func(
		ctx context.Context,
		grant protocolsession.LaneGrant,
		channel protocolsession.FrameChannel,
	) (receiversession.LaneAdmissionResult, error) {
		owned = channel
		close(attachEntered)
		<-ctx.Done()
		return receiversession.LaneAdmissionResult{
			GrantOperationID: grant.OperationID,
			Lane:             harness.lanes.lane,
			Disposition:      receiversession.LaneAdmissionAccepted,
			LaneInstallation: receiversession.LaneInstalled,
		}, nil
	}
	receiveTest(t, timers.created) // negotiation
	harness.answer(t)
	harness.channel.open()
	receiveTest(t, harness.lanes.requested)
	admissionTimer := receiveTest(t, timers.created)
	receiveTest(t, attachEntered)

	admissionTimer.timer.Fire()
	receiveTest(t, harness.attempt.Done())
	if owned != nil {
		defer owned.Close()
	}

	outcome := harness.attempt.Outcome()
	if !outcome.Admitted() || outcome.RetainedCause() != nil {
		t.Fatalf("timeout-raced installed lane outcome = %+v, want Admitted", outcome)
	}
	if lane, ok := harness.attempt.Lane(); !ok || lane != harness.lanes.lane {
		t.Fatalf("timeout-raced installed lane = %+v, %v, want %+v", lane, ok, harness.lanes.lane)
	}
	if calls := harness.operation.retireAdmittedCalls.Load(); calls != 1 {
		t.Fatalf("RetireAdmitted calls = %d, want 1", calls)
	}
	if detached := harness.lanes.detachedLanes(); len(detached) != 0 {
		t.Fatalf("admitted lane unexpectedly detached on internal timeout race: %+v", detached)
	}
}

type parentCancelOnRetireOperation struct {
	*exactReceiverTestOperation
	retireEntered          chan struct{}
	releaseRetire          chan struct{}
	receiveContextCanceled atomic.Bool
}

func (operation *parentCancelOnRetireOperation) Receive(ctx context.Context) ReceiverSignalingReceiveResult {
	operation.receiveOnce.Do(func() { close(operation.receiveEntered) })
	select {
	case <-ctx.Done():
		operation.receiveContextCanceled.Store(true)
		termination := operation.finishTerminationWithDecision(
			receiverOperationDecision(ReceiverTerminalLocal, ReceiverProvenanceLocalContextEnded),
			ctx.Err(),
		)
		operation.markReceiveReturned()
		return receiverTestTerminalResult(termination)
	case <-operation.terminateWake:
		operation.markReceiveReturned()
		return receiverTestTerminalResult(operation.terminationResult())
	case control := <-operation.controls:
		return NewReceiverSignalingControlResult(control)
	}
}

func (operation *parentCancelOnRetireOperation) RetireAdmitted() ReceiverSignalingTermination {
	close(operation.retireEntered)
	<-operation.releaseRetire
	return operation.exactReceiverTestOperation.RetireAdmitted()
}

func TestReceiverAttemptParentCancelAfterAdmittedRetirementStillRetiresAdmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancelParent := context.WithCancel(t.Context())
		defer cancelParent()

		retireEntered := make(chan struct{})
		releaseRetire := make(chan struct{})
		var operation *parentCancelOnRetireOperation
		harness := newReceiverHarnessWithContext(t, parent, func(config *ReceiverFactoryConfig, signaling *receiverTestSignaling) {
			config.PhaseTimers = newRecordingReceiverPhaseTimerSource()
			operation = &parentCancelOnRetireOperation{
				exactReceiverTestOperation: newExactReceiverTestOperation(
					signaling.operation.(*receiverTestOperation),
					false,
				),
				retireEntered: retireEntered,
				releaseRetire: releaseRetire,
			}
			signaling.operation = operation
		})
		receiveTest(t, operation.receiveEntered)
		harness.answer(t)

		harness.channel.open()
		receiveTest(t, harness.lanes.requested)
		receiveTest(t, harness.lanes.attachments)
		harness.admittedOwner = receiveTest(t, harness.lanes.ownedAttachments)
		defer harness.admittedOwner.Close()

		// Once beginAdmittedRetirement has committed and RetireAdmitted is
		// entered, canceling parent must not wake Receive into LocalContextEnded
		// before RetireAdmitted seals LocalAdmitted.
		<-retireEntered
		cancelParent()
		synctest.Wait()
		close(releaseRetire)

		<-harness.attempt.Done()
		if operation.receiveContextCanceled.Load() {
			t.Fatal("parent cancellation woke Receive while admitted retirement was in progress")
		}
		outcome := harness.attempt.Outcome()
		if !outcome.Admitted() ||
			outcome.Disposition() != ReceiverDispositionAdmitted ||
			outcome.TransitionProvenance() != ReceiverProvenanceLocalAdmitted ||
			outcome.RetainedCause() != nil {
			t.Fatalf("admitted retirement outcome after parent cancel = %+v, want LocalAdmitted", outcome)
		}
		if lane, ok := harness.attempt.Lane(); !ok || lane != harness.lanes.lane {
			t.Fatalf("admitted lane after parent cancel = %+v, %v, want %+v", lane, ok, harness.lanes.lane)
		}
		if detached := harness.lanes.detachedLanes(); len(detached) != 0 {
			t.Fatalf("admitted lane unexpectedly detached: %+v", detached)
		}
	})
}

func TestReceiverAttemptContextFailureDuringAttachLaneRetainsCauseAndRollsBackLane(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantCause error
		wantClass ReceiverCauseClass
		trigger   func(*receiverHarness, context.CancelCauseFunc)
	}{
		{
			name:      "event capacity overflow",
			wantCause: ErrEventCapacity,
			wantClass: ReceiverCauseEventCapacity,
			trigger: func(harness *receiverHarness, _ context.CancelCauseFunc) {
				harness.attempt.cancel(ErrEventCapacity)
			},
		},
		{
			name:      "parent deadline exceeded",
			wantCause: context.DeadlineExceeded,
			wantClass: ReceiverCauseDeadline,
			trigger: func(_ *receiverHarness, cancelParent context.CancelCauseFunc) {
				cancelParent(context.DeadlineExceeded)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancelParent := context.WithCancelCause(context.Background())
			defer cancelParent(nil)

			harness := newReceiverHarnessWithContext(t, parent, nil)
			attachEntered := make(chan struct{})
			var owned protocolsession.FrameChannel
			harness.lanes.attach = func(
				ctx context.Context,
				grant protocolsession.LaneGrant,
				channel protocolsession.FrameChannel,
			) (receiversession.LaneAdmissionResult, error) {
				owned = channel
				close(attachEntered)
				<-ctx.Done()
				return receiversession.LaneAdmissionResult{
					GrantOperationID: grant.OperationID,
					Lane:             harness.lanes.lane,
					Disposition:      receiversession.LaneAdmissionAccepted,
					LaneInstallation: receiversession.LaneInstalled,
				}, nil
			}
			harness.answer(t)
			harness.channel.open()
			receiveTest(t, harness.lanes.requested)
			receiveTest(t, attachEntered)

			tc.trigger(harness, cancelParent)
			receiveTest(t, harness.attempt.Done())
			if owned != nil {
				defer owned.Close()
			}

			outcome := harness.attempt.Outcome()
			if outcome.Admitted() {
				t.Fatalf("canceled attach outcome = %+v, want non-admitted", outcome)
			}
			if !errors.Is(outcome.RetainedCause(), tc.wantCause) ||
				!errors.Is(harness.attempt.Err(), tc.wantCause) ||
				!outcome.HasRetainedCauseClass(tc.wantClass) {
				t.Fatalf("retained cause = %v classes = %v, want %v (%s)",
					outcome.RetainedCause(), outcome.RetainedCauseClasses(), tc.wantCause, tc.wantClass)
			}
			if lane, ok := harness.attempt.Lane(); ok {
				t.Fatalf("failed attach exposed Lane()=%+v, want none", lane)
			}
			if calls := harness.operation.retireAdmittedCalls.Load(); calls != 0 {
				t.Fatalf("RetireAdmitted calls = %d, want 0", calls)
			}
			if calls := harness.operation.cancelCalls.Load(); calls != 1 {
				t.Fatalf("Terminate calls = %d, want 1", calls)
			}
			if detached := harness.lanes.detachedLanes(); !slices.Equal(detached, []session.LaneIdentity{harness.lanes.lane}) {
				t.Fatalf("detached lanes = %+v, want [%+v]", detached, harness.lanes.lane)
			}
		})
	}
}
