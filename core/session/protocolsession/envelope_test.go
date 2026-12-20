package protocolsession

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"
)

type envelopeVector struct {
	Name                 string `json:"name"`
	AADB64               string `json:"aadB64"`
	ControlPreimageB64   string `json:"controlPreimageB64"`
	ControlSignatureB64  string `json:"controlSignatureB64"`
	EnvelopeB64          string `json:"envelopeB64"`
	LaneEpoch            uint32 `json:"laneEpoch"`
	LaneID               uint32 `json:"laneId"`
	NonceB64             string `json:"nonceB64"`
	OperationIDB64       string `json:"operationIdB64"`
	PlaintextB64         string `json:"plaintextB64"`
	ProtocolSessionIDB64 string `json:"protocolSessionIdB64"`
	Sequence             string `json:"sequence"`
	SemanticBodyB64      string `json:"semanticBodyCborB64"`
	ShareInstanceB64     string `json:"shareInstanceB64"`
	SignedControlB64     string `json:"signedControlCborB64"`
	TrafficKeyB64        string `json:"trafficKeyB64"`
	UnsignedControlB64   string `json:"unsignedControlCborB64"`
}

func TestEnvelopeMatchesGoldenSessionVector(t *testing.T) {
	vector, key, binding := loadEnvelopeVector(t, "sender-signed-operation-error")
	nonce := decodeB64(t, vector.NonceB64)
	plaintext := decodeB64(t, vector.PlaintextB64)
	sealer, err := NewEnvelopeSealer(key, binding, bytes.NewReader(nonce))
	if err != nil {
		t.Fatalf("create envelope sealer: %v", err)
	}
	sealed, err := sealer.Seal(plaintext)
	if err != nil {
		t.Fatalf("seal golden envelope: %v", err)
	}
	if sealed.Sequence != 0 {
		t.Fatalf("sealed sequence = %d, want 0", sealed.Sequence)
	}
	assertBytes(t, "envelope AAD", envelopeAAD(binding, 0, uint32(len(plaintext)+EnvelopeTagBytes)), decodeB64(t, vector.AADB64))
	assertBytes(t, "operation envelope", sealed.Frame, decodeB64(t, vector.EnvelopeB64))

	opener, err := NewEnvelopeOpener(key, binding)
	if err != nil {
		t.Fatalf("create envelope opener: %v", err)
	}
	opened, err := opener.Open(sealed.Frame)
	if err != nil {
		t.Fatalf("open golden envelope: %v", err)
	}
	if opened.Sequence != 0 {
		t.Fatalf("opened sequence = %d, want 0", opened.Sequence)
	}
	assertBytes(t, "opened plaintext", opened.Plaintext, plaintext)
	if _, err := opener.Open(sealed.Frame); !errors.Is(err, ErrEnvelopeSequence) {
		t.Fatalf("replay: got %v, want ErrEnvelopeSequence", err)
	}
}

func TestEnvelopeAuthenticationBindsEverySessionAxis(t *testing.T) {
	vector, key, binding := loadEnvelopeVector(t, "sender-signed-operation-error")
	frame := decodeB64(t, vector.EnvelopeB64)

	tampered := append([]byte(nil), frame...)
	tampered[len(tampered)-1] ^= 1
	opener := mustOpener(t, key, binding)
	if _, err := opener.Open(tampered); !errors.Is(err, ErrEnvelopeAuthentication) {
		t.Fatalf("tampered ciphertext: got %v", err)
	}
	if next, err := opener.NextSequence(); err != nil || next != 0 {
		t.Fatalf("failed authentication consumed sequence: next=%d err=%v", next, err)
	}
	if _, err := opener.Open(frame); err != nil {
		t.Fatalf("valid frame after forgery: %v", err)
	}

	mutations := []struct {
		name   string
		mutate func(*EnvelopeBinding)
		want   error
	}{
		{"share", func(value *EnvelopeBinding) { value.ShareInstance[0] ^= 1 }, ErrEnvelopeAuthentication},
		{"protocol session", func(value *EnvelopeBinding) { value.ProtocolSessionID[0] ^= 1 }, ErrEnvelopeAuthentication},
		{"lane", func(value *EnvelopeBinding) { value.LaneID++ }, ErrEnvelopeAuthentication},
		{"epoch", func(value *EnvelopeBinding) { value.LaneEpoch++ }, ErrEnvelopeAuthentication},
	}
	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			changed := binding
			mutation.mutate(&changed)
			if _, err := mustOpener(t, key, changed).Open(frame); !errors.Is(err, mutation.want) {
				t.Fatalf("got %v, want %v", err, mutation.want)
			}
		})
	}
	wrongDirection, err := TrafficKeyFromBytes(key.Bytes(), DirectionReceiverToSender)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewEnvelopeOpener(wrongDirection, binding); !errors.Is(err, ErrTrafficKeyDirection) {
		t.Fatalf("swapped directional key: got %v", err)
	}
	if _, err := NewEnvelopeSealer(wrongDirection, binding, bytes.NewReader(make([]byte, EnvelopeNonceBytes))); !errors.Is(err, ErrTrafficKeyDirection) {
		t.Fatalf("sealer accepted swapped directional key: got %v", err)
	}
	changedDirection := binding
	changedDirection.Direction = DirectionReceiverToSender
	if _, err := NewEnvelopeOpener(key, changedDirection); !errors.Is(err, ErrTrafficKeyDirection) {
		t.Fatalf("binding/key direction mismatch: got %v", err)
	}
	if _, err := NewEnvelopeOpener(TrafficKey{}, binding); !errors.Is(err, ErrTrafficKeyDirection) {
		t.Fatalf("zero traffic key: got %v", err)
	}
	invalidBinding := binding
	invalidBinding.ProtocolSessionID = ProtocolSessionID{}
	if _, err := NewEnvelopeSealer(key, invalidBinding, bytes.NewReader(make([]byte, EnvelopeNonceBytes))); !errors.Is(err, ErrEnvelopeBinding) {
		t.Fatalf("sealer accepted invalid binding: got %v", err)
	}
}

