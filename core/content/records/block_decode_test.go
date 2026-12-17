package records

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

func blockDescriptor(t *testing.T, size uint64, chunkSize uint32) content.FileRevisionDescriptor {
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

func encodedBlock(t *testing.T, descriptor content.FileRevisionDescriptor, index uint64) ([]byte, []byte) {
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
				payload, ok := expectedBlockData(encoded, descriptor, index)
				if !ok || !bytes.Equal(payload, data) {
					t.Fatalf("encoder output missed the canonical prefix match (ok=%v)", ok)
				}
				record, err := decodeBlock(encoded, descriptor, index)
				if err != nil || !bytes.Equal(record.Data(), data) || record.LocalBlockIndex() != index {
					t.Fatalf("decode = %v, %v", record, err)
				}
				general, generalErr := decodeBlockFields(encoded, descriptor, index)
				if generalErr != nil || !bytes.Equal(general.Data(), data) || general.LocalBlockIndex() != index {
					t.Fatalf("general decode = %v, %v", general, generalErr)
				}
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
	valid, _ := encodedBlock(t, descriptor, 2)
	prefix, err := blockPrefix(descriptor, 2, 300)
	if err != nil || !bytes.HasPrefix(valid, prefix) {
		t.Fatalf("prefix = %x, err = %v", prefix, err)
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
	}
	// A non-minimal head for the same payload is valid CBOR but not canonical.
	widened := append(bytes.Clone(valid[:len(prefix)-3]), 0x5a, 0, 0, 0x01, 0x2c)
	nonMinimalHead := candidate{"non-minimal payload head", append(widened, valid[len(prefix):]...), 2}
	candidates = append(candidates, nonMinimalHead)
	for position := range len(prefix) {
		for _, flip := range []byte{0x01, 0x20, 0x80} {
			mutated := bytes.Clone(valid)
			mutated[position] ^= flip
			candidates = append(candidates, candidate{fmt.Sprintf("byte %d xor %#x", position, flip), mutated, 2})
		}
	}
	sentinels := []error{ErrInvalidRecord, ErrObjectIdentity, ErrNonCanonicalObject}
	for _, test := range candidates {
		got, gotErr := decodeBlock(test.bytes, descriptor, test.index)
		want, wantErr := decodeBlockFields(test.bytes, descriptor, test.index)
		if (gotErr == nil) != (wantErr == nil) {
			t.Fatalf("%s: err = %v, general path err = %v", test.name, gotErr, wantErr)
		}
		for _, sentinel := range sentinels {
			if errors.Is(gotErr, sentinel) != errors.Is(wantErr, sentinel) {
				t.Fatalf("%s: err = %v, general path err = %v", test.name, gotErr, wantErr)
			}
		}
		if gotErr == nil && (!bytes.Equal(got.Data(), want.Data()) || got.LocalBlockIndex() != want.LocalBlockIndex()) {
			t.Fatalf("%s: accepted a different block than the general path", test.name)
		}
	}
	if _, err := decodeBlock(nonMinimalHead.bytes, descriptor, nonMinimalHead.index); !errors.Is(err, ErrNonCanonicalObject) {
		t.Fatalf("non-minimal payload head err = %v", err)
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
		geometry, err := content.NewFileGeometry(shape.size, shape.chunk)
		if err != nil {
			f.Fatal(err)
		}
		descriptor, err := content.NewFileRevisionDescriptor(
			fixedRecordID[catalog.ShareInstance](1), fixedRecordID[catalog.FileID](2),
			fixedRecordID[content.FileRevision](3), geometry, catalog.ModifiedTime{},
		)
		if err != nil {
			f.Fatal(err)
		}
		descriptors[i] = descriptor
		length, err := descriptor.Geometry().BlockPlainLength(shape.index)
		if err != nil {
			f.Fatal(err)
		}
		record, err := NewBlockRecord(descriptor, shape.index, make([]byte, length))
		if err != nil {
			f.Fatal(err)
		}
		encoded, err := (Encoder{}).EncodeBlock(record)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(uint8(i), shape.index, encoded)
		f.Add(uint8(i), shape.index, encoded[:len(encoded)-1])
		f.Add(uint8(i), shape.index+1, encoded)
		if len(encoded) > int(length) {
			widened := append(bytes.Clone(encoded[:len(encoded)-int(length)-3]), 0x5a, 0, 0)
			f.Add(uint8(i), shape.index, append(widened, encoded[len(encoded)-int(length):]...))
		}
	}
	f.Add(uint8(0), uint64(0), []byte(nil))
	sentinels := []error{ErrInvalidRecord, ErrObjectIdentity, ErrNonCanonicalObject, ErrObjectTooLarge}
	f.Fuzz(func(t *testing.T, shape uint8, index uint64, plaintext []byte) {
		descriptor := descriptors[int(shape)%len(descriptors)]
		got, gotErr := decodeBlock(plaintext, descriptor, index)
		want, wantErr := decodeBlockFields(plaintext, descriptor, index)
		if (gotErr == nil) != (wantErr == nil) {
			t.Fatalf("err = %v, general path err = %v", gotErr, wantErr)
		}
		for _, sentinel := range sentinels {
			if errors.Is(gotErr, sentinel) != errors.Is(wantErr, sentinel) {
				t.Fatalf("err = %v, general path err = %v", gotErr, wantErr)
			}
		}
		if gotErr != nil {
			return
		}
		if !bytes.Equal(got.Data(), want.Data()) || got.LocalBlockIndex() != want.LocalBlockIndex() ||
			got.Descriptor() != want.Descriptor() {
			t.Fatal("prefix path accepted a different block than the general path")
		}
	})
}
