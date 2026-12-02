package v2peer

import (
	"errors"
	"fmt"
	"testing"

	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
)

func TestSenderRetirementAdvancesWithoutCumulativeIdentityExhaustion(t *testing.T) {
	authority := newSenderEvidenceAuthority(2)
	first := testBinding(21)
	operation := testPeerOperation(testOperationID(22)).ID()
	for sequence := uint64(1); sequence <= 10000; sequence++ {
		binding := first
		binding.AttemptSequence = sequence
		binding.AttemptID[0] = byte(sequence)
		claim := authority.claim(operation, binding)
		if !claim.acquired || claim.capacity {
			t.Fatalf("ordinary retry %d exhausted identity retention", sequence)
		}
		if len(authority.claims) != 1 || len(authority.latest) != 1 {
			t.Fatal("historical identities retained")
		}
		if !authority.claimed(first) {
			t.Fatal("pruned identity became admissible")
		}
		replay := binding
		replay.AttemptID = v2signal.AttemptID{255}
		if authority.claim(operation, replay).acquired {
			t.Fatal("same sequence with fresh random ID replayed")
		}
	}
}

func TestReceiverRecoveryScopeUsesSealedDecisionAndFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name     string
		decision receiverAttemptDecision
		scope    protocolsession.PeerFailureRecoveryScope
	}{
		{"local ICE", receiverOperationDecision(ReceiverTerminalLocal, ReceiverProvenanceLocalNegotiationFailure), protocolsession.PeerFailureAttemptTransient},
		{"remote operation retry", receiverOperationDecision(ReceiverTerminalRemote, ReceiverProvenanceRemoteOperationRetry), protocolsession.PeerFailureAttemptTransient},
		{"local operation contract", receiverOperationDecision(ReceiverTerminalLocal, ReceiverProvenanceLocalOperationContract), protocolsession.PeerFailurePathTerminal},
		{"unknown rejection", receiverOperationDecision(ReceiverTerminalRemote, ReceiverProvenanceRemoteOperationRejected), protocolsession.PeerFailurePathTerminal},
		{"authentication", receiverAttemptDecision{disposition: ReceiverDispositionSessionUnsafe}, protocolsession.PeerFailureSessionTerminal},
		{"runtime retired", receiverUnavailableDecision(), protocolsession.PeerFailureSessionTerminal},
		{"provider contract", receiverOperationDecision(ReceiverTerminalLocal, ReceiverProvenanceSignalingAdapterContract), protocolsession.PeerFailurePathTerminal},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome := ReceiverAttemptOutcome{decision: test.decision}
			if outcome.RecoveryScope() != test.scope {
				t.Fatalf("scope=%s", outcome.RecoveryScope())
			}
		})
	}
	if scope := (ReceiverAttemptOutcome{decision: receiverAttemptDecision{recoveryScope: protocolsession.PeerFailureAttemptTransient}}).RecoveryScope(); scope != protocolsession.PeerFailureAttemptTransient {
		t.Fatal(scope)
	}
}

func TestReceiverImportsCoreSessionRejectionAuthority(t *testing.T) {
	provenance, ok := receiverProvenanceFromCore(receiversession.PeerProvenanceRemoteSessionRejected)
	if !ok || provenance != ReceiverProvenanceRemoteSessionRejected {
		t.Fatal("lost sealed session rejection")
	}
	if !validReceiverBoundDecision(receiverAttemptDecision{
		transitionOwner: ReceiverTerminalRemote, transitionProvenance: provenance,
		disposition: ReceiverDispositionSessionUnsafe, consequenceProvenance: provenance,
	}) {
		t.Fatal("sealed session rejection invalidated")
	}
}

