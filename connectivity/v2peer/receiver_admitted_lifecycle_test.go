package v2peer

import (
	"context"
	"errors"
	"testing"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/v2signal"
	framechannel "github.com/windshare/windshare/core/framechannel"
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

	harness.openAndAwaitLane(t)
	defer harness.admittedOwner.Close()

	operation.releaseRemoteError()
	receiveTest(t, harness.attempt.Done())

	outcome := harness.attempt.Outcome()
	if outcome.Disposition() != ReceiverDispositionSessionUnsafe ||
		!outcome.RequiresSessionClose() ||
		outcome.ConsequenceProvenance() != ReceiverProvenanceAuthenticatedContinuationViolation {
		t.Fatalf("raced unsafe outcome = %+v, want SessionUnsafe continuation violation", outcome)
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

func TestReceiverAttemptCloseAfterReadyUsesNonBlockingRetireAdmitted(t *testing.T) {
	t.Run("requestShutdown observes signalingAdmitted before execution close", func(t *testing.T) {
		harness := newReceiverHarness(t, nil)
		harness.answer(t)

		// Exercise the exact post-Ready / pre-execution.close window directly.
		harness.attempt.markSignalingAdmitted()
		harness.attempt.requestShutdown()

		if calls := harness.operation.retireAdmittedCalls.Load(); calls != 1 {
			t.Fatalf("RetireAdmitted calls = %d, want 1", calls)
		}
		if calls := harness.operation.cancelCalls.Load(); calls != 0 {
			t.Fatalf("blocking Terminate calls = %d, want 0", calls)
		}
		receiveTest(t, harness.attempt.Done())
	})

	t.Run("concurrent Close immediately on Ready never calls Terminate", func(t *testing.T) {
		for iter := range 16 {
			harness := newReceiverHarness(t, nil)
			harness.answer(t)

			closeErr := make(chan error, 1)
			go func() {
				<-harness.attempt.Ready()
				closeErr <- harness.attempt.Close()
			}()

			harness.openAndAwaitLane(t)
			defer harness.admittedOwner.Close()

			if err := receiveTest(t, closeErr); err != nil {
				t.Fatalf("iter %d: Close after Ready err = %v", iter, err)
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
		}
	})
}

func TestReceiverAttemptSessionUnsafeDuringAttachLaneDoesNotRetireAsAdmitted(t *testing.T) {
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
		select {
		case <-harness.attempt.Ready():
			t.Fatal("Ready closed despite competing SessionUnsafe fault")
		default:
		}
		if lane, ok := harness.attempt.Lane(); !ok || lane != harness.lanes.lane {
			t.Fatalf("installed lane for caller DetachLane = %+v, %v, want %+v", lane, ok, harness.lanes.lane)
		}
	})

	t.Run("core signaling termination violation", func(t *testing.T) {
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
		select {
		case <-harness.attempt.Ready():
			t.Fatal("Ready closed despite core SessionUnsafe termination")
		default:
		}
		if lane, ok := harness.attempt.Lane(); !ok || lane != harness.lanes.lane {
			t.Fatalf("installed lane for caller DetachLane = %+v, %v, want %+v", lane, ok, harness.lanes.lane)
		}
	})
}
