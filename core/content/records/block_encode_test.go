package records

import (
	"bytes"
	"fmt"
	"math"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

func blockIdentityFields(descriptor content.FileRevisionDescriptor, index uint64) map[uint64]any {
	return map[uint64]any{
		blockSchemaKey:   uint64(SchemaVersion),
		blockShareKey:    descriptor.ShareInstance().Bytes(),
		blockFileKey:     descriptor.FileID().Bytes(),
		blockRevisionKey: descriptor.FileRevision().Bytes(),
		blockIndexKey:    index,
	}
}

func encodeBlockGeneral(record BlockRecord) ([]byte, error) {
	fields := blockIdentityFields(record.descriptor, record.index)
	fields[blockPayloadKey] = record.data
	return recordEncMode.Marshal(fields)
}

func TestBlockEncodeMatchesGeneralEncoderAtEveryHeadWidth(t *testing.T) {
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
				length, err := descriptor.Geometry().BlockPlainLength(index)
				if err != nil {
					t.Fatal(err)
				}
				data := make([]byte, length)
				for offset := range data {
					data[offset] = byte(offset*13 + int(index))
				}
				record, err := NewBlockRecord(descriptor, index, data)
				if err != nil {
					t.Fatal(err)
				}
				got, err := (Encoder{}).EncodeBlock(record)
				if err != nil {
					t.Fatal(err)
				}
				want, err := encodeBlockGeneral(record)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("encoded block (%d bytes) differs from general CBOR encoder (%d bytes)", len(got), len(want))
				}
			})
		}
	}
}

func TestBlockEncodeMatchesGeneralEncoderAtEveryIndexWidth(t *testing.T) {
	indices := []uint64{
		0, 1, 23, 24,
		math.MaxUint8, math.MaxUint8 + 1,
		math.MaxUint16, math.MaxUint16 + 1,
		math.MaxUint32, uint64(math.MaxUint32) + 1,
		math.MaxUint64,
	}
	descriptor := blockDescriptor(t, catalog.MinChunkSize, catalog.MinChunkSize)
	payload := []byte("index-width-boundary")
	for _, index := range indices {
		t.Run(fmt.Sprintf("index=%d", index), func(t *testing.T) {
			record := BlockRecord{descriptor: descriptor, index: index, data: payload}
			got, err := encodeBlock(record)
			if err != nil {
				t.Fatal(err)
			}
			want, err := encodeBlockGeneral(record)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("index %d: got %x, want %x", index, got, want)
			}
		})
	}
}

func FuzzBlockEncodeMatchesGeneralEncoder(f *testing.F) {
	f.Add([]byte{1, 2, 3, 4}, uint64(0), []byte("hello"))
	f.Add([]byte{9, 8, 7, 6}, uint64(24), bytes.Repeat([]byte{0xab}, 256))
	f.Add([]byte{5, 4, 3, 2}, uint64(math.MaxUint32)+7, bytes.Repeat([]byte{0xcd}, 70_000))
	f.Fuzz(func(t *testing.T, idSeed []byte, index uint64, payload []byte) {
		if len(payload) == 0 || len(payload) > catalog.MaxChunkSize {
			return
		}
		var share catalog.ShareInstance
		var file catalog.FileID
		var revision content.FileRevision
		for i := range share {
			var b byte
			if len(idSeed) > 0 {
				b = idSeed[i%len(idSeed)]
			}
			share[i] = b ^ byte(i+1)
			file[i] = b ^ byte(i+17)
			revision[i] = b ^ byte(i+33)
		}
		geometry, err := content.NewFileGeometry(uint64(len(payload)), catalog.MaxChunkSize)
		if err != nil {
			t.Fatal(err)
		}
		descriptor, err := content.NewFileRevisionDescriptor(share, file, revision, geometry, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		record := BlockRecord{descriptor: descriptor, index: index, data: payload}
		got, err := encodeBlock(record)
		if err != nil {
			t.Fatal(err)
		}
		want, err := encodeBlockGeneral(record)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("encodeBlock diverged from general CBOR encoder (index=%d, len=%d)", index, len(payload))
		}
	})
}