func TestEnvelopeRejectsMalformedHeaderBeforeDecrypting(t *testing.T) {
	vector, key, binding := loadEnvelopeVector(t, "sender-signed-operation-error")
	valid := decodeB64(t, vector.EnvelopeB64)
	mutate := func(change func([]byte)) []byte {
		frame := append([]byte(nil), valid...)
		change(frame)
		return frame
	}
	tests := []struct {
		name  string
		frame []byte
		want  error
	}{
		{"short", valid[:EnvelopeOverheadBytes-1], ErrEnvelopeMalformed},
		{"oversize", make([]byte, MaxEnvelopeBytes+1), ErrEnvelopeTooLarge},
		{"version", mutate(func(frame []byte) { frame[0]++ }), ErrEnvelopeVersion},
		{"unknown flag", mutate(func(frame []byte) { frame[1] = 2 }), ErrEnvelopeMalformed},
		{"reserved", mutate(func(frame []byte) { frame[2] = 1 }), ErrEnvelopeMalformed},
		{"short ciphertext", mutate(func(frame []byte) { binary.BigEndian.PutUint32(frame[12:16], EnvelopeTagBytes-1) }), ErrEnvelopeMalformed},
		{"declared length mismatch", mutate(func(frame []byte) { binary.BigEndian.PutUint32(frame[12:16], uint32(len(frame)-EnvelopeHeaderBytes-1)) }), ErrEnvelopeMalformed},
		{"trailing byte", append(append([]byte(nil), valid...), 0), ErrEnvelopeMalformed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := mustOpener(t, key, binding).Open(test.frame); !errors.Is(err, test.want) {
				t.Fatalf("got %v, want %v", err, test.want)
			}
		})
	}
}

func TestEnvelopeSequenceIsStrictAndDoesNotWrap(t *testing.T) {
	_, key, binding := loadEnvelopeVector(t, "sender-signed-operation-error")
	nonces := sequentialBytes(0x10, EnvelopeNonceBytes*2)
	sealer, err := NewEnvelopeSealer(key, binding, bytes.NewReader(nonces))
	if err != nil {
		t.Fatalf("create sealer: %v", err)
	}
	first, err := sealer.Seal([]byte("first"))
	if err != nil {
		t.Fatalf("seal first frame: %v", err)
	}
	second, err := sealer.Seal([]byte("second"))
	if err != nil {
		t.Fatalf("seal second frame: %v", err)
	}
	opener := mustOpener(t, key, binding)
	if _, err := opener.Open(second.Frame); !errors.Is(err, ErrEnvelopeSequence) {
		t.Fatalf("sequence skip: got %v", err)
	}
	if _, err := opener.Open(first.Frame); err != nil {
		t.Fatalf("open first after rejected skip: %v", err)
	}
	if _, err := opener.Open(first.Frame); !errors.Is(err, ErrEnvelopeSequence) {
		t.Fatalf("sequence replay: got %v", err)
	}
	if _, err := opener.Open(second.Frame); err != nil {
		t.Fatalf("open second: %v", err)
	}

	maxSealer, err := NewEnvelopeSealer(key, binding, bytes.NewReader(make([]byte, EnvelopeNonceBytes)))
	if err != nil {
		t.Fatalf("create max-sequence sealer: %v", err)
	}
	maxSealer.next = math.MaxUint64
	last, err := maxSealer.Seal(nil)
	if err != nil {
		t.Fatalf("seal maximum sequence: %v", err)
	}
	if last.Sequence != math.MaxUint64 {
		t.Fatalf("last sequence = %d", last.Sequence)
	}
	if _, err := maxSealer.Seal(nil); !errors.Is(err, ErrSequenceExhausted) {
		t.Fatalf("sealer wrap: got %v", err)
	}
	maxOpener := mustOpener(t, key, binding)
	maxOpener.next = math.MaxUint64
	if _, err := maxOpener.Open(last.Frame); err != nil {
		t.Fatalf("open maximum sequence: %v", err)
	}
	if _, err := maxOpener.Open(last.Frame); !errors.Is(err, ErrSequenceExhausted) {
		t.Fatalf("opener wrap: got %v", err)
	}
}

