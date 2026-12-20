package contentflow

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/session/protocolsession"
)

const (
	FragmentHeaderBytes         = 44
	MaxFragmentPayloadBytes     = protocolsession.MaxEnvelopePlaintextBytes - FragmentHeaderBytes
	MaxFragmentCount            = 128
	MaxOperationReassemblyBytes = uint64(records.MaxBlockRecordObjectBytes)
	FragmentInactivityTimeout   = 15 * time.Second
)

var (
	ErrFragmentMalformed  = errors.New("authenticated block fragment is malformed")
	ErrFragmentConflict   = errors.New("authenticated block fragment conflicts with prior data")
	ErrFragmentInactivity = errors.New("block fragment reassembly made no authenticated progress before timeout")
	ErrFragmentCancelled  = errors.New("block fragment operation was cancelled")
	ErrRecordDigest       = errors.New("reassembled block record has the wrong record identity")
	ErrAssemblerClosed    = errors.New("block fragment assembler is closed")
)

type Fragment struct {
	OperationID protocolsession.OperationID
	RecordID    records.RecordID
	Index       uint32
	Count       uint32
	TotalLength uint32
	Last        bool
	Payload     []byte
}

// The digest and its immutable source travel together so a cache hit cannot
// accidentally frame one record with another record's identity.
type encodedBlock struct {
	source   protocolsession.FragmentSource
	recordID records.RecordID
}

func bindEncodedBlock(object []byte) encodedBlock {
	return encodedBlock{
		source:   protocolsession.BorrowFragmentSource(object),
		recordID: records.RecordIDFromObject(object),
	}
}

// FragmentRecord snapshots every fragment so the caller may immediately reuse object.
func FragmentRecord(operationID protocolsession.OperationID, object []byte) ([]protocolsession.Message, error) {
	return bindEncodedBlock(object).fragments(operationID)
}

func (block encodedBlock) fragments(operationID protocolsession.OperationID) ([]protocolsession.Message, error) {
	layout, err := block.layout(operationID)
	if err != nil {
		return nil, err
	}
	messages := make([]protocolsession.Message, layout.count)
	for index := range messages {
		header, start, end := layout.at(index)
		messages[index], err = block.source.Message(header[:], start, end)
		if err != nil {
			return nil, fmt.Errorf("build block fragment %d: %w", index, err)
		}
	}
	return messages, nil
}

// Both snapshot and streaming callers need identical geometry, independently
// of who owns the payload and how long each fragment can be retained.
type fragmentLayout struct {
	operationID   protocolsession.OperationID
	recordID      records.RecordID
	length, count int
}

func (block encodedBlock) layout(operationID protocolsession.OperationID) (fragmentLayout, error) {
	length := block.source.Len()
	if operationID.IsZero() || block.recordID.IsZero() || length == 0 || length > records.MaxBlockRecordObjectBytes {
		return fragmentLayout{}, ErrFragmentMalformed
	}
	count := (length + MaxFragmentPayloadBytes - 1) / MaxFragmentPayloadBytes
	if count > MaxFragmentCount {
		return fragmentLayout{}, ErrFragmentMalformed
	}
	return fragmentLayout{operationID: operationID, recordID: block.recordID, length: length, count: count}, nil
}

func (layout fragmentLayout) at(index int) (header [FragmentHeaderBytes]byte, start, end int) {
	start = index * MaxFragmentPayloadBytes
	end = min(start+MaxFragmentPayloadBytes, layout.length)
	header[0] = protocolsession.FragmentCodecVersion
	header[1] = byte(protocolsession.MessageBlockFragment)
	if index == layout.count-1 {
		header[2] = 1
	}
	layout.operationID.PutBigEndian(header[4:12])
	copy(header[12:28], layout.recordID[:])
	binary.BigEndian.PutUint32(header[28:32], uint32(index))
	binary.BigEndian.PutUint32(header[32:36], uint32(layout.count))
	binary.BigEndian.PutUint32(header[36:40], uint32(layout.length))
	binary.BigEndian.PutUint32(header[40:44], uint32(end-start))
	return header, start, end
}

// DecodeAuthenticatedFragment must only receive plaintext returned by an
// OperationEnvelope opener. Its strict validation completes before any caller
// can use TotalLength to reserve or allocate reassembly storage.
func DecodeAuthenticatedFragment(plaintext []byte) (Fragment, error) {
	fragment, _, err := decodeAuthenticatedFragmentHeader(plaintext, len(plaintext))
	if err != nil {
		return Fragment{}, err
	}
	fragment.Payload = slices.Clone(plaintext[FragmentHeaderBytes:])
	return fragment, nil
}

func decodeAuthenticatedFragmentHeader(header []byte, totalPlaintextLen int) (Fragment, uint32, error) {
	if len(header) < FragmentHeaderBytes || totalPlaintextLen < FragmentHeaderBytes || totalPlaintextLen > protocolsession.MaxEnvelopePlaintextBytes {
		return Fragment{}, 0, ErrFragmentMalformed
	}
	if header[0] != protocolsession.FragmentCodecVersion || header[1] != byte(protocolsession.MessageBlockFragment) || header[2]&^byte(1) != 0 || header[3] != 0 {
		return Fragment{}, 0, ErrFragmentMalformed
	}
	operationID, err := protocolsession.OperationIDFromBigEndian(header[4:12])
	if err != nil || operationID.IsZero() {
		return Fragment{}, 0, ErrFragmentMalformed
	}
	recordID, err := records.RecordIDFromBytes(header[12:28])
	if err != nil || recordID.IsZero() {
		return Fragment{}, 0, ErrFragmentMalformed
	}
	index := binary.BigEndian.Uint32(header[28:32])
	count := binary.BigEndian.Uint32(header[32:36])
	total := binary.BigEndian.Uint32(header[36:40])
	payloadLength := binary.BigEndian.Uint32(header[40:44])
	if count == 0 || count > MaxFragmentCount || index >= count || total == 0 || total > records.MaxBlockRecordObjectBytes {
		return Fragment{}, 0, ErrFragmentMalformed
	}
	expectedCount := (uint64(total) + MaxFragmentPayloadBytes - 1) / MaxFragmentPayloadBytes
	if uint64(count) != expectedCount || uint64(payloadLength) != uint64(totalPlaintextLen-FragmentHeaderBytes) {
		return Fragment{}, 0, ErrFragmentMalformed
	}
	last := header[2]&1 != 0
	if last != (index == count-1) {
		return Fragment{}, 0, ErrFragmentMalformed
	}
	expectedPayload := uint32(MaxFragmentPayloadBytes)
	if last {
		expectedPayload = total - uint32(uint64(count-1)*MaxFragmentPayloadBytes)
	}
	if payloadLength != expectedPayload {
		return Fragment{}, 0, ErrFragmentMalformed
	}
	return Fragment{
		OperationID: operationID, RecordID: recordID, Index: index, Count: count,
		TotalLength: total, Last: last,
	}, payloadLength, nil
}

func recordDigestMatches(id records.RecordID, object []byte) bool {
	digest := sha256.Sum256(object)
	return slices.Equal(id[:], digest[:len(id)])
}
