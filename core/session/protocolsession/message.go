package protocolsession

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"

	"github.com/fxamacker/cbor/v2"
	"golang.org/x/text/unicode/norm"
)

// MessageKind identifies the operation carried inside an authenticated envelope.
// Values are wire contract values and therefore intentionally explicit.
type MessageKind uint8

const (
	MessageListChildren      MessageKind = 1
	MessageCatalogResult     MessageKind = 2
	MessageOpenRevisions     MessageKind = 3
	MessageOpenResults       MessageKind = 4
	MessageRenewLease        MessageKind = 5
	MessageReleaseLease      MessageKind = 6
	MessageRequestBlocks     MessageKind = 7
	MessageBlockFragment     MessageKind = 8
	MessageCancel            MessageKind = 9
	MessageOperationError    MessageKind = 10
	MessageSessionTerminal   MessageKind = 11
	MessageLaneAttach        MessageKind = 12
	MessageScanProgress      MessageKind = 13
	MessageOperationComplete MessageKind = 14
	MessageLeaseResult       MessageKind = 15
	MessagePeerOffer         MessageKind = 16
	MessagePeerAnswer        MessageKind = 17
	MessagePeerCandidate     MessageKind = 18
	MessagePeerPathControl   MessageKind = 19
	MessageTURNControl       MessageKind = 20
	MessageOperationRetry    MessageKind = 21
)

const (
	FragmentCodecVersion       = 1
	fragmentRoutingHeaderBytes = 4 + OperationIDBytes
)

var (
	ErrInvalidMessage      = errors.New("protocolsession: invalid message")
	ErrNonCanonicalMessage = errors.New("protocolsession: message is not canonical CBOR")
	ErrUnknownMessageKind  = errors.New("protocolsession: unknown message kind")
	ErrInvalidOperationID  = errors.New("protocolsession: invalid operation identity")
	ErrMessageTooLarge     = errors.New("protocolsession: message exceeds the envelope plaintext limit")
	ErrFragmentHeader      = errors.New("protocolsession: invalid fragment routing header")
)

var messageEncMode = func() cbor.EncMode {
	mode, err := cbor.CoreDetEncOptions().EncMode()
	if err != nil {
		panic(err)
	}
	return mode
}()

var messageDecMode = func() cbor.DecMode {
	mode, err := cbor.DecOptions{
		DupMapKey:        cbor.DupMapKeyEnforcedAPF,
		IndefLength:      cbor.IndefLengthForbidden,
		TagsMd:           cbor.TagsForbidden,
		MaxNestedLevels:  16,
		MaxArrayElements: 2048,
		MaxMapPairs:      256,
	}.DecMode()
	if err != nil {
		panic(err)
	}
	return mode
}()

// Message is an immutable authenticated-plaintext message. Body remains opaque
// because catalog, revision, and block schemas belong to their business modules.
// For MessageBlockFragment, Body returns the complete binary fragment plaintext.
type Message struct {
	operationID     OperationID
	kind            MessageKind
	hasID           bool
	bodyOffset      int
	plaintext       []byte
	fragmentPayload []byte
}

func (m Message) Kind() MessageKind { return m.kind }

func (m Message) OperationID() (OperationID, bool) {
	return m.operationID, m.hasID
}

func (m Message) bodyBytes() []byte { return m.plaintext[m.bodyOffset:] }

func (m Message) Body() []byte {
	if len(m.fragmentPayload) == 0 {
		return bytes.Clone(m.bodyBytes())
	}
	header := m.bodyBytes()
	out := make([]byte, len(header)+len(m.fragmentPayload))
	copy(out, header)
	copy(out[len(header):], m.fragmentPayload)
	return out
}

// BodyLen returns the length of the authenticated message body without copying.
func (m Message) BodyLen() int { return len(m.plaintext) - m.bodyOffset + len(m.fragmentPayload) }

