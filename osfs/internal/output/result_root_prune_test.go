//go:build windows || linux || darwin

package output

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func mkdirAll(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func discardActiveOp(t *testing.T, auth *Authority, op *Operation) {
	t.Helper()
	if err := op.Discard(t.Context()); err != nil {
		_ = auth.Close()
		t.Fatalf("Operation.Discard = %v", err)
	}
	if err := auth.Close(); err != nil {
		t.Fatalf("Authority.Close = %v", err)
	}
}

func requireDiscarded(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s survived discard: %v", path, err)
	}
}

func requirePresent(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("discard removed %s: %v", p, err)
		}
	}
}

// A discarded receive that kept no files must not leave its reserved folder
// behind: the next receive of the same folder would otherwise be renamed.
func TestOperationDiscardRemovesResultRootHoldingOnlyEmptyDirectories(t *testing.T) {
	root := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0x31, "photos")
	result := filepath.Join(root, "photos")
	mkdirAll(t, filepath.Join(result, "a", "b"), filepath.Join(result, "c"))

	discardActiveOp(t, auth, op)
	requireDiscarded(t, result)
	requirePresent(t, root)

	next, _, nextIntent := openActiveResultRootOp(t, root, 0x41, "photos")
	nextRes, _ := nextIntent.MaterializationPlan().DestinationReservation()
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	if nextRes.PhysicalName() != "photos" {
		t.Fatalf("receive after discard physical name = %q, want %q", nextRes.PhysicalName(), "photos")
	}
}

func TestOperationDiscardKeepsResultRootWithAnyFile(t *testing.T) {
	root := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0x51, "photos")
	result := filepath.Join(root, "photos")
	empty := filepath.Join(result, "empty")
	kept := filepath.Join(result, "a", "b", "kept.txt")
	mkdirAll(t, empty, filepath.Dir(kept))
	if err := os.WriteFile(kept, []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}

	discardActiveOp(t, auth, op)
	// Kept files keep their whole tree, including sibling empty directories.
	requirePresent(t, kept, empty)
}

func TestOperationDiscardKeepsResultRootWithLink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0x61, "photos")
	result := filepath.Join(root, "photos")
	link := filepath.Join(result, "sub", "link")
	mkdirAll(t, filepath.Dir(link))
	if err := os.Symlink(outside, link); err != nil {
		discardActiveOp(t, auth, op)
		t.Skipf("symlink unavailable: %v", err)
	}

	discardActiveOp(t, auth, op)
	requirePresent(t, link, outside)
}

func TestOperationDiscardKeepsReplacedResultRoot(t *testing.T) {
	root := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0x71, "photos")
	if op.journal.meta().ResultRoot.Method != rootByNativeID {
		discardActiveOp(t, auth, op)
		t.Skip("result root identity is not a native ID on this filesystem")
	}
	result := filepath.Join(root, "photos")
	if err := os.Rename(result, filepath.Join(root, "moved")); err != nil {
		discardActiveOp(t, auth, op)
		t.Skipf("cannot rename an open result root here: %v", err)
	}
	mkdirAll(t, result)

	discardActiveOp(t, auth, op)
	requirePresent(t, result, filepath.Join(root, "moved"))
}

func TestDiscardOperationRemovesRetainedEmptyResultRoot(t *testing.T) {
	root := t.TempDir()
	auth, _, intent := openActiveResultRootOp(t, root, 0x81, "photos")
	result := filepath.Join(root, "photos")
	mkdirAll(t, filepath.Join(result, "a"))
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	summary, err := DiscardOperation(t.Context(), root, intent.OperationID())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("discard = %v, %v", summary.State(), err)
	}
	requireDiscarded(t, result)
	requireDiscarded(t, filepath.Join(root, ControlDirName))
}

func TestDiscardOperationKeepsRetainedResultRootWithFile(t *testing.T) {
	root := t.TempDir()
	auth, _, intent := openActiveResultRootOp(t, root, 0x91, "photos")
	kept := filepath.Join(root, "photos", "a", "kept.txt")
	mkdirAll(t, filepath.Dir(kept))
	if err := os.WriteFile(kept, []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := DiscardOperation(t.Context(), root, intent.OperationID()); err != nil {
		t.Fatal(err)
	}
	requirePresent(t, kept)
}

// A finished selection whose only gap is a missing --only target retires its
// scratch without discarding output: delivered empty directories must stay.
func TestOperationRetireKeepsResultRootHoldingOnlyEmptyDirectories(t *testing.T) {
	root := t.TempDir()
	auth, op, intent := openActiveResultRootOp(t, root, 0xa1, "photos")
	inner := filepath.Join(root, "photos", "emptydir", "inner")
	mkdirAll(t, inner)

	if err := op.Retire(t.Context()); err != nil {
		_ = auth.Close()
		t.Fatalf("Operation.Retire = %v", err)
	}
	if op.Retirement() != OperationRetired {
		_ = auth.Close()
		t.Fatalf("Operation.Retirement = %v, want OperationRetired", op.Retirement())
	}
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}
	requirePresent(t, inner)
	requireDiscarded(t, filepath.Join(root, ControlDirName, hex.EncodeToString(intent.OperationID().Bytes())))
}
