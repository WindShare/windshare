package engine

import (
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestTranslateReceiverRecoveryTerminalNeverReportsBandwidthWait(t *testing.T) {
	t.Parallel()
	const endpoint = "https://relay.example:8443"
	wrappedProtocol := &framechannel.BandwidthWaitError{
		Cause:      relayv2.ErrProtocol,
		RetryAfter: 15 * time.Second,
	}

	terminal, ok := translateReceiverRecovery(relayset.ReceiverRecoveryObservation{
		Endpoint: endpoint, Attempt: 1, Phase: relayset.ReceiverRecoveryTerminal,
		ConnectionGeneration: 1, Err: wrappedProtocol,
	})
	if !ok || !terminal.Terminal || terminal.State != RelayRecoveryFailed {
		t.Fatalf("translateReceiverRecovery(terminal) = (%+v, %v), want terminal failed", terminal, ok)
	}
	if terminal.WaitReason != RelayWaitConnection {
		t.Fatalf("terminal WaitReason = %q, want %q", terminal.WaitReason, RelayWaitConnection)
	}
	if terminal.Failure == nil || terminal.Failure.Code != FailureRelayUnavailable {
		t.Fatalf("terminal Failure = %+v, want %q", terminal.Failure, FailureRelayUnavailable)
	}

	waiting, ok := translateReceiverRecovery(relayset.ReceiverRecoveryObservation{
		Endpoint: endpoint, Attempt: 1, Phase: relayset.ReceiverRecoveryWaiting,
		ConnectionGeneration: 1, Err: &framechannel.BandwidthWaitError{
			Cause:      relayv2.ErrClosed,
			RetryAfter: 15 * time.Second,
		},
	})
	if !ok || waiting.Terminal || waiting.State != RelayRecoveryWaiting || waiting.WaitReason != RelayWaitBandwidth {
		t.Fatalf("translateReceiverRecovery(waiting) = (%+v, %v), want non-terminal waiting bandwidth", waiting, ok)
	}

	connected, ok := translateReceiverRecovery(relayset.ReceiverRecoveryObservation{
		Endpoint: endpoint, Attempt: 2, Phase: relayset.ReceiverRecoveryConnected,
		ConnectionGeneration: 2, Recovered: true, Err: wrappedProtocol,
	})
	if !ok || connected.State != RelayRecoverySucceeded || connected.WaitReason != RelayWaitConnection {
		t.Fatalf("translateReceiverRecovery(connected) = (%+v, %v), want succeeded without bandwidth wait", connected, ok)
	}
}
