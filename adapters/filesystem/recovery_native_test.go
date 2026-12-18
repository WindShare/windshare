//go:build windows || linux

package filesystem

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/engine/recovery"
)

const nativeResumeControlDirectoryName = ".windshare-tmp"

func TestFilesystemResumeInventoryBindsExplicitRootWithoutCreatingGlobalState(t *testing.T) {
	root := newResumeCertifiedOutputTestRoot(t)
	inventory, err := recovery.Inspect(context.Background(), Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil || len(snapshot.Operations) != 0 || snapshot.RegistryUnknown {
		t.Fatalf("empty native inventory=(%+v, %v)", snapshot, err)
	}
	reader := Recovery(RecoveryConfig{RootPath: root})
	if op, err := reader.Lookup(t.Context(), receivecontract.OperationID{1}); op != nil || err != nil {
		t.Fatalf("absent lookup: %+v, %v", op, err)
	}
	if _, err := reader.Lookup(t.Context(), receivecontract.OperationID{}); !errors.Is(err, recovery.ErrContract) {
		t.Fatalf("zero ID: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("read-only inventory created State: entries=%v err=%v", entries, err)
	}
}

func TestFilesystemResumeInventoryNeverCreatesAMissingRequestedRoot(t *testing.T) {
	parent := newResumeCertifiedOutputTestRoot(t)
	missing := filepath.Join(parent, "missing")
	if _, err := recovery.Inspect(context.Background(), Recovery(RecoveryConfig{RootPath: missing})); err == nil {
		t.Fatal("missing resume root was accepted")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing root was mutated: %v", err)
	}
}

func TestFilesystemResumeInventoryRestartsAndDiscardsExactOperationWithoutDeletingForeignObjects(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)
	authority, intent := createNativeResumeOperation(t, ctx, root, 1)
	reservation, ok := intent.MaterializationPlan().DestinationReservation()
	if !ok {
		t.Fatal("operation omitted its named destination reservation")
	}
	foreignPath := filepath.Join(root, reservation.PhysicalName(), "foreign.txt")
	foreignContent := []byte("foreign content must survive discard")
	if err := os.WriteFile(foreignPath, foreignContent, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := authority.Close(); err != nil {
		t.Fatal(err)
	}

	// Closing the original authority simulates a process boundary: the command
	// must reacquire root identity, registry ownership, and the exact operation.
	inventory, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil || len(snapshot.Operations) != 1 {
		t.Fatalf("Operations=(%+v, %v)", snapshot.Operations, err)
	}
	wantOperation := intent.OperationID()
	if snapshot.Operations[0].ID != wantOperation ||
		snapshot.Operations[0].State != recovery.OperationIncomplete ||
		snapshot.Operations[0].Running || len(snapshot.Operations[0].BlockedItems) != 0 {
		t.Fatalf("projected operation=%+v", snapshot.Operations[0])
	}
	result := inventory.Discard(ctx, snapshot.Operations[0].ID)
	report, err := result.Report, result.Err
	if err != nil || report.Status != recovery.Discarded || report.ID != wantOperation {
		t.Fatalf("discard report=(%+v, %v)", report, err)
	}
	got, err := os.ReadFile(foreignPath)
	if err != nil || !bytes.Equal(got, foreignContent) {
		t.Fatalf("foreign object changed: content=%q err=%v", got, err)
	}

	reopened, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatal(err)
	}
	after, err := reopened.Snapshot()
	if err != nil || len(after.Operations) != 0 {
		t.Fatalf("terminal provenance remained after cleanup: snapshot=%+v err=%v", after, err)
	}
}

func TestFilesystemResumeInventoryReportsLeaseContentionWithoutCheckpointGuessing(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)
	authority, _ := createNativeResumeOperation(t, ctx, root, 2)
	t.Cleanup(func() { _ = authority.Close() })

	inventory, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil || len(snapshot.Operations) != 1 || !snapshot.Operations[0].Running ||
		len(snapshot.Operations[0].BlockedItems) != 0 {
		t.Fatalf("busy snapshot=(%+v, %v)", snapshot, err)
	}
	if result := inventory.Discard(ctx, snapshot.Operations[0].ID); !errors.Is(result.Err, recovery.ErrBusy) && result.Failure.Kind != recovery.FailureBusy {
		t.Fatalf("busy discard result=%+v", result)
	}
}

