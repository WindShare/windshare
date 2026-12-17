//go:build windows || linux || darwin

package output

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/osfs/internal/containerfs"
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

func requirePruneTraceDecision(t *testing.T, stream *diagnostics.Stream, wantDecision string) {
	t.Helper()
	stream.Close()
	for rec := range stream.Records() {
		p := rec.Payload()
		if p.Get("runtime_operation").Text() == "prune_result_root" &&
			p.Get("runtime_decision").Text() == wantDecision {
			return
		}
	}
	t.Fatalf("missing prune_result_root trace with decision=%q", wantDecision)
}

func attachDiagnosticsStream(t *testing.T, auth *Authority) *diagnostics.Stream {
	t.Helper()
	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth.diagnostics = stream.Sink()
	return stream
}

func TestDiscardOperationKeepsRetirePendingEmptyResultRoot(t *testing.T) {
	root := t.TempDir()
	auth, op, intent := openActiveResultRootOp(t, root, 0xa2, "scaffold")
	inner := filepath.Join(root, "scaffold", "src", "empty")
	mkdirAll(t, inner)

	// Simulate a completed or finished-selection retirement whose scratch
	// removal failed transiently and recorded retire_pending.
	openErr := fs.ErrPermission
	retired, err := retireControlDirWith(
		auth.root,
		op.opDirName,
		op.retirementHooks(),
		containerfs.AcquireDirLock,
		func(*containerfs.Dir, string) (*containerfs.Dir, error) { return nil, openErr },
	)
	if retired || !errors.Is(err, openErr) {
		_ = auth.Close()
		t.Fatalf("retireControlDirWith = (retired=%t, err=%v), want (false, %v)", retired, err, openErr)
	}
	// A subsequent failed discard-mode mark must never downgrade retire_pending
	// into discard_pending.
	ctrlDir, err := containerfs.OpenChildDir(auth.root, ControlDirName)
	if err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}
	markOperationCleanupPending(ctrlDir, op.opDirName, retireDiscardOutput)
	_ = ctrlDir.Close()
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	summary, err := DiscardOperation(t.Context(), root, intent.OperationID())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation(retire_pending) = (%+v, %v)", summary, err)
	}
	requirePresent(t, inner)
	requireDiscarded(t, filepath.Join(root, ControlDirName))
}

func TestDiscardOperationPrunesDiscardPendingEmptyResultRoot(t *testing.T) {
	root := t.TempDir()
	auth, op, intent := openActiveResultRootOp(t, root, 0xa3, "aborted")
	result := filepath.Join(root, "aborted")
	mkdirAll(t, filepath.Join(result, "sub"))

	meta, hasDelivered := op.journal.retirementSnapshot()
	hooks := op.retirementHooksFor(t.Context(), retireDiscardOutput, auth.root, meta, hasDelivered, nil, containerfs.SetDirModifiedTime)
	openErr := fs.ErrPermission
	retired, err := retireControlDirWith(
		auth.root,
		op.opDirName,
		hooks,
		containerfs.AcquireDirLock,
		func(*containerfs.Dir, string) (*containerfs.Dir, error) { return nil, openErr },
	)
	if retired || !errors.Is(err, openErr) {
		_ = auth.Close()
		t.Fatalf("retireControlDirWith(discard) = (retired=%t, err=%v), want (false, %v)", retired, err, openErr)
	}
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	summary, err := DiscardOperation(t.Context(), root, intent.OperationID())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation(discard_pending) = (%+v, %v)", summary, err)
	}
	requireDiscarded(t, result)
	requireDiscarded(t, filepath.Join(root, ControlDirName))
}

func TestOperationDiscardKeepsResultRootAfterDeliveredFilesMoved(t *testing.T) {
	root := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0xa4, "photos")
	stream := attachDiagnosticsStream(t, auth)
	userSubdir := filepath.Join(root, "photos", "organized")
	mkdirAll(t, userSubdir)

	if err := op.journal.recordDelivered(deliveredEntry{
		FileID:    testID16[catalog.FileID](0xa5),
		Path:      "photos/a.jpg",
		Revision:  testID16[content.FileRevision](0xa6),
		ExactSize: 12,
	}, true); err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}

	// Even after the user moves every delivered file elsewhere leaving only
	// empty directories, discarding must preserve the result folder.
	discardActiveOp(t, auth, op)
	requirePresent(t, userSubdir)
	requirePruneTraceDecision(t, stream, "kept_delivered")
}

func TestDiscardOperationKeepsResultRootAfterDeliveredFilesMoved(t *testing.T) {
	root := t.TempDir()
	auth, op, intent := openActiveResultRootOp(t, root, 0xa7, "photos")
	userSubdir := filepath.Join(root, "photos", "organized")
	mkdirAll(t, userSubdir)
	if err := op.journal.recordDelivered(deliveredEntry{
		FileID:    testID16[catalog.FileID](0xa8),
		Path:      "photos/a.jpg",
		Revision:  testID16[content.FileRevision](0xa9),
		ExactSize: 12,
	}, true); err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := DiscardOperationWithDiagnostics(t.Context(), root, intent.OperationID(), stream.Sink())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperationWithDiagnostics = (%+v, %v)", summary, err)
	}
	requirePresent(t, userSubdir)
	requirePruneTraceDecision(t, stream, "kept_delivered")
}

