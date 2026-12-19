package receiversession

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/internal/sessioncore"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type earlyPeerReplyClient struct {
	*sessioncore.Requests
	reply func(protocolsession.OperationID)
}

func (client earlyPeerReplyClient) BeginCall(ctx context.Context, lane *session.LaneIdentity, call *sessioncore.Call, message protocolsession.Message) error {
	if err := client.Requests.BeginCall(ctx, lane, call, message); err != nil {
		return err
	}
	client.reply(call.ID())
	return nil
}

func TestPeerOfferPreservesScopeViolationBeforeOpenReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime, _ := newUnstartedRuntimeWithContinuations(t, protocolsession.RoleReceiver,
			protocolsession.OperationLimits{}, nil, continuationReplayClassifier{})
		recorder := newProtocolTraceRecorder(runtime)
		validator, err := newReceiverSenderControlValidator(nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := protocolsession.EncodeOperationFailure(protocolsession.OperationFailure{
			Scope: contentflow.BlockErrorScope, Code: contentflow.BlockCodeInvalidRef, Message: "wrong scope",
		})
		if err != nil {
			t.Fatal(err)
		}
		rpc := earlyPeerReplyClient{Requests: sessioncore.NewRequests(runtime), reply: func(id protocolsession.OperationID) {
			// A fast peer can answer while the offer sender is still waiting to resume.
			// Let the pump and RPC finalizer run to completion before it resumes.
			message := peerOperationControl(t, protocolsession.MessageOperationError, id, body)
			sendAuthenticatedTestMessage(t, runtime, message, protocolsession.SenderMessageValidator(validator))
			<-runtime.Done()
			if events := recorder.snapshot(); len(events) != 0 {
				t.Errorf("terminal trace published before the offer send returned: %+v", events)
			}
		}}
		if err := runtime.AddFinalizer(rpc.Close); err != nil {
			t.Fatal(err)
		}
		if err := rpc.Register(); err != nil {
			t.Fatal(err)
		}
		startReceiverPeerWriter(t, runtime)
		receiver := &Runtime{core: runtime, lifecycle: runtime, rpc: rpc}
		operation, err := receiver.OpenPeerOperation(t.Context(), []byte{0xf6})
		if err != nil {
			t.Fatal(err)
		}
		terminal := requireReceiverPeerTermination(t, operation.Receive(t.Context()))
		assertReceiverPeerTermination(t, operation, terminal, PeerTerminalAuthorityRemote,
			PeerProvenanceRemoteFailureScopeViolation, PeerTerminalSessionUnsafe,
			PeerProvenanceRemoteFailureScopeViolation, PeerDiagnosticRemoteFailureScopeViolation)
		if receiverPeerDiagnosticsContain(terminal.Diagnostics(), PeerDiagnosticOperationMissing) {
			t.Errorf("RPC finalization triggered a second cleanup: %+v", terminal.Diagnostics().Components())
		}
		fixture := receiverPeerTerminalFixture{runtime: runtime, operation: operation}
		assertReceiverPeerProtocolTrace(t, fixture, recorder, sessionobs.ProtocolOperationReceiverFailed, sessionobs.ProtocolOperationCauseProtocolFailure)
	})
}

func TestAuthenticatedMalformedPeerFailurePublishesUnsafeExactOperationBeforeShutdown(t *testing.T) {
	fixture := newReceiverPeerTerminalFixture(t)
	received := make(chan PeerReceiveResult, 1)
	go func() { received <- fixture.operation.Receive(context.Background()) }()
	waitReceiverPeerState(t, fixture.operation, "receive admitted before malformed failure", func(
		_ receiverPeerTerminalTransition,
		_ receiverPeerTerminalConsequence,
		_ PeerDiagnosticSnapshot,
		receiving bool,
	) bool {
		return receiving
	})

	validator, err := newReceiverSenderControlValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	authenticator := protocolsession.SenderMessageValidator(validator)
	operationID := fixture.operation.OperationID()
	message, err := protocolsession.NewMessage(protocolsession.MessageOperationError, &operationID, []byte{0xf6})
	if err != nil {
		t.Fatal(err)
	}
	sendAuthenticatedTestMessage(t, fixture.runtime, message, authenticator)

	termination := requireReceiverPeerTermination(t, <-received)
	if !fixture.operation.OwnsTermination(termination) ||
		termination.Authority() != PeerTerminalAuthorityRemote ||
		termination.TransitionProvenance() != PeerProvenanceRemoteFailureMalformed ||
		termination.Severity() != PeerTerminalSessionUnsafe ||
		termination.ConsequenceProvenance() != PeerProvenanceRemoteFailureMalformed {
		t.Fatalf("malformed failure termination = %+v", termination)
	}
	if !receiverPeerDiagnosticsContain(
		termination.Diagnostics(),
		PeerDiagnosticRemoteFailureMalformed,
	) {
		t.Fatalf("malformed failure diagnostics = %+v", termination.Diagnostics().Components())
	}
}

