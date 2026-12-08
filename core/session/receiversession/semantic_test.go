package receiversession

import (
	"context"
	"errors"
	"fmt"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"testing"
)

func TestReceiverSemanticRegistryRejectsEveryAuthenticatedMalformedSenderControl(t *testing.T) {
	validator, err := newReceiverSenderControlValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	operationID := protocolsession.OperationID(1)
	authenticator := protocolsession.SenderMessageValidator(validator)
	kinds := []protocolsession.MessageKind{
		protocolsession.MessageCatalogResult,
		protocolsession.MessageOpenResults,
		protocolsession.MessageOperationError,
		protocolsession.MessageSessionTerminal,
		protocolsession.MessageLaneAttach,
		protocolsession.MessageScanProgress,
		protocolsession.MessageOperationComplete,
		protocolsession.MessageLeaseResult,
		protocolsession.MessagePeerAnswer,
		protocolsession.MessagePeerCandidate,
	}
	for _, kind := range kinds {
		t.Run(fmt.Sprintf("kind-%d", kind), func(t *testing.T) {
			var messageOperation *protocolsession.OperationID
			if kind != protocolsession.MessageSessionTerminal {
				messageOperation = &operationID
			}
			message, err := protocolsession.NewMessage(kind, messageOperation, []byte{0xf6})
			if err != nil {
				t.Fatal(err)
			}
			result, err := authenticator.ValidateInbound(message)
			switch kind {
			case protocolsession.MessageOperationError,
				protocolsession.MessagePeerAnswer,
				protocolsession.MessagePeerCandidate:
				if err != nil || !result.HasOperationViolation() {
					t.Fatalf("signed malformed operation control lost structural violation: result=%+v err=%v", result, err)
				}
				return
			}
			if !errors.Is(err, protocolsession.ErrControlSemantic) || result.HasOperationViolation() {
				t.Fatalf("signed malformed control crossed authentication boundary: result=%+v err=%v", result, err)
			}
		})
	}
}

func TestMalformedAuthenticatedFinalTerminatesBeforeOperationTransition(t *testing.T) {
	runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
	startReceiverPeerWriter(t, runtime)
	rpc := newTestRequests(runtime)
	if err := rpc.Register(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rpc.Close)
	requestBody, _ := protocolsession.EncodeBody([]any{})
	call, err := rpc.Begin(context.Background(), protocolsession.MessageOpenRevisions, requestBody)
	if err != nil {
		t.Fatal(err)
	}
	op := call.Operation()
	if !op.IsActive() {
		t.Fatal("receiver operation was not active")
	}
	validator, _ := newReceiverSenderControlValidator(nil)
	authenticator := protocolsession.SenderMessageValidator(validator)
	operationID := call.ID()
	malformed, _ := protocolsession.NewMessage(protocolsession.MessageOpenResults, &operationID, []byte{0xf6})
	sendAuthenticatedTestMessage(t, runtime, malformed, authenticator)
	<-runtime.Done()
	if !errors.Is(runtime.Err(), protocolsession.ErrInboundSemantic) ||
		!errors.Is(runtime.Err(), protocolsession.ErrControlSemantic) {
		t.Fatalf("malformed final rejection = %v", runtime.Err())
	}
	if op.IsCurrent() {
		t.Fatal("malformed final left operation authority live after session termination")
	}
}

