//go:build windows

package output

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
	"github.com/windshare/windshare/osfs/internal/linkresolve"
	"golang.org/x/sys/windows"
)

const (
	testMetadataIO               = windows.ERROR_IO_DEVICE
	testWindowsMaxShortDirPath   = 248
	testWindowsMaxComponentUTF16 = 255
)

func hasWindowsReparsePoint(info os.FileInfo) bool {
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	native, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && native.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func TestWindowsOpenContainerAndRecoverySupportLongPathsBeyondMaxPath(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	seg := strings.Repeat("d", 60)
	longParent := filepath.Join(base, seg, seg, seg, seg)
	longDest := filepath.Join(longParent, "destination-root")
	if len(longDest) <= 260 {
		t.Fatalf("expected destination path > 260 chars, got len=%d (%q)", len(longDest), longDest)
	}

	// 1. Authority with CreateRoot=true defers, materializes, and binds a > MAX_PATH
	// destination without leaking \\?\ into Dir.Path, and OpenExistingContainer reopens it.
	createAuth := bindDeferredRoot(t, longDest, diagnostics.Sink{})
	if _, err := createSingleFileOperation(t, createAuth, 0x90); err != nil {
		t.Fatalf("CreateOperation(longDest) failed: %v", err)
	}
	if createAuth.root == nil || createAuth.root.Path() != longDest {
		t.Fatalf("materialized root.Path() = %q, want %q", createAuth.root.Path(), longDest)
	}
	if err := createAuth.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(longDest, ControlDirName)); err != nil {
		t.Fatal(err)
	}

	// 2. OpenExistingContainer reopens an existing > MAX_PATH destination.
	reopened, err := containerfs.OpenExistingContainer(longDest)
	if err != nil {
		t.Fatalf("OpenExistingContainer(longDest) failed: %v", err)
	}
	if reopened.Path() != longDest {
		_ = reopened.Close()
		t.Fatalf("OpenExistingContainer(longDest).Path() = %q, want %q", reopened.Path(), longDest)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	// 3. Full PrepareDestination, CreateOperation, ListOperations, and DiscardOperation
	// work end-to-end on the > MAX_PATH destination.
	auth, err := New(Config{RootPath: longDest, CreateRoot: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.PrepareDestination(ctx); err != nil {
		_ = auth.Close()
		t.Fatalf("PrepareDestination(longDest) failed: %v", err)
	}
	sel := testSelectionSpec(t, 0x91)
	lookup, err := auth.SelectOperation(ctx, sel, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupCreateReady {
		_ = auth.Close()
		t.Fatalf("SelectOperation(longDest) = (kind=%v, err=%v), want LookupCreateReady", lookup.Kind(), err)
	}
	art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](0x92), "long.bin", "long.bin")
	if err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}
	op, err := auth.CreateOperation(ctx, lookup, art)
	if err != nil {
		_ = auth.Close()
		t.Fatalf("CreateOperation(longDest) failed: %v", err)
	}
	intent, _ := op.ReceiveIntent()
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	inv, err := ListOperations(ctx, longDest)
	if err != nil || inv.Status() != RecoveryListReady || len(inv.Summaries()) != 1 ||
		inv.Summaries()[0].OperationID() != intent.OperationID() {
		t.Fatalf("ListOperations(longDest) = (%+v, %v)", inv, err)
	}
	summary, err := DiscardOperation(ctx, longDest, intent.OperationID())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation(longDest) = (%+v, %v)", summary, err)
	}
	if _, err := os.Lstat(filepath.Join(longDest, ControlDirName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("control dir survived discard on longDest: %v", err)
	}

	// 4. Junctions targeting or living beyond MAX_PATH resolve and open cleanly
	// without leaking \\?\ into Dir.Path.
	targetInfo, err := os.Stat(longDest)
	if err != nil {
		t.Fatal(err)
	}
	shortLink := filepath.Join(base, "short-to-long-junction")
	createWindowsJunction(t, shortLink, linkresolve.WindowsExtendedPrefix+longDest)
	viaShort, err := containerfs.OpenExistingContainer(shortLink)
	if err != nil {
		t.Fatalf("OpenExistingContainer(shortLink -> longDest) failed: %v", err)
	}
	if strings.HasPrefix(viaShort.Path(), linkresolve.WindowsExtendedPrefix) {
		_ = viaShort.Close()
		t.Fatalf("viaShort.Path() leaked extended prefix: %q", viaShort.Path())
	}
	viaShortInfo, err := os.Stat(viaShort.Path())
	_ = viaShort.Close()
	if err != nil || !os.SameFile(targetInfo, viaShortInfo) {
		t.Fatalf("viaShort target mismatch: err=%v path=%q", err, viaShort.Path())
	}

	longLink := filepath.Join(longParent, "long-junction-link")
	if len(longLink) <= 260 {
		t.Fatalf("expected longLink > 260 chars, got len=%d", len(longLink))
	}
	createWindowsJunction(t, linkresolve.WindowsExtendedPrefix+longLink, linkresolve.WindowsExtendedPrefix+longDest)
	viaLong, err := containerfs.OpenExistingContainer(longLink)
	if err != nil {
		t.Fatalf("OpenExistingContainer(longLink -> longDest) failed: %v", err)
	}
	viaLongInfo, err := os.Stat(viaLong.Path())
	_ = viaLong.Close()
	if err != nil || !os.SameFile(targetInfo, viaLongInfo) || strings.HasPrefix(viaLong.Path(), linkresolve.WindowsExtendedPrefix) {
		t.Fatalf("viaLong target mismatch: err=%v path=%q", err, viaLong.Path())
	}
}

func TestWindowsOpenContainerPreservesTrailingDotNormalization(t *testing.T) {
	base := t.TempDir()

	// Short path (< 248): os.Mkdir and containerfs open must both apply standard
	// Win32 normalization instead of mismatching via unconditional \\?\.
	shortWithDot := filepath.Join(base, "short-dot") + "."
	if len(shortWithDot) >= testWindowsMaxShortDirPath {
		t.Fatalf("expected shortWithDot < %d chars, got %d", testWindowsMaxShortDirPath, len(shortWithDot))
	}
	shortAuth := bindDeferredRoot(t, shortWithDot, diagnostics.Sink{})
	if _, err := createSingleFileOperation(t, shortAuth, 0x95); err != nil {
		t.Fatalf("CreateOperation(shortWithDot) failed: %v", err)
	}
	if err := shortAuth.Close(); err != nil {
		t.Fatal(err)
	}
	shortDir, err := containerfs.OpenExistingContainer(shortWithDot)
	if err != nil {
		t.Fatalf("OpenExistingContainer(shortWithDot) failed: %v", err)
	}
	if err := shortDir.Close(); err != nil {
		t.Fatal(err)
	}

	// Long path (>= 248): GetFullPathName normalizes trailing dots before \\?\
	// identically across os.Mkdir, os.Lstat, and containerfs open.
	seg := strings.Repeat("e", 60)
	longWithDot := filepath.Join(base, seg, seg, seg, seg, "long-dot") + "."
	if len(longWithDot) <= 260 {
		t.Fatalf("expected longWithDot > 260 chars, got %d", len(longWithDot))
	}
	longAuth := bindDeferredRoot(t, longWithDot, diagnostics.Sink{})
	if _, err := createSingleFileOperation(t, longAuth, 0x96); err != nil {
		t.Fatalf("CreateOperation(longWithDot) failed: %v", err)
	}
	if err := longAuth.Close(); err != nil {
		t.Fatal(err)
	}
	longDir, err := containerfs.OpenExistingContainer(longWithDot)
	if err != nil {
		t.Fatalf("OpenExistingContainer(longWithDot) failed: %v", err)
	}
	if err := longDir.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsListOperationsReportsSharingViolationTaskLockAsAttentionLease(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	_, intent, _ := createPausedSingleFileOp(t, root, 0x99)
	lockPath := filepath.Join(root, ControlDirName, hex.EncodeToString(intent.OperationID().Bytes()), taskLockFileName)

	// Open task.lock without FILE_SHARE_WRITE so AcquireLockFile's O_RDWR open
	// receives ERROR_SHARING_VIOLATION rather than LockFileEx's ERROR_LOCK_VIOLATION.
	encoded, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	held, err := windows.CreateFile(encoded, windows.FILE_GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = windows.CloseHandle(held)
		}
	})

	inv, err := ListOperations(ctx, root)
	if err != nil || inv.Status() != RecoveryListNeedsAttention || inv.UnknownEntries() || len(inv.Summaries()) != 1 {
		t.Fatalf("sharing-violation inventory = (%+v, %v), want needs-attention without unknownEntries", inv, err)
	}
	got := inv.Summaries()[0]
	if got.OperationID() != intent.OperationID() || got.Busy() ||
		got.State() != RecoveryOperationNeedsAttention ||
		got.NeedsAttentionReason() != AttentionLease ||
		len(got.Items()) != 0 {
		t.Fatalf("sharing-violation summary = %+v, want AttentionLease without items", got)
	}

	if err := windows.CloseHandle(held); err != nil {
		t.Fatal(err)
	}
	closed = true

	recovered, err := ListOperations(ctx, root)
	if err != nil || recovered.Status() != RecoveryListReady || recovered.UnknownEntries() || len(recovered.Summaries()) != 1 ||
		recovered.Summaries()[0].State() != RecoveryOperationResumable {
		t.Fatalf("recovered inventory = (%+v, %v), want ready resumable", recovered, err)
	}
}

