//go:build windows || linux || darwin

package output

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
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
	if err := persistCleanupPending(ctrlDir, op.opDirName, retirementIntent{mode: retireDiscardOutput}, AttentionCleanup); err != nil {
		t.Fatal(err)
	}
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

	hooks := op.buildRetirementHooks(newDiscardPrunePlan(retireDiscardOutput, op.journal.meta(), false), nil)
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
	summary, err := Recovery{RootPath: root, Diagnostics: stream.Sink()}.Discard(t.Context(), intent.OperationID(), receivecontract.DiscardAllowProgressLoss)
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("Recovery.Discard = (%+v, %v)", summary, err)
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
	summary, err := Recovery{RootPath: root, Diagnostics: stream.Sink()}.Discard(t.Context(), id, receivecontract.DiscardAllowProgressLoss)
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("Recovery.Discard(marker) = (%+v, %v)", summary, err)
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
	summary, err := Recovery{RootPath: root, Diagnostics: stream.Sink()}.Discard(t.Context(), id, receivecontract.DiscardAllowProgressLoss)
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("Recovery.Discard(tampered) = (%+v, %v)", summary, err)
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

// blockScratchStagingRemoval injects a transient removal failure for a
// non-journal entry inside opDir while keeping opDir itself writable so
// state.log can still record discard_pending.
func blockScratchStagingRemoval(t *testing.T, opDir string) (release func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		// The empty lease belongs to the operation. An untracked .part must
		// survive cleanup regardless of whether another process holds it.
		held, err := os.Open(filepath.Join(opDir, taskLockFileName))
		if err != nil {
			t.Fatal(err)
		}
		released := false
		release = func() {
			if !released {
				released = true
				_ = held.Close()
			}
		}
		t.Cleanup(release)
		return release
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 0500 does not block deletion as root")
	}
	if err := os.Chmod(opDir, 0o500); err != nil {
		t.Fatal(err)
	}
	released := false
	release = func() {
		if !released {
			released = true
			_ = os.Chmod(opDir, 0o700)
		}
	}
	t.Cleanup(release)
	return release
}

// A transient staging removal failure (such as a locked .part file) must leave
// the reservation marker intact across both active Operation.Discard and offline
// DiscardOperation so retrying still verifies and prunes the empty result root
// rather than failing with kept_identity_mismatch.
func TestMarkerDiscardPreservesMarkerAcrossStagingFailureAndPrunesOnRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active bool
	}{
		{"active", true},
		{"offline", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, op, marker := openMarkerReservation(t)
			root, id, opDir, result := owner.root.Path(), op.intent.OperationID(), op.opDir.Path(), op.resultDir.Path()
			mkdirAll(t, filepath.Join(result, "nested"))

			releaseBlock := blockScratchStagingRemoval(t, opDir)
			if tc.active {
				if err := op.Discard(t.Context()); err == nil || op.Retirement() != OperationCleanupPending {
					t.Fatalf("first Operation.Discard = (retirement=%v, err=%v), want cleanup-pending with error", op.Retirement(), err)
				}
				if err := owner.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := owner.Close(); err != nil {
					t.Fatal(err)
				}
				firstSummary, firstErr := DiscardOperation(t.Context(), root, id)
				if firstErr == nil || firstSummary.State() != RecoveryOperationCleanupPending {
					t.Fatalf("first DiscardOperation = (%+v, %v), want cleanup-pending with error", firstSummary, firstErr)
				}
			}
			requirePresent(t, marker, result)

			releaseBlock()
			stream, err := diagnostics.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			retrySummary, retryErr := Recovery{RootPath: root, Diagnostics: stream.Sink()}.Discard(t.Context(), id, receivecontract.DiscardAllowProgressLoss)
			if retryErr != nil || retrySummary.State() != RecoveryOperationDiscarded {
				t.Fatalf("retry Recovery.Discard = (%+v, %v)", retrySummary, retryErr)
			}
			requireDiscarded(t, marker)
			requireDiscarded(t, result)
			requireDiscarded(t, filepath.Join(root, ControlDirName))
			requirePruneTraceDecision(t, stream, "removed")
		})
	}
}