func TestFilesystemResumeRunnerPreservesCorruptUnknownControlOwnership(t *testing.T) {
	root := newResumeCertifiedOutputTestRoot(t)
	foreignControl := filepath.Join(root, nativeResumeControlDirectoryName)
	content := []byte("not WindShare-owned control State")
	if err := os.WriteFile(foreignControl, content, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := recovery.Inspect(context.Background(), Recovery(RecoveryConfig{RootPath: root}))
	var failure *recovery.Failure
	if !errors.As(err, &failure) || failure.Detail.Stage != output.FailureDestinationBinding {
		t.Fatalf("unverified control ownership error=%v", err)
	}
	got, err := os.ReadFile(foreignControl)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("unknown control object changed: content=%q err=%v", got, err)
	}
}

func createNativeResumeOperation(
	t *testing.T,
	ctx context.Context,
	root string,
	seed byte,
) (output.Authority, transfer.ReceiveIntent) {
	t.Helper()
	authority, err := FilesystemOutput{RootPath: root, CreateRoot: true}.NewOutputAuthority(output.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var share catalog.ShareInstance
	share[0] = seed
	var syntheticRoot catalog.DirectoryID
	syntheticRoot[0] = seed + 1
	rules, err := transfer.NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(share, syntheticRoot, rules)
	if err != nil {
		t.Fatal(err)
	}
	if err := authority.PrepareDestination(ctx); err != nil {
		t.Fatalf("PrepareDestination() = %v", err)
	}
	lookup, err := authority.SelectOperation(ctx, selection, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind != output.OutputLookupCreateReady || lookup.Reservation == nil {
		t.Fatalf("active lookup = (%+v, %v)", lookup, err)
	}
	artifact, err := receivecontract.NewResultRootDirectoryTree(
		receivecontract.NewSyntheticSelectionResultRoot(),
	)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := lookup.Reservation.Create(ctx, artifact)
	if err != nil {
		t.Fatal(err)
	}
	return authority, operation.Intent
}

func newResumeCertifiedOutputTestRoot(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	testBase := filepath.Join(home, ".windshare-test-temp")
	if err := os.MkdirAll(testBase, 0o700); err != nil {
		t.Fatal(err)
	}
	reserved, err := os.MkdirTemp(testBase, ".windshare-resume-command-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(reserved); err != nil {
			t.Errorf("remove certified resume command test root: %v", err)
		}
	})
	return reserved
}

func TestFilesystemRecoveryStaleSelectionCannotDiscardReplacementOperation(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)
	original, intent := createNativeResumeOperation(t, ctx, root, 10)
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	inventory, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatal(err)
	}
	if report, err := Recovery(RecoveryConfig{RootPath: root}).Discard(ctx, intent.OperationID(), receivecontract.DiscardAllowProgressLoss); err != nil || report.Status != recovery.Discarded {
		t.Fatalf("concurrent discard=(%+v, %v)", report, err)
	}
	replacement, replacementIntent := createNativeResumeOperation(t, ctx, root, 20)
	if err := replacement.Close(); err != nil {
		t.Fatal(err)
	}
	result := inventory.Discard(ctx, intent.OperationID())
	if result.Successful() || result.Failure == nil || result.Failure.Kind != recovery.FailureChanged {
		t.Fatalf("stale selection=%+v", result)
	}
	current, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := current.Snapshot()
	if err != nil || len(snapshot.Operations) != 1 || snapshot.Operations[0].ID != replacementIntent.OperationID() {
		t.Fatalf("replacement operation changed: snapshot=%+v err=%v", snapshot, err)
	}
}

