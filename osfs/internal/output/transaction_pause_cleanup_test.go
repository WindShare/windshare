//go:build windows || linux || darwin

package output

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/windshare/windshare/core/transfer"
)

func partFilesInOpDirForTest(t *testing.T, opDirPath string) []string {
	t.Helper()
	entries, err := os.ReadDir(opDirPath)
	if err != nil {
		t.Fatalf("ReadDir opDir: %v", err)
	}
	var parts []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".part") {
			parts = append(parts, entry.Name())
		}
	}
	return parts
}

func blockPartUnlinkForTest(t *testing.T, opDirPath, partName string) func() {
	t.Helper()
	if runtime.GOOS == "windows" {
		// os.Open omits FILE_SHARE_DELETE on Windows, causing UnlinkVerifiedFile
		// to fail with ERROR_SHARING_VIOLATION until the handle is closed.
		held, err := os.Open(filepath.Join(opDirPath, partName))
		if err != nil {
			t.Fatal(err)
		}
		released := false
		release := func() {
			if !released {
				released = true
				_ = held.Close()
			}
		}
		t.Cleanup(release)
		return release
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 0500 does not block unlink as root")
	}
	if err := os.Chmod(opDirPath, 0o500); err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_ = os.Chmod(opDirPath, 0o700)
		}
	}
	t.Cleanup(release)
	return release
}

func simulatedNoSpaceError() error {
	if runtime.GOOS == "windows" {
		// windows.ERROR_DISK_FULL == 112
		return &os.PathError{Op: "write", Path: journalFileName, Err: syscall.Errno(112)}
	}
	return &os.PathError{Op: "write", Path: journalFileName, Err: syscall.ENOSPC}
}