func TestEnvelopeLimitsAndNonceFailureAreFailClosed(t *testing.T) {
	_, key, binding := loadEnvelopeVector(t, "sender-signed-operation-error")
	if size, err := EnvelopeFrameSize(MaxEnvelopePlaintextBytes); err != nil || size != MaxEnvelopeBytes {
		t.Fatalf("maximum frame size = %d, err=%v", size, err)
	}
	for _, size := range []int{-1, MaxEnvelopePlaintextBytes + 1} {
		if _, err := EnvelopeFrameSize(size); !errors.Is(err, ErrEnvelopeTooLarge) {
			t.Fatalf("plaintext size %d: got %v", size, err)
		}
	}
	sealer, err := NewEnvelopeSealer(key, binding, bytes.NewReader(make([]byte, EnvelopeNonceBytes)))
	if err != nil {
		t.Fatalf("create maximum sealer: %v", err)
	}
	sealed, err := sealer.Seal(make([]byte, MaxEnvelopePlaintextBytes))
	if err != nil || len(sealed.Frame) != MaxEnvelopeBytes {
		t.Fatalf("seal maximum frame: len=%d err=%v", len(sealed.Frame), err)
	}
	if _, err := sealer.Seal(make([]byte, MaxEnvelopePlaintextBytes+1)); !errors.Is(err, ErrEnvelopeTooLarge) {
		t.Fatalf("oversize plaintext: got %v", err)
	}

	failing, err := NewEnvelopeSealer(key, binding, bytes.NewReader(make([]byte, EnvelopeNonceBytes-1)))
	if err != nil {
		t.Fatalf("create short-source sealer: %v", err)
	}
	if _, err := failing.Seal([]byte("payload")); !errors.Is(err, ErrNonceSource) {
		t.Fatalf("short nonce source: got %v", err)
	}
	if _, err := failing.NextSequence(); !errors.Is(err, ErrNonceSource) || failing.next != 0 {
		t.Fatalf("nonce failure consumed sequence: next=%d err=%v", failing.next, err)
	}
	if _, err := NewEnvelopeSealer(key, binding, nil); !errors.Is(err, ErrNonceSource) {
		t.Fatalf("nil nonce source: got %v", err)
	}
	invalid := binding
	invalid.LaneID = 0
	if _, err := NewEnvelopeOpener(key, invalid); !errors.Is(err, ErrEnvelopeBinding) {
		t.Fatalf("invalid binding: got %v", err)
	}
}

func loadEnvelopeVector(t *testing.T, name string) (envelopeVector, TrafficKey, EnvelopeBinding) {
	t.Helper()
	var vector envelopeVector
	decodeSessionCase(t, name, &vector)
	share := mustShare(t, decodeB64(t, vector.ShareInstanceB64))
	sessionID, err := ProtocolSessionIDFromBytes(decodeB64(t, vector.ProtocolSessionIDB64))
	if err != nil {
		t.Fatalf("decode vector protocol session identity: %v", err)
	}
	key, err := TrafficKeyFromBytes(decodeB64(t, vector.TrafficKeyB64), DirectionSenderToReceiver)
	if err != nil {
		t.Fatalf("decode vector traffic key: %v", err)
	}
	return vector, key, EnvelopeBinding{
		ShareInstance: share, ProtocolSessionID: sessionID, LaneID: vector.LaneID,
		LaneEpoch: vector.LaneEpoch, Direction: DirectionSenderToReceiver,
	}
}

func mustOpener(t *testing.T, key TrafficKey, binding EnvelopeBinding) *EnvelopeOpener {
	t.Helper()
	opener, err := NewEnvelopeOpener(key, binding)
	if err != nil {
		t.Fatalf("create opener: %v", err)
	}
	return opener
}

