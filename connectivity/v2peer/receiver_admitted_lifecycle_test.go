package v2peer

import (
	"errors"
	"testing"

	pion "github.com/pion/webrtc/v4"
	framechannel "github.com/windshare/windshare/core/framechannel"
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
		if !errors.Is(harness.channel.Err(), errChannelAdmission) ||
			!errors.Is(harness.channel.Err(), errUnexpectedSenderDataChannel) {
			t.Fatalf("post-admission unexpected datachannel err = %v", harness.channel.Err())
		}
	})
}
