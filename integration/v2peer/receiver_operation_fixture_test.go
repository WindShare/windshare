package v2peer_test

import (
	"bytes"
	"context"
	"errors"
	"sync"

	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type receiverIntegrationControl struct {
	kind protocolsession.MessageKind
	body []byte
}

func (control receiverIntegrationControl) Kind() protocolsession.MessageKind { return control.kind }
func (control receiverIntegrationControl) Body() []byte                      { return bytes.Clone(control.body) }

type receiverIntegrationResult struct {
	control v2peer.ReceiverControl
	err     error
}

type receiverIntegrationOperation struct {
	id      protocolsession.OperationID
	ingress *integrationPeerIngress
	results chan receiverIntegrationResult

	terminalOnce sync.Once
	terminalDone chan struct{}
	terminal     v2peer.ReceiverSignalingTermination
	binding      v2peer.ReceiverSignalingOperationBinding
	wireBinding  v2signal.Binding
}

func newReceiverIntegrationOperation(id protocolsession.OperationID) *receiverIntegrationOperation {
	return &receiverIntegrationOperation{
		id: id, results: make(chan receiverIntegrationResult, 64),
		terminalDone: make(chan struct{}),
	}
}

func (operation *receiverIntegrationOperation) OperationID() protocolsession.OperationID {
	return operation.id
}

func (operation *receiverIntegrationOperation) MaximumContinuations() (int, bool) {
	return operation.ingress.MaximumContinuationsForID(operation.id)
}

func (operation *receiverIntegrationOperation) SendCandidate(
	ctx context.Context,
	body []byte,
) (protocolsession.OperationDisposition, error) {
	message, err := protocolsession.NewMessage(protocolsession.MessagePeerCandidate, &operation.id, body)
	if err != nil {
		return protocolsession.OperationDrop, err
	}
	return operation.ingress.Route(ctx, message)
}

func (operation *receiverIntegrationOperation) Receive(
	ctx context.Context,
) v2peer.ReceiverSignalingReceiveResult {
	select {
	case <-operation.terminalDone:
		return receiverIntegrationTerminalResult(operation.terminal)
	case <-ctx.Done():
		// The receive context is already exhausted; exact in-memory router cleanup
		// still needs an independent authority so the fixture cannot leak its call.
		terminal := operation.finish(
			context.Background(),
			ctx.Err(),
			true,
			v2peer.NewReceiverSignalingLocalTermination,
		)
		return receiverIntegrationTerminalResult(terminal)
	case result := <-operation.results:
		if result.err != nil {
			terminal := operation.finish(
				ctx,
				result.err,
				false,
				v2peer.NewReceiverSignalingRemoteTermination,
			)
			return receiverIntegrationTerminalResult(terminal)
		}
		select {
		case <-operation.terminalDone:
			return receiverIntegrationTerminalResult(operation.terminal)
		default:
			return v2peer.NewReceiverSignalingControlResult(result.control)
		}
	}
}

func (operation *receiverIntegrationOperation) RetireAdmitted() v2peer.ReceiverSignalingTermination {
	return operation.finishWithReason(
		context.Background(),
		nil,
		true,
		contentflow.CancelReasonAdmitted,
		func(binding v2peer.ReceiverSignalingOperationBinding, _ error) v2peer.ReceiverSignalingTermination {
			return v2peer.NewReceiverSignalingAdmittedTermination(binding)
		},
	)
}

func (operation *receiverIntegrationOperation) Terminate(
	ctx context.Context,
) v2peer.ReceiverSignalingTermination {
	return operation.finish(
		ctx,
		nil,
		true,
		v2peer.NewReceiverSignalingLocalTermination,
	)
}

func (operation *receiverIntegrationOperation) finish(
	ctx context.Context,
	cause error,
	cancelExact bool,
	newTermination func(
		v2peer.ReceiverSignalingOperationBinding,
		error,
	) v2peer.ReceiverSignalingTermination,
) v2peer.ReceiverSignalingTermination {
	return operation.finishWithReason(
		ctx,
		cause,
		cancelExact,
		contentflow.CancelReasonSuperseded,
		newTermination,
	)
}

func (operation *receiverIntegrationOperation) finishWithReason(
	ctx context.Context,
	cause error,
	cancelExact bool,
	reason contentflow.CancelReason,
	newTermination func(
		v2peer.ReceiverSignalingOperationBinding,
		error,
	) v2peer.ReceiverSignalingTermination,
) v2peer.ReceiverSignalingTermination {
	operation.terminalOnce.Do(func() {
		if cancelExact {
			cause = errors.Join(cause, operation.ingress.CancelWithReason(ctx, operation.id, reason))
		}
		operation.terminal = newTermination(operation.binding, cause)
		close(operation.terminalDone)
	})
	<-operation.terminalDone
	return operation.terminal
}

func receiverIntegrationTerminalResult(
	terminal v2peer.ReceiverSignalingTermination,
) v2peer.ReceiverSignalingReceiveResult {
	return v2peer.NewReceiverSignalingTerminationResult(terminal)
}

type receiverIntegrationSignaling struct {
	operation *receiverIntegrationOperation
}

func (signaling receiverIntegrationSignaling) OpenPeerOperation(
	ctx context.Context,
	binding v2peer.ReceiverSignalingOperationBinding,
	offer []byte,
) (v2peer.ReceiverSignalingOperation, error) {
	signaling.operation.binding = binding
	decodedOffer, err := v2signal.DecodeOffer(offer)
	if err != nil {
		return nil, err
	}
	signaling.operation.wireBinding = decodedOffer.Binding
	message, err := protocolsession.NewMessage(
		protocolsession.MessagePeerOffer,
		&signaling.operation.id,
		offer,
	)
	if err != nil {
		return nil, err
	}
	if err := signaling.operation.ingress.Deliver(ctx, message); err != nil {
		return nil, err
	}
	return signaling.operation, nil
}
