package receiversession

import (
	"context"
	"errors"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/internal/sessioncore"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
	"testing"
	"testing/synctest"
	"time"
)

func newReceiverPeerProtocolTraceFixture(t *testing.T) (receiverPeerTerminalFixture, *protocolTraceRecorder) {
	t.Helper()
	runtime, _ := newUnstartedRuntimeWithContinuations(t, protocolsession.RoleReceiver,
		protocolsession.OperationLimits{}, nil, continuationReplayClassifier{})
	recorder := newProtocolTraceRecorder(runtime)
	return openReceiverPeerTerminalFixture(t, runtime), recorder
}

func assertReceiverPeerProtocolTrace(t *testing.T, fixture receiverPeerTerminalFixture, recorder *protocolTraceRecorder, stage sessionobs.ProtocolOperationStage, cause sessionobs.ProtocolOperationCause) {
	t.Helper()
	events := recorder.snapshot()
	if len(events) != 1 {
		t.Fatalf("terminal observations = %+v, want exactly one", events)
	}
	event := events[0]
	if event.Stage != stage || event.Cause != cause ||
		event.OperationID != fixture.operation.OperationID() ||
		event.ProtocolSessionID != fixture.runtime.ProtocolSessionID() ||
		event.RequestKind != protocolsession.MessagePeerOffer ||
		!event.HasSend || event.SendStatus != sessionobs.SendStatusConfirmed {
		t.Fatalf("terminal observation = %+v, want stage %v cause %v", event, stage, cause)
	}
}

func TestReceiverPeerProtocolTraceNormalCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, recorder := newReceiverPeerProtocolTraceFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		received := make(chan PeerReceiveResult, 1)
		go func() { received <- fixture.operation.Receive(ctx) }()
		synctest.Wait()
		cancel()
		terminal := requireReceiverPeerTermination(t, <-received)
		if terminal.TransitionProvenance() != PeerProvenanceLocalContextEnded ||
			!receiverPeerDiagnosticsContain(terminal.Diagnostics(), PeerDiagnosticContextCanceled) {
			t.Fatalf("local cancellation lost its owner or diagnostics: %+v", terminal)
		}
		_ = fixture.operation.Terminate(context.Background())
		fixture.operation.rpc.Close()
		assertReceiverPeerProtocolTrace(t, fixture, recorder, sessionobs.ProtocolOperationReceiverEnded, sessionobs.ProtocolOperationCauseCanceled)
	})
}

func TestReceiverPeerProtocolTraceExplicitStopWakesReceive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, recorder := newReceiverPeerProtocolTraceFixture(t)
		received := make(chan PeerReceiveResult, 1)
		go func() { received <- fixture.operation.Receive(context.Background()) }()
		synctest.Wait()
		terminal := fixture.operation.Terminate(context.Background())
		requireReceiverPeerTermination(t, <-received)
		if terminal.TransitionProvenance() != PeerProvenanceLocalExplicitStop {
			t.Fatalf("explicit stop lost ownership: %+v", terminal)
		}
		assertReceiverPeerProtocolTrace(t, fixture, recorder, sessionobs.ProtocolOperationReceiverEnded, sessionobs.ProtocolOperationCauseOperationClosed)
	})
}

func TestReceiverPeerProtocolTraceWaitsForJoinedFault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, recorder := newReceiverPeerProtocolTraceFixture(t)
		call, terminal, err := fixture.operation.beginReceive()
		if err != nil || terminal != nil {
			t.Fatalf("begin receive: %v %+v", err, terminal)
		}
		terminated := make(chan PeerTermination, 1)
		go func() { terminated <- fixture.operation.Terminate(context.Background()) }()
		synctest.Wait()
		// Receive may already hold an authenticated response when local cleanup
		// closes its RPC sink. Only the joined owner can classify the final result.
		if events := recorder.snapshot(); len(events) != 0 {
			t.Errorf("RPC cleanup published before the in-flight receive joined: %+v", events)
		}
		result := fixture.operation.terminateFromReceive(call, newReceiverPeerTerminalEvidence(
			PeerTerminalAuthorityRemote, PeerProvenanceRemoteUnknownControl,
			PeerTerminalOperationOnly, receiverPeerDiagnostic(PeerDiagnosticUnknownControl)))
		joined := requireReceiverPeerTermination(t, result)
		if joined.Authority() != PeerTerminalAuthorityLocal ||
			!receiverPeerDiagnosticsContain(joined.Diagnostics(), PeerDiagnosticUnknownControl) {
			t.Fatalf("losing remote fault was not retained: %+v", joined)
		}
		<-terminated
		assertReceiverPeerProtocolTrace(t, fixture, recorder, sessionobs.ProtocolOperationReceiverFailed, sessionobs.ProtocolOperationCauseProtocolFailure)
	})
}

