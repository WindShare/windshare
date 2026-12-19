package records

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/fxamacker/cbor/v2"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

var recordEncMode = func() cbor.EncMode {
	mode, err := cbor.CoreDetEncOptions().EncMode()
	if err != nil {
		panic(err)
	}
	return mode
}()

var recordDecMode = func() cbor.DecMode {
	mode, err := cbor.DecOptions{
		DupMapKey:        cbor.DupMapKeyEnforcedAPF,
		IndefLength:      cbor.IndefLengthForbidden,
		TagsMd:           cbor.TagsForbidden,
		MaxNestedLevels:  4,
		MaxArrayElements: 16,
		MaxMapPairs:      16,
	}.DecMode()
	if err != nil {
		panic(err)
	}
	return mode
}()

func encodeRevision(descriptor content.FileRevisionDescriptor) ([]byte, error) {
	modified := descriptor.ModifiedTime()
	var seconds any
	var nanos uint64
	var precision uint64
	if modified.Present() {
		seconds = modified.Seconds()
		nanos = uint64(modified.Nanoseconds())
		precision = uint64(modified.Precision())
	}
	return recordEncMode.Marshal(map[uint64]any{
		0: uint64(RevisionSchemaVersion),
		1: descriptor.ShareInstance().Bytes(),
		2: descriptor.FileID().Bytes(),
		3: descriptor.FileRevision().Bytes(),
		4: descriptor.ExactSize(),
		5: seconds,
		6: nanos,
		7: precision,
		8: descriptor.SourceMetadata().Bytes(),
	})
}

func decodeRevision(plaintext []byte, expectedShare catalog.ShareInstance, expectedFile catalog.FileID, chunkSize uint32) (content.FileRevisionDescriptor, error) {
	fields, err := decodeMap(plaintext, 9)
	if err != nil {
		return content.FileRevisionDescriptor{}, err
	}
	if version, err := decodeUint(fields[0]); err != nil || version != RevisionSchemaVersion {
		return content.FileRevisionDescriptor{}, ErrInvalidRecord
	}
	share, err := decodeShare(fields[1])
	if err != nil || share != expectedShare {
		return content.FileRevisionDescriptor{}, ErrObjectIdentity
	}
	file, err := decodeFile(fields[2])
	if err != nil || file != expectedFile {
		return content.FileRevisionDescriptor{}, ErrObjectIdentity
	}
	revisionBytes, err := decodeBytes(fields[3])
	if err != nil {
		return content.FileRevisionDescriptor{}, ErrInvalidRecord
	}
	revision, err := content.FileRevisionFromBytes(revisionBytes)
	if err != nil || revision.IsZero() {
		return content.FileRevisionDescriptor{}, ErrInvalidRecord
	}
	exactSize, err := decodeUint(fields[4])
	if err != nil || exactSize > catalog.MaxFileSize {
		return content.FileRevisionDescriptor{}, ErrInvalidRecord
	}
	modified, err := decodeModified(fields[5], fields[6], fields[7])
	if err != nil {
		return content.FileRevisionDescriptor{}, err
	}
	geometry, err := content.NewFileGeometry(exactSize, chunkSize)
	if err != nil {
		return content.FileRevisionDescriptor{}, err
	}
	descriptor, err := content.NewFileRevisionDescriptor(share, file, revision, geometry, modified)
	if err != nil {
		return content.FileRevisionDescriptor{}, fmt.Errorf("%w: %w", ErrInvalidRecord, err)
	}
	metadataBytes, err := decodeBytes(fields[8])
	if err != nil {
		return content.FileRevisionDescriptor{}, ErrInvalidRecord
	}
	metadata, err := content.SourceMetadataFromBytes(metadataBytes)
	if err != nil {
		return content.FileRevisionDescriptor{}, ErrInvalidRecord
	}
	return content.BindRevisionMetadata(descriptor, metadata), nil
}

const (
	blockSchemaKey      = 0
	blockShareKey       = 1
	blockFileKey        = 2
	blockRevisionKey    = 3
	blockIndexKey       = 4
	blockPayloadKey     = 5
	cborMajorUint       = 0x00
	cborMajorByteString = 0x40
	cborSixPairMap      = 0xa6
	cborInlineMax       = 23
	cborAddUint8        = 24
	cborAddUint16       = 25
	cborAddUint32       = 26
	cborAddUint64       = 27
	// Maximum deterministic CBOR prefix size for a 6-pair block record map:
	// 1B map head + (1B key + 9B uint64) schema + 3*(1B key + 1B bstr head + 16B id)
	// + (1B key + 9B uint64) index + (1B key + 5B uint32 bstr head) payload head.
	// The 1B byte-string heads assume each identity is at most 23 bytes
	// (IdentityBytes is currently 16). Larger identities would need longer heads;
	// append would then grow the stack buffer onto the heap, so output stays correct.
	maxBlockPrefixBytes = 1 + 10 + 2*(2+catalog.IdentityBytes) + (2 + content.IdentityBytes) + 10 + 6
)

