package protocolsession

import (
	"bytes"
	"errors"
	"maps"
	"reflect"
	"testing"
	"time"
)

func TestOperationFailureSchemaSpansAllFrozenServiceScopes(t *testing.T) {
	for _, failure := range []OperationFailure{
		{Scope: OperationScopeDirectory, Code: directoryOperationCodeFirst + 5, Message: "Catalog operation failed"},
		{Scope: OperationScopeRevision, Code: revisionOperationCodeFirst + 6, Message: "Revision drifted"},
		{Scope: OperationScopeBlock, Code: blockOperationCodeFirst + 3, Retryable: true, RetryAfter: 250 * time.Millisecond, Message: "Block timed out"},
		{Scope: OperationScopePeer, PeerAttempt: testPeerAttemptBinding(), Code: PeerOperationCodeAdmission, Message: "Peer channel admission failed"},
	} {
		encoded, err := EncodeOperationFailure(failure)
		if err != nil {
			t.Fatalf("encode scope %d: %v", failure.Scope, err)
		}
		fields := map[uint64]any{
			0: operationFailureSchemaVersion, 1: uint64(failure.Scope), 2: uint64(failure.Code),
			3: failure.Retryable, 4: operationFailureRetryValue(failure), 5: failure.Message,
		}
		if failure.PeerAttempt != nil {
			fields[0] = uint64(3)
			fields[6] = []any{failure.PeerAttempt.PeerPathID[:], failure.PeerAttempt.AttemptID[:], failure.PeerAttempt.AttemptSequence, uint64(failure.PeerAttempt.PeerSlot)}
		}
		canonical, err := EncodeBody(fields)
		if err != nil || !bytes.Equal(encoded, canonical) {
			t.Fatalf("scope %d changed canonical body: %x / %v", failure.Scope, encoded, err)
		}
		decoded, err := DecodeOperationFailure(encoded)
		if err != nil || !reflect.DeepEqual(decoded, failure) {
			t.Fatalf("decode scope %d = %+v, want %+v, error %v", failure.Scope, decoded, failure, err)
		}
	}
}

