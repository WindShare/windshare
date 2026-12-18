package records

import (
	"bytes"
	"fmt"
	"math"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

// maxFuzzEncodePayloadBytes bounds fuzz payloads at about 70,000 bytes.
const maxFuzzEncodePayloadBytes = 70_000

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
		(catalog.MaxFileSize - 1) / catalog.MinChunkSize,
	}
	payload := []byte("index-width-boundary")
	for _, index := range indices {
		t.Run(fmt.Sprintf("index=%d", index), func(t *testing.T) {
			// A short final block makes even multi-terabyte offsets valid at constant cost.
			size := index*catalog.MinChunkSize + uint64(len(payload))
			descriptor := blockDescriptor(t, size, catalog.MinChunkSize)
			record, err := NewBlockRecord(descriptor, index, payload)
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
				t.Fatalf("index %d: got %x, want %x", index, got, want)
			}
			decoder := Decoder{ShareInstance: descriptor.ShareInstance()}
			decoded, err := decoder.DecodeBlock(descriptor, index, got)
			checkDecodedBlock(t, "DecodeBlock", decoded, err, index, payload)
		})
	}
}

func fuzzBlockIdentity[T ~[catalog.IdentityBytes]byte](start byte, seed []byte) T {
	var id T
	for i := range id {
		id[i] = start + byte(i)
		if len(seed) > 0 {
			id[i] ^= seed[i%len(seed)]
		}
	}
	// A seed matching the mask must still reach the encoder with a valid descriptor.
	if id == (T{}) {
		id[0] = start
	}
	return id
}

func FuzzBlockEncodeMatchesGeneralEncoder(f *testing.F) {
	const (
		shareStart    = 1
		fileStart     = shareStart + catalog.IdentityBytes
		revisionStart = fileStart + catalog.IdentityBytes
	)
	f.Add([]byte{1, 2, 3, 4}, uint64(0), []byte("hello"))
	f.Add([]byte{9, 8, 7, 6}, uint64(24), bytes.Repeat([]byte{0xab}, 256))
	f.Add([]byte{5, 4, 3, 2}, uint64(math.MaxUint32)+7, bytes.Repeat([]byte{0xcd}, maxFuzzEncodePayloadBytes))
	for _, start := range []byte{shareStart, fileStart, revisionStart} {
		mask := fuzzBlockIdentity[[catalog.IdentityBytes]byte](start, nil)
		f.Add(mask[:], uint64(0), []byte{42})
	}
	f.Fuzz(func(t *testing.T, idSeed []byte, index uint64, payload []byte) {
		// Cap payloads well below MaxChunkSize so fuzzing keeps its throughput.
		// 70,000 bytes exceeds 65,535, so every reachable byte-string head width
		// (1, 2, 3 and 5 bytes) is still exercised; 1 MiB and 4 MiB blocks are
		// also covered by the deterministic head-width test above.
		if len(payload) == 0 || len(payload) > maxFuzzEncodePayloadBytes {
			return
		}
		share := fuzzBlockIdentity[catalog.ShareInstance](shareStart, idSeed)
		file := fuzzBlockIdentity[catalog.FileID](fileStart, idSeed)
		revision := fuzzBlockIdentity[content.FileRevision](revisionStart, idSeed)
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

// The widest prefix (longest index and payload heads) must still fit the stack
// buffer, so prefix formatting never allocates on the heap in practice.
func TestBlockPrefixFitsStackBufferAtWorstCase(t *testing.T) {
	descriptor := blockDescriptor(t, catalog.MinChunkSize, catalog.MinChunkSize)
	prefix := appendBlockPrefix(nil, descriptor, math.MaxUint64, math.MaxUint32)
	if len(prefix) > maxBlockPrefixBytes {
		t.Fatalf("worst-case prefix has %d bytes, stack buffer holds %d", len(prefix), maxBlockPrefixBytes)
	}
	record := BlockRecord{descriptor: descriptor, index: math.MaxUint64, data: []byte("worst-case-index")}
	got, err := encodeBlock(record)
	if err != nil {
		t.Fatal(err)
	}
	want, err := encodeBlockGeneral(record)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("worst-case index: got %x, want %x", got, want)
	}
}

// Encoded objects are immutable payloads held by the sender cache, so neither
// the record nor a later encoding may share bytes with a returned object.
func TestEncodedBlockDoesNotAliasRecordOrLaterEncodings(t *testing.T) {
	data := []byte("cached block payload")
	descriptor := blockDescriptor(t, uint64(len(data)), catalog.MinChunkSize)
	record, err := NewBlockRecord(descriptor, 0, data)
	if err != nil {
		t.Fatal(err)
	}
	first, err := (Encoder{}).EncodeBlock(record)
	if err != nil {
		t.Fatal(err)
	}
	original := bytes.Clone(first)
	second, err := (Encoder{}).EncodeBlock(record)
	if err != nil {
		t.Fatal(err)
	}
	for i := range first {
		first[i] ^= 0xff
	}
	if !bytes.Equal(record.Data(), data) {
		t.Fatal("mutating the encoded block changed record.Data()")
	}
	if !bytes.Equal(second, original) {
		t.Fatal("mutating the first encoding changed the second")
	}
}
