package sessioncore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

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

func TestNormalizePeerStoppingError(t *testing.T) {
	runtimeErr := fmt.Errorf("pump failed: %w", errors.New("peer stopped"))
	runtime := &Runtime{err: runtimeErr}

	t.Run("normalizes shutdown sentinels and nested joins", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"runtime closed", session.ErrRuntimeClosed},
			{"operation missing", session.ErrOperationMissing},
			{"session terminated", protocolsession.ErrSessionTerminated},
			{"writer stopped", protocolsession.ErrWriterStopped},
			{"writer terminal", protocolsession.ErrWriterTerminal},
			{"await runtime join", errors.Join(session.ErrRuntimeClosed, runtimeErr)},
			{"await nil runtimeErr join", errors.Join(session.ErrRuntimeClosed, nil)},
			{"nested cleanup join", errors.Join(errors.Join(session.ErrOperationMissing, runtimeErr), session.ErrOperationMissing)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := NormalizePeerStoppingError(tc.err, runtimeErr)
				if got != session.ErrRuntimeClosed {
					t.Fatalf("NormalizePeerStoppingError() = %v, want %v", got, session.ErrRuntimeClosed)
				}
			})
		}
	})

	t.Run("preserves MarkNotSent on rpcDeliveryError", func(t *testing.T) {
		notSent := protocolsession.MarkNotSent(rpcDeliveryError(
			runtime,
			errRequestNotDelivered,
			protocolsession.MarkNotSent(protocolsession.ErrWriterStopped),
			true,
		))
		got := NormalizePeerStoppingError(notSent, runtimeErr)
		if !errors.Is(got, session.ErrRuntimeClosed) || !protocolsession.IsNotSent(got) || protocolsession.IsSendUncertain(got) {
			t.Fatalf("got = %v (notSent=%v uncertain=%v), want NotSent(ErrRuntimeClosed)",
				got, protocolsession.IsNotSent(got), protocolsession.IsSendUncertain(got))
		}
	})

	t.Run("preserves MarkSendUncertain on rpcUncertainDeliveryError", func(t *testing.T) {
		uncertain := rpcUncertainDeliveryError(
			runtime,
			errContinuationNotDelivered,
			protocolsession.ErrWriterTerminal,
			true,
		)
		got := NormalizePeerStoppingError(uncertain, runtimeErr)
		if !errors.Is(got, session.ErrRuntimeClosed) || !protocolsession.IsSendUncertain(got) || protocolsession.IsNotSent(got) {
			t.Fatalf("got = %v (notSent=%v uncertain=%v), want SendUncertain(ErrRuntimeClosed)",
				got, protocolsession.IsNotSent(got), protocolsession.IsSendUncertain(got))
		}
	})

	t.Run("fails closed on semantic boundaries, unknown wrappers, and unrelated causes", func(t *testing.T) {
		sessionFault, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol)
		if err != nil {
			t.Fatal(err)
		}
		boundaryErr := transferfault.Wrap(sessionFault, session.ErrRuntimeClosed)
		customWrapped := fmt.Errorf("custom wrapper must not be stripped: %w", session.ErrRuntimeClosed)
		laneErr := rpcDeliveryError(runtime, errContinuationNotDelivered, &laneDeliveryError{err: errors.New("write failed")}, true)
		unrelatedJoin := errors.Join(session.ErrRuntimeClosed, errors.New("other error"))
		var typedNilWrapper *rpcDeliveryWrapper

		for _, tc := range []struct {
			name       string
			err        error
			runtimeErr error
		}{
			{"boundary error", boundaryErr, runtimeErr},
			{"arbitrary single wrapper", customWrapped, runtimeErr},
			{"lane delivery error", laneErr, runtimeErr},
			{"unrelated sibling", unrelatedJoin, runtimeErr},
			{"bare runtimeErr without shutdown sentinel", runtimeErr, runtimeErr},
			{"context canceled", context.Canceled, runtimeErr},
			{"context canceled matching runtimeErr", context.Canceled, context.Canceled},
			{"typed nil wrapper", typedNilWrapper, runtimeErr},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := NormalizePeerStoppingError(tc.err, tc.runtimeErr); got != tc.err {
					t.Fatalf("NormalizePeerStoppingError() = %v, want original %v", got, tc.err)
				}
			})
		}

		deep := error(session.ErrRuntimeClosed)
		for range maxPeerStoppingErrorDepth + 4 {
			deep = &rpcDeliveryWrapper{sentinel: errRequestNotDelivered, cause: deep}
		}
		if got := NormalizePeerStoppingError(deep, runtimeErr); got != deep {
			t.Fatalf("excessive depth was stripped: got %v", got)
		}
	})
}

func TestRuntimeOperationsTerminatedPrecedesLifecycleCancel(t *testing.T) {
	runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
	if runtime.OperationsTerminated() || runtime.Stopping() {
		t.Fatalf("fresh runtime reported terminated=%v stopping=%v", runtime.OperationsTerminated(), runtime.Stopping())
	}
	if err := runtime.operations.TerminateLocal(); err != nil {
		t.Fatal(err)
	}
	if !runtime.OperationsTerminated() || runtime.Stopping() {
		t.Fatalf("after TerminateLocal: terminated=%v stopping=%v, want true/false", runtime.OperationsTerminated(), runtime.Stopping())
	}
}