func TestWindowsDeferredRootPreflightAndLongPaths(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()

	// 1. Junction ancestor resolves once during preflight and materializes under the real target.
	realDir := filepath.Join(base, "real-target")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(base, "junction-ancestor")
	createWindowsJunction(t, junction, realDir)

	viaJunction := filepath.Join(junction, "sub", "leaf")
	auth := bindDeferredRoot(t, viaJunction, diagnostics.Sink{})
	requireAbsent(t, filepath.Join(realDir, "sub"))
	if _, err := createSingleFileOperation(t, auth, 0x81); err != nil {
		t.Fatalf("CreateOperation via junction ancestor: %v", err)
	}
	requireDirectory(t, filepath.Join(realDir, "sub", "leaf", ControlDirName))

	// 2. Deferred > MAX_PATH destination stays absent until CreateOperation.
	seg := strings.Repeat("f", 60)
	longDest := filepath.Join(base, seg, seg, seg, seg, "deferred-long-root")
	if len(longDest) <= 260 {
		t.Fatalf("expected longDest > 260 chars, got %d", len(longDest))
	}
	longAuth := bindDeferredRoot(t, longDest, diagnostics.Sink{})
	requireAbsent(t, filepath.Join(base, seg))
	if _, err := createSingleFileOperation(t, longAuth, 0x85); err != nil {
		t.Fatalf("CreateOperation(deferred longDest): %v", err)
	}
	requireDirectory(t, filepath.Join(longDest, ControlDirName))
	if err := longAuth.Close(); err != nil {
		t.Fatal(err)
	}
	inv, err := ListOperations(ctx, longDest)
	if err != nil || inv.Status() != RecoveryListReady || len(inv.Summaries()) != 1 {
		t.Fatalf("ListOperations(deferred longDest) = (%+v, %v)", inv, err)
	}

	// 3. Deferred invalid Windows path segments (including >255 UTF-16 code units
	// and intermediate segments with trailing spaces or multiple trailing dots)
	// fail fast at PrepareDestination without creating any missing parent directory.
	existingAliasParent := filepath.Join(base, "existing-alias")
	if err := os.Mkdir(existingAliasParent, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		"bad:name",
		filepath.Join("never", "bad:name"),
		"CON",
		filepath.Join("never", "CON.txt"),
		filepath.Join("never", "NUL", "sub"),
		filepath.Join("never", "...", "leaf"),
		filepath.Join("never", "   ", "leaf"),
		filepath.Join("never", "multi-dot..", "leaf"),
		filepath.Join("never", "trailing-space ", "leaf"),
		filepath.Join("never", "mixed. ", "leaf"),
		filepath.Join("existing-alias ", "leaf"),
		filepath.Join("existing-alias..", "leaf"),
		filepath.Join("never", strings.Repeat("a", testWindowsMaxComponentUTF16+1)),
		filepath.Join("never", strings.Repeat("😀", 128)), // 256 UTF-16 code units
	} {
		auth, err := New(Config{RootPath: filepath.Join(base, rel), CreateRoot: true})
		if err != nil {
			t.Fatal(err)
		}
		bindErr := auth.PrepareDestination(ctx)
		_ = auth.Close()
		if bindErr == nil {
			t.Fatalf("PrepareDestination(%q) succeeded, want invalid-name failure", rel)
		}
		diag, ok := DiagnosticFor(bindErr)
		wantReason := DestinationBindingInvalidPath
		if rel == "CON" {
			// Directly under an existing parent, Windows Lstat may resolve DOS
			// device names as non-directory devices rather than invalid names.
			if !ok || diag.Stage != FailureDestinationBinding ||
				(diag.DestinationBinding != DestinationBindingInvalidPath && diag.DestinationBinding != DestinationBindingNotADirectory) {
				t.Fatalf("PrepareDestination(%q) diag = (%+v, %t), want invalid_path or not_a_directory", rel, diag, ok)
			}
			continue
		}
		if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != wantReason {
			t.Fatalf("PrepareDestination(%q) diag = (%+v, %t), want destination_binding/%v", rel, diag, ok, wantReason)
		}
	}
	requireAbsent(t, filepath.Join(base, "never"))
	requireAbsent(t, filepath.Join(existingAliasParent, "leaf"))

	// 4. Deferred trailing-dot paths (both leaf and single-dot intermediate
	// segments stripped by Win32 RtlGetFullPathName_U) keep normalization parity.
	dotAuth := bindDeferredRoot(t, filepath.Join(base, "deferred-dot")+".", diagnostics.Sink{})
	if _, err := createSingleFileOperation(t, dotAuth, 0x87); err != nil {
		t.Fatalf("CreateOperation(deferred trailing dot): %v", err)
	}
	midDotAuth := bindDeferredRoot(t, filepath.Join(base, "deferred-mid-dot.", "leaf"), diagnostics.Sink{})
	if _, err := createSingleFileOperation(t, midDotAuth, 0x88); err != nil {
		t.Fatalf("CreateOperation(deferred intermediate trailing dot): %v", err)
	}
	requireDirectory(t, filepath.Join(base, "deferred-mid-dot", "leaf", ControlDirName))

	// 5. A deferred leaf or intermediate segment replaced by a junction during
	// wait is rejected without following it into the junction target.
	hijackTarget := filepath.Join(base, "hijack-target")
	if err := os.Mkdir(hijackTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	hijackLeaf := filepath.Join(base, "deferred-hijack")
	hijackAuth := bindDeferredRoot(t, hijackLeaf, diagnostics.Sink{})
	createWindowsJunction(t, hijackLeaf, hijackTarget)
	if _, err := hijackAuth.SelectOperation(ctx, testSelectionSpec(t, 0x89), receivecontract.AutomaticOperation()); !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
		t.Fatalf("SelectOperation after leaf became junction = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
	} else if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingChanged {
		t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/changed", err, diag, ok)
	}
	requireAbsent(t, filepath.Join(hijackTarget, ControlDirName))

	midParent := filepath.Join(base, "deferred-mid-hijack")
	midLeaf := filepath.Join(midParent, "child")
	midAuthSelect := bindDeferredRoot(t, midLeaf, diagnostics.Sink{})
	midAuthCreate := bindDeferredRoot(t, midLeaf, diagnostics.Sink{})
	midLookup, err := midAuthCreate.SelectOperation(ctx, testSelectionSpec(t, 0x8b), receivecontract.AutomaticOperation())
	if err != nil || midLookup.Kind() != LookupCreateReady {
		t.Fatalf("SelectOperation(midAuthCreate) = (%v, %v)", midLookup.Kind(), err)
	}
	createWindowsJunction(t, midParent, hijackTarget)
	if _, err := midAuthSelect.SelectOperation(ctx, testSelectionSpec(t, 0x8d), receivecontract.AutomaticOperation()); !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
		t.Fatalf("SelectOperation after intermediate segment became junction = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
	} else if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingChanged {
		t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/changed", err, diag, ok)
	}
	art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](0x8e), "a.txt", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := midAuthCreate.CreateOperation(ctx, midLookup, art); !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
		t.Fatalf("CreateOperation after intermediate segment became junction = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
	} else if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingChanged {
		t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/changed", err, diag, ok)
	}
	requireAbsent(t, filepath.Join(hijackTarget, "child"))
	requireAbsent(t, filepath.Join(hijackTarget, ControlDirName))
}

