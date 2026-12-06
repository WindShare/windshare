package sessionobs

import (
	"math"
	"testing"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/requestlane"
)

func diagnosticContext() ProtocolObservationContext {
	return ProtocolObservationContext{
		ObservedAt: time.Unix(1, 123),
		Correlation: ProtocolObservationCorrelation{
			Role:              protocolsession.RoleSender,
			ProtocolSessionID: protocolsession.ProtocolSessionID{1},
			OperationID:       protocolsession.OperationID(2),
			RequestKind:       protocolsession.MessageOpenRevisions,
		},
	}
}

func TestDiagnosticPreservesDeadlineAndSchedulingContext(t *testing.T) {
	ctx := diagnosticContext()
	ctx.Correlation.Role = protocolsession.RoleReceiver
	for _, phase := range []contentflow.BlockReceivePhase{contentflow.BlockAwaitingFirstFragment, contentflow.BlockReceivingFragments, "future_wait_phase"} {
		source := NewProtocolOperationObservation(ctx, ProtocolOperationObservation{
			Stage: ProtocolOperationReceiverFailed, Cause: ProtocolOperationCauseDeadline,
			Lane: session.LaneIdentity{ID: 3, Epoch: 2}, HasLane: true, HasDeadline: true, DeadlineRemainingMillis: 17,
			HasSend: true, SendStatus: SendStatusUncertain,
			HasResponse: true, ResponseKind: protocolsession.MessageOperationError, ResponseCount: math.MaxUint64,
			BlockWait:         contentflow.BlockWaitTimeout{Phase: phase, Waited: 35 * time.Second, QueueProgress: 12},
			RequestScheduling: requestlane.Estimate{Expected: 42 * time.Millisecond, Response: 10 * time.Millisecond, QueuedContent: 12 * time.Millisecond, Pending: 2},
		})
		record := source.DiagnosticRecord()
		p := record.Payload()
		if !record.ObservedAt().Equal(ctx.ObservedAt) || p.Get("response_count").Text() != "18446744073709551615" ||
			p.Get("block_wait").Get("phase").Text() != string(phase) || p.Get("block_wait").Get("waited_ms").Uint() != 35000 ||
			p.Get("request_scheduling").Get("expected_ms").Uint() != 42 || p.Get("send").Get("status").Text() != "uncertain" ||
			record.Correlation().Get("lane_epoch").Uint() != 2 || record.Correlation().Get("protocol_operation_id").Text() != ctx.Correlation.OperationID.String() {
			t.Fatalf("lost decision context: %+v", record)
		}
	}
}

func TestDiagnosticRetainsResponseSendAndAuthenticatedError(t *testing.T) {
	ctx := diagnosticContext()
	content, err := NewProtocolErrorContent(ProtocolErrorContentSpec{
		WireScope: ProtocolErrorRevision, WireCode: 0x3008, Retryable: true, HasRetryAfter: true, RetryAfterMillis: 125,
	})
	if err != nil {
		t.Fatal(err)
	}
	returned := NewResponseSendObserved(
		ctx, 7, protocolsession.MessageOperationError,
		session.LaneIdentity{ID: 3, Epoch: 2}, SendStatusNotSent, 2, content,
	).DiagnosticRecord()
	ctx.Correlation.Role = protocolsession.RoleReceiver
	received := NewReceivedProtocolError(ctx, content, session.LaneIdentity{ID: 9, Epoch: 4}).DiagnosticRecord()
	for _, record := range []diagnostics.Record{returned, received} {
		p := record.Payload().Get("protocol_error")
		if p.Get("code").Uint() != 0x3008 || !p.Get("retryable").Bool() || p.Get("retry_after_ms").Uint() != 125 {
			t.Fatal("authenticated error changed")
		}
	}
	if returned.Payload().Get("send_status").Text() != "not_sent" ||
		returned.Payload().Get("attempts").Uint() != 2 ||
		returned.Correlation().Get("lane_id").Uint() != 3 ||
		received.Correlation().Get("lane_id").Uint() != 9 {
		t.Fatalf("response send or receive correlation lost: %+v", returned)
	}
}

func TestDiagnosticDecisionKeepsCanonicalJoinKey(t *testing.T) {
	ctx := diagnosticContext()
	decision := contentflow.SenderDecisionTrace{
		Stage: contentflow.SenderDecisionCapacityBusy, OperationID: ctx.Correlation.OperationID,
		RequestKind: ctx.Correlation.RequestKind, CapacityDecisionID: "store-17-decision-5",
	}
	record := NewSenderContentDecision(ctx, decision, session.LaneIdentity{}, false).DiagnosticRecord()
	if record.Payload().Get("content_decision").Get("capacity_decision_id").Text() != string(decision.CapacityDecisionID) ||
		record.Correlation().Get("protocol_session_id").Text() != diagnostics.Identity(ctx.Correlation.ProtocolSessionID[:]).Text() {
		t.Fatal("source join keys changed")
	}
}