func encodeBlock(record BlockRecord) ([]byte, error) {
	if len(record.data) == 0 || uint64(len(record.data)) > math.MaxUint32 {
		return nil, ErrInvalidRecord
	}
	var prefixBuf [maxBlockPrefixBytes]byte
	prefix := appendBlockPrefix(prefixBuf[:0], record.descriptor, record.index, uint32(len(record.data)))
	return slices.Concat(prefix, record.data), nil
}

func prepareBlockBuffer(descriptor content.FileRevisionDescriptor, index uint64) ([]byte, []byte, error) {
	if descriptor.ShareInstance().IsZero() || descriptor.FileID().IsZero() || descriptor.FileRevision().IsZero() {
		return nil, nil, ErrInvalidRecord
	}
	plainLength, err := descriptor.Geometry().BlockPlainLength(index)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrInvalidRecord, err)
	}
	if plainLength == 0 {
		return nil, nil, ErrInvalidRecord
	}
	var prefixBuf [maxBlockPrefixBytes]byte
	prefix := appendBlockPrefix(prefixBuf[:0], descriptor, index, plainLength)
	object := make([]byte, len(prefix)+int(plainLength))
	copy(object, prefix)
	return object, object[len(prefix):], nil
}

func decodeBlock(plaintext []byte, expected content.FileRevisionDescriptor, index uint64) (BlockRecord, error) {
	return decodeBlockWithOwnership(plaintext, expected, index, false)
}

func decodeBlockWithOwnership(plaintext []byte, expected content.FileRevisionDescriptor, index uint64, owned bool) (BlockRecord, error) {
	if data, ok := matchCanonicalBlockPayload(plaintext, expected, index); ok {
		if owned {
			return newOwnedBlockRecord(expected, index, data)
		}
		return NewBlockRecord(expected, index, data)
	}
	return decodeBlockGeneralWithOwnership(plaintext, expected, index, owned)
}

func decodeBlockGeneral(plaintext []byte, expected content.FileRevisionDescriptor, index uint64) (BlockRecord, error) {
	return decodeBlockGeneralWithOwnership(plaintext, expected, index, false)
}

func decodeBlockGeneralWithOwnership(plaintext []byte, expected content.FileRevisionDescriptor, index uint64, owned bool) (BlockRecord, error) {
	fields, err := decodeMap(plaintext, 6)
	if err != nil {
		return BlockRecord{}, err
	}
	if err := requireSchema(fields[blockSchemaKey]); err != nil {
		return BlockRecord{}, err
	}
	share, err := decodeShare(fields[blockShareKey])
	if err != nil || share != expected.ShareInstance() {
		return BlockRecord{}, ErrObjectIdentity
	}
	file, err := decodeFile(fields[blockFileKey])
	if err != nil || file != expected.FileID() {
		return BlockRecord{}, ErrObjectIdentity
	}
	revisionBytes, err := decodeBytes(fields[blockRevisionKey])
	if err != nil {
		return BlockRecord{}, ErrInvalidRecord
	}
	revision, err := content.FileRevisionFromBytes(revisionBytes)
	if err != nil || revision != expected.FileRevision() {
		return BlockRecord{}, ErrObjectIdentity
	}
	decodedIndex, err := decodeUint(fields[blockIndexKey])
	if err != nil || decodedIndex != index {
		return BlockRecord{}, ErrObjectIdentity
	}
	data, err := decodeBytes(fields[blockPayloadKey])
	if err != nil {
		return BlockRecord{}, ErrInvalidRecord
	}
	if owned {
		return newOwnedBlockRecord(expected, index, data)
	}
	return NewBlockRecord(expected, index, data)
}

// matchCanonicalBlockPayload borrows the payload only when the entire record
// matches the expected deterministic encoding. The payload is the last map
// value, so the prefix and exact length prove canonical form without copying
// or re-encoding the contents. A miss leaves error classification to the
// general decoder.
func matchCanonicalBlockPayload(plaintext []byte, expected content.FileRevisionDescriptor, index uint64) ([]byte, bool) {
	length, err := expected.Geometry().BlockPlainLength(index)
	if err != nil || length == 0 || uint64(len(plaintext)) <= uint64(length) {
		return nil, false
	}
	var prefixBuf [maxBlockPrefixBytes]byte
	prefix := appendBlockPrefix(prefixBuf[:0], expected, index, length)
	if uint64(len(plaintext)) != uint64(len(prefix))+uint64(length) ||
		!bytes.Equal(plaintext[:len(prefix)], prefix) {
		return nil, false
	}
	return plaintext[len(prefix):], true
}

