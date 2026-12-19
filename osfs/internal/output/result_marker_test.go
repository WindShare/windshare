//go:build windows || linux || darwin

package output

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func TestResultRootEvidenceIsExclusive(t *testing.T) {
	const root = receivecontract.ContainerEntryResultRoot
	const file = receivecontract.ContainerEntrySingleFile
	native := resultRootIdentity{Method: rootByNativeID, NativeID: containerfs.NumberedDirIdentity(42).NativeID}
	for _, tc := range []struct {
		kind receivecontract.ContainerEntryKind
		id   resultRootIdentity
	}{
		{root, resultRootIdentity{}},
		{root, resultRootIdentity{Method: rootByNativeID}},
		{root, resultRootIdentity{Method: rootByNativeID, NativeID: "native-v1:bad"}},
		{root, resultRootIdentity{Method: rootByMarker, NativeID: native.NativeID}},
		{root, resultRootIdentity{Method: rootByReservation, NativeID: native.NativeID}},
		{root, resultRootIdentity{Method: "unknown"}},
		{file, resultRootIdentity{Method: rootByMarker}},
		{file, native},
	} {
		if tc.id.validFor(tc.kind) {
			t.Fatalf("accepted invalid evidence %+v", tc)
		}
	}
}

// Exercise portable evidence even when ordinary unit tests run on NTFS or ext4.
// The image suite independently checks the filesystem-specific selection.
func openMarkerReservation(t *testing.T) (*Authority, *Operation, string) {
	t.Helper()
	owner, op, intent := openActiveResultRootOp(t, t.TempDir(), 0x74, "photos")
	t.Cleanup(func() { _ = owner.Close() })
	res, _ := intent.MaterializationPlan().DestinationReservation()
	if op.journal.meta().ResultRoot.Method != rootByMarker {
		if err := publishResultMarker(op.opDir, op.resultDir, res); err != nil {
			t.Fatal(err)
		}
	}
	op.journal.mu.Lock()
	op.journal.state.meta.ResultRoot = resultRootIdentity{Method: rootByMarker}
	err := op.journal.compactLocked()
	op.journal.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return owner, op, filepath.Join(op.resultDir.Path(), resultMarkerName(res))
}