func TestReceiverPeerProtocolTraceRetainsTerminalFailures(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		stop  func(*testing.T, receiverPeerTerminalFixture)
		cause sessionobs.ProtocolOperationCause
	}{
		{"deadline", func(t *testing.T, fixture receiverPeerTerminalFixture) {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now())
			defer cancel()
			requireReceiverPeerTermination(t, fixture.operation.Receive(ctx))
		}, sessionobs.ProtocolOperationCauseDeadline},
		{"remote control failure", func(t *testing.T, fixture receiverPeerTerminalFixture) {
			enqueueUnexpectedPeerResponse(t, fixture.call)
			requireReceiverPeerTermination(t, fixture.operation.Receive(context.Background()))
		}, sessionobs.ProtocolOperationCauseProtocolFailure},
		{"runtime shutdown", func(_ *testing.T, fixture receiverPeerTerminalFixture) {
			fixture.runtime.Fail(context.Canceled)
			fixture.operation.rpc.Close()
			_ = fixture.operation.Terminate(context.Background())
		}, sessionobs.ProtocolOperationCauseRuntimeClosed},
		{"cancellation with cleanup failure", func(t *testing.T, fixture receiverPeerTerminalFixture) {
			result := fixture.operation.terminateWithoutReceive(
				receiverPeerLocalEvidence(PeerProvenanceLocalContextEnded, context.Canceled),
				func(call *sessioncore.Call) error {
					err := fixture.operation.rpc.CancelAndEnd(call, contentflow.CancelReasonOutputAbort)
					return errors.Join(err, context.Canceled, errors.New("cleanup failed"))
				})
			requireReceiverPeerTermination(t, result)
		}, sessionobs.ProtocolOperationCauseProtocolFailure},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture, recorder := newReceiverPeerProtocolTraceFixture(t)
				testCase.stop(t, fixture)
				assertReceiverPeerProtocolTrace(t, fixture, recorder, sessionobs.ProtocolOperationReceiverFailed, testCase.cause)
			})
		})
	}
}

func TestProtocolTraceDoesNotTreatUnownedCancellationAsNormal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, recorder := newReceiverPeerProtocolTraceFixture(t)
		call, err := fixture.operation.rpc.Begin(context.Background(), protocolsession.MessageListChildren, []byte{0xa0})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := fixture.operation.rpc.Await(ctx, call); !errors.Is(err, context.Canceled) {
			t.Fatalf("request cancellation = %v", err)
		}
		fixture.operation.rpc.End(call)
		events := recorder.snapshot()
		if len(events) != 1 || events[0].OperationID != call.ID() ||
			events[0].Stage != sessionobs.ProtocolOperationReceiverFailed || events[0].Cause != sessionobs.ProtocolOperationCauseCanceled {
			t.Fatalf("cancellation without a normal terminal owner was hidden: %+v", events)
		}
	})
}

func TestReceiverPeerOperationRetryClassificationAndTrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, recorder := newReceiverPeerProtocolTraceFixture(t)
		operationID := fixture.operation.OperationID()
		body, err := protocolsession.EncodeOperationRetry(protocolsession.OperationRetryReasonReplayWindow)
		if err != nil {
			t.Fatal(err)
		}
		retryMessage, err := protocolsession.NewMessage(
			protocolsession.MessageOperationRetry,
			&operationID,
			body,
		)
		if err != nil {
			t.Fatal(err)
		}
		enqueueCallResponse(fixture.call, retryMessage)

		termination := requireReceiverPeerTermination(t, fixture.operation.Receive(context.Background()))
		assertReceiverPeerTermination(
			t,
			fixture.operation,
			termination,
			PeerTerminalAuthorityRemote,
			PeerProvenanceRemoteOperationRetry,
			PeerTerminalOperationOnly,
			PeerProvenanceRemoteOperationRetry,
			PeerDiagnosticOperationRetry,
		)
		if receiverPeerDiagnosticsContain(termination.Diagnostics(), PeerDiagnosticOpaqueFailure) {
			t.Fatalf("operation retry recorded opaque diagnostic: %+v", termination.Diagnostics().Components())
		}
		if fixture.operation.OperationID() != operationID {
			t.Fatal("operation retry mutated stable operation identity")
		}
		assertReceiverPeerTerminationsEqual(t, termination, fixture.operation.Terminate(context.Background()))
		assertReceiverPeerProtocolTrace(
			t,
			fixture,
			recorder,
			sessionobs.ProtocolOperationReceiverFailed,
			sessionobs.ProtocolOperationCauseReplayWindow,
		)
	})
}

