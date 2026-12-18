//go:build windows || linux || darwin

package output

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func TestCleanupPendingLifecycleListedWithoutRegistryUnknownAndBlocksReopen(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	selA, intentA, _ := createPausedSingleFileOp(t, root, 0x91)
	_, intentB, _ := createPausedSingleFileOp(t, root, 0x95)
	opIDA := intentA.OperationID()
	opIDB := intentB.OperationID()

	rootDir, err := containerfs.OpenExistingContainer(root)
	if err != nil {
		t.Fatal(err)
	}
	ctrlDir, err := containerfs.OpenChildDir(rootDir, ControlDirName)
	if err != nil {
		_ = rootDir.Close()
		t.Fatal(err)
	}
	if err := persistCleanupPending(ctrlDir, hex.EncodeToString(opIDA.Bytes()), retirementIntent{mode: retireDiscardOutput}, AttentionCleanup); err != nil {
		t.Fatal(err)
	}
	// Repeated marking must be idempotent without churning state generations.
	if err := persistCleanupPending(ctrlDir, hex.EncodeToString(opIDA.Bytes()), retirementIntent{mode: retireDiscardOutput}, AttentionCleanup); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(ctrlDir.Close(), rootDir.Close()); err != nil {
		t.Fatal(err)
	}

	inv, err := ListOperations(ctx, root)
	if err != nil {
		t.Fatalf("ListOperations = %v", err)
	}
	if inv.Status() != RecoveryListReady || inv.UnknownEntries() || len(inv.Summaries()) != 2 {
		t.Fatalf("inventory = (status=%v unknown=%t count=%d)", inv.Status(), inv.UnknownEntries(), len(inv.Summaries()))
	}
	var gotA, gotB RecoverySummary
	for _, s := range inv.Summaries() {
		switch s.OperationID() {
		case opIDA:
			gotA = s
		case opIDB:
			gotB = s
		}
	}
	if !gotA.Valid() || gotA.State() != RecoveryOperationCleanupPending ||
		gotA.NeedsAttentionReason() != AttentionCleanup || len(gotA.Items()) != 0 {
		t.Fatalf("opA summary = %+v, want cleanup-pending with cleanup-uncertain and no items", gotA)
	}
	if !gotB.Valid() || gotB.State() != RecoveryOperationResumable {
		t.Fatalf("opB summary = %+v, want resumable", gotB)
	}

	// Neither automatic nor explicit-ID lookup may resurrect a cleanup-pending operation.
	byID, err := receivecontract.SelectOperationID(opIDA)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		selector receivecontract.OperationSelection
	}{
		{name: "automatic", selector: receivecontract.AutomaticOperation()},
		{name: "by_id", selector: byID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth, err := New(Config{RootPath: root})
			if err != nil {
				t.Fatal(err)
			}
			defer auth.Close()
			if err := auth.PrepareDestination(ctx); err != nil {
				t.Fatal(err)
			}
			lookup, err := auth.SelectOperation(ctx, selA, tc.selector)
			if err != nil || lookup.Kind() != LookupNeedsAttention || lookup.Attention() != AttentionCleanup {
				t.Fatalf("SelectOperation(%s) = (kind=%v attn=%q err=%v), want LookupNeedsAttention(%q)",
					tc.name, lookup.Kind(), lookup.Attention(), err, AttentionCleanup)
			}
		})
	}

	if summary, err := DiscardOperation(ctx, root, opIDB); err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation(opB) = (%+v, %v)", summary, err)
	}
	if summary, err := DiscardOperation(ctx, root, opIDA); err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation(opA) = (%+v, %v)", summary, err)
	}
	if _, err := os.Stat(filepath.Join(root, ControlDirName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("control dir survived final cleanup: %v", err)
	}
}

