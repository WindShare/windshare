package records

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

func blockDescriptor(t testing.TB, size uint64, chunkSize uint32) content.FileRevisionDescriptor {
	t.Helper()
	geometry, err := content.NewFileGeometry(size, chunkSize)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := content.NewFileRevisionDescriptor(
		fixedRecordID[catalog.ShareInstance](1), fixedRecordID[catalog.FileID](2),
		fixedRecordID[content.FileRevision](3), geometry, catalog.ModifiedTime{},
	)
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func encodedBlock(t testing.TB, descriptor content.FileRevisionDescriptor, index uint64) ([]byte, []byte) {
	t.Helper()
	length, err := descriptor.Geometry().BlockPlainLength(index)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, length)
	for offset := range data {
		data[offset] = byte(offset*7 + int(index))
	}
	record, err := NewBlockRecord(descriptor, index, data)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := (Encoder{}).EncodeBlock(record)
	if err != nil {
		t.Fatal(err)
	}
	return encoded, data
}

func blockWithNonMinimalHead(t testing.TB, descriptor content.FileRevisionDescriptor, index uint64, data []byte) []byte {
	t.Helper()
	// RawMessage preserves the oversized length head while the encoder keeps
	// every other field canonical, regardless of the original head width.
	const byteString32, byteString64 = 0x5a, 0x5b
	var head []byte
	if len(data) <= math.MaxUint16 {
		head = binary.BigEndian.AppendUint32([]byte{byteString32}, uint32(len(data)))
	} else {
		head = binary.BigEndian.AppendUint64([]byte{byteString64}, uint64(len(data)))
	}
	fields := blockIdentityFields(descriptor, index)
	fields[blockPayloadKey] = cbor.RawMessage(append(head, data...))
	encoded, err := recordEncMode.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeBlockGeneral(encoded, descriptor, index); !errors.Is(err, ErrNonCanonicalObject) {
		t.Fatalf("non-minimal head for %d bytes: got %v, want ErrNonCanonicalObject", len(data), err)
	}
	return encoded
}

func checkDecodedBlock(t *testing.T, path string, record BlockRecord, err error, index uint64, data []byte) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s block %d: %v", path, index, err)
	}
	if record.LocalBlockIndex() != index || record.DataLength() != len(data) {
		t.Fatalf("%s: got block %d (%d bytes), want block %d (%d bytes)",
			path, record.LocalBlockIndex(), record.DataLength(), index, len(data))
	}
	for offset, got := range record.Data() {
		if got != data[offset] {
			t.Fatalf("%s block %d (%d bytes): first mismatch at byte %d, got %#x, want %#x",
				path, index, len(data), offset, got, data[offset])
		}
	}
}

// The prefix match must recognize every encoder output, across each reachable
// byte-string head width and for a short final block.
func TestBlockDecodeRecognizesEncoderOutputAtEveryHeadWidth(t *testing.T) {
	cases := []struct {
		size  uint64
		chunk uint32
	}{
		{1, catalog.MinChunkSize}, {23, catalog.MinChunkSize}, {24, catalog.MinChunkSize},
		{255, catalog.MinChunkSize}, {256, catalog.MinChunkSize},
		{65_535, catalog.MaxChunkSize}, {65_536, catalog.MaxChunkSize},
		{catalog.DefaultChunkSize, catalog.DefaultChunkSize}, {catalog.MaxChunkSize, catalog.MaxChunkSize},
		{2*catalog.MinChunkSize + 512, catalog.MinChunkSize},
	}
	for _, test := range cases {
		descriptor := blockDescriptor(t, test.size, test.chunk)
		for index := range descriptor.Geometry().BlockCount() {
			t.Run(fmt.Sprintf("size=%d/block=%d", test.size, index), func(t *testing.T) {
				encoded, data := encodedBlock(t, descriptor, index)
				payload, ok := matchCanonicalBlockPayload(encoded, descriptor, index)
				if !ok || !bytes.Equal(payload, data) {
					t.Fatalf("encoder output missed the canonical prefix match (ok=%v)", ok)
				}
				record, err := decodeBlock(encoded, descriptor, index)
				checkDecodedBlock(t, "decode", record, err, index, data)
				general, generalErr := decodeBlockGeneral(encoded, descriptor, index)
				checkDecodedBlock(t, "general decode", general, generalErr, index, data)
				// The record must own its bytes rather than alias the plaintext.
				clear(encoded)
				if !bytes.Equal(record.Data(), data) {
					t.Fatal("decoded block aliases the plaintext buffer")
				}
			})
		}
	}
}

