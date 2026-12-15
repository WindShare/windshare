//go:build linux || darwin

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
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
	"golang.org/x/sys/unix"
)

const testMetadataIO = unix.ESTALE

// The macOS image harness puts t.TempDir on FAT32. Exercise admission separately
// so a failed empty-file probe doesn't hide how real cross-directory moves behave.
func TestUnixPublicationIdentity(t *testing.T) {
	t.Run("admission", func(t *testing.T) {
		if err := newBoundAuthority(t, t.TempDir()).Close(); err != nil {
			t.Fatal(err)
		}
	})

	for _, tc := range []struct {
		name, payload string
		crossDir      bool
	}{
		{"empty/same", "", false},
		{"empty/cross", "", true},
		{"nonempty/same", "data", false},
		{"nonempty/cross", "data", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, err := containerfs.OpenExistingContainer(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			dst := src
			if tc.crossDir {
				dst, err = containerfs.OpenExistingContainer(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				defer dst.Close()
			}

			stage := containerfs.NewStagedFile(src, "download.part", nil)
			if err := stage.EnsureWriter(publicFileMode); err != nil {
				t.Fatal(err)
			}
			defer stage.Close()
			if _, err := stage.File().WriteString(tc.payload); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dst.Path(), "other"), []byte(tc.payload), privateFileMode); err != nil {
				t.Fatal(err)
			}

			// A constant ID for every empty file survives rename but cannot
			// distinguish our download from a different file of the same size.
			var original unix.Stat_t
			if err := unix.Fstat(int(stage.File().Fd()), &original); err != nil {
				t.Fatal(err)
			}
			t.Logf("writer dev=%d ino=%d", original.Dev, original.Ino)
			checkEntry := func(dir *containerfs.Dir, name string, wantSame bool) {
				t.Helper()
				var entry unix.Stat_t
				if err := unix.Lstat(filepath.Join(dir.Path(), name), &entry); err != nil {
					t.Fatalf("stat %s: %v", name, err)
				}
				t.Logf("%s dev=%d ino=%d", name, entry.Dev, entry.Ino)
				if same := entry.Dev == original.Dev && entry.Ino == original.Ino; same != wantSame {
					t.Errorf("%s matches writer = %t, want %t", name, same, wantSame)
				}
			}
			checkEntry(src, stage.Name(), true)
			checkEntry(dst, "other", false)
			if err := stage.Publish(dst, "final"); err != nil {
				t.Errorf("publish: %v", err)
				if !errors.Is(err, containerfs.ErrPublicationUnverified) {
					return
				}
			}
			checkEntry(dst, "final", true)
		})
	}
}

func TestFIFOInControlDirDoesNotDeadlockReceiveOrRecovery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ctrlPath := filepath.Join(root, ControlDirName)

	badOpID := testID16[receivecontract.OperationID](0xa1)
	badOpDir := filepath.Join(ctrlPath, hex.EncodeToString(badOpID.Bytes()))
	if err := os.MkdirAll(badOpDir, privateDirMode); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(badOpDir, journalFileName), uint32(privateFileMode)); err != nil {
		t.Fatal(err)
	}

	// An unrelated receive must isolate the FIFO-poisoned sibling header without
	// blocking while holding dirLock.
	auth := newBoundAuthority(t, root)
	sel := testSelectionSpec(t, 0xa2)
	lookup, err := auth.SelectOperation(ctx, sel, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupCreateReady {
		_ = auth.Close()
		t.Fatalf("SelectOperation with FIFO sibling = (kind=%v, err=%v), want LookupCreateReady", lookup.Kind(), err)
	}
	art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](0xa3), "ok.bin", "ok.bin")
	if err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}
	op, err := auth.CreateOperation(ctx, lookup, art)
	if err != nil {
		_ = auth.Close()
		t.Fatalf("CreateOperation with FIFO sibling = %v, want nil", err)
	}
	goodIntent, _ := op.ReceiveIntent()
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}

	// Recovery listing must not wedge on the FIFO journal and must still report
	// the healthy sibling alongside unknownEntries.
	inv, err := ListOperations(ctx, root)
	if err != nil {
		t.Fatalf("ListOperations with FIFO sibling = %v, want nil", err)
	}
	if inv.Status() != RecoveryListNeedsAttention || !inv.UnknownEntries() || len(inv.Summaries()) != 1 ||
		inv.Summaries()[0].OperationID() != goodIntent.OperationID() {
		t.Fatalf("ListOperations = %+v, want needs-attention with unknownEntries and healthy op %v", inv, goodIntent.OperationID())
	}

	// Explicit discard must be able to remove the FIFO-poisoned scratch dir.
	if _, err := DiscardOperation(ctx, root, badOpID); err != nil {
		t.Fatalf("DiscardOperation on FIFO sibling = %v, want nil", err)
	}
	if _, err := os.Lstat(badOpDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("badOpDir still exists after discard: %v", err)
	}
}

func TestFIFOAuthorityRefFailsFastAndReleasesDirLock(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ctrlPath := filepath.Join(root, ControlDirName)
	if err := os.MkdirAll(ctrlPath, privateDirMode); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(ctrlPath, authorityIDFile), uint32(privateFileMode)); err != nil {
		t.Fatal(err)
	}

	auth := newBoundAuthority(t, root)
	defer auth.Close()

	sel := testSelectionSpec(t, 0xb1)
	lookup, err := auth.SelectOperation(ctx, sel, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupCreateReady {
		t.Fatalf("SelectOperation = (kind=%v, err=%v), want LookupCreateReady", lookup.Kind(), err)
	}
	art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](0xb2), "file.bin", "file.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := auth.CreateOperation(ctx, lookup, art); !errors.Is(err, ErrUnsafeNamespace) {
		t.Fatalf("CreateOperation with FIFO authority.id = %v, want ErrUnsafeNamespace", err)
	}

	// Confirm dirLock was released cleanly by re-acquiring it on the container.
	rootDir, err := containerfs.OpenExistingContainer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootDir.Close()
	lock, err := containerfs.AcquireDirLock(rootDir)
	if err != nil {
		t.Fatalf("AcquireDirLock after FIFO authority.id failure: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestUnixDeferredRollbackCertifyFailurePreservesSymlinkReplacement(t *testing.T) {
	t.Parallel()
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
		if err := os.Symlink(target, root); err != nil {
			t.Fatalf("symlink %q -> %q: %v", root, target, err)
		}
		return containerfs.Capabilities{}, fs.ErrPermission
	}
	if _, err := createSingleFileOperation(t, auth, 0xb9); err == nil {
		t.Fatal("expected CreateOperation to fail when certification fails")
	}
	info, err := os.Lstat(root)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s: want symlink preserved, got info=%v err=%v", root, info, err)
	}
	requireDirectory(t, target)
	requireDirectory(t, filepath.Join(base, "n"))
}