func TestRemoveOperationDirectoryDefersJournalOnUnixChildFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX read-only directory failure test requires non-root Unix")
	}
	ctx := context.Background()
	root := t.TempDir()
	_, intent, _ := createPausedSingleFileOp(t, root, 0x99)
	opID := intent.OperationID()
	opDir := filepath.Join(root, ControlDirName, hex.EncodeToString(opID.Bytes()))

	// The task owns flat files only. Deny unlink in their parent.
	if err := os.Chmod(opDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(opDir, 0o700) })

	summary, err := DiscardOperation(ctx, root, opID)
	if err == nil || summary.State() != RecoveryOperationCleanupPending || summary.NeedsAttentionReason() != AttentionCleanup {
		t.Fatalf("first DiscardOperation = (%+v, %v), want cleanup-pending with error", summary, err)
	}
	if _, statErr := os.Stat(filepath.Join(opDir, journalFileName)); statErr != nil {
		t.Fatalf("state.log was removed before stuck child cleared: %v", statErr)
	}

	inv, err := ListOperations(ctx, root)
	if err != nil || inv.Status() != RecoveryListReady || inv.UnknownEntries() || len(inv.Summaries()) != 1 ||
		inv.Summaries()[0].State() != RecoveryOperationCleanupPending {
		t.Fatalf("ListOperations after failed cleanup = (%+v, %v)", inv, err)
	}

	if err := os.Chmod(opDir, 0o700); err != nil {
		t.Fatal(err)
	}
	summary, err = DiscardOperation(ctx, root, opID)
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("retry DiscardOperation = (%+v, %v), want discarded", summary, err)
	}
	if _, statErr := os.Stat(filepath.Join(root, ControlDirName)); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("control dir survived retry discard: %v", statErr)
	}
}

func TestEmptyOperationDirListedAsCleanupPendingAndStaysRetryable(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	selA, intentA, _ := createPausedSingleFileOp(t, root, 0x9a)
	_, intentB, _ := createPausedSingleFileOp(t, root, 0x9e)
	opIDA := intentA.OperationID()
	opIDB := intentB.OperationID()
	opDirA := filepath.Join(root, ControlDirName, hex.EncodeToString(opIDA.Bytes()))

	// Simulate final rmdir failing or crashing right after state.log was unlinked.
	entries, err := os.ReadDir(opDirA)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(opDirA, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}

	inv, err := ListOperations(ctx, root)
	if err != nil {
		t.Fatalf("ListOperations = %v", err)
	}
	if inv.Status() != RecoveryListReady || inv.UnknownEntries() || len(inv.Summaries()) != 2 {
		t.Fatalf("inventory = (status=%v unknown=%t count=%d)", inv.Status(), inv.UnknownEntries(), len(inv.Summaries()))
	}
	var gotA, gotB RecoverySummary
	for _, s := range inv.Summaries() {
		switch s.OperationID() {
		case opIDA:
			gotA = s
		case opIDB:
			gotB = s
		}
	}
	if !gotA.Valid() || gotA.State() != RecoveryOperationCleanupPending ||
		gotA.NeedsAttentionReason() != AttentionCleanup || len(gotA.Items()) != 0 {
		t.Fatalf("empty opA summary = %+v, want cleanup-pending with cleanup-uncertain", gotA)
	}
	if !gotB.Valid() || gotB.State() != RecoveryOperationResumable {
		t.Fatalf("sibling opB summary = %+v, want resumable", gotB)
	}
	if _, statErr := os.Stat(opDirA); statErr != nil {
		t.Fatalf("read-only ListOperations mutated empty opDirA: %v", statErr)
	}

	// Explicit reopen by ID must refuse resurrection without creating task.lock inside opDirA.
	byID, err := receivecontract.SelectOperationID(opIDA)
	if err != nil {
		t.Fatal(err)
	}
	authByID, err := New(Config{RootPath: root})
	if err != nil {
		t.Fatal(err)
	}
	defer authByID.Close()
	if err := authByID.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	lookupByID, err := authByID.SelectOperation(ctx, selA, byID)
	if err != nil || lookupByID.Kind() != LookupNeedsAttention || lookupByID.Attention() != AttentionCleanup {
		t.Fatalf("SelectOperation(by_id) = (kind=%v attn=%q err=%v), want LookupNeedsAttention(%q)",
			lookupByID.Kind(), lookupByID.Attention(), err, AttentionCleanup)
	}
	afterEntries, err := os.ReadDir(opDirA)
	if err != nil || len(afterEntries) != 0 {
		t.Fatalf("SelectOperation(by_id) mutated empty opDirA: entries=%v err=%v", afterEntries, err)
	}

	// Automatic selection sees no journal left and stays free to create a fresh download.
	authAuto, err := New(Config{RootPath: root})
	if err != nil {
		t.Fatal(err)
	}
	defer authAuto.Close()
	if err := authAuto.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	lookupAuto, err := authAuto.SelectOperation(ctx, selA, receivecontract.AutomaticOperation())
	if err != nil || lookupAuto.Kind() != LookupCreateReady {
		t.Fatalf("SelectOperation(automatic) = (kind=%v err=%v), want LookupCreateReady", lookupAuto.Kind(), err)
	}

	if summary, err := DiscardOperation(ctx, root, opIDB); err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation(opB) = (%+v, %v)", summary, err)
	}
	if summary, err := DiscardOperation(ctx, root, opIDA); err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation(opA) = (%+v, %v)", summary, err)
	}
	if _, statErr := os.Stat(filepath.Join(root, ControlDirName)); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("control dir survived empty opA discard: %v", statErr)
	}
}