func TestFilesystemRecoveryDiscardRejectsReplacedOperationIdentityAndPreservesData(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)
	original, originalIntent := createNativeResumeOperation(t, ctx, root, 30)
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}

	// Inspect captures the listed identity before releasing all locks, matching
	// the interactive confirmation gap before Discard reacquires them.
	inventory, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatal(err)
	}

	replacement, replacementIntent := createNativeResumeOperation(t, ctx, root, 40)
	if err := replacement.Close(); err != nil {
		t.Fatal(err)
	}
	originalDir := filepath.Join(root, nativeResumeControlDirectoryName, hex.EncodeToString(originalIntent.OperationID().Bytes()))
	replacementDir := filepath.Join(root, nativeResumeControlDirectoryName, hex.EncodeToString(replacementIntent.OperationID().Bytes()))
	if err := os.RemoveAll(originalDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacementDir, originalDir); err != nil {
		t.Fatal(err)
	}
	payloadPath := filepath.Join(originalDir, "retained.part")
	payloadContent := []byte("replacement operation data must survive")
	if err := os.WriteFile(payloadPath, payloadContent, 0o600); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(originalDir, "task.lock")
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	reader := Recovery(RecoveryConfig{RootPath: root})
	if op, err := reader.Lookup(ctx, originalIntent.OperationID()); op != nil || !errors.Is(err, output.ErrOperationChanged) {
		t.Fatalf("replaced identity lookup returned %+v, %v", op, err)
	}
	result := inventory.Discard(ctx, originalIntent.OperationID())
	if result.Successful() || result.Failure == nil ||
		result.Failure.Kind != recovery.FailureChanged ||
		result.Failure.Reason != "operation-no-longer-matches" ||
		!errors.Is(result.Err, output.ErrOperationChanged) {
		t.Fatalf("replaced-identity discard=%+v", result)
	}
	gotPayload, err := os.ReadFile(payloadPath)
	if err != nil || !bytes.Equal(gotPayload, payloadContent) {
		t.Fatalf("replacement payload changed: content=%q err=%v", gotPayload, err)
	}
	if _, err := os.Lstat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused discard created task.lock in replaced dir: %v", err)
	}
}

func TestFilesystemResumeInventoryListsSiblingWhenRunningOperationHasRevisionConflict(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)

	siblingAuth, siblingIntent := createNativeResumeOperation(t, ctx, root, 50)
	if err := siblingAuth.Close(); err != nil {
		t.Fatal(err)
	}

	conflictedAuth, conflictedSession, conflictedIntent, conflictPath := openRunningConflictedNativeOperation(t, ctx, root, 60)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = conflictedAuth.Close()
		}
	})

	inventory, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatalf("Inspect() with running conflicted operation = %v, want nil", err)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil || snapshot.RegistryUnknown || len(snapshot.Operations) != 2 {
		t.Fatalf("running snapshot = (%+v, %v), want 2 operations", snapshot, err)
	}

	byID := make(map[receivecontract.OperationID]recovery.Operation, len(snapshot.Operations))
	for _, op := range snapshot.Operations {
		byID[op.ID] = op
	}
	runningOp, ok := byID[conflictedIntent.OperationID()]
	if !ok || !runningOp.Running || runningOp.State != recovery.OperationIncomplete ||
		runningOp.Attention != recovery.AttentionNone || len(runningOp.BlockedItems) != 0 {
		t.Fatalf("running conflicted op = (%+v, found=%t), want running incomplete without blocked items", runningOp, ok)
	}
	siblingOp, ok := byID[siblingIntent.OperationID()]
	if !ok || siblingOp.Running || siblingOp.State != recovery.OperationIncomplete || len(siblingOp.BlockedItems) != 0 {
		t.Fatalf("sibling op = (%+v, found=%t), want idle incomplete", siblingOp, ok)
	}

	reader := Recovery(RecoveryConfig{RootPath: root})
	if op, err := reader.Lookup(ctx, runningOp.ID); err != nil || op == nil || !op.Running || len(op.BlockedItems) != 0 {
		t.Fatalf("busy lookup: %+v, %v", op, err)
	}
	if busyResult := inventory.Discard(ctx, runningOp.ID); busyResult.Failure == nil || busyResult.Failure.Kind != recovery.FailureBusy {
		t.Fatalf("discard running conflicted op = %+v, want FailureBusy", busyResult)
	}
	if siblingResult := inventory.Discard(ctx, siblingOp.ID); !siblingResult.Successful() {
		t.Fatalf("discard idle sibling while conflicted op runs = %+v, want success", siblingResult)
	}

	if _, err := conflictedSession.PauseTree(ctx); err != nil {
		t.Fatal(err)
	}
	if err := conflictedAuth.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true

	afterClose, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatalf("Inspect() after closing conflicted operation = %v", err)
	}
	afterSnapshot, err := afterClose.Snapshot()
	if err != nil || len(afterSnapshot.Operations) != 1 {
		t.Fatalf("idle snapshot = (%+v, %v), want 1 operation", afterSnapshot, err)
	}
	idleOp := afterSnapshot.Operations[0]
	if len(idleOp.BlockedItems) != 1 {
		t.Fatalf("expected one blocked item: %+v", idleOp)
	}
	if op, err := reader.Lookup(ctx, siblingOp.ID); op != nil || err != nil {
		t.Fatalf("retired sibling: %+v, %v", op, err)
	}
	exact, err := reader.Lookup(ctx, idleOp.ID)
	if err != nil || exact == nil || exact.ID != idleOp.ID || exact.Running || len(exact.BlockedItems) != 1 || exact.BlockedItems[0] != idleOp.BlockedItems[0] {
		t.Fatalf("lookup disagrees with inventory: %+v, %v", exact, err)
	}
	blocked := idleOp.BlockedItems[0]
	stage := filepath.Join(root, filepath.FromSlash(blocked.ReviewTarget.Path))
	if blocked.ReviewTarget.Kind != receivecontract.ReviewTemporaryFile || filepath.Dir(stage) != filepath.Join(root, nativeResumeControlDirectoryName, hex.EncodeToString(idleOp.ID.Bytes())) || !ValidRestartID(blocked.RestartID) {
		t.Fatalf("invalid checkpoint reference: %+v", blocked)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal(err)
	}
	wantBlocked := recovery.BlockedItem{
		ReviewTarget: blocked.ReviewTarget,
		RestartID:    blocked.RestartID,
		ArtifactPath: conflictPath,
		PathKnown:    true,
		Reason:       recovery.BlockedRevisionConflict,
	}
	if idleOp.ID != conflictedIntent.OperationID() || idleOp.Running ||
		len(idleOp.BlockedItems) != 1 || idleOp.BlockedItems[0] != wantBlocked {
		t.Fatalf("idle conflicted op = %+v, want blocked item %+v", idleOp, wantBlocked)
	}
}

