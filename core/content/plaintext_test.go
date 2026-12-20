package content

import (
	"bytes"
	"testing"
)

func TestPlaintextSharesOnlyTheRequestedRange(t *testing.T) {
	source := []byte("before/data/after")
	view := BorrowPlaintext(source[:12]).Slice(7, 11)
	if view.Len() != 4 || &view.data[0] != &source[7] || cap(view.data) != view.Len() {
		t.Fatal("partial reads must share storage without exposing the rest of the block")
	}
	owned := view.Clone()
	owned[0] ^= 0xff
	dst := make([]byte, view.Len())
	if view.CopyTo(dst) != len(dst) || !bytes.Equal(dst, []byte("data")) {
		t.Fatalf("modifying an owned copy changed the view: %q", dst)
	}
}