// CopyBodyAt copies authenticated body bytes starting at offset into dst without
// exposing the Message's internal backing slice.
func (m Message) CopyBodyAt(dst []byte, offset int) int {
	total := m.BodyLen()
	if offset < 0 || offset >= total || len(dst) == 0 {
		return 0
	}
	if len(m.fragmentPayload) == 0 {
		return copy(dst, m.bodyBytes()[offset:])
	}
	header := m.bodyBytes()
	copied := 0
	if offset < len(header) {
		copied = copy(dst, header[offset:])
		if copied == len(dst) {
			return copied
		}
		offset = 0
	} else {
		offset -= len(header)
	}
	return copied + copy(dst[copied:], m.fragmentPayload[offset:])
}

// BodyEqualAt reports whether the len(target) authenticated body bytes starting
// at offset equal target, without exposing or copying the backing slice. The
// body may extend past offset+len(target); only those len(target) bytes are
// compared.
func (m Message) BodyEqualAt(offset int, target []byte) bool {
	total := m.BodyLen()
	if offset < 0 || offset > total || len(target) > total-offset {
		return false
	}
	if len(m.fragmentPayload) == 0 {
		return bytes.Equal(m.bodyBytes()[offset:offset+len(target)], target)
	}
	header := m.bodyBytes()
	if offset < len(header) {
		headLen := min(len(target), len(header)-offset)
		if !bytes.Equal(header[offset:offset+headLen], target[:headLen]) {
			return false
		}
		target = target[headLen:]
		offset = 0
	} else {
		offset -= len(header)
	}
	return bytes.Equal(m.fragmentPayload[offset:offset+len(target)], target)
}

// PlaintextLen returns the length of the validated wire plaintext without copying.
func (m Message) PlaintextLen() int { return len(m.plaintext) + len(m.fragmentPayload) }

// CanSeal covers envelope framing only. Fragment geometry and control schemas
// are validated by their respective consumers.
func (m Message) CanSeal() bool { return m.PlaintextLen() != 0 && m.kind.Valid() }

func (m Message) IsData() bool { return m.kind == MessageBlockFragment }

// EncodeBody produces the deterministic CBOR representation expected by
// NewMessage. Keeping this helper here lets services share one canonical mode
// without moving their typed schema into the session runtime.
func EncodeBody(value any) ([]byte, error) {
	encoded, err := messageEncMode.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode message body: %w", err)
	}
	if err := validateCanonicalBody(encoded); err != nil {
		return nil, err
	}
	return encoded, nil
}

// NewMessage validates an ordinary CBOR message and owns copies of all input.
// Binary block fragments use DecodeMessage or FragmentSource.Message because their
// operation identity is part of the fixed fragment header rather than the CBOR
// wrapper.
func NewMessage(kind MessageKind, operationID *OperationID, body []byte) (Message, error) {
	if !kind.Valid() {
		return Message{}, fmt.Errorf("%w: %d", ErrUnknownMessageKind, kind)
	}
	if kind == MessageBlockFragment {
		return Message{}, fmt.Errorf("%w: block fragments use their binary plaintext", ErrInvalidMessage)
	}
	if err := validateMessageIdentity(kind, operationID); err != nil {
		return Message{}, err
	}
	if err := validateCanonicalBody(body); err != nil {
		return Message{}, err
	}

	fields := map[uint64]any{
		0: uint64(kind),
		1: nil,
		2: cbor.RawMessage(body),
	}
	var id OperationID
	var hasID bool
	if operationID != nil {
		id = *operationID
		hasID = true
		fields[1] = id.Uint64()
	}
	plaintext, err := messageEncMode.Marshal(fields)
	if err != nil {
		return Message{}, fmt.Errorf("encode message: %w", err)
	}
	if len(plaintext) > MaxEnvelopePlaintextBytes {
		return Message{}, fmt.Errorf("%w: %d bytes", ErrMessageTooLarge, len(plaintext))
	}
	// The deterministic CBOR map ends with key 2 and its verbatim RawMessage.
	// A single backing buffer keeps the entire queued control within its frame
	// budget even after the caller drops its reference.
	if !bytes.HasSuffix(plaintext, body) {
		return Message{}, ErrNonCanonicalMessage
	}
	return Message{
		kind:        kind,
		operationID: id,
		hasID:       hasID,
		bodyOffset:  len(plaintext) - len(body),
		plaintext:   plaintext,
	}, nil
}

