package records

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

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

// blockIdentityFields holds keys 0 through 4 of a block record, which bind the
// payload to one block of one revision. encodeBlock adds the payload under
// key 5, and blockPrefix recognizes the same layout.
func blockIdentityFields(descriptor content.FileRevisionDescriptor, index uint64) map[uint64]any {
	return map[uint64]any{
		0: uint64(SchemaVersion),
		1: descriptor.ShareInstance().Bytes(),
		2: descriptor.FileID().Bytes(),
		3: descriptor.FileRevision().Bytes(),
		4: index,
	}
}

const blockPayloadKey = uint64(5)

func encodeBlock(record BlockRecord) ([]byte, error) {
	fields := blockIdentityFields(record.descriptor, record.index)
	fields[blockPayloadKey] = record.data
	return recordEncMode.Marshal(fields)
}

func decodeBlock(plaintext []byte, expected content.FileRevisionDescriptor, index uint64) (BlockRecord, error) {
	if data, ok := expectedBlockData(plaintext, expected, index); ok {
		return NewBlockRecord(expected, index, data)
	}
	return decodeBlockFields(plaintext, expected, index)
}

func decodeBlockFields(plaintext []byte, expected content.FileRevisionDescriptor, index uint64) (BlockRecord, error) {
	fields, err := decodeMap(plaintext, 6)
	if err != nil {
		return BlockRecord{}, err
	}
	if err := requireSchema(fields[0]); err != nil {
		return BlockRecord{}, err
	}
	share, err := decodeShare(fields[1])
	if err != nil || share != expected.ShareInstance() {
		return BlockRecord{}, ErrObjectIdentity
	}
	file, err := decodeFile(fields[2])
	if err != nil || file != expected.FileID() {
		return BlockRecord{}, ErrObjectIdentity
	}
	revisionBytes, err := decodeBytes(fields[3])
	if err != nil {
		return BlockRecord{}, ErrInvalidRecord
	}
	revision, err := content.FileRevisionFromBytes(revisionBytes)
	if err != nil || revision != expected.FileRevision() {
		return BlockRecord{}, ErrObjectIdentity
	}
	decodedIndex, err := decodeUint(fields[4])
	if err != nil || decodedIndex != index {
		return BlockRecord{}, ErrObjectIdentity
	}
	data, err := decodeBytes(fields[5])
	if err != nil {
		return BlockRecord{}, ErrInvalidRecord
	}
	return NewBlockRecord(expected, index, data)
}

// expectedBlockData accepts only the exact bytes encodeBlock produces for the
// expected identity, index and length, so it never widens what decodeBlock
// admits. The deterministic encoding is the identity fields followed by the
// payload as the last map value. Matching that prefix avoids decoding the
// payload twice and re-encoding it to prove canonical form. Anything else,
// including every rejection, takes the general path and keeps its error.
func expectedBlockData(plaintext []byte, expected content.FileRevisionDescriptor, index uint64) ([]byte, bool) {
	length, err := expected.Geometry().BlockPlainLength(index)
	if err != nil || length == 0 || uint64(len(plaintext)) <= uint64(length) {
		return nil, false
	}
	prefix, err := blockPrefix(expected, index, uint64(length))
	if err != nil || uint64(len(plaintext)) != uint64(len(prefix))+uint64(length) ||
		!bytes.Equal(plaintext[:len(prefix)], prefix) {
		return nil, false
	}
	return plaintext[len(prefix):], true
}

// blockPrefix is the deterministic encoding of a block record up to its
// payload bytes: the six-pair map head, keys 0 through 4 with their values,
// key 5 and the payload's byte-string head. Deterministic CBOR orders the
// single-byte integer keys numerically, so the payload is always last.
func blockPrefix(descriptor content.FileRevisionDescriptor, index, length uint64) ([]byte, error) {
	identity, err := recordEncMode.Marshal(blockIdentityFields(descriptor, index))
	const fivePairMap, sixPairMap = 0xa5, 0xa6
	if err != nil || len(identity) == 0 || identity[0] != fivePairMap {
		return nil, ErrInvalidRecord
	}
	identity[0] = sixPairMap
	return appendByteStringHead(append(identity, byte(blockPayloadKey)), length), nil
}

// appendByteStringHead appends the shortest CBOR major type 2 head, which
// deterministic encoding requires.
func appendByteStringHead(out []byte, length uint64) []byte {
	const byteString = 0x40
	switch {
	case length < 24:
		return append(out, byteString|byte(length))
	case length <= math.MaxUint8:
		return append(out, byteString|24, byte(length))
	case length <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, byteString|25), uint16(length))
	case length <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(out, byteString|26), uint32(length))
	default:
		return binary.BigEndian.AppendUint64(append(out, byteString|27), length)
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
