package records

import (
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

const (
	RevisionSchemaVersion     = 2
	SchemaVersion             = 1
	MaxRevisionPayloadBytes   = 16 << 10
	MaxBlockRecordObjectBytes = (4 << 20) + 512
)

var (
	ErrInvalidRecord      = errors.New("content record is invalid")
	ErrObjectTooLarge     = errors.New("content record exceeds its limit")
	ErrObjectIdentity     = errors.New("content record has the wrong identity")
	ErrNonCanonicalObject = errors.New("content record is not canonical CBOR")
)

type RecordID [catalog.IdentityBytes]byte

func RecordIDFromObject(object []byte) RecordID {
	digest := sha256.Sum256(object)
	var id RecordID
	copy(id[:], digest[:len(id)])
	return id
}

func RecordIDFromBytes(raw []byte) (RecordID, error) {
	var id RecordID
	if len(raw) != len(id) {
		return id, fmt.Errorf("%w: record ID has %d bytes", ErrInvalidRecord, len(raw))
	}
	copy(id[:], raw)
	return id, nil
}

func (id RecordID) Bytes() []byte { return append([]byte(nil), id[:]...) }
func (id RecordID) IsZero() bool  { return id == RecordID{} }

// BlockRecord owns plaintext from exactly one file-local block. Its identity is
// semantic; RecordID commits to its canonical encoded payload.
type BlockRecord struct {
	descriptor content.FileRevisionDescriptor
	index      uint64
	data       []byte
}

func validateBlockRecord(descriptor content.FileRevisionDescriptor, index uint64, dataLen int) error {
	if descriptor.ShareInstance().IsZero() || descriptor.FileID().IsZero() || descriptor.FileRevision().IsZero() {
		return ErrInvalidRecord
	}
	expected, err := descriptor.Geometry().BlockPlainLength(index)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRecord, err)
	}
	if uint64(dataLen) != uint64(expected) {
		return fmt.Errorf("%w: block %d has %d bytes, expected %d", ErrInvalidRecord, index, dataLen, expected)
	}
	return nil
}

func NewBlockRecord(descriptor content.FileRevisionDescriptor, index uint64, data []byte) (BlockRecord, error) {
	if err := validateBlockRecord(descriptor, index, len(data)); err != nil {
		return BlockRecord{}, err
	}
	return BlockRecord{descriptor: descriptor, index: index, data: append([]byte(nil), data...)}, nil
}

func newOwnedBlockRecord(descriptor content.FileRevisionDescriptor, index uint64, data []byte) (BlockRecord, error) {
	if err := validateBlockRecord(descriptor, index, len(data)); err != nil {
		return BlockRecord{}, err
	}
	return BlockRecord{descriptor: descriptor, index: index, data: data[:len(data):len(data)]}, nil
}

func (r BlockRecord) Descriptor() content.FileRevisionDescriptor { return r.descriptor }
func (r BlockRecord) LocalBlockIndex() uint64                    { return r.index }
func (r BlockRecord) DataLength() int                            { return len(r.data) }
func (r BlockRecord) Data() []byte                               { return append([]byte(nil), r.data...) }

// TakeData transfers ownership of the block's plaintext bytes to the caller and
// empties the receiver's reference. A consumed receiver is no longer a valid
// block record and must not be passed to EncodeBlock. Callers must not mutate
// the returned slice if this BlockRecord value was copied and shared with
// another owner.
func (r *BlockRecord) TakeData() []byte {
	if r == nil {
		return nil
	}
	data := r.data
	r.data = nil
	return data
}