func TestAuthenticatedMalformedPeerControlTerminatesOnlyExactOperation(t *testing.T) {
	testCases := []struct {
		name string
		kind protocolsession.MessageKind
	}{
		{name: "answer", kind: protocolsession.MessagePeerAnswer},
		{name: "candidate", kind: protocolsession.MessagePeerCandidate},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newReceiverPeerTerminalFixture(t)
			received := make(chan PeerReceiveResult, 1)
			go func() { received <- fixture.operation.Receive(context.Background()) }()
			waitReceiverPeerState(t, fixture.operation, "receive admitted before malformed peer control", func(
				_ receiverPeerTerminalTransition,
				_ receiverPeerTerminalConsequence,
				_ PeerDiagnosticSnapshot,
				receiving bool,
			) bool {
				return receiving
			})

			validator, err := newReceiverSenderControlValidator(nil)
			if err != nil {
				t.Fatal(err)
			}
			authenticator := protocolsession.SenderMessageValidator(validator)
			operationID := fixture.operation.OperationID()
			message, err := protocolsession.NewMessage(testCase.kind, &operationID, []byte{0xf6})
			if err != nil {
				t.Fatal(err)
			}
			sendAuthenticatedTestMessage(t, fixture.runtime, message, authenticator)

			termination := requireReceiverPeerTermination(t, <-received)
			if !fixture.operation.OwnsTermination(termination) ||
				termination.Authority() != PeerTerminalAuthorityRemote ||
				termination.TransitionProvenance() != PeerProvenanceRemoteControlMalformed ||
				termination.Severity() != PeerTerminalOperationOnly ||
				termination.ConsequenceProvenance() != PeerProvenanceRemoteControlMalformed {
				t.Fatalf("malformed peer control termination = %+v", termination)
			}
			if !receiverPeerDiagnosticsContain(
				termination.Diagnostics(),
				PeerDiagnosticControlMalformed,
			) {
				t.Fatalf("malformed peer control diagnostics = %+v", termination.Diagnostics().Components())
			}
			if fixture.runtime.Lifetime().Err() != nil {
				t.Fatal("operation-local malformed peer control terminated the protocol session")
			}
		})
	}
}

func TestReceiverPeerAuthenticatedViolationEvidenceCodes(t *testing.T) {
	tests := []struct {
		code protocolsession.AuthenticatedOperationViolationCode
		want PeerTerminalProvenance
		diag PeerDiagnosticCode
	}{
		{
			protocolsession.AuthenticatedOperationViolationMalformedFailure,
			PeerProvenanceRemoteFailureMalformed,
			PeerDiagnosticRemoteFailureMalformed,
		},
		{
			protocolsession.AuthenticatedOperationViolationMalformedPeerControl,
			PeerProvenanceRemoteControlMalformed,
			PeerDiagnosticControlMalformed,
		},
		{
			protocolsession.AuthenticatedOperationViolationConflictingPeerAnswer,
			PeerProvenanceRemoteAnswerConflict,
			PeerDiagnosticRemoteAnswerConflict,
		},
		{
			protocolsession.AuthenticatedOperationViolationConflictingFinal,
			PeerProvenanceRemoteFinalConflict,
			PeerDiagnosticRemoteFinalConflict,
		},
		{
			protocolsession.AuthenticatedOperationViolationContinuationContract,
			PeerProvenanceRemoteContinuationViolation,
			PeerDiagnosticRemoteContinuationViolation,
		},
		{
			protocolsession.AuthenticatedOperationViolationFailureScope,
			PeerProvenanceRemoteFailureScopeViolation,
			PeerDiagnosticRemoteFailureScopeViolation,
		},
	}
	for _, test := range tests {
		violation, err := protocolsession.NewAuthenticatedOperationViolation(test.code)
		if err != nil {
			t.Fatal(err)
		}
		evidence, ok := receiverPeerAuthenticatedViolationEvidence(violation)
		if !ok || evidence.transition.provenance != test.want || !receiverPeerDiagnosticsContain(evidence.diagnostics, test.diag) {
			t.Fatalf("code %v evidence = %+v, ok = %v", test.code, evidence, ok)
		}
	}
	scopeViolation, err := protocolsession.NewAuthenticatedFailureScopeViolation(protocolsession.OperationFailure{
		Scope:   protocolsession.OperationScopeBlock,
		Code:    0x4001,
		Message: "wrong scope",
	})
	if err != nil {
		t.Fatal(err)
	}
	scopeEvidence, ok := receiverPeerAuthenticatedViolationEvidence(scopeViolation)
	if !ok || scopeEvidence.transition.provenance != PeerProvenanceRemoteFailureScopeViolation {
		t.Fatalf("scope violation evidence = %+v, ok = %v", scopeEvidence, ok)
	}
	var retainedFailure RemoteOperationFailureSnapshot
	var foundFailure bool
	for _, component := range scopeEvidence.diagnostics.Components() {
		if component.Code() == PeerDiagnosticRemoteFailureScopeViolation {
			retainedFailure, foundFailure = component.RemoteFailure()
		}
	}
	if !foundFailure || retainedFailure.Scope() != protocolsession.OperationScopeBlock ||
		retainedFailure.Code() != 0x4001 || retainedFailure.Message() != "wrong scope" {
		t.Fatalf("scope violation remote failure = (%+v, %t)", retainedFailure, foundFailure)
	}
	invalidViolation := protocolsession.AuthenticatedOperationViolation{}
	if _, ok := receiverPeerAuthenticatedViolationEvidence(invalidViolation); ok {
		t.Fatal("invalid violation produced evidence")
	}
}