func TestPeerOperationFailureIsPermanentlyBoundToOneNegotiationIdentity(t *testing.T) {
	failure := OperationFailure{
		Scope: OperationScopePeer, PeerAttempt: testPeerAttemptBinding(), Code: PeerOperationCodeTimeout,
		Retryable: true, RetryAfter: time.Second, Message: "Peer negotiation timed out",
	}
	if _, err := EncodeOperationFailure(failure); err == nil {
		t.Fatal("retryable peer failure was encoded")
	}
	encoded, err := messageEncMode.Marshal(map[uint64]any{
		0: operationFailureSchemaVersion, 1: uint64(OperationScopePeer),
		2: uint64(PeerOperationCodeTimeout), 3: true, 4: uint64(1_000),
		5: "Peer negotiation timed out",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeOperationFailure(encoded); !errors.Is(err, ErrInvalidOperationFailure) {
		t.Fatalf("retryable signed peer failure = %v", err)
	}
}

func TestOperationFailureRejectsCrossScopeAndAmbiguousRetrySemantics(t *testing.T) {
	valid := OperationFailure{Scope: OperationScopeBlock, Code: blockOperationCodeFirst + 3, Message: "failed"}
	for name, mutate := range map[string]func(*OperationFailure){
		"unknown scope":    func(failure *OperationFailure) { failure.Scope = 1 },
		"cross-scope code": func(failure *OperationFailure) { failure.Code = revisionOperationCodeFirst + 3 },
		"empty message":    func(failure *OperationFailure) { failure.Message = "" },
		"non-NFC message":  func(failure *OperationFailure) { failure.Message = "e\u0301" },
		"oversized message": func(failure *OperationFailure) {
			failure.Message = string(bytes.Repeat([]byte{'x'}, MaxOperationFailureMessageBytes+1))
		},
		"fractional retry": func(failure *OperationFailure) { failure.Retryable, failure.RetryAfter = true, time.Nanosecond },
		"zero retry":       func(failure *OperationFailure) { failure.Retryable = true },
		"permanent delay":  func(failure *OperationFailure) { failure.RetryAfter = time.Second },
	} {
		t.Run(name, func(t *testing.T) {
			failure := valid
			mutate(&failure)
			if _, err := EncodeOperationFailure(failure); err == nil {
				t.Fatal("invalid operation failure was encoded")
			}
		})
	}
}

func TestOperationFailureRetryDelayBounds(t *testing.T) {
	base := OperationFailure{
		Scope: OperationScopeBlock, Code: blockOperationCodeFirst,
		Retryable: true, Message: "retry later",
	}
	for _, test := range []struct {
		name       string
		retryAfter time.Duration
		wantError  bool
	}{
		{name: "zero", retryAfter: 0, wantError: true},
		{name: "minimum", retryAfter: MinOperationFailureRetryAfter},
		{name: "maximum", retryAfter: MaxOperationFailureRetryAfter},
		{name: "above maximum", retryAfter: MaxOperationFailureRetryAfter + time.Millisecond, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := base
			failure.RetryAfter = test.retryAfter
			_, err := EncodeOperationFailure(failure)
			if (err != nil) != test.wantError {
				t.Fatalf("EncodeOperationFailure() error = %v, want error %v", err, test.wantError)
			}
		})
	}
}

func TestDecodeOperationFailureRejectsHostileSignedSemantics(t *testing.T) {
	valid := map[uint64]any{
		0: operationFailureSchemaVersion,
		1: uint64(OperationScopeBlock),
		2: uint64(blockOperationCodeFirst),
		3: true,
		4: uint64(MaxOperationFailureRetryAfter / time.Millisecond),
		5: "retry later",
	}
	for name, mutate := range map[string]func(map[uint64]any){
		"schema":        func(fields map[uint64]any) { fields[0] = uint64(2) },
		"scope":         func(fields map[uint64]any) { fields[1] = uint64(1) },
		"cross-scope":   func(fields map[uint64]any) { fields[2] = uint64(revisionOperationCodeFirst) },
		"zero-retry":    func(fields map[uint64]any) { fields[4] = uint64(0) },
		"large-retry":   func(fields map[uint64]any) { fields[4] = uint64(30_001) },
		"empty-message": func(fields map[uint64]any) { fields[5] = "" },
		"non-NFC":       func(fields map[uint64]any) { fields[5] = "e\u0301" },
		"extra-field":   func(fields map[uint64]any) { fields[6] = uint64(0) },
	} {
		t.Run(name, func(t *testing.T) {
			fields := make(map[uint64]any, len(valid)+1)
			maps.Copy(fields, valid)
			mutate(fields)
			encoded, err := messageEncMode.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeOperationFailure(encoded); !errors.Is(err, ErrInvalidOperationFailure) {
				t.Fatalf("hostile operation failure error = %v", err)
			}
		})
	}
}

func operationFailureRetryValue(failure OperationFailure) any {
	if !failure.Retryable {
		return nil
	}
	return uint64(failure.RetryAfter / time.Millisecond)
}

func testPeerAttemptBinding() *PeerAttemptBinding {
	return &PeerAttemptBinding{
		PeerSlot:        1,
		PeerPathID:      [16]byte{1, 2, 3, 4},
		AttemptID:       [16]byte{5, 6, 7, 8},
		AttemptSequence: 1,
	}
}

func TestSendEvidenceAndUncertainErrorClosure(t *testing.T) {
	var zero SendEvidence
	if zero != SendUncertain {
		t.Fatalf("zero SendEvidence = %d, want SendUncertain (%d)", zero, SendUncertain)
	}

	uncertainCause := errors.New("lane 1 transport ownership unknown")
	notSentCause := errors.New("lane 2 queue full")
	markedNotSent := MarkNotSent(notSentCause)
	if !IsNotSent(markedNotSent) || !errors.Is(markedNotSent, ErrNotSent) || !errors.Is(markedNotSent, notSentCause) {
		t.Fatalf("MarkNotSent(%v) failed contract", markedNotSent)
	}

	for _, test := range []struct {
		name   string
		joined error
	}{
		{name: "uncertain then not-sent", joined: errors.Join(uncertainCause, markedNotSent)},
		{name: "not-sent then uncertain", joined: errors.Join(markedNotSent, uncertainCause)},
		{name: "bare ErrNotSent and uncertain", joined: errors.Join(ErrNotSent, uncertainCause)},
	} {
		t.Run(test.name, func(t *testing.T) {
			uncertain := MarkSendUncertain(test.joined)
			if uncertain == nil {
				t.Fatal("MarkSendUncertain returned nil")
			}
			if IsNotSent(uncertain) {
				t.Fatalf("IsNotSent(%v) = true, want false", uncertain)
			}
			if errors.Is(uncertain, ErrNotSent) {
				t.Fatalf("errors.Is(%v, ErrNotSent) = true, want false", uncertain)
			}
			if !errors.Is(uncertain, uncertainCause) {
				t.Fatalf("lost uncertain cause in %v", uncertain)
			}
			if errors.Is(test.joined, notSentCause) && !errors.Is(uncertain, notSentCause) {
				t.Fatalf("lost pre-transport cause in %v", uncertain)
			}
			if laterJoined := errors.Join(uncertain, MarkNotSent(errors.New("later pretransport"))); IsNotSent(laterJoined) {
				t.Fatalf("later join reversed uncertain evidence: %v", laterJoined)
			}
			if rewrapped := MarkNotSent(uncertain); IsNotSent(rewrapped) {
				t.Fatalf("MarkNotSent reversed uncertain evidence: %v", rewrapped)
			}
		})
	}

	bare := MarkSendUncertain(ErrNotSent)
	if bare == nil || IsNotSent(bare) || !IsSendUncertain(bare) {
		t.Fatalf("MarkSendUncertain(ErrNotSent) = %v, IsNotSent=%v IsSendUncertain=%v", bare, IsNotSent(bare), IsSendUncertain(bare))
	}

	if IsSendUncertain(markedNotSent) || IsSendUncertain(notSentCause) {
		t.Fatalf("non-uncertain errors reported IsSendUncertain=true")
	}
	if inner, ok := UnwrapSendMarker(markedNotSent); !ok || inner != notSentCause {
		t.Fatalf("UnwrapSendMarker(notSent) = (%v, %v), want (%v, true)", inner, ok, notSentCause)
	}
	uncertainWrapped := MarkSendUncertain(uncertainCause)
	if !IsSendUncertain(uncertainWrapped) {
		t.Fatalf("IsSendUncertain(uncertainWrapped) = false, want true")
	}
	if inner, ok := UnwrapSendMarker(uncertainWrapped); !ok || inner != uncertainCause {
		t.Fatalf("UnwrapSendMarker(uncertain) = (%v, %v), want (%v, true)", inner, ok, uncertainCause)
	}
	if _, ok := UnwrapSendMarker(notSentCause); ok {
		t.Fatal("UnwrapSendMarker unwrapped bare error")
	}
	var typedNilNotSent *notSentError
	var typedNilUncertain *uncertainSendError
	if _, ok := UnwrapSendMarker(typedNilNotSent); ok {
		t.Fatal("UnwrapSendMarker unwrapped typed-nil notSentError")
	}
	if _, ok := UnwrapSendMarker(typedNilUncertain); ok {
		t.Fatal("UnwrapSendMarker unwrapped typed-nil uncertainSendError")
	}
}