// appendBlockPrefix appends the deterministic CBOR encoding of a block record
// up to its payload bytes: the six-pair map head, keys 0 through 4 with their
// values, key 5, and the payload's byte-string head. Deterministic CBOR orders
// the single-byte integer keys numerically, so the payload is always last.
// This prefix is shared by encoding and canonical matching, which relies on the
// single-prefix invariant: blockPayloadKey (5) must stay the largest key and
// therefore the last map entry in deterministic order. A schema change must
// update this function and blockIdentityFields in block_encode_test.go together.
func appendBlockPrefix(out []byte, descriptor content.FileRevisionDescriptor, index uint64, length uint32) []byte {
	share := descriptor.ShareInstance()
	file := descriptor.FileID()
	revision := descriptor.FileRevision()
	out = append(out, cborSixPairMap, blockSchemaKey)
	out = appendCBORHead(out, cborMajorUint, SchemaVersion)
	out = append(out, blockShareKey)
	out = appendCBORBytes(out, share[:])
	out = append(out, blockFileKey)
	out = appendCBORBytes(out, file[:])
	out = append(out, blockRevisionKey)
	out = appendCBORBytes(out, revision[:])
	out = append(out, blockIndexKey)
	out = appendCBORHead(out, cborMajorUint, index)
	out = append(out, blockPayloadKey)
	return appendCBORHead(out, cborMajorByteString, uint64(length))
}

func appendCBORBytes(out, value []byte) []byte {
	out = appendCBORHead(out, cborMajorByteString, uint64(len(value)))
	return append(out, value...)
}

// appendCBORHead appends the shortest CBOR major-type head required by
// deterministic encoding.
func appendCBORHead(out []byte, major byte, value uint64) []byte {
	switch {
	case value <= cborInlineMax:
		return append(out, major|byte(value))
	case value <= math.MaxUint8:
		return append(out, major|cborAddUint8, byte(value))
	case value <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, major|cborAddUint16), uint16(value))
	case value <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(out, major|cborAddUint32), uint32(value))
	default:
		return binary.BigEndian.AppendUint64(append(out, major|cborAddUint64), value)
	}
}

func decodeMap(plaintext []byte, expectedFields int) (map[uint64]cbor.RawMessage, error) {
	if len(plaintext) == 0 {
		return nil, ErrInvalidRecord
	}
	var fields map[uint64]cbor.RawMessage
	if err := recordDecMode.Unmarshal(plaintext, &fields); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRecord, err)
	}
	if len(fields) != expectedFields {
		return nil, ErrInvalidRecord
	}
	for key := range expectedFields {
		if fields[uint64(key)] == nil {
			return nil, ErrInvalidRecord
		}
	}
	var decoded any
	if err := recordDecMode.Unmarshal(plaintext, &decoded); err != nil {
		return nil, ErrInvalidRecord
	}
	canonical, err := recordEncMode.Marshal(decoded)
	if err != nil || !bytes.Equal(canonical, plaintext) {
		return nil, ErrNonCanonicalObject
	}
	return fields, nil
}

func requireSchema(encoded cbor.RawMessage) error {
	value, err := decodeUint(encoded)
	if err != nil || value != SchemaVersion {
		return ErrInvalidRecord
	}
	return nil
}

func decodeShare(encoded cbor.RawMessage) (catalog.ShareInstance, error) {
	raw, err := decodeBytes(encoded)
	if err != nil {
		return catalog.ShareInstance{}, err
	}
	return catalog.ShareInstanceFromBytes(raw)
}

func decodeFile(encoded cbor.RawMessage) (catalog.FileID, error) {
	raw, err := decodeBytes(encoded)
	if err != nil {
		return catalog.FileID{}, err
	}
	return catalog.FileIDFromBytes(raw)
}

func decodeBytes(encoded cbor.RawMessage) ([]byte, error) {
	var value []byte
	if err := recordDecMode.Unmarshal(encoded, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func decodeUint(encoded cbor.RawMessage) (uint64, error) {
	var value uint64
	if err := recordDecMode.Unmarshal(encoded, &value); err != nil {
		return 0, err
	}
	return value, nil
}

func decodeModified(secondsCBOR, nanosCBOR, precisionCBOR cbor.RawMessage) (catalog.ModifiedTime, error) {
	nanos, err := decodeUint(nanosCBOR)
	if err != nil || nanos > math.MaxUint32 {
		return catalog.ModifiedTime{}, ErrInvalidRecord
	}
	precision, err := decodeUint(precisionCBOR)
	if err != nil || precision > math.MaxUint8 {
		return catalog.ModifiedTime{}, ErrInvalidRecord
	}
	if bytes.Equal(secondsCBOR, []byte{0xf6}) {
		if nanos != 0 || precision != 0 {
			return catalog.ModifiedTime{}, ErrInvalidRecord
		}
		return catalog.ModifiedTime{}, nil
	}
	var seconds int64
	if err := recordDecMode.Unmarshal(secondsCBOR, &seconds); err != nil {
		return catalog.ModifiedTime{}, ErrInvalidRecord
	}
	modified, err := catalog.NewModifiedTime(seconds, uint32(nanos), catalog.TimePrecision(precision))
	if err != nil {
		return catalog.ModifiedTime{}, errors.Join(ErrInvalidRecord, err)
	}
	return modified, nil
}