func TestMissingJournalPreservesStagingAndAllowsCleanupAfterReview(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	_, intent, _ := createPausedSingleFileOp(t, root, 0x9f)
	id := intent.OperationID()
	dir := filepath.Join(root, ControlDirName, hex.EncodeToString(id.Bytes()))
	parts := partFilesInOpDirForTest(t, dir)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	part := filepath.Join(dir, parts[0])
	if err := os.Remove(filepath.Join(dir, journalFileName)); err != nil {
		t.Fatal(err)
	}

	checkInventory := func(reason AttentionReason) {
		t.Helper()
		inv, err := ListOperations(ctx, root)
		if err != nil || inv.UnknownEntries() || len(inv.Summaries()) != 1 {
			t.Fatalf("missing journal inventory = %+v, %v", inv, err)
		}
		s := inv.Summaries()[0]
		if s.OperationID() != id || s.State() != RecoveryOperationCleanupPending || s.NeedsAttentionReason() != reason ||
			!s.ReceiveIntentDigest().IsZero() || s.StagedBytes() != 0 {
			t.Fatalf("expected cleanup only, reason %q, got %+v", reason, s)
		}
	}
	checkInventory(AttentionUnclaimed)
	summary, err := DiscardOperation(ctx, root, id)
	if !errors.Is(err, errUnclaimedStage) || summary.State() != RecoveryOperationCleanupPending ||
		summary.NeedsAttentionReason() != AttentionUnclaimed {
		t.Fatalf("unverified stage discard = %+v, %v", summary, err)
	}
	checkInventory(AttentionUnclaimed)
	requireScratchContents(t, part, retirementFirstHalf)
	moved := filepath.Join(root, "saved")
	if err := os.Rename(part, moved); err != nil {
		t.Fatal(err)
	}
	checkInventory(AttentionCleanup)
	if summary, err := DiscardOperation(ctx, root, id); err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("retry with just the verified lock = %+v, %v", summary, err)
	}
	requireDiscarded(t, dir)
	requireScratchContents(t, moved, retirementFirstHalf)
	if summary, err := DiscardOperation(ctx, root, id); err != nil || summary.State() != RecoveryOperationAlreadyAbsent ||
		summary.OperationID() != id {
		t.Fatalf("retry after removal = %+v, %v", summary, err)
	}
}

