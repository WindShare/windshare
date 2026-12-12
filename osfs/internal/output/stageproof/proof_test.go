package stageproof

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/content"
)

func volatile(*os.File) (Proof, error) { return "", nil }

func TestNativeProofCannotDowngrade(t *testing.T) {
	ctx := t.Context()
	var writer Witness
	id := Native("original")
	identify := func(*os.File) (Proof, error) { return id, nil }
	p, err := writer.Capture(ctx, nil, nil, identify)
	if err != nil || p != id || !p.Valid() {
		t.Fatal(p, err)
	}
	failed := func(*os.File) (Proof, error) { return "", os.ErrPermission }
	if cached, err := writer.Capture(ctx, nil, nil, failed); err != nil || cached != id {
		t.Fatal("writer identity not pinned")
	}
	if _, ok, err := p.Verify(ctx, nil, nil, failed); ok || !errors.Is(err, os.ErrPermission) {
		t.Fatal("lost identity error")
	}
	if _, ok, err := p.Verify(ctx, nil, nil, volatile); ok || err == nil {
		t.Fatal("fell back to content after identity became unavailable")
	}
	id = Native("another file")
	if _, ok, err := p.Verify(ctx, nil, nil, identify); ok || err != nil {
		t.Fatal("did not reject foreign file")
	}
	for _, bad := range []Proof{"", "other:abc", Proof(nativeProofPrefix + "ab"), Proof(coverageProofPrefix + strings.Repeat("x", 64))} {
		if bad.Valid() {
			t.Fatal("accepted malformed evidence", bad)
		}
	}
}

func TestPortableProofCoversOnlyPersistedRanges(t *testing.T) {
	ctx := t.Context()
	f, err := os.Create(filepath.Join(t.TempDir(), "test.part"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data := bytes.Repeat([]byte{1}, proofReadBuffer*2)
	if _, err = f.Write(data); err != nil {
		t.Fatal(err)
	}
	const gap = 16 << 10
	ranges := []content.Range{{Offset: 0, End: gap}, {Offset: 2 * gap, End: uint64(len(data))}}
	var w Witness
	proof, err := w.Capture(ctx, f, ranges, volatile)
	if err != nil || !proof.ByContent() || !proof.Valid() {
		t.Fatal(proof, err)
	}
	if _, err = f.WriteAt([]byte{2}, gap); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := proof.Verify(ctx, f, ranges, volatile); err != nil || !ok {
		t.Fatalf("write to hole lost checkpoint: %v", err)
	}
	if _, err = f.WriteAt([]byte{2}, gap*3); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := proof.Verify(ctx, f, ranges, volatile); err != nil || ok {
		t.Fatalf("missed unsampled change: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok, err := proof.Verify(canceled, f, ranges, volatile); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("ignored cancellation: %v", err)
	}
	if err = f.Truncate(gap); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := proof.Verify(ctx, f, ranges, volatile); ok || !errors.Is(err, io.EOF) {
		t.Fatalf("lost read failure: %v", err)
	}
}

func TestPortableDigestExtendsWithoutRereading(t *testing.T) {
	ctx := t.Context()
	data := []byte("abcdefghi")
	var w Witness
	runs := []content.Range{{Offset: 0, End: 2}, {Offset: 5, End: 7}}
	if _, err := w.coverage(ctx, bytes.NewReader(data), runs); err != nil {
		t.Fatal(err)
	}
	w.Wrote(2, data[2:4])
	w.Wrote(7, data[7:])
	runs[0].End = 4
	runs[1].End = uint64(len(data))
	check := func(reader io.ReaderAt) {
		t.Helper()
		got, err := w.coverage(ctx, reader, runs)
		if err != nil {
			t.Fatal(err)
		}
		var independent Witness
		want, err := independent.coverage(ctx, bytes.NewReader(data), runs)
		if err != nil || got != want {
			t.Fatalf("incremental digest %v, want %v, err=%v", got, want, err)
		}
	}
	check(bytes.NewReader(nil))
	data[6]++
	w.Wrote(6, data[6:7])
	check(bytes.NewReader(data))
	w.Wrote(4, data[4:5])
	runs = []content.Range{{Offset: 0, End: uint64(len(data))}}
	check(bytes.NewReader(data))
	check(bytes.NewReader(nil))
}