func TestWindowsDeferredRollbackCertifyFailurePreservesJunctionAndHandlesLongPaths(t *testing.T) {
	t.Run("certifyDir failure preserves junction", func(t *testing.T) {
		base := t.TempDir()
		target := filepath.Join(base, "external-empty")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(base, "n", "a")
		auth := bindDeferredRoot(t, root, diagnostics.Sink{})
		auth.probeDest = func(*containerfs.Dir) (containerfs.Capabilities, error) {
			displaced := filepath.Join(base, "displaced-"+filepath.Base(root))
			if err := os.Rename(root, displaced); err != nil {
				t.Fatalf("rename %q aside: %v", root, err)
			}
			createWindowsJunction(t, root, target)
			return containerfs.Capabilities{}, fs.ErrPermission
		}
		if _, err := createSingleFileOperation(t, auth, 0x9b); err == nil {
			t.Fatal("expected CreateOperation to fail when certification fails")
		}
		info, err := os.Lstat(root)
		if err != nil || !hasWindowsReparsePoint(info) {
			t.Fatalf("%s: want junction preserved, got info=%v err=%v", root, info, err)
		}
		requireDirectory(t, target)
		requireDirectory(t, filepath.Join(base, "n"))
	})

	t.Run("certification failure rolls back >MAX_PATH created tree", func(t *testing.T) {
		base := t.TempDir()
		seg := strings.Repeat("r", 60)
		longDest := filepath.Join(base, seg, seg, seg, seg, "long-rollback")
		if len(longDest) <= 260 {
			t.Fatalf("expected longDest > 260 chars, got %d", len(longDest))
		}
		auth := bindDeferredRoot(t, longDest, diagnostics.Sink{})
		auth.probeDest = func(*containerfs.Dir) (containerfs.Capabilities, error) {
			return containerfs.Capabilities{}, fs.ErrPermission
		}
		if _, err := createSingleFileOperation(t, auth, 0x9c); err == nil {
			t.Fatal("expected CreateOperation on long path to fail when certification fails")
		}
		requireAbsent(t, filepath.Join(base, seg))
		requireDirectory(t, base)
	})
}
