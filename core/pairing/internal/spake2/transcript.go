// Package spake2 implements the curve-independent SHA-256 key confirmation
// step of RFC 9382. The pairing protocol owns point validation and role choice.
package spake2

import (
	"encoding/binary"
	"errors"
)

const (
	lengthBytes = 8
	// Both edwards25519 and the P-256 reference vectors use a 32-byte w.
	scalarBytes = 32
)

var ErrTranscript = errors.New("spake2: invalid transcript")

type Party struct {
	Identity    []byte
	PublicPoint []byte
}

type Transcript struct{ singleUse[[]byte] }

// NewTranscript takes already validated, encoded points. Only w is a
// big-endian scalar, even for groups with little-endian point encodings.
func NewTranscript(a, b Party, sharedPoint, wBigEndian []byte) (*Transcript, error) {
	pointBytes := len(sharedPoint)
	if pointBytes == 0 || len(a.PublicPoint) != pointBytes || len(b.PublicPoint) != pointBytes || len(wBigEndian) != scalarBytes {
		return nil, ErrTranscript
	}

	fields := [...][]byte{a.Identity, b.Identity, a.PublicPoint, b.PublicPoint, sharedPoint, wBigEndian}
	size := lengthBytes * len(fields)
	for _, field := range fields {
		size += len(field)
	}
	tt := make([]byte, 0, size)
	for _, field := range fields {
		tt = binary.LittleEndian.AppendUint64(tt, uint64(len(field)))
		tt = append(tt, field...)
	}
	return &Transcript{protect(tt)}, nil
}

func (t *Transcript) Destroy() { clear(t.take()) }