type plaintextOwnership uint8

const (
	borrowedPlaintext plaintextOwnership = iota
	ownedPlaintext
)

// DecodeMessage rejects merely decodable CBOR. Re-encoding the typed outer map
// and the opaque body prevents alternate integers, map order, and indefinite
// forms from creating multiple authenticated byte representations.
func DecodeMessage(plaintext []byte) (Message, error) {
	return decodeMessage(plaintext, borrowedPlaintext)
}

// Only the envelope opener can transfer fresh, exclusively owned plaintext.
// Public callers retain their input and may reuse it immediately.
func decodeMessage(plaintext []byte, ownership plaintextOwnership) (Message, error) {
	if len(plaintext) == 0 {
		return Message{}, fmt.Errorf("%w: empty plaintext", ErrInvalidMessage)
	}
	if len(plaintext) > MaxEnvelopePlaintextBytes {
		return Message{}, fmt.Errorf("%w: %d bytes", ErrMessageTooLarge, len(plaintext))
	}
	if isFragmentPlaintext(plaintext) {
		operationID, err := validateFragmentRoutingHeader(plaintext)
		if err != nil {
			return Message{}, err
		}
		if ownership != ownedPlaintext {
			plaintext = bytes.Clone(plaintext)
		}
		return ownedFragmentMessage(operationID, plaintext), nil
	}

	var fields map[uint64]cbor.RawMessage
	if err := messageDecMode.Unmarshal(plaintext, &fields); err != nil {
		return Message{}, fmt.Errorf("%w: %w", ErrInvalidMessage, err)
	}
	if len(fields) != 3 || fields[0] == nil || fields[1] == nil || fields[2] == nil {
		return Message{}, fmt.Errorf("%w: expected exactly keys 0, 1, and 2", ErrInvalidMessage)
	}

	var kindValue uint64
	if err := messageDecMode.Unmarshal(fields[0], &kindValue); err != nil || kindValue > 255 {
		return Message{}, fmt.Errorf("%w: message kind", ErrInvalidMessage)
	}
	kind := MessageKind(kindValue)
	operationID, err := decodeOperationID(fields[1])
	if err != nil {
		return Message{}, err
	}
	message, err := NewMessage(kind, operationID, fields[2])
	if err != nil {
		return Message{}, err
	}
	if !bytes.Equal(message.plaintext, plaintext) {
		return Message{}, ErrNonCanonicalMessage
	}
	return message, nil
}

// EncodeMessage returns a copy so callers cannot mutate a queued message after
// it has passed lifecycle validation.
func EncodeMessage(message Message) ([]byte, error) {
	if !message.CanSeal() {
		return nil, ErrInvalidMessage
	}
	if len(message.fragmentPayload) == 0 {
		return bytes.Clone(message.plaintext), nil
	}
	out := make([]byte, len(message.plaintext)+len(message.fragmentPayload))
	copy(out, message.plaintext)
	copy(out[len(message.plaintext):], message.fragmentPayload)
	return out, nil
}

// FragmentSource shares an encoded object across recipients without exposing
// writable bytes after the sender has committed the record digest.
type FragmentSource struct {
	data []byte
}

// BorrowFragmentSource requires the owner to keep data unchanged until the
// last source is dropped. Message copies and owns its bytes independently,
// whereas BorrowedMessage borrows data, which must remain immutable for the
// lifetime of the returned Message.
func BorrowFragmentSource(data []byte) FragmentSource {
	return FragmentSource{data: data}
}

func (s FragmentSource) Len() int { return len(s.data) }

func (s FragmentSource) Clone() []byte { return bytes.Clone(s.data) }

