package content

import (
	"bytes"
	"slices"
)

// Plaintext is a read-only view of file bytes. Copies and subranges share
// storage, so concurrent readers cannot overwrite each other's verified data.
type Plaintext struct {
	data []byte
}

// BorrowPlaintext requires the owner to keep data unchanged while any view is
// in use. Only the original owner can reach the writable backing slice.
func BorrowPlaintext(data []byte) Plaintext {
	return Plaintext{data: slices.Clip(data)}
}

func (p Plaintext) Len() int { return len(p.data) }

func (p Plaintext) Slice(start, end int) Plaintext {
	return Plaintext{data: p.data[start:end:end]}
}

func (p Plaintext) CopyTo(dst []byte) int { return copy(dst, p.data) }

// Clone gives a caller independent, writable bytes.
func (p Plaintext) Clone() []byte { return bytes.Clone(p.data) }