func TestFilesystemRecoveryProjectsEmptyCleanupPendingOpDirAndUnblocksSibling(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)

	opAuthA, intentA := createNativeResumeOperation(t, ctx, root, 70)
	if err := opAuthA.Close(); err != nil {
		t.Fatal(err)
	}
	opAuthB, intentB := createNativeResumeOperation(t, ctx, root, 80)
	if err := opAuthB.Close(); err != nil {
		t.Fatal(err)
	}

	opDirA := filepath.Join(root, nativeResumeControlDirectoryName, hex.EncodeToString(intentA.OperationID().Bytes()))
	entries, err := os.ReadDir(opDirA)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(opDirA, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}

	inventory, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatalf("Inspect() over empty opDir = %v", err)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil || snapshot.RegistryUnknown || len(snapshot.Operations) != 2 {
		t.Fatalf("snapshot = (%+v, %v), want 2 operations with RegistryUnknown=false", snapshot, err)
	}
	var gotA recovery.Operation
	for _, op := range snapshot.Operations {
		if op.ID == intentA.OperationID() {
			gotA = op
		}
	}
	if gotA.ID != intentA.OperationID() || gotA.State != recovery.OperationCleanupPending ||
		gotA.Attention != recovery.AttentionCleanup {
		t.Fatalf("projected empty opA = %+v, want cleanup-pending(cleanup-uncertain)", gotA)
	}
	if siblingRes := inventory.Discard(ctx, intentB.OperationID()); !siblingRes.Successful() {
		t.Fatalf("sibling discard = %+v, want success", siblingRes)
	}
	if retryRes := inventory.Discard(ctx, intentA.OperationID()); !retryRes.Successful() {
		t.Fatalf("retry empty opA discard = %+v, want success", retryRes)
	}
	after, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatal(err)
	}
	afterSnap, err := after.Snapshot()
	if err != nil || afterSnap.RegistryUnknown || len(afterSnap.Operations) != 0 {
		t.Fatalf("final snapshot = (%+v, %v), want empty ready inventory", afterSnap, err)
	}
}