// Every input outside the exact expected encoding must reach the general
// decoder and keep its classification.
func TestBlockDecodeFallbackKeepsGeneralDecision(t *testing.T) {
	descriptor := blockDescriptor(t, 2*catalog.MinChunkSize+300, catalog.MinChunkSize)
	valid, data := encodedBlock(t, descriptor, 2)
	prefix := appendBlockPrefix(nil, descriptor, 2, uint32(len(data)))
	if !bytes.HasPrefix(valid, prefix) {
		t.Fatalf("prefix = %x not a prefix of encoded block", prefix)
	}
	type candidate struct {
		name  string
		bytes []byte
		index uint64
	}
	candidates := []candidate{
		{"truncated", valid[:len(valid)-1], 2},
		{"extended", append(bytes.Clone(valid), 0), 2},
		{"wrong index", valid, 1},
		{"index past the file", valid, 3},
		{"empty", nil, 2},
		{"payload only", valid[len(prefix):], 2},
		{"non-minimal payload head", blockWithNonMinimalHead(t, descriptor, 2, data), 2},
	}
	for position := range len(prefix) {
		for _, flip := range []byte{0x01, 0x20, 0x80} {
			mutated := bytes.Clone(valid)
			mutated[position] ^= flip
			candidates = append(candidates, candidate{fmt.Sprintf("byte %d xor %#x", position, flip), mutated, 2})
		}
	}
	for _, test := range candidates {
		checkBlockDecision(t, test.name, test.bytes, descriptor, test.index)
	}
}

func checkBlockDecision(t *testing.T, name string, plaintext []byte, descriptor content.FileRevisionDescriptor, index uint64) {
	t.Helper()
	got, gotErr := decodeBlock(plaintext, descriptor, index)
	want, wantErr := decodeBlockGeneral(plaintext, descriptor, index)
	if (gotErr == nil) != (wantErr == nil) {
		t.Fatalf("%s: err = %v, general path err = %v", name, gotErr, wantErr)
	}
	if gotErr != nil {
		for _, sentinel := range []error{ErrInvalidRecord, ErrObjectIdentity, ErrNonCanonicalObject, content.ErrBlockOutOfRange} {
			if errors.Is(gotErr, sentinel) != errors.Is(wantErr, sentinel) {
				t.Fatalf("%s: err = %v, general path err = %v", name, gotErr, wantErr)
			}
		}
		return
	}
	if got.Descriptor() != want.Descriptor() || got.LocalBlockIndex() != want.LocalBlockIndex() || !bytes.Equal(got.Data(), want.Data()) {
		t.Fatalf("%s: accepted a different block than the general path", name)
	}
}

// Arbitrary plaintext must reach the same decision on the prefix path and the
// general decoder: accept or reject, every error classification, and data.
func FuzzBlockDecodeMatchesGeneralDecoder(f *testing.F) {
	shapes := []struct {
		size  uint64
		chunk uint32
		index uint64
	}{
		{1, catalog.MinChunkSize, 0},
		{23, catalog.MinChunkSize, 0},
		{24, catalog.MinChunkSize, 0},
		{255, catalog.MinChunkSize, 0},
		{256, catalog.MinChunkSize, 0},
		{65_536, catalog.MaxChunkSize, 0},
		{2*catalog.MinChunkSize + 300, catalog.MinChunkSize, 2},
	}
	descriptors := make([]content.FileRevisionDescriptor, len(shapes))
	for i, shape := range shapes {
		descriptor := blockDescriptor(f, shape.size, shape.chunk)
		descriptors[i] = descriptor
		encoded, data := encodedBlock(f, descriptor, shape.index)
		f.Add(uint8(i), shape.index, encoded)
		f.Add(uint8(i), shape.index, encoded[:len(encoded)-1])
		f.Add(uint8(i), shape.index+1, encoded)
		f.Add(uint8(i), shape.index, blockWithNonMinimalHead(f, descriptor, shape.index, data))
	}
	f.Add(uint8(0), uint64(0), []byte(nil))
	f.Fuzz(func(t *testing.T, shape uint8, index uint64, plaintext []byte) {
		descriptor := descriptors[int(shape)%len(descriptors)]
		checkBlockDecision(t, "fuzz", plaintext, descriptor, index)
	})
}