func TestPauseUncheckpointedStageCleanup(t *testing.T) {
	ctx := context.Background()
	const fileName = "payload.bin"
	const totalSize uint64 = 1 << 20 // 1 MiB
	payload := bytes.Repeat([]byte{0x5a}, 64*1024)

	t.Run("Pause removes uncheckpointed part file when initial checkpoint fails", func(t *testing.T) {
		root := t.TempDir()
		auth, op, session, sel, tx := openLargeFileTransactionForTest(t, root, 0x31, fileName, totalSize)
		defer auth.Close()

		if err := tx.WriteRange(ctx, 0, payload); err != nil {
			t.Fatal(err)
		}
		if parts := partFilesInOpDirForTest(t, op.opDir.Path()); len(parts) != 1 {
			t.Fatalf("parts before Pause = %v, want 1", parts)
		}

		op.journal.appendHook = func(kind string) error {
			if kind == "partial" {
				return errors.New("simulated no space on journal append")
			}
			return nil
		}
		if _, err := tx.Pause(ctx); err == nil {
			t.Fatal("expected Pause to fail on journal append error")
		} else if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDurability {
			t.Fatalf("Pause diagnostic = (%+v, %v), want FailureDurability", diag, ok)
		}

		if parts := partFilesInOpDirForTest(t, op.opDir.Path()); len(parts) != 0 {
			t.Fatalf("leaked uncheckpointed .part files after failed Pause: %v", parts)
		}

		op.journal.appendHook = nil
		if _, err := session.PauseTree(ctx); err != nil {
			t.Fatalf("PauseTree: %v", err)
		}
		if err := auth.Close(); err != nil {
			t.Fatal(err)
		}
		if reopened := reopenReusableRangesForTest(t, root, sel, 0x31, fileName, totalSize); len(reopened) != 0 {
			t.Fatalf("reopened reusable ranges = %v, want empty", reopened)
		}
	})

	t.Run("PauseTree removes uncheckpointed part file when initial checkpoint fails", func(t *testing.T) {
		root := t.TempDir()
		auth, op, session, _, tx := openLargeFileTransactionForTest(t, root, 0x39, fileName, totalSize)
		defer auth.Close()

		if err := tx.WriteRange(ctx, 0, payload); err != nil {
			t.Fatal(err)
		}
		op.journal.appendHook = func(kind string) error {
			if kind == "partial" {
				return errors.New("simulated no space on journal append")
			}
			return nil
		}
		if _, err := session.PauseTree(ctx); err == nil {
			t.Fatal("expected PauseTree to fail on journal append error")
		} else if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDurability {
			t.Fatalf("PauseTree diagnostic = (%+v, %v), want FailureDurability", diag, ok)
		}

		if parts := partFilesInOpDirForTest(t, op.opDir.Path()); len(parts) != 0 {
			t.Fatalf("leaked uncheckpointed .part files after failed PauseTree: %v", parts)
		}
	})

	t.Run("Pause removes empty uncheckpointed part file when no ranges were accepted", func(t *testing.T) {
		root := t.TempDir()
		auth, op, session, _, tx := openLargeFileTransactionForTest(t, root, 0x41, fileName, totalSize)
		defer auth.Close()

		if parts := partFilesInOpDirForTest(t, op.opDir.Path()); len(parts) != 1 {
			t.Fatalf("parts before Pause = %v, want 1", parts)
		}
		paused, err := tx.Pause(ctx)
		if err != nil || paused.Kind() != transfer.FilePaused {
			t.Fatalf("Pause = (%v, %v), want FilePaused without error", paused.Kind(), err)
		}
		if parts := partFilesInOpDirForTest(t, op.opDir.Path()); len(parts) != 0 {
			t.Fatalf("leaked empty .part files after Pause: %v", parts)
		}
		if _, err := session.PauseTree(ctx); err != nil {
			t.Fatalf("PauseTree: %v", err)
		}
	})

	t.Run("Pause preserves previously checkpointed part file when later checkpoint fails", func(t *testing.T) {
		root := t.TempDir()
		auth, op, session, sel, tx := openLargeFileTransactionForTest(t, root, 0x49, fileName, totalSize)
		defer auth.Close()

		if err := tx.WriteRange(ctx, 0, payload); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Checkpoint(ctx); err != nil {
			t.Fatalf("initial Checkpoint: %v", err)
		}
		if err := tx.WriteRange(ctx, uint64(len(payload)), payload); err != nil {
			t.Fatal(err)
		}
		op.journal.appendHook = func(kind string) error {
			if kind == "partial" {
				return errors.New("simulated no space on second checkpoint")
			}
			return nil
		}
		if _, err := tx.Pause(ctx); err == nil {
			t.Fatal("expected Pause to fail on second checkpoint error")
		}
		if parts := partFilesInOpDirForTest(t, op.opDir.Path()); len(parts) != 1 {
			t.Fatalf("parts after failed second checkpoint = %v, want 1 preserved", parts)
		}
		op.journal.appendHook = nil
		if _, err := session.PauseTree(ctx); err != nil {
			t.Fatalf("PauseTree: %v", err)
		}
		if err := auth.Close(); err != nil {
			t.Fatal(err)
		}
		reopened := reopenReusableRangesForTest(t, root, sel, 0x49, fileName, totalSize)
		if rangeTotalBytes(reopened) != uint64(len(payload)) {
			t.Fatalf("reopened reusable bytes = %d, want %d", rangeTotalBytes(reopened), len(payload))
		}
	})

	t.Run("Pause preserves part file when journal applied partial before sync failed", func(t *testing.T) {
		root := t.TempDir()
		auth, op, session, sel, tx := openLargeFileTransactionForTest(t, root, 0x61, fileName, totalSize)
		defer auth.Close()

		if err := tx.WriteRange(ctx, 0, payload); err != nil {
			t.Fatal(err)
		}
		syncErr := errors.New("simulated journal sync failure after partial append")
		op.journal.mu.Lock()
		wrapper := &settlementFaultJournalFile{
			base:     op.journal.file,
			syncHook: func(journalFile) error { return syncErr },
		}
		op.journal.file = wrapper
		op.journal.mu.Unlock()

		if _, err := tx.Pause(ctx); !errors.Is(err, syncErr) {
			t.Fatalf("Pause error = %v, want %v", err, syncErr)
		} else if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDurability {
			t.Fatalf("Pause diagnostic = (%+v, %v), want FailureDurability", diag, ok)
		}

		// The partial record was written to state.log and applied in journal state
		// even though Sync failed (leaving tx.persistedGen == 0); the referenced
		// .part file must remain intact for reopen/resume.
		if parts := partFilesInOpDirForTest(t, op.opDir.Path()); len(parts) != 1 {
			t.Fatalf("parts after post-write sync failure = %v, want 1 preserved", parts)
		}

		op.journal.mu.Lock()
		wrapper.syncHook = nil
		op.journal.mu.Unlock()
		if _, err := session.PauseTree(ctx); err != nil {
			t.Fatalf("PauseTree: %v", err)
		}
		if err := auth.Close(); err != nil {
			t.Fatal(err)
		}
		reopened := reopenReusableRangesForTest(t, root, sel, 0x61, fileName, totalSize)
		if rangeTotalBytes(reopened) != uint64(len(payload)) {
			t.Fatalf("reopened reusable bytes = %d, want %d", rangeTotalBytes(reopened), len(payload))
		}
	})

	t.Run("Pause ignores best-effort unlink failure on zero-byte pause", func(t *testing.T) {
		root := t.TempDir()
		auth, op, session, _, tx := openLargeFileTransactionForTest(t, root, 0x69, fileName, totalSize)
		defer auth.Close()

		parts := partFilesInOpDirForTest(t, op.opDir.Path())
		if len(parts) != 1 {
			t.Fatalf("parts before Pause = %v, want 1", parts)
		}
		release := blockPartUnlinkForTest(t, op.opDir.Path(), parts[0])

		paused, err := tx.Pause(ctx)
		if err != nil || paused.Kind() != transfer.FilePaused {
			t.Fatalf("Pause with blocked unlink = (%v, %v), want FilePaused without error", paused.Kind(), err)
		}

		release()
		if got := partFilesInOpDirForTest(t, op.opDir.Path()); len(got) != 1 {
			t.Fatalf("parts after blocked unlink = %v, want 1 (confirming unlink actually failed)", got)
		}
		if _, err := session.PauseTree(ctx); err != nil {
			t.Fatalf("PauseTree: %v", err)
		}
	})

	t.Run("Pause preserves ENOSPC classification when best-effort unlink also fails", func(t *testing.T) {
		root := t.TempDir()
		auth, op, session, _, tx := openLargeFileTransactionForTest(t, root, 0x71, fileName, totalSize)
		defer auth.Close()

		if err := tx.WriteRange(ctx, 0, payload); err != nil {
			t.Fatal(err)
		}
		parts := partFilesInOpDirForTest(t, op.opDir.Path())
		if len(parts) != 1 {
			t.Fatalf("parts before Pause = %v, want 1", parts)
		}

		op.journal.appendHook = func(kind string) error {
			if kind == "partial" {
				return simulatedNoSpaceError()
			}
			return nil
		}
		release := blockPartUnlinkForTest(t, op.opDir.Path(), parts[0])

		_, err := tx.Pause(ctx)
		if err == nil {
			t.Fatal("expected Pause to fail with ENOSPC")
		}
		if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDurability {
			t.Fatalf("Pause diagnostic = (%+v, %v), want FailureDurability", diag, ok)
		}
		if class, ok := ClassifyNativeError(err); !ok || class != NativeErrorNoSpace {
			t.Fatalf("ClassifyNativeError(Pause err) = (%v, %t), want NativeErrorNoSpace", class, ok)
		}

		release()
		if got := partFilesInOpDirForTest(t, op.opDir.Path()); len(got) != 1 {
			t.Fatalf("parts after blocked unlink = %v, want 1 (confirming unlink actually failed)", got)
		}
		op.journal.appendHook = nil
		if _, err := session.PauseTree(ctx); err != nil {
			t.Fatalf("PauseTree: %v", err)
		}
	})

	t.Run("Pause does not unlink externally replaced uncheckpointed part file", func(t *testing.T) {
		root := t.TempDir()
		auth, op, session, _, tx := openLargeFileTransactionForTest(t, root, 0x51, fileName, totalSize)
		defer auth.Close()

		parts := partFilesInOpDirForTest(t, op.opDir.Path())
		if len(parts) != 1 {
			t.Fatalf("parts before replacement = %v, want 1", parts)
		}
		partPath := filepath.Join(op.opDir.Path(), parts[0])
		replacement := []byte("external-replacement-file")
		if err := os.Rename(partPath, filepath.Join(root, "displaced.part")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(partPath, replacement, 0o600); err != nil {
			t.Fatal(err)
		}

		paused, err := tx.Pause(ctx)
		if err != nil || paused.Kind() != transfer.FilePaused {
			t.Fatalf("Pause = (%v, %v), want FilePaused without error", paused.Kind(), err)
		}
		got, err := os.ReadFile(partPath)
		if err != nil || !bytes.Equal(got, replacement) {
			t.Fatalf("replacement file = (%q, %v), want preserved %q", got, err, replacement)
		}
		if _, err := session.PauseTree(ctx); err != nil {
			t.Fatalf("PauseTree: %v", err)
		}
	})

	t.Run("Pause preserves externally resized uncheckpointed part file on size mismatch", func(t *testing.T) {
		root := t.TempDir()
		auth, op, session, _, tx := openLargeFileTransactionForTest(t, root, 0x59, fileName, totalSize)
		defer auth.Close()

		if err := tx.WriteRange(ctx, 0, payload); err != nil {
			t.Fatal(err)
		}
		parts := partFilesInOpDirForTest(t, op.opDir.Path())
		if len(parts) != 1 {
			t.Fatalf("parts before resize = %v, want 1", parts)
		}
		partPath := filepath.Join(op.opDir.Path(), parts[0])
		if err := os.Truncate(partPath, 1024); err != nil {
			t.Fatal(err)
		}

		if _, err := tx.Pause(ctx); err == nil || !errors.Is(err, errStageSizeMismatch) {
			t.Fatalf("Pause error = %v, want errStageSizeMismatch", err)
		}
		info, err := os.Stat(partPath)
		if err != nil || info.Size() != 1024 {
			t.Fatalf("externally resized file stat = (%v, %v), want preserved 1024 bytes", info, err)
		}
		if _, err := session.PauseTree(ctx); err != nil {
			t.Fatalf("PauseTree: %v", err)
		}
	})
}
