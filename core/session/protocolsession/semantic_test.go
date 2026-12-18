package protocolsession

import (
	"bytes"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestSenderControlSemanticRegistryFailsClosed(t *testing.T) {
	valid := SenderControlSemanticValidatorFunc(func(MessageKind, OperationID, []byte) error { return nil })
	for name, rules := range map[string][]SenderControlSemanticRule{
		"empty":         nil,
		"nil validator": {{Kind: MessageCatalogResult}},
		"receiver kind": {{Kind: MessageListChildren, Validate: valid}},
		"duplicate kind": {
			{Kind: MessageCatalogResult, Validate: valid},
			{Kind: MessageCatalogResult, Validate: valid},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewSenderControlSemanticRegistry(rules...); !errors.Is(err, ErrControlSemantic) {
				t.Fatalf("registry error = %v, want %v", err, ErrControlSemantic)
			}
		})
	}

	var nilFunc SenderControlSemanticValidatorFunc
	if err := nilFunc.ValidateSenderControl(MessageCatalogResult, 0, nil); !errors.Is(err, ErrControlSemantic) {
		t.Fatalf("nil validator function error = %v", err)
	}
	var nilRegistry *SenderControlSemanticRegistry
	if err := nilRegistry.ValidateSenderControl(MessageCatalogResult, 0, nil); !errors.Is(err, ErrControlSemantic) {
		t.Fatalf("nil registry error = %v", err)
	}
}

