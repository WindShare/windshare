package sessioncore

import (
	"errors"
	"testing"

	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestOperationTableRejectsOperationErrorOnLaneAttachAndCrossScope(t *testing.T) {
	lane := session.LaneIdentity{ID: 1, Epoch: 1}
	blockBody, err := protocolsession.EncodeOperationFailure(protocolsession.OperationFailure{
		Scope:   protocolsession.OperationScopeBlock,
		Code:    contentflow.BlockCodeInvalidRef,
		Message: "block rejected",
	})
	if err != nil {
		t.Fatal(err)
	}
	revisionBody, err := protocolsession.EncodeOperationFailure(protocolsession.OperationFailure{
		Scope:   protocolsession.OperationScopeRevision,
		Code:    contentflow.RevisionCodeInvalidLease,
		Message: "revision rejected",
	})
	if err != nil {
		t.Fatal(err)
	}
	retryBody, err := protocolsession.EncodeOperationRetry(protocolsession.OperationRetryReasonReplayWindow)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("active lane_attach rejects operation_error but admits operation_retry", func(t *testing.T) {
		table, err := newOperationTable(protocolsession.OperationLimits{MaxActive: 8, MaxRecentTombstones: 8}, nil)
		if err != nil {
			t.Fatal(err)
		}
		attachID := protocolsession.OperationID(1)
		attachReq := operationMessageForTest(t, protocolsession.MessageLaneAttach, attachID, []byte{0xa0})
		_, _, _, release, err := table.AdmitOutboundRequest(attachReq, nil)
		if err != nil {
			t.Fatal(err)
		}
		release(false)
		errMsg := operationMessageForTest(t, protocolsession.MessageOperationError, attachID, blockBody)
		if _, err := table.ObserveInbound(protocolsession.DirectionSenderToReceiver, lane, errMsg); !errors.Is(err, protocolsession.ErrUnexpectedOperation) {
			t.Fatalf("lane_attach operation_error = %v, want ErrUnexpectedOperation", err)
		}
		retryMsg := operationMessageForTest(t, protocolsession.MessageOperationRetry, attachID, retryBody)
		if adm, err := table.ObserveInbound(protocolsession.DirectionSenderToReceiver, lane, retryMsg); err != nil || adm.disposition != protocolsession.OperationDeliver {
			t.Fatalf("lane_attach operation_retry = (%+v, %v), want OperationDeliver", adm, err)
		}
	})

	t.Run("cancelled lane_attach tombstone rejects late operation_error", func(t *testing.T) {
		table, err := newOperationTable(protocolsession.OperationLimits{MaxActive: 8, MaxRecentTombstones: 8}, nil)
		if err != nil {
			t.Fatal(err)
		}
		attachID := protocolsession.OperationID(2)
		attachReq := operationMessageForTest(t, protocolsession.MessageLaneAttach, attachID, []byte{0xa0})
		_, _, _, release, err := table.AdmitOutboundRequest(attachReq, nil)
		if err != nil {
			t.Fatal(err)
		}
		release(false)
		if _, err := table.CancelOperation(attachID); err != nil {
			t.Fatal(err)
		}
		lateErr := operationMessageForTest(t, protocolsession.MessageOperationError, attachID, blockBody)
		if _, err := table.ObserveInbound(protocolsession.DirectionSenderToReceiver, lane, lateErr); !errors.Is(err, protocolsession.ErrOperationIDReused) {
			t.Fatalf("cancelled lane_attach late operation_error = %v, want ErrOperationIDReused", err)
		}
	})

	t.Run("active and cancelled operations reject cross-scope operation_error and notify violation", func(t *testing.T) {
		for _, cancelled := range []bool{false, true} {
			table, err := newOperationTable(protocolsession.OperationLimits{MaxActive: 8, MaxRecentTombstones: 8}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var observed protocolsession.AuthenticatedOperationViolation
			id := protocolsession.OperationID(3)
			offerReq := operationMessageForTest(t, protocolsession.MessagePeerOffer, id, []byte{0xa0})
			_, _, _, release, err := table.AdmitOutboundRequest(offerReq, func(v protocolsession.AuthenticatedOperationViolation) {
				observed = v
			})
			if err != nil {
				t.Fatal(err)
			}
			release(false)
			if cancelled {
				if _, err := table.CancelOperation(id); err != nil {
					t.Fatal(err)
				}
			}
			crossScope := operationMessageForTest(t, protocolsession.MessageOperationError, id, blockBody)
			if _, err := table.ObserveInbound(protocolsession.DirectionSenderToReceiver, lane, crossScope); !errors.Is(err, protocolsession.ErrInvalidOperationFailure) {
				t.Fatalf("cancelled=%t cross-scope error = %v, want ErrInvalidOperationFailure", cancelled, err)
			}
			if observed.Code() != protocolsession.AuthenticatedOperationViolationFailureScope {
				t.Fatalf("cancelled=%t violation = %+v, want FailureScope", cancelled, observed)
			}
			snapshot, ok := observed.Failure()
			if !ok || snapshot.Scope != protocolsession.OperationScopeBlock || snapshot.Code != contentflow.BlockCodeInvalidRef || snapshot.Message != "block rejected" {
				t.Fatalf("cancelled=%t snapshot = (%+v, %t)", cancelled, snapshot, ok)
			}
		}
	})

	t.Run("request_blocks admits both block and revision scopes", func(t *testing.T) {
		for idx, body := range [][]byte{blockBody, revisionBody} {
			table, err := newOperationTable(protocolsession.OperationLimits{MaxActive: 8, MaxRecentTombstones: 8}, nil)
			if err != nil {
				t.Fatal(err)
			}
			id := protocolsession.OperationID(10 + idx)
			req := operationMessageForTest(t, protocolsession.MessageRequestBlocks, id, []byte{0xa0})
			_, _, _, release, err := table.AdmitOutboundRequest(req, nil)
			if err != nil {
				t.Fatal(err)
			}
			release(false)
			errMsg := operationMessageForTest(t, protocolsession.MessageOperationError, id, body)
			if adm, err := table.ObserveInbound(protocolsession.DirectionSenderToReceiver, lane, errMsg); err != nil || adm.disposition != protocolsession.OperationDeliver {
				t.Fatalf("request_blocks scope %d = (%+v, %v), want OperationDeliver", idx, adm, err)
			}
		}
	})

	t.Run("sender outbound response rejects operation_error on lane_attach and cross-scope replies", func(t *testing.T) {
		table, err := newOperationTable(protocolsession.OperationLimits{MaxActive: 8, MaxRecentTombstones: 8}, nil)
		if err != nil {
			t.Fatal(err)
		}
		attachID := protocolsession.OperationID(20)
		attachAdm, err := table.ObserveInbound(protocolsession.DirectionReceiverToSender, lane, operationMessageForTest(t, protocolsession.MessageLaneAttach, attachID, []byte{0xa0}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := table.BeginOutboundResponse(attachAdm.op, operationMessageForTest(t, protocolsession.MessageOperationError, attachID, blockBody)); !errors.Is(err, protocolsession.ErrUnexpectedOperation) || !protocolsession.IsNotSent(err) {
			t.Fatalf("outbound lane_attach operation_error = %v, want NotSent ErrUnexpectedOperation", err)
		}

		listID := protocolsession.OperationID(21)
		listAdm, err := table.ObserveInbound(protocolsession.DirectionReceiverToSender, lane, operationMessageForTest(t, protocolsession.MessageListChildren, listID, []byte{0xa0}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := table.BeginOutboundResponse(listAdm.op, operationMessageForTest(t, protocolsession.MessageOperationError, listID, blockBody)); !errors.Is(err, protocolsession.ErrInvalidOperationFailure) || !protocolsession.IsNotSent(err) {
			t.Fatalf("outbound cross-scope operation_error = %v, want NotSent ErrInvalidOperationFailure", err)
		}
	})
}