// When active Discard cannot open root/<name> by name on a rootByMarker volume,
// fallbackDir must still remove its own marker so scratch retirement succeeds
// while pruneEmptyResultRoot surfaces kept_unavailable with the open error.
func TestPrepareMarkerForRetirementFallsBackToOpenHandleOnOpenError(t *testing.T) {
	owner, op, marker := openMarkerReservation(t)
	meta := op.journal.meta()
	res, _ := meta.Intent.MaterializationPlan().DestinationReservation()
	result := op.resultDir.Path()

	closedRoot, err := containerfs.OpenExistingContainer(owner.root.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := closedRoot.Close(); err != nil {
		t.Fatal(err)
	}

	// Offline mode (no fallback handle) must propagate the open error so
	// state.log stays intact until the marker can be inspected and removed.
	_, _, offlineErr := prepareMarkerForRetirement(closedRoot, nil, res, containerfs.SetDirModifiedTime, true)
	if !errors.Is(offlineErr, fs.ErrClosed) {
		t.Fatalf("prepareMarkerForRetirement(offline, closed root) err = %v, want fs.ErrClosed", offlineErr)
	}
	requirePresent(t, marker)

	// Active mode (open fallbackDir) cleans the marker via fallbackDir without
	// failing retirement, and carries the open error to pruneEmptyResultRoot.
	verified, mtimeDenied, activeErr := prepareMarkerForRetirement(closedRoot, op.resultDir, res, containerfs.SetDirModifiedTime, true)
	defer verified.close()
	if activeErr != nil || mtimeDenied || verified.dir != nil || verified.state != markerRootUnavailable || !errors.Is(verified.err, fs.ErrClosed) {
		t.Fatalf("prepareMarkerForRetirement(active, closed root) = (verified=%+v denied=%t err=%v)", verified, mtimeDenied, activeErr)
	}
	requireDiscarded(t, marker)

	decision, pruneErr := pruneEmptyResultRoot(t.Context(), owner.root, meta, &verified)
	if decision != "kept_unavailable" || !errors.Is(pruneErr, fs.ErrClosed) {
		t.Fatalf("pruneEmptyResultRoot = (%q, %v), want (kept_unavailable, fs.ErrClosed)", decision, pruneErr)
	}
	requirePresent(t, result)
}

// Empty result-root pruning must run without acquiring or holding dirLock so
// recursive directory walks never block unrelated concurrent operations.
func TestPruneEmptyResultRootDoesNotContendOnDirLock(t *testing.T) {
	root := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0xae, "photos")
	meta := op.journal.meta()
	result := filepath.Join(root, "photos")
	mkdirAll(t, filepath.Join(result, "a", "b"))
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	rootDir, err := containerfs.OpenExistingContainer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootDir.Close()

	dirLock, err := containerfs.AcquireDirLock(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dirLock.Close()

	decision, pruneErr := pruneEmptyResultRoot(t.Context(), rootDir, meta, nil)
	if decision != "removed" || pruneErr != nil {
		t.Fatalf("pruneEmptyResultRoot while dirLock held = (%q, %v), want (removed, nil)", decision, pruneErr)
	}
	requireDiscarded(t, result)
}

// Finished 0-file directory operations persist retire_pending before releasing
// the open journal so even a deletion failure that also blocks post-hoc journal
// reopening never leaves an active 0-file journal that DiscardOperation would
// misclassify as a prunable unfinished result root.
func TestFinishedEmptyDirectoryRetirePersistsIntentBeforeScratchRemoval(t *testing.T) {
	root := t.TempDir()
	auth, op, intent := openActiveResultRootOp(t, root, 0xaf, "scaffold")
	opDir := op.opDir.Path()
	inner := filepath.Join(root, "scaffold", "empty", "leaf")
	mkdirAll(t, inner)

	journalPath := filepath.Join(opDir, journalFileName)
	releaseBlock := blockScratchStagingRemoval(t, opDir)
	hooks := op.retirementHooks()
	baseRelease := hooks.release
	hooks.release = func() error {
		err := baseRelease()
		// Make state.log read-only immediately after the active journal closes so
		// post-failure persistCleanupPending cannot append retire_pending.
		_ = os.Chmod(journalPath, 0o400)
		return err
	}
	t.Cleanup(func() { _ = os.Chmod(journalPath, privateFileMode) })

	retired, retireErr := retireControlDir(auth.root, op.opDirName, hooks)
	if retired || retireErr == nil {
		_ = auth.Close()
		t.Fatalf("retireControlDir(blocked empty-dir retire) = (retired=%t, err=%v), want failure", retired, retireErr)
	}
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	releaseBlock()
	if err := os.Chmod(journalPath, privateFileMode); err != nil {
		t.Fatal(err)
	}
	summary, err := DiscardOperation(t.Context(), root, intent.OperationID())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation after failed empty-dir retire = (%+v, %v)", summary, err)
	}
	requirePresent(t, inner)
	requireDiscarded(t, filepath.Join(root, ControlDirName))
}