func TestReceiverOutcomeRuntimeClosedOnly(t *testing.T) {
	for _, test := range []struct {
		name      string
		meta      receiverTerminalMetadata
		wantClean bool
	}{
		{
			name:      "unavailable without extra causes",
			meta:      receiverTerminalMetadata{decision: receiverUnavailableDecision()},
			wantClean: true,
		},
		{
			name: "unavailable with runtime_closed only",
			meta: receiverTerminalMetadata{
				decision:             receiverUnavailableDecision(),
				retainedCauseClasses: []ReceiverCauseClass{ReceiverCauseRuntimeClosed},
			},
			wantClean: true,
		},
		{
			name: "unavailable with secondary teardown failure",
			meta: receiverTerminalMetadata{
				decision:             receiverUnavailableDecision(),
				retainedCauseClasses: []ReceiverCauseClass{ReceiverCauseRuntimeClosed, ReceiverCausePeerShutdown},
			},
			wantClean: false,
		},
		{
			name: "unavailable with truncated diagnostics fails closed",
			meta: receiverTerminalMetadata{
				decision:             receiverUnavailableDecision(),
				retainedCauseClasses: []ReceiverCauseClass{ReceiverCauseRuntimeClosed},
				diagnosticsTruncated: true,
			},
			wantClean: false,
		},
		{
			name: "unsafe with runtime_closed is never runtime-closed-only",
			meta: receiverTerminalMetadata{
				decision:             receiverAttemptDecision{disposition: ReceiverDispositionSessionUnsafe},
				retainedCauseClasses: []ReceiverCauseClass{ReceiverCauseRuntimeClosed},
			},
			wantClean: false,
		},
		{
			name: "fallback-allowed with runtime_closed is never runtime-closed-only",
			meta: receiverTerminalMetadata{
				decision:             receiverOperationDecision(ReceiverTerminalLocal, ReceiverProvenanceLocalNegotiationFailure),
				retainedCauseClasses: []ReceiverCauseClass{ReceiverCauseRuntimeClosed},
			},
			wantClean: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome := ReceiverAttemptOutcome{receiverTerminalMetadata: test.meta}
			if got := outcome.RuntimeClosedOnly(); got != test.wantClean {
				t.Fatalf("RuntimeClosedOnly() = %v, want %v", got, test.wantClean)
			}
		})
	}
}

func TestNormalizeRuntimeStoppingErrorPreservesSemanticFaults(t *testing.T) {
	runtimeErr := fmt.Errorf("pump failed: %w", errors.New("peer stopped"))
	shutdownJoined := protocolsession.MarkNotSent(
		fmt.Errorf("request not delivered: %w", errors.Join(
			protocolsession.MarkNotSent(protocolsession.ErrWriterStopped),
			session.ErrRuntimeClosed,
			runtimeErr,
		)),
	)
	normalized := normalizeRuntimeStoppingError(shutdownJoined, runtimeErr)
	if !errors.Is(normalized, session.ErrRuntimeClosed) || !protocolsession.IsNotSent(normalized) {
		t.Fatalf("normalized = %v (notSent=%v), want NotSent(ErrRuntimeClosed)", normalized, protocolsession.IsNotSent(normalized))
	}
	if classes := ReceiverCauseClasses(normalized); len(classes) != 1 || classes[0] != ReceiverCauseRuntimeClosed {
		t.Fatalf("classes = %v, want [%s]", classes, ReceiverCauseRuntimeClosed)
	}

	sessionFault, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol)
	if err != nil {
		t.Fatal(err)
	}
	boundaryErr := transferfault.Wrap(sessionFault, session.ErrRuntimeClosed)
	if got := normalizeRuntimeStoppingError(boundaryErr, runtimeErr); got != boundaryErr {
		t.Fatalf("boundary error was stripped: got %v", got)
	}

	unrelated := errors.Join(session.ErrRuntimeClosed, errors.New("other error"))
	if got := normalizeRuntimeStoppingError(unrelated, runtimeErr); got != unrelated {
		t.Fatalf("unrelated sibling error was stripped: got %v", got)
	}
}