func TestFilesystemResumeInventoryReportsUnsafeTaskLockAsLeaseAttentionAndPreservesSiblingDiscard(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)

	opAuthA, intentA := createNativeResumeOperation(t, ctx, root, 85)
	if err := opAuthA.Close(); err != nil {
		t.Fatal(err)
	}
	opAuthB, intentB := createNativeResumeOperation(t, ctx, root, 90)
	if err := opAuthB.Close(); err != nil {
		t.Fatal(err)
	}

	opDirA := filepath.Join(root, nativeResumeControlDirectoryName, hex.EncodeToString(intentA.OperationID().Bytes()))
	lockPathA := filepath.Join(opDirA, "task.lock")
	if err := os.Remove(lockPathA); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lockPathA, 0o700); err != nil {
		t.Fatal(err)
	}

	inventory, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatalf("Inspect() with unsafe task.lock = %v", err)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil || snapshot.RegistryUnknown || !snapshot.NeedsAttention() || len(snapshot.Operations) != 2 {
		t.Fatalf("snapshot = (%+v, %v), want 2 operations with NeedsAttention=true and RegistryUnknown=false", snapshot, err)
	}
	byID := make(map[receivecontract.OperationID]recovery.Operation, len(snapshot.Operations))
	for _, op := range snapshot.Operations {
		byID[op.ID] = op
	}
	gotA, ok := byID[intentA.OperationID()]
	if !ok || gotA.Running || gotA.State != recovery.OperationNeedsAttention ||
		gotA.Attention != recovery.AttentionLease || len(gotA.BlockedItems) != 0 {
		t.Fatalf("unsafe-lock opA = (%+v, found=%t), want OperationNeedsAttention(%q)", gotA, ok, recovery.AttentionLease)
	}
	gotB, ok := byID[intentB.OperationID()]
	if !ok || gotB.Running || gotB.State != recovery.OperationIncomplete || len(gotB.BlockedItems) != 0 {
		t.Fatalf("sibling opB = (%+v, found=%t), want idle incomplete", gotB, ok)
	}

	if siblingRes := inventory.Discard(ctx, intentB.OperationID()); !siblingRes.Successful() {
		t.Fatalf("sibling discard = %+v, want success", siblingRes)
	}
	badRes := inventory.Discard(ctx, intentA.OperationID())
	if badRes.Successful() || badRes.Failure == nil || badRes.Failure.Kind != recovery.FailureNeedsAttention {
		t.Fatalf("unsafe-lock discard = %+v, want FailureNeedsAttention", badRes)
	}
	if _, statErr := os.Stat(opDirA); statErr != nil {
		t.Fatalf("unsafe-lock operation directory disappeared after refused discard: %v", statErr)
	}
}

func nativeRecoveryScope(t *testing.T) receivecontract.RecoveryScope {
	t.Helper()
	capability, err := link.NewSenderAuthenticated(bytes.Repeat([]byte{1}, link.ReadSecretBytes), make(ed25519.PublicKey, ed25519.PublicKeySize), []string{"https://relay.example"})
	if err != nil {
		t.Fatal(err)
	}
	return receivecontract.NewRecoveryScope(capability)
}

func openNativeResultTree(
	t *testing.T,
	ctx context.Context,
	root string,
	seed byte,
) (output.Authority, transfer.DirectTreeSession, transfer.ReceiveIntent, transfer.DirectoryMaterializationRequest, transfer.DirectoryAdmission) {
	t.Helper()
	authority, err := FilesystemOutput{RootPath: root, CreateRoot: true}.NewOutputAuthority(output.Config{RecoveryScope: nativeRecoveryScope(t)})
	if err != nil {
		t.Fatal(err)
	}
	var share catalog.ShareInstance
	share[0] = seed
	var syntheticRoot catalog.DirectoryID
	syntheticRoot[0] = seed + 1
	rules, err := transfer.NewSelectionRules(true, nil)
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(share, syntheticRoot, rules)
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	if err := authority.PrepareDestination(ctx); err != nil {
		_ = authority.Close()
		t.Fatalf("PrepareDestination() = %v", err)
	}
	lookup, err := authority.SelectOperation(ctx, selection, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind != output.OutputLookupCreateReady || lookup.Reservation == nil {
		_ = authority.Close()
		t.Fatalf("SelectOperation() = (%+v, %v)", lookup, err)
	}
	artifact, err := receivecontract.NewResultRootDirectoryTree(receivecontract.NewSyntheticSelectionResultRoot())
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	operation, err := lookup.Reservation.Create(ctx, artifact)
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	session, err := operation.Materializer.OpenDirectTree(ctx, operation.Intent)
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}

	var dirGen catalog.DirectoryGeneration
	dirGen[0] = seed + 2
	rootReq, err := transfer.NewDirectoryMaterializationRequest(
		operation.Intent,
		transfer.AuthenticatedSourceDirectory{
			DirectoryID: operation.Intent.SyntheticRoot(),
			Generation:  dirGen,
			SourcePath:  ordinaryoutput.EmptySourceCatalogPath(),
		},
		ordinaryoutput.SourceNodeSelected,
		transfer.MaterializedDirectoryClaim{},
	)
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	rootAdm, err := session.AdmitDirectory(ctx, rootReq)
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}

	return authority, session, operation.Intent, rootReq, rootAdm
}