func TestCompletedDirectoryWithDeliveredFileWritesZeroExtraMetaRecords(t *testing.T) {
	root := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0xb0, "photos")
	if err := op.journal.recordDelivered(deliveredEntry{
		FileID:    testID16[catalog.FileID](0xb1),
		Path:      "photos/a.jpg",
		Revision:  testID16[content.FileRevision](0xb2),
		ExactSize: 12,
	}, true); err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}

	metaAppends := 0
	op.journal.mu.Lock()
	op.journal.appendHook = func(kind string) error {
		if kind == "meta" {
			metaAppends++
		}
		return nil
	}
	op.journal.mu.Unlock()

	if err := op.Retire(t.Context()); err != nil {
		_ = auth.Close()
		t.Fatalf("Operation.Retire(with delivered file) = %v", err)
	}
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}
	if metaAppends != 0 {
		t.Fatalf("retiring directory operation with delivered files appended %d extra meta records, want 0", metaAppends)
	}
}

func TestPruneEmptyResultRootRespectsVisitedDirBudget(t *testing.T) {
	root := t.TempDir()
	auth, op, _ := openActiveResultRootOp(t, root, 0xb3, "deep")
	meta := op.journal.meta()
	leaf := filepath.Join(root, "deep", "a", "b")
	mkdirAll(t, leaf)
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	rootDir, err := containerfs.OpenExistingContainer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootDir.Close()

	// The tree contains 3 directories (deep, deep/a, deep/a/b); a budget of 2
	// must stop during Pass 1 and keep the entire tree untouched.
	decision, pruneErr := pruneEmptyResultRootWithLimit(t.Context(), rootDir, meta, nil, 2)
	if decision != "kept_limit" || pruneErr != nil {
		t.Fatalf("pruneEmptyResultRootWithLimit(budget=2) = (%q, %v), want (kept_limit, nil)", decision, pruneErr)
	}
	requirePresent(t, leaf)
}

func TestPruneEmptyResultRootReportsAlreadyAbsentWhenUserRemovedRoot(t *testing.T) {
	t.Run("native-id", func(t *testing.T) {
		root := t.TempDir()
		auth, _, intent := openActiveResultRootOp(t, root, 0xb4, "gone")
		result := filepath.Join(root, "gone")
		if err := auth.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(result); err != nil {
			t.Fatal(err)
		}

		stream, err := diagnostics.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}
		summary, err := Recovery{RootPath: root, Diagnostics: stream.Sink()}.Discard(t.Context(), intent.OperationID(), receivecontract.DiscardAllowProgressLoss)
		if err != nil || summary.State() != RecoveryOperationDiscarded {
			t.Fatalf("Recovery.Discard(absent native-id root) = (%+v, %v)", summary, err)
		}
		requirePruneTraceDecision(t, stream, "already_absent")
	})

	t.Run("marker-offline", func(t *testing.T) {
		owner, op, _ := openMarkerReservation(t)
		root, id, result := owner.root.Path(), op.intent.OperationID(), op.resultDir.Path()
		if err := owner.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(result); err != nil {
			t.Fatal(err)
		}

		stream, err := diagnostics.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}
		summary, err := Recovery{RootPath: root, Diagnostics: stream.Sink()}.Discard(t.Context(), id, receivecontract.DiscardAllowProgressLoss)
		if err != nil || summary.State() != RecoveryOperationDiscarded {
			t.Fatalf("Recovery.Discard(absent marker root) = (%+v, %v)", summary, err)
		}
		requirePruneTraceDecision(t, stream, "already_absent")
	})
}