func TestAuthenticatedOperationErrorOnLaneAttachFailsSessionClosed(t *testing.T) {
	coreRuntime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
	startReceiverPeerWriter(t, coreRuntime)
	rpc := newTestRequests(coreRuntime)
	if err := rpc.Register(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rpc.Close)
	receiver := &Runtime{lifecycle: coreRuntime, core: coreRuntime, rpc: rpc}

	grantCh := make(chan error, 1)
	go func() {
		_, err := receiver.RequestLane(context.Background(), 0)
		grantCh <- err
	}()
	lane := runtimeIdentity(coreRuntime)
	opener, err := protocolsession.NewEnvelopeOpener(
		testCore(coreRuntime).keys.ReceiverToSender(),
		protocolsession.EnvelopeBinding{
			ShareInstance:     coreRuntime.ShareInstance(),
			ProtocolSessionID: coreRuntime.ProtocolSessionID(),
			LaneID:            lane.ID,
			LaneEpoch:         lane.Epoch,
			Direction:         protocolsession.DirectionReceiverToSender,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer opener.Destroy()
	opened, err := opener.Open(<-testCore(coreRuntime).peer.Recv())
	if err != nil {
		t.Fatal(err)
	}
	sent, err := protocolsession.DecodeMessage(opened.Plaintext)
	if err != nil {
		t.Fatal(err)
	}
	operationID, ok := sent.OperationID()
	if !ok || sent.Kind() != protocolsession.MessageLaneAttach {
		t.Fatalf("outbound lane_attach message = kind %d ok %t", sent.Kind(), ok)
	}

	validator, err := newReceiverSenderControlValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	authenticator := protocolsession.SenderMessageValidator(validator)
	failureBody, err := protocolsession.EncodeOperationFailure(protocolsession.OperationFailure{
		Scope:   protocolsession.OperationScopeBlock,
		Code:    contentflow.BlockCodeInvalidRef,
		Message: "illegal lane_attach failure",
	})
	if err != nil {
		t.Fatal(err)
	}
	message, err := protocolsession.NewMessage(protocolsession.MessageOperationError, &operationID, failureBody)
	if err != nil {
		t.Fatal(err)
	}
	sendAuthenticatedTestMessage(t, coreRuntime, message, authenticator)

	<-coreRuntime.Done()
	if !errors.Is(coreRuntime.Err(), protocolsession.ErrInboundRejected) ||
		!errors.Is(coreRuntime.Err(), protocolsession.ErrUnexpectedOperation) {
		t.Fatalf("lane_attach operation_error runtime cause = %v", coreRuntime.Err())
	}
	err = <-grantCh
	if err == nil {
		t.Fatal("RequestLane succeeded after illegal MessageOperationError")
	}
	if _, isRemote := errors.AsType[RemoteOperationError](err); isRemote {
		t.Fatalf("RequestLane returned unscoped RemoteOperationError: %v", err)
	}
}

func TestCrossScopeOperationErrorTerminatesSessionAsSessionProtocol(t *testing.T) {
	coreRuntime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
	startReceiverPeerWriter(t, coreRuntime)
	rpc := newTestRequests(coreRuntime)
	if err := rpc.Register(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rpc.Close)
	receiver := &Runtime{lifecycle: coreRuntime, core: coreRuntime, rpc: rpc}

	requestBody, _ := protocolsession.EncodeBody([]any{})
	call, err := rpc.Begin(context.Background(), protocolsession.MessageListChildren, requestBody)
	if err != nil {
		t.Fatal(err)
	}
	validator, err := newReceiverSenderControlValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	authenticator := protocolsession.SenderMessageValidator(validator)
	failureBody, err := protocolsession.EncodeOperationFailure(protocolsession.OperationFailure{
		Scope:   protocolsession.OperationScopeBlock,
		Code:    contentflow.BlockCodeInvalidRef,
		Message: "block failure on directory listing",
	})
	if err != nil {
		t.Fatal(err)
	}
	operationID := call.ID()
	message, err := protocolsession.NewMessage(protocolsession.MessageOperationError, &operationID, failureBody)
	if err != nil {
		t.Fatal(err)
	}
	sendAuthenticatedTestMessage(t, coreRuntime, message, authenticator)

	<-coreRuntime.Done()
	if !errors.Is(coreRuntime.Err(), protocolsession.ErrInboundRejected) ||
		!errors.Is(coreRuntime.Err(), protocolsession.ErrInvalidOperationFailure) {
		t.Fatalf("cross-scope runtime cause = %v", coreRuntime.Err())
	}
	_, awaitErr := rpc.Await(context.Background(), call)
	classified := (receiverTransferDependencies{runtime: receiver}).classifyCatalog(context.Background(), awaitErr)
	var boundary *transferfault.BoundaryError
	if !errors.As(classified, &boundary) {
		t.Fatalf("classified cross-scope error = %v, want BoundaryError", classified)
	}
	if code, ok := boundary.Fault().SessionCode(); !ok ||
		boundary.Fault().Scope() != transferfault.ScopeSessionTerminal ||
		code != transferfault.SessionProtocol {
		t.Fatalf("classified cross-scope fault = %v, want ScopeSessionTerminal/SessionProtocol", boundary.Fault())
	}
}

func TestCatalogProgressStateIsMonotonicAndReplayIdempotent(t *testing.T) {
	firstAttempt := id16[catalog.ScanAttemptID](11)
	otherAttempt := id16[catalog.ScanAttemptID](12)
	var state catalogProgressState
	for _, progress := range []protocolsession.ScanProgress{
		{AttemptID: firstAttempt, DiscoveredEntries: 1},
		{AttemptID: firstAttempt, DiscoveredEntries: 256},
	} {
		if notify, err := state.observe(progress); err != nil || !notify {
			t.Fatalf("increasing progress = notify %v err %v", notify, err)
		}
	}
	if notify, err := state.observe(protocolsession.ScanProgress{
		AttemptID: firstAttempt, DiscoveredEntries: 256,
	}); err != nil || notify {
		t.Fatalf("equal replay = notify %v err %v", notify, err)
	}
	for name, progress := range map[string]protocolsession.ScanProgress{
		"regression":   {AttemptID: firstAttempt, DiscoveredEntries: 255},
		"substitution": {AttemptID: otherAttempt, DiscoveredEntries: 257},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := state.observe(progress); !errors.Is(err, ErrScanProgress) {
				t.Fatalf("hostile progress = %v", err)
			}
		})
	}
}

type semanticTestOpener struct {
	opened protocolsession.OpenedEnvelope
}

func (opener semanticTestOpener) Open([]byte) (protocolsession.OpenedEnvelope, error) {
	return opener.opened, nil
}
