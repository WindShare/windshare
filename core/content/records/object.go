package records

import (
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

// Encoder produces immutable payloads that a session can frame for any
// recipient. Live lease validation stays with the sender service.
type Encoder struct{}

func (Encoder) EncodeRevision(descriptor content.FileRevisionDescriptor) ([]byte, error) {
	if descriptor.ShareInstance().IsZero() || descriptor.FileID().IsZero() || descriptor.FileRevision().IsZero() {
		return nil, ErrInvalidRecord
	}
	return encodeRevision(descriptor)
}

func (Encoder) EncodeBlock(record BlockRecord) ([]byte, error) {
	if err := validateBlockRecord(record.descriptor, record.index, len(record.data)); err != nil {
		return nil, err
	}
	return encodeBlock(record)
}

// PrepareBlockBuffer allocates a single buffer sized for the canonical CBOR
// block record of (descriptor, index) with its deterministic prefix already
// populated. Callers fill payload with the block plaintext and then treat
// object as the complete encoded block record.
func (Encoder) PrepareBlockBuffer(descriptor content.FileRevisionDescriptor, index uint64) (object []byte, payload []byte, err error) {
	return prepareBlockBuffer(descriptor, index)
}

// Decoder interprets payloads delivered by the authenticated operation. The
// request and lease still determine which identities and sizes are admissible.
type Decoder struct {
	ShareInstance catalog.ShareInstance
}

func (d Decoder) DecodeRevision(file catalog.FileID, chunkSize uint32, payload []byte) (content.FileRevisionDescriptor, error) {
	if len(payload) > MaxRevisionPayloadBytes {
		return content.FileRevisionDescriptor{}, ErrObjectTooLarge
	}
	return decodeRevision(payload, d.ShareInstance, file, chunkSize)
}

func (d Decoder) DecodeBlock(descriptor content.FileRevisionDescriptor, index uint64, payload []byte) (BlockRecord, error) {
	if err := d.validateBlockObject(descriptor, payload); err != nil {
		return BlockRecord{}, err
	}
	return decodeBlock(payload, descriptor, index)
}

// DecodeBlockOwned decodes a block record while taking ownership of payload so
// canonical records avoid copying the block plaintext. Callers must not retain
// or mutate payload after calling DecodeBlockOwned.
func (d Decoder) DecodeBlockOwned(descriptor content.FileRevisionDescriptor, index uint64, payload []byte) (BlockRecord, error) {
	if err := d.validateBlockObject(descriptor, payload); err != nil {
		return BlockRecord{}, err
	}
	if data, ok := matchCanonicalBlockPayload(payload, descriptor, index); ok {
		return newOwnedBlockRecord(descriptor, index, data)
	}
	return decodeBlockGeneral(payload, descriptor, index)
}

func (d Decoder) validateBlockObject(descriptor content.FileRevisionDescriptor, payload []byte) error {
	if descriptor.ShareInstance() != d.ShareInstance {
		return ErrObjectIdentity
	}
	if len(payload) > MaxBlockRecordObjectBytes {
		return ErrObjectTooLarge
	}
	return nil
}
