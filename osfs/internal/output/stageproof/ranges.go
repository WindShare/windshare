package stageproof

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"

	"github.com/windshare/windshare/core/content"
)

const proofReadBuffer = 128 << 10

type rangeDigest struct {
	sum hash.Hash
	end uint64
}

// Only providers with volatile IDs maintain running digests. Checkpoints can
// extend several disjoint runs without rescanning the tail across a hole.
// An overlapping rewrite invalidates just the affected digest.
func (w *Witness) Wrote(offset uint64, data []byte) {
	if w.runs == nil {
		return
	}
	end := offset + uint64(len(data))
	for start, run := range w.runs {
		switch {
		case offset == run.end:
			_, _ = run.sum.Write(data)
			run.end = end
		case offset < run.end && end > start:
			delete(w.runs, start)
		}
	}
}

func (w *Witness) coverage(ctx context.Context, reader io.ReaderAt, ranges []content.Range) (Proof, error) {
	h := sha256.New()
	var buf []byte
	next := make(map[uint64]*rangeDigest, len(ranges))
	for _, r := range ranges {
		if r.End <= r.Offset {
			return "", content.ErrNonCanonicalRange
		}
		var bounds [16]byte
		binary.BigEndian.PutUint64(bounds[:8], r.Offset)
		binary.BigEndian.PutUint64(bounds[8:], r.End)
		_, _ = h.Write(bounds[:])
		run := w.runs[r.Offset]
		if run == nil || run.end > r.End {
			run = &rangeDigest{sum: sha256.New(), end: r.Offset}
		}
		next[r.Offset] = run
		for run.end < r.End {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if buf == nil {
				buf = make([]byte, proofReadBuffer)
			}
			block := buf[:min(uint64(len(buf)), r.End-run.end)]
			n, err := reader.ReadAt(block, int64(run.end))
			if err != nil {
				return "", err
			}
			if n != len(block) {
				return "", io.ErrUnexpectedEOF
			}
			_, _ = run.sum.Write(block)
			run.end += uint64(n)
		}
		_, _ = h.Write(run.sum.Sum(nil))
	}
	w.runs = next
	return Proof(coverageProofPrefix + hex.EncodeToString(h.Sum(nil))), nil
}