func TestOperationDiscardRemovesMarkerResultRootHoldingOnlyEmptyDirectories(t *testing.T) {
	owner, op, marker := openMarkerReservation(t)
	stream := attachDiagnosticsStream(t, owner)
	root := owner.root.Path()
	result := op.resultDir.Path()
	mkdirAll(t, filepath.Join(result, "a", "b"))

	if err := op.Discard(t.Context()); err != nil {
		t.Fatalf("Operation.Discard(marker) = %v", err)
	}
	requireDiscarded(t, marker)
	requireDiscarded(t, result)
	requireDiscarded(t, filepath.Join(root, ControlDirName))
	requirePruneTraceDecision(t, stream, "removed")

	next, _, nextIntent := openActiveResultRootOp(t, root, 0xaa, "photos")
	nextRes, _ := nextIntent.MaterializationPlan().DestinationReservation()
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	if nextRes.PhysicalName() != "photos" {
		t.Fatalf("receive after marker discard physical name = %q, want %q", nextRes.PhysicalName(), "photos")
	}
}

func TestOperationDiscardKeepsReplacedMarkerResultRoot(t *testing.T) {
	owner, op, marker := openMarkerReservation(t)
	stream := attachDiagnosticsStream(t, owner)
	root := owner.root.Path()
	result := op.resultDir.Path()
	moved := filepath.Join(root, "moved")
	if err := os.Rename(result, moved); err != nil {
		t.Skipf("cannot rename an open result root here: %v", err)
	}
	mkdirAll(t, result)

	if err := op.Discard(t.Context()); err != nil {
		t.Fatalf("Operation.Discard(replaced marker) = %v", err)
	}
	requirePresent(t, result, moved)
	requireDiscarded(t, filepath.Join(moved, filepath.Base(marker)))
	requirePruneTraceDecision(t, stream, "kept_identity_mismatch")
}

func TestDiscardOperationRemovesRetainedEmptyMarkerResultRoot(t *testing.T) {
	owner, op, marker := openMarkerReservation(t)
	root, id, result := owner.root.Path(), op.intent.OperationID(), op.resultDir.Path()
	mkdirAll(t, filepath.Join(result, "nested"))
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}

	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := DiscardOperationWithDiagnostics(t.Context(), root, id, stream.Sink())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperationWithDiagnostics(marker) = (%+v, %v)", summary, err)
	}
	requireDiscarded(t, marker)
	requireDiscarded(t, result)
	requireDiscarded(t, filepath.Join(root, ControlDirName))
	requirePruneTraceDecision(t, stream, "removed")
}

func TestDiscardOperationKeepsTamperedMarkerResultRoot(t *testing.T) {
	owner, op, marker := openMarkerReservation(t)
	root, id, result := owner.root.Path(), op.intent.OperationID(), op.resultDir.Path()
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("tampered"), privateFileMode); err != nil {
		t.Fatal(err)
	}

	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := DiscardOperationWithDiagnostics(t.Context(), root, id, stream.Sink())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperationWithDiagnostics(tampered) = (%+v, %v)", summary, err)
	}
	requirePresent(t, result, marker)
	requirePruneTraceDecision(t, stream, "kept_identity_mismatch")
}

func TestOperationDiscardSkipsUnverifiedReservationIdentity(t *testing.T) {
	root := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0xab, "photos")
	stream := attachDiagnosticsStream(t, auth)
	result := filepath.Join(root, "photos")
	mkdirAll(t, filepath.Join(result, "sub"))

	op.journal.mu.Lock()
	op.journal.state.meta.ResultRoot = resultRootIdentity{Method: rootByReservation}
	err := op.journal.compactLocked()
	op.journal.mu.Unlock()
	if err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}

	discardActiveOp(t, auth, op)
	requirePresent(t, filepath.Join(result, "sub"))
	requirePruneTraceDecision(t, stream, "skipped_unverified_identity")
}

func TestPruneEmptyResultRootRespectsCanceledContext(t *testing.T) {
	root := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0xac, "photos")
	meta := op.journal.meta()
	inner := filepath.Join(root, "photos", "a", "b")
	mkdirAll(t, inner)
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	rootDir, err := containerfs.OpenExistingContainer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootDir.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	decision, pruneErr := pruneEmptyResultRoot(ctx, rootDir, meta, nil)
	if decision != "kept_canceled" || !errors.Is(pruneErr, context.Canceled) {
		t.Fatalf("pruneEmptyResultRoot(canceled) = (%q, %v), want (kept_canceled, context.Canceled)", decision, pruneErr)
	}
	requirePresent(t, inner)
}

func TestOperationRetireFailureEmitsRetireOperationTrace(t *testing.T) {
	root := t.TempDir()
	auth, op, intent := openActiveResultRootOp(t, root, 0xad, "photos")
	inner := filepath.Join(root, "photos", "emptydir")
	mkdirAll(t, inner)
	stream := attachDiagnosticsStream(t, auth)
	// Closing auth.root while auth remains open makes AcquireDirLock fail with
	// fs.ErrClosed deterministically across platforms, exercising Retire's
	// failure trace and retire_pending persistence.
	if err := auth.root.Close(); err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}
	if err := op.Retire(t.Context()); err == nil {
		_ = auth.Close()
		t.Fatal("expected Operation.Retire to fail when destination handle was closed")
	}
	_ = auth.Close()

	stream.Close()
	sawRetireOp := false
	for rec := range stream.Records() {
		if rec.Payload().Get("runtime_operation").Text() == "retire_operation" {
			sawRetireOp = true
		}
	}
	if !sawRetireOp {
		t.Fatal("missing filesystem_output trace with runtime_operation=retire_operation")
	}

	// Retrying cleanup via DiscardOperation must honor retire_pending and keep
	// the delivered empty directory.
	summary, err := DiscardOperation(t.Context(), root, intent.OperationID())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation after failed Retire = (%+v, %v)", summary, err)
	}
	requirePresent(t, inner)
	requireDiscarded(t, filepath.Join(root, ControlDirName))
}