func TestDiagnosticHandshakeRootPreloadProjectsSafeFactsAndCorrelation(t *testing.T) {
	observedAt := time.Unix(2, 456).UTC()
	sessionID := protocolsession.ProtocolSessionID{9, 8, 7}
	lane := session.LaneIdentity{ID: 4, Epoch: 0}

	admitted := HandshakeRootPreloadObserved{
		ObservedAtTime:  observedAt,
		Role:            protocolsession.RoleReceiver,
		ProtocolSession: sessionID,
		Lane:            lane,
		Requested:       true,
		Outcome:         HandshakeRootPreloadAdmitted,
		CiphertextBytes: 312,
		HandshakeRTT:    27 * time.Millisecond,
		HasHandshakeRTT: true,
	}.DiagnosticRecord()
	if admitted.Name() != "handshake_root_preload" || !admitted.ObservedAt().Equal(observedAt) {
		t.Fatalf("unexpected record metadata: %+v", admitted)
	}
	p := admitted.Payload()
	if p.Get("role").Text() != "receiver" || !p.Get("requested").Bool() ||
		p.Get("outcome").Text() != "admitted" || p.Get("ciphertext_bytes").Uint() != 312 ||
		p.Get("handshake_rtt_ms").Uint() != 27 ||
		p.Get("omission_reason").Present() || p.Get("failure_reason").Present() ||
		p.Get("request_kind").Present() {
		t.Fatalf("admitted payload mismatch: %+v", admitted)
	}
	c := admitted.Correlation()
	if c.Get("protocol_session_id").Text() != diagnostics.Identity(sessionID[:]).Text() ||
		c.Get("lane_id").Uint() != 4 || c.Get("lane_epoch").Uint() != 0 ||
		c.Get("protocol_operation_id").Present() {
		t.Fatalf("admitted correlation mismatch: %+v", admitted)
	}

	omitted := HandshakeRootPreloadObserved{
		ObservedAtTime:  observedAt,
		Role:            protocolsession.RoleSender,
		ProtocolSession: sessionID,
		Lane:            lane,
		Requested:       true,
		Outcome:         HandshakeRootPreloadOmitted,
		OmissionReason:  HandshakeRootPreloadOmissionExceedsLimit,
	}.DiagnosticRecord()
	if omitted.Payload().Get("role").Text() != "sender" ||
		omitted.Payload().Get("outcome").Text() != "omitted" ||
		omitted.Payload().Get("omission_reason").Text() != "exceeds_limit" ||
		omitted.Payload().Get("ciphertext_bytes").Present() ||
		omitted.Payload().Get("handshake_rtt_ms").Present() {
		t.Fatalf("omitted payload mismatch: %+v", omitted)
	}

	preSessionRejected := HandshakeRootPreloadObserved{
		ObservedAtTime:  observedAt,
		Role:            protocolsession.RoleReceiver,
		Requested:       false,
		Outcome:         HandshakeRootPreloadRejected,
		FailureReason:   HandshakeRootPreloadFailureUnsolicited,
		HandshakeRTT:    -5 * time.Millisecond,
		HasHandshakeRTT: true,
	}.DiagnosticRecord()
	if preSessionRejected.Correlation().Present() {
		t.Fatalf("pre-session rejection emitted correlation: %+v", preSessionRejected.Correlation())
	}
	if preSessionRejected.Payload().Get("failure_reason").Text() != "unsolicited" ||
		preSessionRejected.Payload().Get("handshake_rtt_ms").Uint() != 0 {
		t.Fatalf("pre-session rejection payload mismatch: %+v", preSessionRejected)
	}

	if !HandshakeRootPreloadOmissionMultiPage.IsSenderPreparationOmission() ||
		!HandshakeRootPreloadOmissionExceedsLimit.IsSenderPreparationOmission() ||
		!HandshakeRootPreloadOmissionUnavailable.IsSenderPreparationOmission() ||
		HandshakeRootPreloadOmissionNotRequested.IsSenderPreparationOmission() ||
		HandshakeRootPreloadOmissionSenderOmitted.IsSenderPreparationOmission() ||
		HandshakeRootPreloadOmissionNone.IsSenderPreparationOmission() {
		t.Fatal("IsSenderPreparationOmission classification mismatch")
	}
}