func TestFragmentSourceMessageMatchesDecodeAndIsolatesCallerBuffers(t *testing.T) {
	header := make([]byte, 44)
	header[0] = 1
	header[1] = byte(MessageBlockFragment)
	header[2] = 1
	OperationID(77).PutBigEndian(header[4:12])
	for i := 12; i < len(header); i++ {
		header[i] = byte(i)
	}
	payload := []byte("fragment-payload-bytes")
	combined := append(append([]byte(nil), header...), payload...)

	want, err := DecodeMessage(combined)
	if err != nil {
		t.Fatalf("DecodeMessage: %v", err)
	}
	source := BorrowFragmentSource(payload)
	if &source.data[0] != &payload[0] {
		t.Fatal("borrowing a source copied the encoded record")
	}
	clone := source.Clone()
	clone[0] ^= 0xff
	got, err := source.Message(header, 0, source.Len())
	if err != nil {
		t.Fatal(err)
	}
	for _, bounds := range [][2]int{{-1, 0}, {1, 0}, {0, 0}, {0, source.Len() + 1}} {
		if _, err := source.Message(header, bounds[0], bounds[1]); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("invalid fragment bounds %v: %v", bounds, err)
		}
	}
	// The message can outlive both the header and the borrowed source.
	header[0] ^= 0xff
	payload[0] ^= 0xff
	if !got.CanSeal() || got.Kind() != want.Kind() || got.PlaintextLen() != len(combined) || got.BodyLen() != len(combined) {
		t.Fatalf("metadata mismatch: canSeal=%t kind=%d len=%d/%d", got.CanSeal(), got.Kind(), got.PlaintextLen(), got.BodyLen())
	}
	gotOp, ok := got.OperationID()
	wantOp, _ := want.OperationID()
	if !ok || gotOp != wantOp {
		t.Fatalf("operationID=%v ok=%t want=%v", gotOp, ok, wantOp)
	}
	if !bytes.Equal(got.Body(), combined) {
		t.Fatal("Body mutated or mismatched")
	}
	enc, err := EncodeMessage(got)
	if err != nil || !bytes.Equal(enc, combined) {
		t.Fatalf("EncodeMessage err=%v match=%t", err, bytes.Equal(enc, combined))
	}
}

func TestFragmentSourceRejectsInvalidHeadersAndSize(t *testing.T) {
	source := BorrowFragmentSource([]byte("payload"))
	if _, err := source.Message(make([]byte, 4), 0, source.Len()); !errors.Is(err, ErrFragmentHeader) {
		t.Fatalf("short header err=%v want ErrFragmentHeader", err)
	}
	badKind := make([]byte, 12)
	badKind[0] = 1
	badKind[1] = byte(MessageSessionTerminal)
	if _, err := source.Message(badKind, 0, source.Len()); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("bad kind err=%v want ErrInvalidMessage", err)
	}
	zeroOp := make([]byte, 12)
	zeroOp[0] = 1
	zeroOp[1] = byte(MessageBlockFragment)
	if _, err := source.Message(zeroOp, 0, source.Len()); !errors.Is(err, ErrInvalidOperationID) {
		t.Fatalf("zero op err=%v want ErrInvalidOperationID", err)
	}
	validHeader := make([]byte, 12)
	validHeader[0] = 1
	validHeader[1] = byte(MessageBlockFragment)
	OperationID(9).PutBigEndian(validHeader[4:12])
	oversized := make([]byte, MaxEnvelopePlaintextBytes-len(validHeader)+1)
	if _, err := BorrowFragmentSource(oversized).Message(validHeader, 0, len(oversized)); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("oversized err=%v want ErrMessageTooLarge", err)
	}
}

