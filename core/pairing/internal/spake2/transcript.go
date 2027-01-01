// Package spake2 implements RFC 9382 edwards25519 key exchange and
// SHA-256 key confirmation for online pickup.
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

type party struct {
	Identity    []byte
	PublicPoint []byte
}

type transcript struct {
	singleUse[[]byte]
	sharedIsIdentity int
}

// newTranscript takes already validated, encoded points. Only w is a
// big-endian scalar, even for groups with little-endian point encodings.
func newTranscript(a, b party, sharedPoint, wBigEndian []byte) (*transcript, error) {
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
	return &transcript{singleUse: protect(tt)}, nil
}

func (t *transcript) Destroy() { clear(t.take()) }