func TestMissingJournalWithUnsafeLockKeepsReviewVisible(t *testing.T) {
	root := t.TempDir()
	id := receivecontract.OperationID{0x44}
	dir := filepath.Join(root, ControlDirName, hex.EncodeToString(id.Bytes()))
	mkdirAll(t, filepath.Join(dir, taskLockFileName))
	part := filepath.Join(dir, "unverified.part")
	if err := os.WriteFile(part, []byte("keep"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if s, err := DiscardOperation(t.Context(), root, id); s.Valid() || err == nil {
		t.Fatalf("discard without lease = %+v, %v", s, err)
	}
	inv, err := ListOperations(t.Context(), root)
	if err != nil || inv.UnknownEntries() || len(inv.Summaries()) != 1 || inv.Summaries()[0].OperationID() != id ||
		inv.Summaries()[0].NeedsAttentionReason() != AttentionUnclaimed {
		t.Fatalf("lost review after lock failure = %+v, %v", inv, err)
	}
	requireScratchContents(t, part, "keep")
}

func TestMissingJournalNeverAuthorizesRemovalOfReplacedLock(t *testing.T) {
	root := t.TempDir()
	id := receivecontract.OperationID{0x42}
	dir := filepath.Join(root, ControlDirName, hex.EncodeToString(id.Bytes()))
	mkdirAll(t, dir)
	lock := filepath.Join(dir, taskLockFileName)
	replacement := receivecontract.OperationID{0x43}
	if err := os.WriteFile(lock, replacement.Bytes(), privateFileMode); err != nil {
		t.Fatal(err)
	}
	s, err := DiscardOperation(t.Context(), root, id)
	if err == nil || s.NeedsAttentionReason() != AttentionUnclaimed {
		t.Fatalf("unverified lock discard = %+v, %v", s, err)
	}
	requireScratchContents(t, lock, string(replacement.Bytes()))
}

func TestSettleCreateRecheckLookupLockedTranslatesClaimAndReopenOutcomes(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sel, intent, _ := createPausedSingleFileOp(t, root, 0xa1)
	opID := intent.OperationID()
	opDir := filepath.Join(root, ControlDirName, hex.EncodeToString(opID.Bytes()))

	// Empty the operation directory so claimOpUnderDirLock returns LookupNeedsAttention(AttentionCleanup).
	entries, err := os.ReadDir(opDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(opDir, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("empty dir claim translates to AttentionCleanup", func(t *testing.T) {
		stream, err := diagnostics.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}
		auth, err := New(Config{RootPath: root, Diagnostics: stream.Sink()})
		if err != nil {
			t.Fatal(err)
		}
		defer auth.Close()
		if err := auth.PrepareDestination(ctx); err != nil {
			t.Fatal(err)
		}
		auth.admission = &pendingAdmission{selection: sel}
		auth.stage = stageLookupHeld

		ctrlDir, err := containerfs.OpenChildDir(auth.root, ControlDirName)
		if err != nil {
			t.Fatal(err)
		}
		defer ctrlDir.Close()

		claimed, early, err := auth.claimOpUnderDirLock(ctx, ctrlDir, opID, false)
		if err != nil || claimed.taskLock != nil || early.kind != LookupNeedsAttention ||
			early.attention != AttentionCleanup || early.BlockingOperation() != opID {
			t.Fatalf("claimOpUnderDirLock(empty) = (claimed=%+v early=%+v err=%v), want LookupNeedsAttention(%q, %x)",
				claimed, early, err, AttentionCleanup, opID.Bytes())
		}

		settledErr := auth.settleCreateRecheckLookupLocked(early)
		attn, ok := errors.AsType[*AttentionError](settledErr)
		if !ok || attn == nil || attn.Reason != AttentionCleanup || attn.Operation != opID {
			t.Fatalf("settleCreateRecheckLookupLocked = %v, want *AttentionError(%q, %x)", settledErr, AttentionCleanup, opID.Bytes())
		}
		if !isAdmissionOutcomeError(settledErr) {
			t.Fatalf("AttentionError must bypass FailureCreate diagnostic wrapping")
		}
		if auth.admission != nil || auth.stage != stageStopped {
			t.Fatalf("authority state = (admission=%v stage=%v), want (nil, stageStopped)", auth.admission, auth.stage)
		}
		assertCreateOperationTraceDecision(t, stream, "needs_attention")

		afterEntries, err := os.ReadDir(opDir)
		if err != nil || len(afterEntries) != 0 {
			t.Fatalf("empty op dir was mutated during claim: entries=%v err=%v", afterEntries, err)
		}
	})

	var blockedOp receivecontract.OperationID
	blockedOp[0] = 0x5c
	cases := []struct {
		name         string
		lookup       ActiveLookup
		wantDecision string
		checkErr     func(t *testing.T, err error)
	}{
		{
			name:         "needs attention with invalid reason falls back to operation",
			lookup:       ActiveLookup{kind: LookupNeedsAttention, operationID: blockedOp, attention: AttentionNone},
			wantDecision: "needs_attention",
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				attn, ok := errors.AsType[*AttentionError](err)
				if !ok || attn == nil || attn.Reason != AttentionOperation || attn.Operation != blockedOp {
					t.Fatalf("err = %v, want *AttentionError(%q, %x)", err, AttentionOperation, blockedOp.Bytes())
				}
			},
		},
		{
			name:         "already running preserves blocking operation ID",
			lookup:       ActiveLookup{kind: LookupAlreadyRunning, operationID: blockedOp},
			wantDecision: "already_running",
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				if !errors.Is(err, ErrAlreadyRunning) {
					t.Fatalf("err = %v, want ErrAlreadyRunning", err)
				}
				running, ok := errors.AsType[*AlreadyRunningError](err)
				if !ok || running == nil || running.Operation != blockedOp {
					t.Fatalf("err = %v, want *AlreadyRunningError(%x)", err, blockedOp.Bytes())
				}
			},
		},
		{
			name:         "ambiguous",
			lookup:       ActiveLookup{kind: LookupAmbiguous},
			wantDecision: "ambiguous",
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				if !errors.Is(err, ErrAmbiguous) {
					t.Fatalf("err = %v, want ErrAmbiguous", err)
				}
			},
		},
		{
			name:   "unexpected lookup kind fails closed",
			lookup: ActiveLookup{kind: LookupNotFound},
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				if !errors.Is(err, transfer.ErrInvalidOutputBinding) {
					t.Fatalf("err = %v, want ErrInvalidOutputBinding", err)
				}
				if isAdmissionOutcomeError(err) {
					t.Fatalf("ErrInvalidOutputBinding must not be treated as an admission outcome")
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := diagnostics.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			auth, err := New(Config{RootPath: root, Diagnostics: stream.Sink()})
			if err != nil {
				t.Fatal(err)
			}
			auth.admission = &pendingAdmission{selection: sel}
			auth.stage = stageLookupHeld

			gotErr := auth.settleCreateRecheckLookupLocked(tc.lookup)
			tc.checkErr(t, gotErr)
			if auth.admission != nil || auth.stage != stageStopped {
				t.Fatalf("authority state = (admission=%v stage=%v), want (nil, stageStopped)", auth.admission, auth.stage)
			}
			if tc.wantDecision != "" {
				assertCreateOperationTraceDecision(t, stream, tc.wantDecision)
			}
		})
	}
}