func (s FragmentSource) validateFragment(header []byte, start, end int) (OperationID, []byte, error) {
	if start < 0 || start >= end || end > len(s.data) {
		return 0, nil, fmt.Errorf("%w: fragment range [%d,%d) outside source of %d bytes", ErrInvalidMessage, start, end, len(s.data))
	}
	payload := s.data[start:end:end]
	if len(header) < fragmentRoutingHeaderBytes {
		return 0, nil, ErrFragmentHeader
	}
	if len(header) > MaxEnvelopePlaintextBytes || len(payload) > MaxEnvelopePlaintextBytes-len(header) {
		return 0, nil, fmt.Errorf("%w: %d bytes", ErrMessageTooLarge, len(header)+len(payload))
	}
	if !isFragmentPlaintext(header) {
		return 0, nil, fmt.Errorf("%w: expected block fragment header", ErrInvalidMessage)
	}
	operationID, err := validateFragmentRoutingHeader(header)
	if err != nil {
		return 0, nil, err
	}
	return operationID, payload, nil
}

func (s FragmentSource) Message(header []byte, start, end int) (Message, error) {
	operationID, payload, err := s.validateFragment(header, start, end)
	if err != nil {
		return Message{}, err
	}
	owned := make([]byte, len(header)+len(payload))
	copy(owned, header)
	copy(owned[len(header):], payload)
	return ownedFragmentMessage(operationID, owned), nil
}

// BorrowedMessage builds a block-fragment Message that clones header and
// borrows s.data[start:end] without copying the payload. Callers must keep the
// underlying FragmentSource bytes immutable for the lifetime of the returned
// Message.
func (s FragmentSource) BorrowedMessage(header []byte, start, end int) (Message, error) {
	operationID, payload, err := s.validateFragment(header, start, end)
	if err != nil {
		return Message{}, err
	}
	return Message{
		kind:            MessageBlockFragment,
		operationID:     operationID,
		hasID:           true,
		plaintext:       bytes.Clone(header),
		fragmentPayload: payload,
	}, nil
}

func ownedFragmentMessage(operationID OperationID, plaintext []byte) Message {
	return Message{kind: MessageBlockFragment, operationID: operationID, hasID: true, plaintext: plaintext}
}

func isFragmentPlaintext(plaintext []byte) bool {
	return len(plaintext) >= 2 && plaintext[0] == FragmentCodecVersion && plaintext[1] == byte(MessageBlockFragment)
}

func validateFragmentRoutingHeader(plaintext []byte) (OperationID, error) {
	// Full fragment geometry and reassembly are deliberately outside this module;
	// these fields are the minimum authenticated prefix required for safe routing.
	if len(plaintext) < fragmentRoutingHeaderBytes || plaintext[2]&^byte(1) != 0 || plaintext[3] != 0 {
		return 0, ErrFragmentHeader
	}
	operationID, err := OperationIDFromBigEndian(plaintext[4:fragmentRoutingHeaderBytes])
	if err != nil || operationID.IsZero() {
		return 0, ErrInvalidOperationID
	}
	return operationID, nil
}

func decodeOperationID(encoded cbor.RawMessage) (*OperationID, error) {
	if bytes.Equal(encoded, []byte{0xf6}) {
		return nil, nil
	}
	var raw uint64
	if err := messageDecMode.Unmarshal(encoded, &raw); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidOperationID, err)
	}
	id, err := OperationIDFromUint64(raw)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func validateMessageIdentity(kind MessageKind, operationID *OperationID) error {
	if kind == MessageSessionTerminal || kind.IsSessionControl() {
		if operationID != nil {
			return fmt.Errorf("%w: session control must not have an operation identity", ErrInvalidOperationID)
		}
		return nil
	}
	if operationID == nil || operationID.IsZero() {
		return fmt.Errorf("%w: operation message requires a nonzero identity", ErrInvalidOperationID)
	}
	return nil
}

func validateCanonicalBody(body []byte) error {
	if len(body) == 0 {
		return fmt.Errorf("%w: empty body", ErrInvalidMessage)
	}
	var value any
	if err := messageDecMode.Unmarshal(body, &value); err != nil {
		return fmt.Errorf("%w: body: %w", ErrInvalidMessage, err)
	}
	if err := validateCBORValue(value); err != nil {
		return err
	}
	canonical, err := messageEncMode.Marshal(value)
	if err != nil {
		return fmt.Errorf("%w: body: %w", ErrInvalidMessage, err)
	}
	if !bytes.Equal(canonical, body) {
		return fmt.Errorf("%w: body", ErrNonCanonicalMessage)
	}
	return nil
}

