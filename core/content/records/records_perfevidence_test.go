package records

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

var fileLocalBlockSizes = [...]uint32{
	catalog.MinChunkSize,
	64 << 10,
	catalog.DefaultChunkSize,
	catalog.MaxChunkSize,
}

func benchmarkRecordsIdentity[T ~[catalog.IdentityBytes]byte](seed byte) T {
	var identity T
	for index := range identity {
		identity[index] = seed + byte(index)
	}
	return identity
}

type benchmarkBlock struct {
	source     []byte
	descriptor content.FileRevisionDescriptor
	encoder    Encoder
	decoder    Decoder
}

func prepareBenchmarkBlock(b *testing.B, blockBytes uint32) benchmarkBlock {
	b.Helper()
	share := benchmarkRecordsIdentity[catalog.ShareInstance](11)
	file := benchmarkRecordsIdentity[catalog.FileID](29)
	revision := benchmarkRecordsIdentity[content.FileRevision](47)
	geometry, err := content.NewFileGeometry(uint64(blockBytes), blockBytes)
	if err != nil {
		b.Fatal(err)
	}
	descriptor, err := content.NewFileRevisionDescriptor(share, file, revision, geometry, catalog.ModifiedTime{})
	if err != nil {
		b.Fatal(err)
	}
	return benchmarkBlock{
		source:     bytes.Repeat([]byte{0xa5}, int(blockBytes)),
		descriptor: descriptor,
		decoder:    Decoder{ShareInstance: share},
	}
}

// A memory source stands in for ReadBlockInto so the codec measurement
// includes one fill of the final object and no filesystem or transport cost.
func (fixture benchmarkBlock) prepareAndFill(b *testing.B) []byte {
	object, slot, err := fixture.encoder.PrepareBlockBuffer(fixture.descriptor, 0)
	if err != nil {
		b.Fatal(err)
	}
	if len(slot) != len(fixture.source) {
		b.Fatal("prepared block length differs from source")
	}
	copy(slot, fixture.source)
	return object
}

func BenchmarkFileLocalBlock(b *testing.B) {
	for _, blockBytes := range fileLocalBlockSizes {
		b.Run(fmt.Sprintf("block_bytes=%07d", blockBytes), func(b *testing.B) {
			fixture := prepareBenchmarkBlock(b, blockBytes)
			b.ReportAllocs()
			b.SetBytes(int64(blockBytes))
			var recordBytes int
			b.ResetTimer()
			for b.Loop() {
				object := fixture.prepareAndFill(b)
				recordBytes = len(object)
				opened, err := fixture.decoder.DecodeBlockOwned(fixture.descriptor, 0, object)
				if err != nil {
					b.Fatal(err)
				}
				checkBenchmarkBlock(b, opened, fixture.descriptor, blockBytes)
			}
			b.ReportMetric(float64(recordBytes), "record-bytes/op")
			b.ReportMetric(float64(recordBytes-int(blockBytes)), "record-overhead-bytes/op")
			b.ReportMetric(1, "file-local-blocks/op")
		})
	}
}

// A reusable input exercises the defensive-copy API. The production path
// needs a fresh object per iteration and is covered by BenchmarkFileLocalBlock.
func BenchmarkDecodeBlockCopy(b *testing.B) {
	for _, blockBytes := range fileLocalBlockSizes {
		b.Run(fmt.Sprintf("block_bytes=%07d", blockBytes), func(b *testing.B) {
			fixture := prepareBenchmarkBlock(b, blockBytes)
			encoded := fixture.prepareAndFill(b)
			b.ReportAllocs()
			b.SetBytes(int64(blockBytes))
			for b.Loop() {
				opened, err := fixture.decoder.DecodeBlock(fixture.descriptor, 0, encoded)
				if err != nil {
					b.Fatal(err)
				}
				checkBenchmarkBlock(b, opened, fixture.descriptor, blockBytes)
			}
		})
	}
}

func BenchmarkPrepareAndFillBlock(b *testing.B) {
	for _, blockBytes := range fileLocalBlockSizes {
		b.Run(fmt.Sprintf("block_bytes=%07d", blockBytes), func(b *testing.B) {
			fixture := prepareBenchmarkBlock(b, blockBytes)
			b.ReportAllocs()
			b.SetBytes(int64(blockBytes))
			for b.Loop() {
				encoded := fixture.prepareAndFill(b)
				if len(encoded) <= int(blockBytes) {
					b.Fatal("encoded block missing header")
				}
			}
		})
	}
}

func checkBenchmarkBlock(b *testing.B, opened BlockRecord, descriptor content.FileRevisionDescriptor, blockBytes uint32) {
	b.Helper()
	if opened.Descriptor() != descriptor || opened.LocalBlockIndex() != 0 || opened.DataLength() != int(blockBytes) {
		b.Fatal("file-local block identity changed during open")
	}
}