func TestCreateOperationRecheckSurfacesAttentionErrorForCleanupPending(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sel := testSelectionSpec(t, 0xa3)

	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := New(Config{RootPath: root, Diagnostics: stream.Sink()})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	if err := auth.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	lookup, err := auth.SelectOperation(ctx, sel, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupCreateReady {
		t.Fatalf("SelectOperation = (kind=%v err=%v), want LookupCreateReady", lookup.Kind(), err)
	}

	// Another instance creates a matching operation and leaves it cleanup-pending
	// before auth enters CreateOperation's automatic uniqueness re-check.
	_, intent, fileID := createPausedSingleFileOp(t, root, 0xa3)
	rootDir, err := containerfs.OpenExistingContainer(root)
	if err != nil {
		t.Fatal(err)
	}
	ctrlDir, err := containerfs.OpenChildDir(rootDir, ControlDirName)
	if err != nil {
		_ = rootDir.Close()
		t.Fatal(err)
	}
	if err := persistCleanupPending(ctrlDir, hex.EncodeToString(intent.OperationID().Bytes()), retirementIntent{mode: retireDiscardOutput}, AttentionCleanup); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(ctrlDir.Close(), rootDir.Close()); err != nil {
		t.Fatal(err)
	}

	art, err := receivecontract.NewSingleFileDirectoryTree(fileID, "cleanup-recheck.bin", "cleanup-recheck.bin")
	if err != nil {
		t.Fatal(err)
	}
	op, createErr := auth.CreateOperation(ctx, lookup, art)
	if op != nil {
		t.Fatalf("CreateOperation unexpectedly returned operation %+v", op)
	}
	attn, ok := errors.AsType[*AttentionError](createErr)
	if !ok || attn == nil || attn.Reason != AttentionCleanup {
		t.Fatalf("CreateOperation = %v, want *AttentionError(%q)", createErr, AttentionCleanup)
	}
	if _, hasDiag := DiagnosticFor(createErr); hasDiag {
		t.Fatalf("CreateOperation wrapped AttentionError in failure diagnostic: %v", createErr)
	}
	assertCreateOperationTraceDecision(t, stream, "needs_attention")

	if _, retryErr := auth.CreateOperation(ctx, lookup, art); !errors.Is(retryErr, transfer.ErrInvalidOutputBinding) {
		t.Fatalf("retry CreateOperation on stopped authority = %v, want ErrInvalidOutputBinding", retryErr)
	}
}

func assertCreateOperationTraceDecision(t *testing.T, stream *diagnostics.Stream, wantDecision string) {
	t.Helper()
	for {
		select {
		case rec := <-stream.Records():
			p := rec.Payload()
			if p.Get("runtime_operation").Text() == "create_operation" &&
				p.Get("runtime_decision").Text() == wantDecision {
				return
			}
		default:
			t.Fatalf("missing filesystem_output trace with runtime_operation=create_operation runtime_decision=%s", wantDecision)
		}
	}
}

func TestRetireControlDirEarlyFailuresRecordCleanupPendingBeforeRelease(t *testing.T) {
	ctx := context.Background()

	openPausedOp := func(t *testing.T, root string, seed byte) (*Authority, *Operation, transfer.ReceiveIntent) {
		t.Helper()
		auth, op, intent := openActiveSingleFileOp(t, root, seed)
		session, err := auth.OpenOperation(ctx, op)
		if err != nil {
			_ = auth.Close()
			t.Fatal(err)
		}
		fileID := testID16[catalog.FileID](seed + 2)
		f := testSingleFileMaterialization(t, session, intent, fileID, seed+3, retirementFileName, uint64(len(retirementFullPayload)))
		start, err := session.BeginFile(ctx, f)
		if err != nil {
			_ = auth.Close()
			t.Fatal(err)
		}
		tx, _, ok := start.Transaction()
		if !ok {
			_ = auth.Close()
			t.Fatal("expected file transaction")
		}
		if err := tx.WriteRange(ctx, 0, []byte(retirementFirstHalf)); err != nil {
			_ = auth.Close()
			t.Fatal(err)
		}
		if _, err := tx.Pause(ctx); err != nil {
			_ = auth.Close()
			t.Fatal(err)
		}
		if _, err := session.PauseTree(ctx); err != nil {
			_ = auth.Close()
			t.Fatal(err)
		}
		return auth, op, intent
	}

	assertCleanupPendingAndRetryable := func(t *testing.T, root string, intent transfer.ReceiveIntent) {
		t.Helper()
		opID := intent.OperationID()
		inv, err := ListOperations(ctx, root)
		if err != nil || inv.Status() != RecoveryListReady || inv.UnknownEntries() ||
			len(inv.Summaries()) != 1 || inv.Summaries()[0].OperationID() != opID ||
			inv.Summaries()[0].State() != RecoveryOperationCleanupPending ||
			inv.Summaries()[0].NeedsAttentionReason() != AttentionCleanup ||
			len(inv.Summaries()[0].Items()) != 0 {
			t.Fatalf("ListOperations after early retirement failure = (%+v, %v), want cleanup-pending", inv, err)
		}

		byID, err := receivecontract.SelectOperationID(opID)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name     string
			selector receivecontract.OperationSelection
		}{
			{name: "automatic", selector: receivecontract.AutomaticOperation()},
			{name: "by_id", selector: byID},
		} {
			reopen, err := New(Config{RootPath: root})
			if err != nil {
				t.Fatal(err)
			}
			if err := reopen.PrepareDestination(ctx); err != nil {
				_ = reopen.Close()
				t.Fatal(err)
			}
			lookup, lookupErr := reopen.SelectOperation(ctx, intent.SelectionSpec(), tc.selector)
			_ = reopen.Close()
			if lookupErr != nil || lookup.Kind() != LookupNeedsAttention || lookup.Attention() != AttentionCleanup {
				t.Fatalf("SelectOperation(%s) = (kind=%v attn=%q err=%v), want LookupNeedsAttention(%q)",
					tc.name, lookup.Kind(), lookup.Attention(), lookupErr, AttentionCleanup)
			}
		}

		if summary, err := DiscardOperation(ctx, root, opID); err != nil || summary.State() != RecoveryOperationDiscarded {
			t.Fatalf("retry DiscardOperation = (%+v, %v), want discarded", summary, err)
		}
		if _, statErr := os.Stat(filepath.Join(root, ControlDirName)); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("control dir survived retry discard: %v", statErr)
		}
	}

	t.Run("dirLockFailure", func(t *testing.T) {
		root := t.TempDir()
		auth, op, intent := openPausedOp(t, root, 0xa8)
		defer auth.Close()

		lockErr := errors.New("injected dir lock failure")
		retired, err := retireControlDirWith(
			auth.root,
			op.opDirName,
			op.retirementHooks(),
			func(*containerfs.Dir) (*containerfs.DirLock, error) { return nil, lockErr },
			containerfs.OpenChildDir,
		)
		if retired || !errors.Is(err, lockErr) {
			t.Fatalf("retireControlDirWith(dirLock fail) = (retired=%t, err=%v), want (false, %v)", retired, err, lockErr)
		}
		assertCleanupPendingAndRetryable(t, root, intent)
	})

	t.Run("controlDirOpenFailure", func(t *testing.T) {
		root := t.TempDir()
		auth, op, intent := openPausedOp(t, root, 0xa9)
		defer auth.Close()

		// Simulate a journal exceeding the compaction threshold to verify
		// cleanup_pending recording never triggers compaction on a failure path.
		op.journal.mu.Lock()
		op.journal.state.lineCount = journalCompactMinLines + 16
		op.journal.mu.Unlock()

		openErr := fs.ErrPermission
		retired, err := retireControlDirWith(
			auth.root,
			op.opDirName,
			op.retirementHooks(),
			containerfs.AcquireDirLock,
			func(*containerfs.Dir, string) (*containerfs.Dir, error) { return nil, openErr },
		)
		if retired || !errors.Is(err, openErr) {
			t.Fatalf("retireControlDirWith(openCtrl fail) = (retired=%t, err=%v), want (false, %v)", retired, err, openErr)
		}
		journalPath := filepath.Join(root, ControlDirName, op.opDirName, journalFileName)
		raw, readErr := os.ReadFile(journalPath)
		if readErr != nil || bytes.Count(raw, []byte("\n")) != 3 {
			t.Fatalf("state.log after cleanup_pending write = (lines=%d err=%v), want 3 uncompacted lines",
				bytes.Count(raw, []byte("\n")), readErr)
		}
		assertCleanupPendingAndRetryable(t, root, intent)
	})

	t.Run("releaseFailure", func(t *testing.T) {
		root := t.TempDir()
		auth, op, intent := openPausedOp(t, root, 0xaa)
		defer auth.Close()

		releaseErr := errors.New("injected handle close failure")
		hooks := op.retirementHooks()
		baseRelease := hooks.release
		hooks.release = func() error {
			return errors.Join(baseRelease(), releaseErr)
		}
		retired, err := retireControlDir(auth.root, op.opDirName, hooks)
		if retired || !errors.Is(err, releaseErr) {
			t.Fatalf("retireControlDir(release fail) = (retired=%t, err=%v), want (false, %v)", retired, err, releaseErr)
		}
		assertCleanupPendingAndRetryable(t, root, intent)
	})

	t.Run("markFailureEmitsTraceWithoutMaskingPrimaryError", func(t *testing.T) {
		root := t.TempDir()
		stream, err := diagnostics.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}
		auth, err := New(Config{RootPath: root, CreateRoot: true, Diagnostics: stream.Sink()})
		if err != nil {
			t.Fatal(err)
		}
		defer auth.Close()
		if err := auth.PrepareDestination(ctx); err != nil {
			t.Fatal(err)
		}
		sel := testSelectionSpec(t, 0xab)
		lookup, err := auth.SelectOperation(ctx, sel, receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != LookupCreateReady {
			t.Fatalf("SelectOperation = (%v, %v)", lookup.Kind(), err)
		}
		art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](0xad), retirementFileName, retirementFileName)
		if err != nil {
			t.Fatal(err)
		}
		op, err := auth.CreateOperation(ctx, lookup, art)
		if err != nil {
			t.Fatal(err)
		}

		op.journal.mu.Lock()
		op.journal.appendHook = func(kind string) error {
			if kind == "meta" {
				return errors.New("disk full")
			}
			return nil
		}
		op.journal.mu.Unlock()

		openErr := errors.New("control dir locked")
		retired, retireErr := retireControlDirWith(
			auth.root,
			op.opDirName,
			op.retirementHooks(),
			containerfs.AcquireDirLock,
			func(*containerfs.Dir, string) (*containerfs.Dir, error) { return nil, openErr },
		)
		if retired || !errors.Is(retireErr, openErr) {
			t.Fatalf("retireControlDirWith = (retired=%t, err=%v), want (false, %v)", retired, retireErr, openErr)
		}
		if !op.closed {
			t.Fatal("operation resources were not closed after failed cleanup_pending write")
		}
		sawMarkFailed := false
		for !sawMarkFailed {
			select {
			case rec := <-stream.Records():
				p := rec.Payload()
				if p.Get("runtime_operation").Text() == "mark_cleanup_pending" &&
					p.Get("runtime_decision").Text() == "failed" {
					sawMarkFailed = true
				}
			default:
				t.Fatal("missing filesystem_output trace for failed mark_cleanup_pending")
			}
		}
	})

	t.Run("normalRetirementWritesZeroExtraMetaRecords", func(t *testing.T) {
		for _, mode := range []string{"discard", "complete"} {
			t.Run(mode, func(t *testing.T) {
				root := t.TempDir()
				seed := byte(0xb5)
				if mode == "complete" {
					seed = 0xb9
				}
				auth, op, intent := openActiveSingleFileOp(t, root, seed)
				defer auth.Close()

				metaAppends := 0
				op.journal.mu.Lock()
				op.journal.appendHook = func(kind string) error {
					if kind == "meta" {
						metaAppends++
					}
					return nil
				}
				op.journal.mu.Unlock()

				if mode == "discard" {
					if err := op.Discard(ctx); err != nil {
						t.Fatalf("Operation.Discard = %v", err)
					}
				} else {
					session, err := auth.OpenOperation(ctx, op)
					if err != nil {
						t.Fatal(err)
					}
					fileID := testID16[catalog.FileID](seed + 2)
					f := testSingleFileMaterialization(t, session, intent, fileID, seed+3, retirementFileName, uint64(len(retirementFullPayload)))
					start, err := session.BeginFile(ctx, f)
					if err != nil {
						t.Fatal(err)
					}
					tx, _, ok := start.Transaction()
					if !ok {
						t.Fatal("expected transaction")
					}
					if err := tx.WriteRange(ctx, 0, []byte(retirementFullPayload)); err != nil {
						t.Fatal(err)
					}
					if _, err := tx.Commit(ctx); err != nil {
						t.Fatal(err)
					}
					if _, err := session.FinalizeTree(ctx, transfer.TreeFinalization{Outcome: transfer.DirectTreeOutcomeSuccess}); err != nil {
						t.Fatalf("FinalizeTree(Success) = %v", err)
					}
				}
				if metaAppends != 0 {
					t.Fatalf("normal %s retirement appended %d extra meta records, want 0", mode, metaAppends)
				}
			})
		}
	})
}