func TestMessageBodyReadHelpersAndZeroValue(t *testing.T) {
	var zero Message
	if zero.CanSeal() || zero.BodyLen() != 0 || zero.PlaintextLen() != 0 {
		t.Fatalf("zero message should be invalid and empty")
	}
	dst := make([]byte, 4)
	if n := zero.CopyBodyAt(dst, 0); n != 0 {
		t.Fatalf("zero CopyBodyAt = %d want 0", n)
	}
	if zero.BodyEqualAt(0, []byte{1}) {
		t.Fatalf("zero BodyEqualAt matched non-empty target")
	}

	header := make([]byte, 12)
	header[0] = 1
	header[1] = byte(MessageBlockFragment)
	OperationID(12).PutBigEndian(header[4:12])
	source := BorrowFragmentSource([]byte("abcdef"))
	msg, err := source.Message(header, 0, source.Len())
	if err != nil {
		t.Fatal(err)
	}
	if msg.CopyBodyAt(dst, -1) != 0 || msg.CopyBodyAt(dst, msg.BodyLen()) != 0 {
		t.Fatalf("out-of-range CopyBodyAt returned non-zero")
	}
	buf := make([]byte, 10)
	if n := msg.CopyBodyAt(buf, 12); n != 6 || string(buf[:n]) != "abcdef" {
		t.Fatalf("CopyBodyAt(12) = %d %q", n, buf[:n])
	}
	if !msg.BodyEqualAt(12, []byte("abcdef")) || !msg.BodyEqualAt(14, []byte("cd")) {
		t.Fatalf("BodyEqualAt failed on matching slice")
	}
	if msg.BodyEqualAt(-1, []byte("a")) || msg.BodyEqualAt(12, []byte("abcdeg")) || msg.BodyEqualAt(16, []byte("efg")) {
		t.Fatalf("BodyEqualAt falsely matched")
	}
}

func TestSealMessageAndOpenMessageParityAndErrorWrapping(t *testing.T) {
	_, key, binding := loadEnvelopeVector(t, "sender-signed-operation-error")
	nonces := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc}, 4)

	sealerDirect, err := NewEnvelopeSealer(key, binding, bytes.NewReader(nonces))
	if err != nil {
		t.Fatal(err)
	}
	sealerLegacy, err := NewEnvelopeSealer(key, binding, bytes.NewReader(nonces))
	if err != nil {
		t.Fatal(err)
	}
	opener := mustOpener(t, key, binding)

	if _, err := sealerDirect.SealMessage(Message{}); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("SealMessage(zero) err=%v want ErrInvalidMessage", err)
	}

	header := make([]byte, 44)
	header[0] = 1
	header[1] = byte(MessageBlockFragment)
	header[2] = 1
	OperationID(42).PutBigEndian(header[4:12])
	// Fill the entire frame so the borrowed payload and the tag share exactly
	// the available space, even when switching layouts on the same lane.
	source := BorrowFragmentSource(bytes.Repeat([]byte{0x5a}, MaxEnvelopePlaintextBytes-len(header)))
	fragMsg, err := source.Message(header, 0, source.Len())
	if err != nil {
		t.Fatal(err)
	}
	borrowed, err := source.BorrowedMessage(header, 0, source.Len())
	if err != nil {
		t.Fatal(err)
	}
	body, err := EncodeBody(map[uint64]any{0: uint64(1)})
	if err != nil {
		t.Fatal(err)
	}
	op := OperationID(43)
	ctrlMsg, err := NewMessage(MessageCancel, &op, body)
	if err != nil {
		t.Fatal(err)
	}

	for _, msg := range []Message{fragMsg, ctrlMsg, borrowed} {
		sealedDirect, err := sealerDirect.SealMessage(msg)
		if err != nil {
			t.Fatalf("SealMessage kind=%d: %v", msg.Kind(), err)
		}
		encoded, err := EncodeMessage(msg)
		if err != nil {
			t.Fatal(err)
		}
		sealedLegacy, err := sealerLegacy.Seal(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if sealedDirect.Sequence != sealedLegacy.Sequence || !bytes.Equal(sealedDirect.Frame, sealedLegacy.Frame) {
			t.Fatalf("wire mismatch for kind=%d", msg.Kind())
		}
		opened, err := opener.OpenMessage(sealedDirect.Frame)
		if err != nil {
			t.Fatalf("OpenMessage kind=%d: %v", msg.Kind(), err)
		}
		if opened.Sequence != sealedDirect.Sequence || opened.Message.Kind() != msg.Kind() || !bytes.Equal(opened.Message.Body(), msg.Body()) {
			t.Fatalf("opened message mismatch for kind=%d", msg.Kind())
		}
	}

	if !borrowed.BodyEqualAt(0, fragMsg.Body()) {
		t.Fatal("sealing changed the shared fragment source")
	}

	// Corrupted ciphertext wraps ErrEnvelopeRejected.
	badFrame := make([]byte, EnvelopeOverheadBytes+16)
	if _, err := opener.OpenMessage(badFrame); !errors.Is(err, ErrEnvelopeRejected) {
		t.Fatalf("corrupted frame err=%v want ErrEnvelopeRejected", err)
	}

	// Valid envelope carrying malformed plaintext wraps ErrInboundRejected.
	malformedSealed, err := sealerDirect.Seal([]byte{0xff, 0xff})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := opener.OpenMessage(malformedSealed.Frame); !errors.Is(err, ErrInboundRejected) {
		t.Fatalf("malformed plaintext err=%v want ErrInboundRejected", err)
	}
}