func validateCBORValue(value any) error {
	switch current := value.(type) {
	case nil, bool, uint64, []byte:
		return nil
	case string:
		if !norm.NFC.IsNormalString(current) {
			return fmt.Errorf("%w: text is not NFC", ErrInvalidMessage)
		}
		return nil
	case []any:
		for _, item := range current {
			if err := validateCBORValue(item); err != nil {
				return err
			}
		}
		return nil
	case map[any]any:
		for key, item := range current {
			if _, ok := key.(uint64); !ok {
				return fmt.Errorf("%w: schema map key is not a nonnegative integer", ErrInvalidMessage)
			}
			if err := validateCBORValue(item); err != nil {
				return err
			}
		}
		return nil
	default:
		// This rejects negative integers, floats, undefined/simple values, and
		// any future decoder representation not frozen by the wire contract.
		return fmt.Errorf("%w: forbidden CBOR value %T", ErrInvalidMessage, value)
	}
}

func (m Message) OperationFingerprint(direction Direction) [sha256.Size]byte {
	body := m.bodyBytes()
	preimage := make([]byte, 0, 2+OperationIDBytes+m.BodyLen())
	preimage = append(preimage, byte(direction), byte(m.kind))
	if m.hasID {
		preimage = m.operationID.AppendBigEndian(preimage)
	} else {
		preimage = append(preimage, make([]byte, OperationIDBytes)...)
	}
	preimage = append(preimage, body...)
	if len(m.fragmentPayload) > 0 {
		preimage = append(preimage, m.fragmentPayload...)
	}
	return sha256.Sum256(preimage)
}

func (kind MessageKind) Valid() bool {
	return kind >= MessageListChildren && kind <= MessageOperationRetry
}

// Session controls outlive negotiation operations and never acquire their permits.
func (kind MessageKind) IsSessionControl() bool {
	return kind == MessagePeerPathControl || kind == MessageTURNControl
}

func (kind MessageKind) IsRequest() bool {
	switch kind {
	case MessageListChildren, MessageOpenRevisions, MessageRenewLease,
		MessageReleaseLease, MessageRequestBlocks, MessagePeerOffer:
		return true
	default:
		return false
	}
}

func (kind MessageKind) IsFinal() bool {
	switch kind {
	case MessageCatalogResult, MessageOpenResults, MessageCancel,
		MessageOperationError, MessageOperationComplete, MessageLeaseResult,
		MessageOperationRetry:
		return true
	default:
		return false
	}
}

// DiagnosticName belongs to the source vocabulary; recorders accept new values.
func (value MessageKind) DiagnosticName() string {
	switch value {
	case MessageListChildren:
		return "list_children"
	case MessageCatalogResult:
		return "catalog_result"
	case MessageOpenRevisions:
		return "open_revisions"
	case MessageOpenResults:
		return "open_results"
	case MessageRenewLease:
		return "renew_lease"
	case MessageReleaseLease:
		return "release_lease"
	case MessageRequestBlocks:
		return "request_blocks"
	case MessageBlockFragment:
		return "block_fragment"
	case MessageCancel:
		return "cancel"
	case MessageOperationError:
		return "operation_error"
	case MessageSessionTerminal:
		return "session_terminal"
	case MessageLaneAttach:
		return "lane_attach"
	case MessageScanProgress:
		return "scan_progress"
	case MessageOperationComplete:
		return "operation_complete"
	case MessageLeaseResult:
		return "lease_result"
	case MessagePeerOffer:
		return "peer_offer"
	case MessagePeerAnswer:
		return "peer_answer"
	case MessagePeerCandidate:
		return "peer_candidate"
	case MessagePeerPathControl:
		return "peer_path_control"
	case MessageTURNControl:
		return "turn_control"
	case MessageOperationRetry:
		return "operation_retry"
	default:
		return "unknown_" + strconv.FormatUint(uint64(value), 10)
	}
}