func TestSenderControlSemanticRegistryDispatchesOnlyRegisteredKind(t *testing.T) {
	operationID := OperationID(1)
	semantic := []byte{2}
	called := false
	registry, err := NewSenderControlSemanticRegistry(SenderControlSemanticRule{
		Kind: MessageCatalogResult,
		Validate: func(kind MessageKind, gotOperationID OperationID, gotSemantic []byte) error {
			called = true
			if kind != MessageCatalogResult || gotOperationID != operationID || len(gotSemantic) != 1 || gotSemantic[0] != 2 {
				t.Fatalf("validator arguments = kind %d operation %x semantic %x", kind, gotOperationID, gotSemantic)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.ValidateSenderControl(MessageCatalogResult, operationID, semantic); err != nil || !called {
		t.Fatalf("registered validation = called %v err %v", called, err)
	}
	if err := registry.ValidateSenderControl(MessageOpenResults, operationID, semantic); !errors.Is(err, ErrControlSemantic) {
		t.Fatalf("unregistered validation error = %v", err)
	}
}

func TestValidateSenderControlSemanticOwnsCoreSchemas(t *testing.T) {
	failure, err := EncodeOperationFailure(OperationFailure{
		Scope: OperationScopePeer, PeerAttempt: testPeerAttemptBinding(), Code: PeerOperationCodeNegotiation, Message: "Peer negotiation failed",
	})
	if err != nil {
		t.Fatal(err)
	}
	progress, err := EncodeScanProgress(ScanProgress{
		AttemptID: catalog.ScanAttemptID{1}, DiscoveredEntries: 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := EncodeSessionTerminal(SessionTerminal{
		Code: SessionTerminalCodeFirst, Message: "Sender stopped",
	})
	if err != nil {
		t.Fatal(err)
	}
	retry, err := EncodeOperationRetry(OperationRetryReasonReplayWindow)
	if err != nil {
		t.Fatal(err)
	}
	externalCalled := false
	external := SenderControlSemanticValidatorFunc(func(MessageKind, OperationID, []byte) error {
		externalCalled = true
		return nil
	})
	for kind, body := range map[MessageKind][]byte{
		MessageOperationError:  failure,
		MessageScanProgress:    progress,
		MessageSessionTerminal: terminal,
		MessageOperationRetry:  retry,
	} {
		if err := validateSenderControlSemantic(external, kind, OperationID(2), body); err != nil {
			t.Fatalf("valid core kind %d: %v", kind, err)
		}
		if err := validateSenderControlSemantic(external, kind, OperationID(2), []byte{0xf6}); !errors.Is(err, ErrControlSemantic) {
			t.Fatalf("malformed core kind %d error = %v", kind, err)
		}
	}
	if externalCalled {
		t.Fatal("core schema validation delegated outside protocolsession")
	}
}

func TestValidateSenderControlSemanticDelegatesNonCoreKinds(t *testing.T) {
	operationID := OperationID(3)
	semantic := []byte{4}
	sentinel := errors.New("typed decoder rejected body")
	external := SenderControlSemanticValidatorFunc(func(
		kind MessageKind,
		gotOperationID OperationID,
		gotSemantic []byte,
	) error {
		if kind != MessageCatalogResult || gotOperationID != operationID || len(gotSemantic) != 1 || gotSemantic[0] != 4 {
			t.Fatalf("delegated arguments = kind %d operation %x semantic %x", kind, gotOperationID, gotSemantic)
		}
		return sentinel
	})
	if err := validateSenderControlSemantic(external, MessageCatalogResult, operationID, semantic); !errors.Is(err, ErrControlSemantic) || !errors.Is(err, sentinel) {
		t.Fatalf("delegated error = %v", err)
	}
	if err := validateSenderControlSemantic(nil, MessageCatalogResult, operationID, semantic); !errors.Is(err, ErrControlSemantic) {
		t.Fatalf("missing external validator error = %v", err)
	}
}

func TestOperationRetryCodecRejectsInvalidReason(t *testing.T) {
	encoded, err := EncodeOperationRetry(OperationRetryReasonReplayWindow)
	if err != nil {
		t.Fatal(err)
	}
	reason, err := DecodeOperationRetry(encoded)
	if err != nil || reason != OperationRetryReasonReplayWindow {
		t.Fatalf("decode retry = (%d, %v), want (%d, nil)", reason, err, OperationRetryReasonReplayWindow)
	}
	if _, err := EncodeOperationRetry(OperationRetryReason(2)); !errors.Is(err, ErrInvalidOperationRetry) {
		t.Fatalf("unknown encode reason err = %v", err)
	}
	invalidBody, err := EncodeBody(map[uint64]any{0: uint64(1), 1: uint64(99)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeOperationRetry(invalidBody); !errors.Is(err, ErrInvalidOperationRetry) {
		t.Fatalf("unknown decode reason err = %v", err)
	}
}

func TestCancelReasonCodecFreezesTheReceiverIntentDomain(t *testing.T) {
	for reason := CancelReasonUser; reason <= CancelReasonAdmitted; reason++ {
		encoded, err := EncodeCancelReason(reason)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeCancelReason(encoded)
		if err != nil || decoded != reason {
			t.Fatalf("reason %d decoded=%d err=%v", reason, decoded, err)
		}
	}
	for _, reason := range []CancelReason{0, CancelReasonAdmitted + 1} {
		if _, err := EncodeCancelReason(reason); !errors.Is(err, ErrInvalidCancelRequest) {
			t.Fatalf("invalid reason %d encode error=%v", reason, err)
		}
	}
	for _, encoded := range [][]byte{
		{0x80},
		{0x81, 0x00},
		{0x81, 0x07},
		{0x81, 0x18, 0x01},
	} {
		if _, err := DecodeCancelReason(encoded); !errors.Is(err, ErrInvalidCancelRequest) {
			t.Fatalf("invalid cancel body %x err=%v, want %v", encoded, err, ErrInvalidCancelRequest)
		}
	}
	if _, err := DecodeCancelReason([]byte{0x81, 0x18, 0x01}); !errors.Is(err, ErrNonCanonicalMessage) {
		t.Fatalf("non-canonical cancel body err=%v, want %v", err, ErrNonCanonicalMessage)
	}
}

func TestControlMessageOwnsWireBytesAcrossValidation(t *testing.T) {
	id := OperationID(1 << 40)
	body, err := EncodeBody(map[uint64]any{0: bytes.Repeat([]byte{0x42}, 4096)})
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.Clone(body)
	message, err := NewMessage(MessageCatalogResult, &id, body)
	if err != nil {
		t.Fatal(err)
	}
	clear(body)
	wire, err := EncodeMessage(message)
	if err != nil {
		t.Fatal(err)
	}
	inbound, err := DecodeMessage(wire)
	if err != nil {
		t.Fatal(err)
	}
	wantWire := bytes.Clone(wire)
	clear(wire)

	validator := SenderMessageValidator(SenderControlSemanticValidatorFunc(func(_ MessageKind, _ OperationID, semantic []byte) error {
		if !bytes.Equal(semantic, want) {
			t.Fatal("validator received different body bytes")
		}
		clear(semantic)
		return nil
	}))
	for _, msg := range []Message{message, inbound} {
		if _, err := validator.ValidateInbound(msg); err != nil {
			t.Fatal(err)
		}
		clear(msg.Body())
		if msg.BodyLen() != len(want) || !bytes.Equal(msg.Body(), want) || !msg.BodyEqualAt(0, want) {
			t.Fatal("validation changed the control body")
		}
		got, err := EncodeMessage(msg)
		if err != nil || !bytes.Equal(got, wantWire) {
			t.Fatalf("control encoding changed: %v", err)
		}
	}
}