func TestFragmentSourceBorrowedMessageAndSealParity(t *testing.T) {
	header := make([]byte, 44)
	header[0] = 1
	header[1] = byte(MessageBlockFragment)
	header[2] = 1
	OperationID(77).PutBigEndian(header[4:12])
	for i := 12; i < len(header); i++ {
		header[i] = byte(i)
	}
	payload := []byte("fragment-payload-bytes-spanning-boundary")
	combined := append(append([]byte(nil), header...), payload...)

	source := BorrowFragmentSource(payload)
	copied, err := source.Message(header, 0, source.Len())
	if err != nil {
		t.Fatal(err)
	}
	borrowed, err := source.BorrowedMessage(header, 0, source.Len())
	if err != nil {
		t.Fatal(err)
	}
	// Mutating the caller's header buffer must not affect the borrowed message.
	header[0] ^= 0xff

	if !borrowed.CanSeal() || borrowed.Kind() != copied.Kind() ||
		borrowed.PlaintextLen() != len(combined) || borrowed.BodyLen() != len(combined) {
		t.Fatalf("metadata mismatch: canSeal=%t kind=%d len=%d/%d",
			borrowed.CanSeal(), borrowed.Kind(), borrowed.PlaintextLen(), borrowed.BodyLen())
	}
	gotOp, ok := borrowed.OperationID()
	wantOp, _ := copied.OperationID()
	if !ok || gotOp != wantOp {
		t.Fatalf("operationID=%v ok=%t want=%v", gotOp, ok, wantOp)
	}
	body := borrowed.Body()
	if !bytes.Equal(body, combined) {
		t.Fatal("Body mismatch")
	}
	enc, err := EncodeMessage(borrowed)
	if err != nil || !bytes.Equal(enc, combined) {
		t.Fatalf("EncodeMessage err=%v match=%t", err, bytes.Equal(enc, combined))
	}
	clear(body)
	clear(enc)
	if !borrowed.BodyEqualAt(0, combined) {
		t.Fatal("caller-owned copies alias the borrowed fragment")
	}
	for _, dir := range []Direction{DirectionSenderToReceiver, DirectionReceiverToSender} {
		if borrowed.OperationFingerprint(dir) != copied.OperationFingerprint(dir) {
			t.Fatalf("OperationFingerprint(%d) mismatch between borrowed and copied messages", dir)
		}
	}

	// CopyBodyAt across header-only, payload-only, boundary-spanning, and OOB.
	for _, tc := range []struct {
		offset int
		size   int
		wantN  int
	}{
		{0, 12, 12},
		{20, 40, 40},
		{44, len(payload), len(payload)},
		{len(combined) - 5, 16, 5},
		{-1, 8, 0},
		{len(combined), 8, 0},
		{0, 0, 0},
	} {
		dst := make([]byte, tc.size)
		n := borrowed.CopyBodyAt(dst, tc.offset)
		if n != tc.wantN {
			t.Fatalf("CopyBodyAt(offset=%d, size=%d) = %d, want %d", tc.offset, tc.size, n, tc.wantN)
		}
		if n > 0 && !bytes.Equal(dst[:n], combined[tc.offset:tc.offset+n]) {
			t.Fatalf("CopyBodyAt(offset=%d, size=%d) bytes mismatch", tc.offset, tc.size)
		}
	}

	// BodyEqualAt across header, boundary, payload, mismatches, and OOB.
	if !borrowed.BodyEqualAt(0, combined[:12]) ||
		!borrowed.BodyEqualAt(20, combined[20:60]) ||
		!borrowed.BodyEqualAt(44, payload) ||
		!borrowed.BodyEqualAt(len(combined), nil) {
		t.Fatal("BodyEqualAt expected true for valid slices")
	}
	badSpan := bytes.Clone(combined[20:60])
	badSpan[0] ^= 0xff
	if borrowed.BodyEqualAt(20, badSpan) {
		t.Fatal("BodyEqualAt accepted header mismatch")
	}
	badSpan = bytes.Clone(combined[20:60])
	badSpan[len(badSpan)-1] ^= 0xff
	if borrowed.BodyEqualAt(20, badSpan) {
		t.Fatal("BodyEqualAt accepted payload mismatch")
	}
	if borrowed.BodyEqualAt(-1, []byte{1}) || borrowed.BodyEqualAt(len(combined), []byte{1}) {
		t.Fatal("BodyEqualAt accepted out-of-bounds range")
	}

	// SealMessage parity: borrowed and copied produce identical ciphertext frames.
	keyBytes := bytes.Repeat([]byte{0x33}, 32)
	key, err := TrafficKeyFromBytes(keyBytes, DirectionSenderToReceiver)
	if err != nil {
		t.Fatal(err)
	}
	var share, sess [16]byte
	share[0], sess[0] = 3, 4
	binding := EnvelopeBinding{
		ShareInstance: share, ProtocolSessionID: sess, LaneID: 2, LaneEpoch: 1, Direction: DirectionSenderToReceiver,
	}
	sealerA, err := NewEnvelopeSealer(key, binding, repeatingNonceReader{})
	if err != nil {
		t.Fatal(err)
	}
	sealerB, err := NewEnvelopeSealer(key, binding, repeatingNonceReader{})
	if err != nil {
		t.Fatal(err)
	}
	sealedCopied, err := sealerA.SealMessage(copied)
	if err != nil {
		t.Fatal(err)
	}
	sealedBorrowed, err := sealerB.SealMessage(borrowed)
	if err != nil {
		t.Fatal(err)
	}
	if sealedCopied.Sequence != sealedBorrowed.Sequence || !bytes.Equal(sealedCopied.Frame, sealedBorrowed.Frame) {
		t.Fatal("SealMessage output differs between copied and borrowed fragment messages")
	}

	// Invalid bounds match Message validation errors.
	for _, bounds := range [][2]int{{-1, 0}, {1, 0}, {0, 0}, {0, source.Len() + 1}} {
		if _, err := source.BorrowedMessage(combined[:44], bounds[0], bounds[1]); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("invalid bounds %v: %v", bounds, err)
		}
	}
}