func TestReceiverPeerOperationRetryYieldsToStrongerSeverity(t *testing.T) {
	retryEvidence := newReceiverPeerTerminalEvidence(
		PeerTerminalAuthorityRemote,
		PeerProvenanceRemoteOperationRetry,
		PeerTerminalOperationOnly,
		receiverPeerDiagnostic(PeerDiagnosticOperationRetry),
	)
	unsafeEvidence := newReceiverPeerTerminalEvidence(
		PeerTerminalAuthorityRemote,
		PeerProvenanceRemoteFailureScopeViolation,
		PeerTerminalSessionUnsafe,
		receiverPeerDiagnostic(PeerDiagnosticRemoteFailureScopeViolation),
	)
	operation := &PeerOperation{
		token:        new(receiverPeerOperationToken),
		receiving:    true,
		terminalDone: make(chan struct{}),
	}
	_, _, done := operation.claimTerminal(retryEvidence)
	operation.claimTerminal(unsafeEvidence)
	operation.completeTerminalCleanup(nil)
	operation.endReceive()
	termination := operation.awaitTerminal(done)
	assertReceiverPeerTermination(
		t,
		operation,
		termination,
		PeerTerminalAuthorityRemote,
		PeerProvenanceRemoteOperationRetry,
		PeerTerminalSessionUnsafe,
		PeerProvenanceRemoteFailureScopeViolation,
		PeerDiagnosticOperationRetry,
		PeerDiagnosticRemoteFailureScopeViolation,
	)
	stage, cause := receiverPeerProtocolOutcome(termination, sessionobs.ProtocolOperationCauseNone)
	if stage != sessionobs.ProtocolOperationReceiverFailed || cause != sessionobs.ProtocolOperationCauseProtocolFailure {
		t.Fatalf("unsafe consequence trace = (%v, %v), want protocol failure", stage, cause)
	}
}

func TestReceiverPeerProtocolTraceRetireAdmittedWakesReceiveAndPreservesFaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, recorder := newReceiverPeerProtocolTraceFixture(t)
		received := make(chan PeerReceiveResult, 1)
		go func() { received <- fixture.operation.Receive(context.Background()) }()
		synctest.Wait()
		terminal := fixture.operation.RetireAdmitted()
		requireReceiverPeerTermination(t, <-received)
		if !fixture.operation.OwnsTermination(terminal) ||
			terminal.Authority() != PeerTerminalAuthorityLocal ||
			terminal.TransitionProvenance() != PeerProvenanceLocalAdmitted ||
			terminal.Severity() != PeerTerminalOperationOnly ||
			terminal.ConsequenceProvenance() != PeerProvenanceLocalAdmitted {
			t.Fatalf("admitted retirement terminal = %+v", terminal)
		}
		assertReceiverPeerProtocolTrace(
			t, fixture, recorder,
			sessionobs.ProtocolOperationReceiverEnded,
			sessionobs.ProtocolOperationCauseAdmitted,
		)
	})

	synctest.Test(t, func(t *testing.T) {
		fixture, recorder := newReceiverPeerProtocolTraceFixture(t)
		call, terminal, err := fixture.operation.beginReceive()
		if err != nil || terminal != nil {
			t.Fatalf("begin receive: %v %+v", err, terminal)
		}
		retired := make(chan PeerTermination, 1)
		go func() { retired <- fixture.operation.RetireAdmitted() }()
		synctest.Wait()
		result := fixture.operation.terminateFromReceive(call, newReceiverPeerTerminalEvidence(
			PeerTerminalAuthorityRemote, PeerProvenanceRemoteAnswerConflict,
			PeerTerminalSessionUnsafe, receiverPeerDiagnostic(PeerDiagnosticRemoteAnswerConflict)))
		joined := requireReceiverPeerTermination(t, result)
		if joined.Severity() != PeerTerminalSessionUnsafe ||
			joined.ConsequenceProvenance() != PeerProvenanceRemoteAnswerConflict {
			t.Fatalf("raced unsafe fault lost during admitted retirement: %+v", joined)
		}
		<-retired
		assertReceiverPeerProtocolTrace(
			t, fixture, recorder,
			sessionobs.ProtocolOperationReceiverFailed,
			sessionobs.ProtocolOperationCauseProtocolFailure,
		)
	})
}