func TestRecoveryDistinguishesDeliveredEmptyTreeFromSourceOmissions(t *testing.T) {
	for _, omitted := range []uint64{0, 2} {
		ctx, root := t.Context(), newResumeCertifiedOutputTestRoot(t)
		authority, session, intent, _, admission := openNativeResultTree(t, ctx, root, 17)
		t.Cleanup(func() { _ = authority.Close() })
		opDir := filepath.Join(root, nativeResumeControlDirectoryName, hex.EncodeToString(intent.OperationID().Bytes()))
		// An interrupted writer can leave an attempt without a receipt.
		stage := filepath.Join(opDir, "attempt-0123456789abcdef0123456789abcdef.part")
		if err := os.WriteFile(stage, []byte("unverified"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := session.FinalizeDirectory(ctx, admission); err != nil {
			t.Fatal(err)
		}
		final := transfer.TreeFinalization{Outcome: transfer.DirectTreeOutcomeSuccess, SourceOmittedEntries: omitted}
		if _, err := session.FinalizeTree(ctx, final); err != nil {
			t.Fatal(err)
		}
		if err := authority.Close(); err != nil {
			t.Fatal(err)
		}
		reader := Recovery(RecoveryConfig{RootPath: root})
		snapshot, err := reader.List(ctx)
		if err != nil || len(snapshot.Operations) != 1 {
			t.Fatalf("empty tree recovery = %+v, %v", snapshot, err)
		}
		op := snapshot.Operations[0]
		m := op.Retained
		if op.State != recovery.OperationCleanupPending || op.Attention != recovery.AttentionUnclaimed ||
			m == nil || m.Delivery == nil || m.Delivery.SourceOmittedEntries != omitted || !m.Delivery.CountersExact ||
			m.Selection != nil || m.PublishedFiles != 0 || m.PhysicalName == "" {
			t.Fatalf("omitted=%d, recovery = %+v", omitted, m)
		}
		if err := os.Rename(stage, filepath.Join(root, "saved")); err != nil {
			t.Fatal(err)
		}
		if report, err := reader.Discard(ctx, op.ID, receivecontract.DiscardAllowProgressLoss); err != nil || report.Status != recovery.Discarded {
			t.Fatalf("cleanup = %+v, %v", report, err)
		}
		if _, err := os.Stat(filepath.Join(root, m.PhysicalName)); err != nil {
			t.Fatalf("lost delivered empty directory: %v", err)
		}
	}
}

func openRunningConflictedNativeOperation(
	t *testing.T,
	ctx context.Context,
	root string,
	seed byte,
) (output.Authority, transfer.DirectTreeSession, transfer.ReceiveIntent, string) {
	t.Helper()
	authority, session, intent, rootReq, rootAdm := openNativeResultTree(t, ctx, root, seed)
	var fileID catalog.FileID
	fileID[0] = seed + 3
	var rev1, rev2 content.FileRevision
	rev1[0] = seed + 4
	rev2[0] = seed + 5
	initialFile := buildNativeMaterializationFile(t, intent, session.SessionID(), rootReq, rootAdm, fileID, rev1, "drift.bin", 8)
	start, err := session.BeginFile(ctx, initialFile)
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	tx, _, ok := start.Transaction()
	if !ok {
		_ = authority.Close()
		t.Fatal("expected initial file transaction")
	}
	if err := tx.WriteRange(ctx, 0, []byte("1234")); err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	if paused, err := tx.Pause(ctx); err != nil || paused.Kind() != transfer.FilePaused {
		_ = authority.Close()
		t.Fatalf("Pause() = (%v, %v)", paused.Kind(), err)
	}

	changedFile := buildNativeMaterializationFile(t, intent, session.SessionID(), rootReq, rootAdm, fileID, rev2, "drift.bin", 12)
	blockedStart, err := session.BeginFile(ctx, changedFile)
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	settled, immediate := blockedStart.ImmediateSettlement()
	if !immediate || settled.Kind() != transfer.FileItemBlocked {
		_ = authority.Close()
		t.Fatalf("changed revision start = (immediate=%t, kind=%v), want FileItemBlocked", immediate, settled.Kind())
	}
	return authority, session, intent, changedFile.MaterializationRelativePath().String()
}

func buildNativeMaterializationFile(
	t *testing.T,
	intent transfer.ReceiveIntent,
	sessionID transfer.OutputSessionID,
	rootReq transfer.DirectoryMaterializationRequest,
	rootAdm transfer.DirectoryAdmission,
	fileID catalog.FileID,
	rev content.FileRevision,
	name string,
	size uint64,
) transfer.MaterializationFile {
	t.Helper()
	geom, err := content.NewFileGeometry(size, catalog.DefaultChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := content.NewFileRevisionDescriptor(intent.ShareInstance(), fileID, rev, geom, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	sourcePath, err := ordinaryoutput.NewSourceCatalogPath(name)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := transfer.NewMaterializedDirectoryClaim(rootAdm, rootReq)
	if err != nil {
		t.Fatal(err)
	}
	parentSrc := rootReq.Source()
	fileParent, err := transfer.NewDirectoryMaterializationFileParent(
		parentSrc.DirectoryID, parentSrc.Generation, parentSrc.SourcePath, rootAdm, claim,
	)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := transfer.NewMaterializationRootRelativePath(rootAdm.Path() + "/" + name)
	if err != nil {
		t.Fatal(err)
	}
	file, err := transfer.NewMaterializationFile(intent, sourcePath, rel, desc, sessionID, fileParent)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func TestFilesystemCollisionProjectsDestinationWithCompleteStage(t *testing.T) {
	ctx := t.Context()
	root := newResumeCertifiedOutputTestRoot(t)
	// The logical output key must survive automatic renaming of its root.
	if err := os.WriteFile(filepath.Join(root, receivecontract.DefaultResultRootName), []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	authority, session, intent, req, dir := openNativeResultTree(t, ctx, root, 39)
	t.Cleanup(func() { _ = authority.Close() })
	const leaf = "collide.bin"
	file := buildNativeMaterializationFile(t, intent, session.SessionID(), req, dir, catalog.FileID{42}, content.FileRevision{43}, leaf, 2)
	start, err := session.BeginFile(ctx, file)
	tx, _, ok := start.Transaction()
	if err != nil || !ok {
		t.Fatalf("begin: %v, %v", ok, err)
	}
	if err := tx.WriteRange(ctx, 0, []byte("ab")); err != nil {
		t.Fatal(err)
	}
	res, _ := intent.MaterializationPlan().DestinationReservation()
	physical := res.PhysicalName() + "/" + leaf
	if physical == file.ArtifactPath().String() {
		t.Fatal("expected a collision-safe public name")
	}
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(physical)), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if settled, err := tx.Commit(ctx); err != nil || settled.Kind() != transfer.FileCollision {
		t.Fatalf("commit: %v, %v", settled.Kind(), err)
	}
	if _, err := session.PauseTree(ctx); err != nil {
		t.Fatal(err)
	}
	if err := authority.Close(); err != nil {
		t.Fatal(err)
	}
	op, err := Recovery(RecoveryConfig{RootPath: root}).Lookup(ctx, intent.OperationID())
	want := recovery.BlockedItem{
		ArtifactPath: file.ArtifactPath().String(), PathKnown: true, Reason: recovery.BlockedDestinationCollision,
		ReviewTarget: receivecontract.ReviewTarget{Kind: receivecontract.ReviewDestinationFile, Path: physical},
	}
	if err != nil || op == nil || op.State != recovery.OperationResumable || op.Retained == nil ||
		op.Retained.StagedBytes != 2 || op.Retained.UnverifiedBytes != 0 ||
		len(op.BlockedItems) != 1 || op.BlockedItems[0] != want {
		t.Fatalf("collision and progress: %+v, %v", op, err)
	}
}

func TestFilesystemResumeInventoryProjectsSafeRetainedMetadataAndProgress(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)
	authority, _, intent, _ := openRunningConflictedNativeOperation(t, ctx, root, 9)
	if err := authority.Close(); err != nil {
		t.Fatal(err)
	}

	inventory, err := recovery.Inspect(ctx, Recovery(RecoveryConfig{RootPath: root}))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil || len(snapshot.Operations) != 1 {
		t.Fatalf("snapshot=(%+v, %v)", snapshot, err)
	}
	op := snapshot.Operations[0]
	if op.Retained == nil {
		t.Fatalf("expected retained metadata on %+v", op)
	}
	res, ok := intent.MaterializationPlan().DestinationReservation()
	if !ok {
		t.Fatal("missing destination reservation")
	}
	if !op.Retained.RecoveryScope.Covers(nativeRecoveryScope(t)) || op.Retained.ShareInstance != intent.ShareInstance() ||
		op.Retained.DestinationName != res.LogicalReservedName() ||
		op.Retained.PhysicalName != res.PhysicalName() ||
		op.Retained.EntryKind != recovery.OperationKindDirectory ||
		op.Retained.Selection == nil || !op.Retained.Selection.HasSelection() ||
		op.Retained.PartialFiles != 1 || op.Retained.PartialTotalBytes != 8 ||
		op.Retained.StagedBytes != 0 || op.Retained.UnverifiedBytes != 4 {
		t.Fatalf("unexpected retained metadata: %+v", op.Retained)
	}
	disk := Recovery(RecoveryConfig{RootPath: root})
	report, err := disk.Discard(ctx, op.ID, receivecontract.DiscardIfNoProgress)
	if err != nil || !report.Valid() || report.Status != recovery.DiscardProgressAtRisk || report.ID != op.ID {
		t.Fatalf("protected checkpoint: %+v, %v", report, err)
	}
}

func TestFilesystemSelectOperationReportsBlockingOperationID(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)
	owner, intent := createNativeResumeOperation(t, ctx, root, 13)
	t.Cleanup(func() { _ = owner.Close() })

	// While owner holds the operation lock, a contending lookup reports AlreadyRunning
	// with the blocking operation's exact ID.
	contender, err := FilesystemOutput{RootPath: root, CreateRoot: false}.NewOutputAuthority(output.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = contender.Close() })
	if err := contender.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	runningLookup, err := contender.SelectOperation(ctx, intent.SelectionSpec(), receivecontract.AutomaticOperation())
	if err != nil || runningLookup.Kind != output.OutputLookupAlreadyRunning ||
		runningLookup.BlockingOperation != intent.OperationID() {
		t.Fatalf("contending lookup = (%+v, %v), want AlreadyRunning blocking=%x", runningLookup, err, intent.OperationID().Bytes())
	}

	// Release the lock and remove the reserved result directory so reopening marks
	// the operation NeedsAttention(AttentionDestination) with its exact ID.
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	res, ok := intent.MaterializationPlan().DestinationReservation()
	if !ok {
		t.Fatal("missing destination reservation")
	}
	if err := os.RemoveAll(filepath.Join(root, res.PhysicalName())); err != nil {
		t.Fatal(err)
	}
	reopener, err := FilesystemOutput{RootPath: root, CreateRoot: false}.NewOutputAuthority(output.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopener.Close() })
	if err := reopener.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	attentionLookup, err := reopener.SelectOperation(ctx, intent.SelectionSpec(), receivecontract.AutomaticOperation())
	if err != nil || attentionLookup.Kind != output.OutputLookupNeedsAttention ||
		attentionLookup.Attention != output.AttentionDestination ||
		attentionLookup.BlockingOperation != intent.OperationID() {
		t.Fatalf("damaged lookup = (%+v, %v), want NeedsAttention(%q) blocking=%x", attentionLookup, err, output.AttentionDestination, intent.OperationID().Bytes())
	}
}

func TestFilesystemRecoveryConfigEmitsPruneDiagnostics(t *testing.T) {
	ctx := context.Background()
	root := newResumeCertifiedOutputTestRoot(t)
	owner, intent := createNativeResumeOperation(t, ctx, root, 19)
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}

	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	report, err := Recovery(RecoveryConfig{RootPath: root, Diagnostics: stream.Sink()}).Discard(ctx, intent.OperationID(), receivecontract.DiscardAllowProgressLoss)
	if err != nil || report.Status != recovery.Discarded {
		t.Fatalf("Recovery.Discard = (%+v, %v), want discarded", report, err)
	}
	stream.Close()

	sawPrune := false
	for rec := range stream.Records() {
		p := rec.Payload()
		if p.Get("runtime_operation").Text() == "prune_result_root" &&
			p.Get("runtime_decision").Text() == "removed" {
			sawPrune = true
		}
	}
	if !sawPrune {
		t.Fatal("missing prune_result_root removed trace from RecoveryConfig diagnostics sink")
	}
}