func TestOpenOwnedAndOpenMessageOwnedParityAndFailure(t *testing.T) {
	keyBytes := bytes.Repeat([]byte{0x55}, 32)
	key, err := TrafficKeyFromBytes(keyBytes, DirectionSenderToReceiver)
	if err != nil {
		t.Fatal(err)
	}
	var share, sess [16]byte
	share[0], sess[0] = 5, 6
	binding := EnvelopeBinding{
		ShareInstance: share, ProtocolSessionID: sess, LaneID: 1, LaneEpoch: 1, Direction: DirectionSenderToReceiver,
	}
	sealer, err := NewEnvelopeSealer(key, binding, repeatingNonceReader{})
	if err != nil {
		t.Fatal(err)
	}
	openerRef, err := NewEnvelopeOpener(key, binding)
	if err != nil {
		t.Fatal(err)
	}
	openerOwned, err := NewEnvelopeOpener(key, binding)
	if err != nil {
		t.Fatal(err)
	}

	// Empty plaintext round-trip with OpenOwned.
	emptySealed, err := sealer.Seal(nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyRef, err := openerRef.Open(emptySealed.Frame)
	if err != nil {
		t.Fatal(err)
	}
	emptyOwned, err := openerOwned.OpenOwned(bytes.Clone(emptySealed.Frame))
	if err != nil {
		t.Fatal(err)
	}
	if emptyOwned.Sequence != emptyRef.Sequence || len(emptyOwned.Plaintext) != 0 || cap(emptyOwned.Plaintext) != 0 {
		t.Fatalf("empty OpenOwned: seq=%d len=%d cap=%d", emptyOwned.Sequence, len(emptyOwned.Plaintext), cap(emptyOwned.Plaintext))
	}

	// Control message + block fragment parity and capacity clipping.
	opID := OperationID(42)
	ctrlBody, err := EncodeBody(map[uint64]any{0: uint64(1)})
	if err != nil {
		t.Fatal(err)
	}
	ctrlMsg, err := NewMessage(MessageCancel, &opID, ctrlBody)
	if err != nil {
		t.Fatal(err)
	}
	fragHeader := make([]byte, 44)
	fragHeader[0] = 1
	fragHeader[1] = byte(MessageBlockFragment)
	opID.PutBigEndian(fragHeader[4:12])
	fragMsg, err := BorrowFragmentSource([]byte("owned-open-fragment-payload")).BorrowedMessage(fragHeader, 0, 27)
	if err != nil {
		t.Fatal(err)
	}

	for _, msg := range []Message{ctrlMsg, fragMsg} {
		sealed, err := sealer.SealMessage(msg)
		if err != nil {
			t.Fatal(err)
		}
		// Tampered frame must fail authentication without advancing sequence.
		badFrame := bytes.Clone(sealed.Frame)
		badFrame[len(badFrame)-1] ^= 0x01
		if _, err := openerOwned.OpenMessageOwned(badFrame); !errors.Is(err, ErrEnvelopeRejected) || !errors.Is(err, ErrEnvelopeAuthentication) {
			t.Fatalf("tampered OpenMessageOwned err=%v", err)
		}

		refOpened, err := openerRef.OpenMessage(sealed.Frame)
		if err != nil {
			t.Fatal(err)
		}
		ownedOpened, err := openerOwned.OpenMessageOwned(bytes.Clone(sealed.Frame))
		if err != nil {
			t.Fatal(err)
		}
		if ownedOpened.Sequence != refOpened.Sequence ||
			ownedOpened.Message.Kind() != refOpened.Message.Kind() ||
			!bytes.Equal(ownedOpened.Message.Body(), refOpened.Message.Body()) {
			t.Fatalf("OpenMessageOwned mismatch for kind=%d", msg.Kind())
		}
		if msg.Kind() == MessageBlockFragment {
			plaintext := ownedOpened.Message.plaintext.contiguous(nil)
			if cap(plaintext) != len(plaintext) {
				t.Fatalf("fragment plaintext cap=%d != len=%d", cap(plaintext), len(plaintext))
			}
		}
	}

	// Malformed plaintext wraps ErrInboundRejected.
	malformed, err := sealer.Seal([]byte{0xff})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openerOwned.OpenMessageOwned(bytes.Clone(malformed.Frame)); !errors.Is(err, ErrInboundRejected) {
		t.Fatalf("malformed OpenMessageOwned err=%v want ErrInboundRejected", err)
	}
}

func BenchmarkFragmentSealOpen(b *testing.B) {
	keyBytes := bytes.Repeat([]byte{0x42}, 32)
	key, err := TrafficKeyFromBytes(keyBytes, DirectionSenderToReceiver)
	if err != nil {
		b.Fatal(err)
	}
	var share [16]byte
	var sess [16]byte
	share[0], sess[0] = 1, 2
	binding := EnvelopeBinding{
		ShareInstance: share, ProtocolSessionID: sess, LaneID: 1, LaneEpoch: 1, Direction: DirectionSenderToReceiver,
	}
	header := make([]byte, 44)
	header[0] = 1
	header[1] = byte(MessageBlockFragment)
	OperationID(9).PutBigEndian(header[4:12])
	payload := bytes.Repeat([]byte{0xab}, MaxEnvelopePlaintextBytes-len(header))

	b.Run("BorrowedSealOpenOwned", func(b *testing.B) {
		sealer, err := NewEnvelopeSealer(key, binding, repeatingNonceReader{})
		if err != nil {
			b.Fatal(err)
		}
		opener, err := NewEnvelopeOpener(key, binding)
		if err != nil {
			b.Fatal(err)
		}
		source := BorrowFragmentSource(payload)
		b.ReportAllocs()
		b.SetBytes(int64(len(payload)))
		b.ResetTimer()
		for range b.N {
			msg, err := source.BorrowedMessage(header, 0, len(payload))
			if err != nil {
				b.Fatal(err)
			}
			sealed, err := sealer.SealMessage(msg)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := opener.OpenMessageOwned(sealed.Frame); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("DirectSealOpenMessage", func(b *testing.B) {
		sealer, err := NewEnvelopeSealer(key, binding, repeatingNonceReader{})
		if err != nil {
			b.Fatal(err)
		}
		opener, err := NewEnvelopeOpener(key, binding)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.SetBytes(int64(len(payload)))
		b.ResetTimer()
		for range b.N {
			msg, err := BorrowFragmentSource(payload).Message(header, 0, len(payload))
			if err != nil {
				b.Fatal(err)
			}
			sealed, err := sealer.SealMessage(msg)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := opener.OpenMessage(sealed.Frame); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("LegacyEncodeDecode", func(b *testing.B) {
		sealer, err := NewEnvelopeSealer(key, binding, repeatingNonceReader{})
		if err != nil {
			b.Fatal(err)
		}
		opener, err := NewEnvelopeOpener(key, binding)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.SetBytes(int64(len(payload)))
		b.ResetTimer()
		for range b.N {
			raw := make([]byte, len(header)+len(payload))
			copy(raw, header)
			copy(raw[len(header):], payload)
			msg, err := DecodeMessage(raw)
			if err != nil {
				b.Fatal(err)
			}
			enc, err := EncodeMessage(msg)
			if err != nil {
				b.Fatal(err)
			}
			sealed, err := sealer.Seal(enc)
			if err != nil {
				b.Fatal(err)
			}
			opened, err := opener.Open(sealed.Frame)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := DecodeMessage(opened.Plaintext); err != nil {
				b.Fatal(err)
			}
		}
	})
}

type repeatingNonceReader struct{}

func (repeatingNonceReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(i + 1)
	}
	return len(p), nil
}
