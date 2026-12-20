package protocolsession

import "bytes"

// A plaintextView is one logical byte string. A borrowed fragment keeps its
// immutable payload separate so the sender can share a block across recipients.
// Offsets and comparisons must be independent of the storage layout.
type plaintextView struct {
	first, second []byte
}

func (v plaintextView) len() int { return len(v.first) + len(v.second) }

// Callers check the offset against the logical length before slicing.
func (v plaintextView) suffix(offset int) plaintextView {
	if offset < len(v.first) {
		v.first = v.first[offset:]
		return v
	}
	return plaintextView{first: v.second[offset-len(v.first):]}
}

func (v plaintextView) copyAt(dst []byte, offset int) int {
	if offset < 0 || offset >= v.len() {
		return 0
	}
	v = v.suffix(offset)
	n := copy(dst, v.first)
	return n + copy(dst[n:], v.second)
}

func (v plaintextView) equalAt(offset int, target []byte) bool {
	if offset < 0 || offset > v.len() || len(target) > v.len()-offset {
		return false
	}
	v = v.suffix(offset)
	n := min(len(target), len(v.first))
	return bytes.Equal(v.first[:n], target[:n]) && bytes.Equal(v.second[:len(target)-n], target[n:])
}

func (v plaintextView) appendTo(dst []byte) []byte {
	dst = append(dst, v.first...)
	return append(dst, v.second...)
}

func (v plaintextView) clone() []byte {
	if len(v.second) == 0 {
		return bytes.Clone(v.first)
	}
	return v.appendTo(make([]byte, 0, v.len()))
}

// contiguous returns a read-only view. Only a split fragment uses scratch,
// allowing the sealer to assemble it directly in the outgoing frame.
func (v plaintextView) contiguous(scratch []byte) []byte {
	if len(v.second) == 0 {
		return v.first
	}
	return v.appendTo(scratch[:0])
}