func TestMarkerConflictPreservesUnownedEntryAndJournal(t *testing.T) {
	owner, op, marker := openMarkerReservation(t)
	root, intent := owner.root.Path(), op.intent
	journal := filepath.Join(op.opDir.Path(), journalFileName)
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	foreign := append(original, '!')
	if err := os.WriteFile(marker, foreign, privateFileMode); err != nil {
		t.Fatal(err)
	}
	var first []byte
	for range 2 {
		a := newBoundAuthority(t, root)
		lookup, err := a.SelectOperation(t.Context(), intent.SelectionSpec(), receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != LookupNeedsAttention || lookup.Attention() != AttentionDestination {
			t.Fatalf("changed marker was accepted: %v %v %v", lookup.Kind(), lookup.Attention(), err)
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(journal)
		if err != nil || (first != nil && !bytes.Equal(first, got)) {
			t.Fatalf("repeated conflict changed journal: %v", err)
		}
		first = got
	}
	summary, err := DiscardOperation(t.Context(), root, intent.OperationID())
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("discard = %v, %v", summary.State(), err)
	}
	if got, err := os.ReadFile(marker); err != nil || !bytes.Equal(got, foreign) {
		t.Fatalf("discard touched unrelated file: %q, %v", got, err)
	}
}

func TestDiscardOperationRemovesOwnedMarkerWithoutTaskLock(t *testing.T) {
	owner, op, marker := openMarkerReservation(t)
	root, id := owner.root.Path(), op.intent.OperationID()
	lockPath := filepath.Join(op.opDir.Path(), taskLockFileName)
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	// A partial cleanup can remove task.lock while leaving state.log for retry.
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	summary, err := DiscardOperation(t.Context(), root, id)
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("discard = %v, %v", summary.State(), err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("discard left an owned marker: %v", err)
	}
}

func TestAbortedRetirementKeepsMarkerUntilDiscard(t *testing.T) {
	owner, op, marker := openMarkerReservation(t)
	root, id := owner.root.Path(), op.intent.OperationID()
	if err := op.retirementHooks().abortBeforeRemove(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("abort lost ownership evidence: %v", err)
	}
	inventory, err := ListOperations(t.Context(), root)
	if rows := inventory.Summaries(); err != nil || len(rows) != 1 || rows[0].State() != RecoveryOperationCleanupPending {
		t.Fatalf("aborted retirement exposed resume: %v %v", rows, err)
	}
	if _, err := DiscardOperation(t.Context(), root, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cleanup left a marker: %v", err)
	}
}

func TestMarkerRetirementToleratesOnlyTimePermissionErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		restoreErr error
		wantDenied bool
	}{
		{"non-owner", syscall.EPERM, true},
		{"access denied", &os.PathError{Op: "utimensat", Err: syscall.EACCES}, true},
		{"storage failure", syscall.EIO, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, op, marker := openMarkerReservation(t)
			scratch := op.opDir.Path()
			stream, err := diagnostics.NewStream(8, nil)
			if err != nil {
				t.Fatal(err)
			}
			owner.diagnostics = stream.Sink()
			hooks := op.retirementHooksWith(func(*containerfs.Dir, time.Time) error {
				if _, statErr := os.Lstat(marker); !errors.Is(statErr, fs.ErrNotExist) {
					t.Errorf("marker still present at time restoration: %v", statErr)
				}
				return tc.restoreErr
			})
			retired, err := retireControlDir(owner.root, op.opDirName, hooks)
			stream.Close()
			var denied bool
			for rec := range stream.Records() {
				if rec.Payload().Get("runtime_decision").Text() == "mtime_restore_denied" &&
					rec.Correlation().Get("receive_operation_id").Text() == diagnostics.Identity(op.intent.OperationID().Bytes()).Text() {
					denied = true
				}
			}
			if denied != tc.wantDenied {
				t.Errorf("mtime denial trace = %t, want %t", denied, tc.wantDenied)
			}
			_, statErr := os.Stat(scratch)
			if tc.wantDenied {
				if !retired || err != nil || !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("permission error blocked cleanup: retired=%t err=%v scratch=%v", retired, err, statErr)
				}
			} else if retired || !errors.Is(err, tc.restoreErr) || statErr != nil {
				t.Fatalf("storage failure lost: retired=%t err=%v scratch=%v", retired, err, statErr)
			}
		})
	}
}

func TestOwnedMarkerRetirementPreservesRootTime(t *testing.T) {
	t.Run("retire empty root", func(t *testing.T) {
		_, op, marker := openMarkerReservation(t)
		path := op.resultDir.Path()
		when := time.Date(2022, time.April, 8, 10, 0, 0, 0, time.UTC)
		if err := containerfs.SetDirModifiedTime(op.resultDir, when); err != nil {
			t.Fatal(err)
		}
		if err := op.Retire(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(marker); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("retired marker still present: %v", err)
		}
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(when) {
			t.Fatalf("retirement changed result directory time: %v %v", info, err)
		}
	})
	t.Run("discard root with kept file", func(t *testing.T) {
		_, op, marker := openMarkerReservation(t)
		path := op.resultDir.Path()
		if err := os.WriteFile(filepath.Join(path, "kept.txt"), []byte("kept"), 0o644); err != nil {
			t.Fatal(err)
		}
		when := time.Date(2022, time.April, 8, 10, 0, 0, 0, time.UTC)
		if err := containerfs.SetDirModifiedTime(op.resultDir, when); err != nil {
			t.Fatal(err)
		}
		if err := op.Discard(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(marker); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("discarded marker still present: %v", err)
		}
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(when) {
			t.Fatalf("discard changed kept result directory time: %v %v", info, err)
		}
	})
}
