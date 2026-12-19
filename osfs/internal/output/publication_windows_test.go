//go:build windows

package output

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
	"golang.org/x/sys/windows"
)

func TestWindowsModifiedTimePreservesNativePrecisionAndHandleIdentity(t *testing.T) {
	path := t.TempDir()
	root, err := containerfs.OpenExistingContainer(path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	owned, err := containerfs.OpenChildFile(root, "partial", os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		t.Fatal(err)
	}
	defer owned.Close()
	if _, err := owned.WriteAt([]byte("data"), 0); err != nil {
		t.Fatal(err)
	}

	var before windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(owned.Fd()), &before); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(path, "partial"), filepath.Join(path, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "partial"), []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	replacementBefore, err := os.Stat(filepath.Join(path, "partial"))
	if err != nil {
		t.Fatal(err)
	}
	// NTFS represents timestamps in 100 ns units.
	modified, err := catalog.NewModifiedTime(1_700_000_000, 123_456_700, catalog.TimePrecisionNanoseconds)
	if err != nil {
		t.Fatal(err)
	}
	if err := setFileModifiedTimeCatalog(owned, modified); err != nil {
		t.Fatal(err)
	}
	if matches, err := fileMetadataMatches(owned, 4, modified); err != nil || !matches {
		t.Fatalf("native timestamp lost precision: matches=%t err=%v", matches, err)
	}
	var after windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(owned.Fd()), &after); err != nil {
		t.Fatal(err)
	}
	if after.LastAccessTime != before.LastAccessTime || after.CreationTime != before.CreationTime {
		t.Fatal("mtime update changed unrelated file times")
	}
	replacementAfter, err := os.Stat(filepath.Join(path, "partial"))
	if err != nil || !replacementAfter.ModTime().Equal(replacementBefore.ModTime()) {
		t.Fatalf("mtime update reached replacement file: %v", err)
	}
}

func createWindowsJunction(t *testing.T, link, target string) {
	t.Helper()
	out, err := exec.Command("cmd", "/d", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J %q %q: %v (%s)", link, target, err, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() { _ = os.Remove(link) })
}

func TestWindowsSessionStaysAnchoredAcrossMovedResultDirAndJunctionReplacement(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	destRoot := filepath.Join(base, "dest")
	movedResult := filepath.Join(base, "moved-result")
	victimDir := filepath.Join(base, "victim")
	for _, p := range []string{destRoot, victimDir} {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	auth, err := New(Config{RootPath: destRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	if err := auth.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	sel := testSelectionSpec(t, 0x81)
	lookup, err := auth.SelectOperation(ctx, sel, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupCreateReady {
		t.Fatalf("select = (%v, %v)", lookup.Kind(), err)
	}
	art, err := receivecontract.NewResultRootDirectoryTree(receivecontract.NewSyntheticSelectionResultRoot())
	if err != nil {
		t.Fatal(err)
	}
	op, err := auth.CreateOperation(ctx, lookup, art)
	if err != nil {
		t.Fatal(err)
	}
	intent, _ := op.ReceiveIntent()
	res, _ := intent.MaterializationPlan().DestinationReservation()
	resPath := filepath.Join(destRoot, res.PhysicalName())

	session, err := auth.OpenOperation(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	rootAdm := testAdmitRoot(t, session, intent, 0x82)

	// Move the active result root away and replace its path with a junction to victimDir.
	if err := os.Rename(resPath, movedResult); err != nil {
		t.Fatalf("rename active result root: %v", err)
	}
	createWindowsJunction(t, resPath, victimDir)

	nestedMod, err := catalog.NewModifiedTime(1_700_000_100, 200_000_000, catalog.TimePrecisionNanoseconds)
	if err != nil {
		t.Fatal(err)
	}
	rootSrc := ordinaryoutput.EmptySourceCatalogPath()
	rootReq, err := transfer.NewDirectoryMaterializationRequest(
		intent,
		transfer.AuthenticatedSourceDirectory{
			DirectoryID: rootAdm.DirectoryID(), Generation: rootAdm.Generation(),
			SourcePath: rootSrc, ModifiedTime: rootAdm.ModifiedTime(),
		},
		ordinaryoutput.SourceNodeSelected,
		transfer.MaterializedDirectoryClaim{},
	)
	if err != nil {
		t.Fatal(err)
	}
	rootClaim, err := transfer.NewMaterializedDirectoryClaim(rootAdm, rootReq)
	if err != nil {
		t.Fatal(err)
	}
	nestedSrc, err := ordinaryoutput.NewSourceCatalogPath("nested")
	if err != nil {
		t.Fatal(err)
	}
	nestedReq, err := transfer.NewDirectoryMaterializationRequest(
		intent,
		transfer.AuthenticatedSourceDirectory{
			DirectoryID: testID16[catalog.DirectoryID](0x83), Generation: testID16[catalog.DirectoryGeneration](0x84),
			SourcePath: nestedSrc, ParentAdmission: rootAdm, ModifiedTime: nestedMod,
		},
		ordinaryoutput.SourceNodeSelected,
		rootClaim,
	)
	if err != nil {
		t.Fatal(err)
	}
	nestedAdm, err := session.AdmitDirectory(ctx, nestedReq)
	if err != nil {
		t.Fatalf("AdmitDirectory(nested): %v", err)
	}

	payload := []byte("anchored-write")
	geom, err := content.NewFileGeometry(uint64(len(payload)), catalog.DefaultChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := content.NewFileRevisionDescriptor(
		intent.ShareInstance(), testID16[catalog.FileID](0x85), testID16[content.FileRevision](0x86),
		geom, catalog.ModifiedTime{},
	)
	if err != nil {
		t.Fatal(err)
	}
	nestedClaim, err := transfer.NewMaterializedDirectoryClaim(nestedAdm, nestedReq)
	if err != nil {
		t.Fatal(err)
	}
	fileParent, err := transfer.NewDirectoryMaterializationFileParent(
		nestedReq.Source().DirectoryID, nestedReq.Source().Generation, nestedReq.Source().SourcePath,
		nestedAdm, nestedClaim,
	)
	if err != nil {
		t.Fatal(err)
	}
	fileSrc, err := ordinaryoutput.NewSourceCatalogPath("nested/payload.bin")
	if err != nil {
		t.Fatal(err)
	}
	fileRel, err := transfer.NewMaterializationRootRelativePath(nestedAdm.Path() + "/payload.bin")
	if err != nil {
		t.Fatal(err)
	}
	matFile, err := transfer.NewMaterializationFile(intent, fileSrc, fileRel, desc, session.SessionID(), fileParent)
	if err != nil {
		t.Fatal(err)
	}
	start, err := session.BeginFile(ctx, matFile)
	if err != nil {
		t.Fatalf("BeginFile: %v", err)
	}
	tx, _, ok := start.Transaction()
	if !ok {
		t.Fatalf("expected active transaction, got %+v", start)
	}
	if err := tx.WriteRange(ctx, 0, payload); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Accept(ctx); err != nil {
		t.Fatal(err)
	}
	if settled, err := tx.Commit(ctx); err != nil || settled.Kind() != transfer.FilePublished {
		t.Fatalf("Commit = (%v, %v)", settled.Kind(), err)
	}
	if settled, err := session.FinalizeDirectory(ctx, nestedAdm); err != nil || settled.Kind() != transfer.DirectoryFinalized {
		t.Fatalf("FinalizeDirectory(nested) = (%v, %v)", settled.Kind(), err)
	}
	if _, err := session.FinalizeDirectory(ctx, rootAdm); err != nil {
		t.Fatal(err)
	}
	if _, err := session.FinalizeTree(ctx, transfer.TreeFinalization{Outcome: transfer.DirectTreeOutcomeSuccess}); err != nil {
		t.Fatal(err)
	}

	if entries, err := os.ReadDir(victimDir); err != nil || len(entries) != 0 {
		t.Fatalf("junction victim directory received writes: entries=%v err=%v", entries, err)
	}
	got, err := os.ReadFile(filepath.Join(movedResult, "nested", "payload.bin"))
	if err != nil || string(got) != string(payload) {
		t.Fatalf("moved nested/payload.bin = (%q, %v)", got, err)
	}
	nestedStat, err := os.Stat(filepath.Join(movedResult, "nested"))
	wantTime := time.Unix(nestedMod.Seconds(), int64(nestedMod.Nanoseconds()))
	if err != nil || !nestedStat.ModTime().Equal(wantTime) {
		t.Fatalf("moved nested mtime = (%v, %v), want %v", nestedStat.ModTime(), err, wantTime)
	}
}

func TestWindowsStagePublicationAndRemovalExceedMaxPath(t *testing.T) {
	base := t.TempDir()
	root, err := containerfs.OpenExistingContainer(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Deep path exceeding Win32 MAX_PATH (260 chars) succeeds via handle-relative NT ops.
	seg := strings.Repeat("d", 40)
	cur := root
	var opened []*containerfs.Dir
	for len(cur.Path()) < 300 {
		if err := containerfs.MkdirChild(cur, seg, publicDirMode); err != nil {
			t.Fatalf("MkdirChild at depth len=%d: %v", len(cur.Path()), err)
		}
		next, err := containerfs.OpenChildDir(cur, seg)
		if err != nil {
			t.Fatalf("OpenChildDir at depth len=%d: %v", len(cur.Path()), err)
		}
		opened = append(opened, next)
		cur = next
	}
	leafFile, err := containerfs.OpenChildFile(cur, "stage.part", os.O_RDWR|os.O_CREATE|os.O_EXCL, publicFileMode)
	if err != nil {
		t.Fatalf("OpenChildFile past MAX_PATH: %v", err)
	}
	if _, err := leafFile.Write([]byte("deep")); err != nil {
		_ = leafFile.Close()
		t.Fatal(err)
	}
	stage := containerfs.NewStagedFile(cur, "stage.part", leafFile)
	if err := errors.Join(stage.Publish(cur, "final.txt"), stage.Close()); err != nil {
		t.Fatalf("Publish past MAX_PATH: %v", err)
	}
	if kind, size, err := containerfs.LstatChild(cur, "final.txt"); err != nil || kind != containerfs.EntryRegularFile || size != 4 {
		t.Fatalf("LstatChild past MAX_PATH = (%v, %d, %v)", kind, size, err)
	}
	if err := containerfs.RemoveChild(cur, "final.txt", false); err != nil {
		t.Fatal(err)
	}
	for i, dir := range slices.Backward(opened) {
		_ = dir.Close()
		parent := root
		if i > 0 {
			parent = opened[i-1]
		}
		if err := containerfs.RemoveChild(parent, seg, true); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsDiscardPreservesScratchJunctionAndTarget(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	_, intent, _ := createPausedSingleFileOp(t, root, 0xc7)
	opID := intent.OperationID()

	victimDir := t.TempDir()
	victimFile := filepath.Join(victimDir, "keep.txt")
	if err := os.WriteFile(victimFile, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}

	opDir := filepath.Join(root, ControlDirName, hex.EncodeToString(opID.Bytes()))
	createWindowsJunction(t, filepath.Join(opDir, "linked-dir"), victimDir)

	summary, err := DiscardOperation(ctx, root, opID)
	if err != nil || summary.State() != RecoveryOperationDiscarded {
		t.Fatalf("DiscardOperation with scratch junction = (%+v, %v)", summary, err)
	}
	requirePresent(t, filepath.Join(opDir, "linked-dir"))
	requireDiscarded(t, filepath.Join(opDir, journalFileName))
	if got, err := os.ReadFile(victimFile); err != nil || string(got) != "precious" {
		t.Fatalf("junction target was modified by scratch cleanup: (%q, %v)", got, err)
	}
}

func TestWindowsNestedReservedNamesReportRelativeAdjustmentsWithoutSidecar(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	auth, err := New(Config{RootPath: root, CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	if err := auth.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	sel := testSelectionSpec(t, 0xd1)
	lookup, err := auth.SelectOperation(ctx, sel, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupCreateReady {
		t.Fatalf("select = (%v, %v)", lookup.Kind(), err)
	}
	art, err := receivecontract.NewResultRootDirectoryTree(receivecontract.NewSyntheticSelectionResultRoot())
	if err != nil {
		t.Fatal(err)
	}
	op, err := auth.CreateOperation(ctx, lookup, art)
	if err != nil {
		t.Fatal(err)
	}
	intent, _ := op.ReceiveIntent()
	res, _ := intent.MaterializationPlan().DestinationReservation()
	session, err := auth.OpenOperation(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	rootAdm := testAdmitRoot(t, session, intent, 0xd3)

	// Admit a Windows-reserved nested directory ("PRN") and write a colon-named
	// file inside it alongside a reserved file ("CON") and an ordinary file.
	rootSrc := ordinaryoutput.EmptySourceCatalogPath()
	rootReq, err := transfer.NewDirectoryMaterializationRequest(
		intent,
		transfer.AuthenticatedSourceDirectory{
			DirectoryID: rootAdm.DirectoryID(), Generation: rootAdm.Generation(),
			SourcePath: rootSrc, ModifiedTime: rootAdm.ModifiedTime(),
		},
		ordinaryoutput.SourceNodeSelected,
		transfer.MaterializedDirectoryClaim{},
	)
	if err != nil {
		t.Fatal(err)
	}
	rootClaim, err := transfer.NewMaterializedDirectoryClaim(rootAdm, rootReq)
	if err != nil {
		t.Fatal(err)
	}
	prnSrc, err := ordinaryoutput.NewSourceCatalogPath("PRN")
	if err != nil {
		t.Fatal(err)
	}
	prnReq, err := transfer.NewDirectoryMaterializationRequest(
		intent,
		transfer.AuthenticatedSourceDirectory{
			DirectoryID: testID16[catalog.DirectoryID](0xd4), Generation: testID16[catalog.DirectoryGeneration](0xd5),
			SourcePath: prnSrc, ParentAdmission: rootAdm,
		},
		ordinaryoutput.SourceNodeSelected,
		rootClaim,
	)
	if err != nil {
		t.Fatal(err)
	}
	prnAdm, err := session.AdmitDirectory(ctx, prnReq)
	if err != nil {
		t.Fatalf("AdmitDirectory(PRN): %v", err)
	}
	prnClaim, err := transfer.NewMaterializedDirectoryClaim(prnAdm, prnReq)
	if err != nil {
		t.Fatal(err)
	}

	writeCommitted := func(file transfer.MaterializationFile, body string) {
		t.Helper()
		start, err := session.BeginFile(ctx, file)
		if err != nil {
			t.Fatal(err)
		}
		tx, _, ok := start.Transaction()
		if !ok {
			t.Fatalf("expected transaction for %s", file.MaterializationRelativePath())
		}
		if err := tx.WriteRange(ctx, 0, []byte(body)); err != nil {
			t.Fatal(err)
		}
		if settled, err := tx.Commit(ctx); err != nil || settled.Kind() != transfer.FilePublished {
			t.Fatalf("commit %s = (%v, %v)", file.MaterializationRelativePath(), settled.Kind(), err)
		}
	}

	writeCommitted(testMaterializationFile(t, session, intent, 0xd6, "CON", 3, rootAdm), "con")
	writeCommitted(testMaterializationFile(t, session, intent, 0xd8, "ok.txt", 2, rootAdm), "ok")

	logGeom, err := content.NewFileGeometry(3, catalog.DefaultChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	logDesc, err := content.NewFileRevisionDescriptor(
		intent.ShareInstance(), testID16[catalog.FileID](0xda), testID16[content.FileRevision](0xdb), logGeom, catalog.ModifiedTime{},
	)
	if err != nil {
		t.Fatal(err)
	}
	logParent, err := transfer.NewDirectoryMaterializationFileParent(
		prnReq.Source().DirectoryID, prnReq.Source().Generation, prnReq.Source().SourcePath, prnAdm, prnClaim,
	)
	if err != nil {
		t.Fatal(err)
	}
	logSrc, err := ordinaryoutput.NewSourceCatalogPath("PRN/12:30.log")
	if err != nil {
		t.Fatal(err)
	}
	logRel, err := transfer.NewMaterializationRootRelativePath(prnAdm.Path() + "/12:30.log")
	if err != nil {
		t.Fatal(err)
	}
	logFile, err := transfer.NewMaterializationFile(intent, logSrc, logRel, logDesc, session.SessionID(), logParent)
	if err != nil {
		t.Fatal(err)
	}
	writeCommitted(logFile, "log")

	if _, err := session.FinalizeDirectory(ctx, prnAdm); err != nil {
		t.Fatal(err)
	}
	if _, err := session.FinalizeDirectory(ctx, rootAdm); err != nil {
		t.Fatal(err)
	}
	if _, err := session.FinalizeTree(ctx, transfer.TreeFinalization{Outcome: transfer.DirectTreeOutcomeSuccess}); err != nil {
		t.Fatal(err)
	}

	summary := op.NameAdjustments()
	if summary.Count != 3 || len(summary.Samples) != 3 {
		t.Fatalf("windows adjustments = %+v, want 3 entries", summary)
	}
	wantLogical := []string{"CON", "PRN", "PRN/12:30.log"}
	destDir := filepath.Join(root, res.PhysicalName())
	for i, want := range wantLogical {
		got := summary.Samples[i]
		if got.LogicalPath != want || got.PhysicalPath == want {
			t.Fatalf("sample[%d] = %+v, want logical %q", i, got, want)
		}
		if _, err := os.Stat(filepath.Join(destDir, filepath.FromSlash(got.PhysicalPath))); err != nil {
			t.Fatalf("adjusted path %q missing on disk: %v", got.PhysicalPath, err)
		}
	}
	topEntries, err := os.ReadDir(root)
	if err != nil || len(topEntries) != 1 || topEntries[0].Name() != res.PhysicalName() {
		t.Fatalf("unexpected sidecar beside destination: %v (%v)", topEntries, err)
	}
}

func TestWindowsJournalCompactionConcurrentWithHeaderReaderAndOpenFallback(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	auth, op, intent := openActiveSingleFileOp(t, root, 0xe2)
	opID := intent.OperationID()
	opPath := filepath.Join(root, ControlDirName, hex.EncodeToString(opID.Bytes()))

	// Hold an active read handle on state.log (with FILE_SHARE_DELETE) while
	// forcing compaction, verifying compaction succeeds and concurrent scans keep
	// observing the running operation.
	readerDir, err := containerfs.OpenExistingContainer(opPath)
	if err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}
	defer readerDir.Close()
	readerFile, err := containerfs.OpenChildFileRetry(readerDir, journalFileName, os.O_RDONLY, 0, containerfs.OpenRetryShort)
	if err != nil {
		_ = auth.Close()
		t.Fatal(err)
	}
	op.journal.mu.Lock()
	compactErr := op.journal.compactLocked()
	op.journal.mu.Unlock()
	if compactErr != nil {
		_ = readerFile.Close()
		_ = auth.Close()
		t.Fatalf("compactLocked while header reader held state.log = %v", compactErr)
	}
	_ = readerFile.Close()

	inv, err := ListOperations(ctx, root)
	if err != nil || inv.Status() != RecoveryListReady || inv.UnknownEntries() || len(inv.Summaries()) != 1 || !inv.Summaries()[0].Busy() {
		_ = auth.Close()
		t.Fatalf("ListOperations after concurrent compaction = (%+v, %v)", inv, err)
	}

	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}
	// Append enough redundant lines so openTaskJournal itself hits
	// shouldCompactLocked() == true on reopen.
	journalPath := filepath.Join(opPath, journalFileName)
	f, err := os.OpenFile(journalPath, os.O_WRONLY|os.O_APPEND, privateFileMode)
	if err != nil {
		t.Fatal(err)
	}
	redundantLine, err := encodeJournalLine(journalRecord{Kind: "retired", Path: "noop.bin"})
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	for range journalCompactMinLines + 4 {
		if _, err := f.Write(redundantLine); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate an external scanner blocking overwrite rename without blocking R/W open.
	scannerLock := openWithoutDeleteShare(t, journalPath)
	defer windows.CloseHandle(scannerLock)

	reopen, err := New(Config{RootPath: root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopen.Close()
	if err := reopen.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	lookup, err := reopen.SelectOperation(ctx, intent.SelectionSpec(), receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupReopened || lookup.Operation() == nil {
		t.Fatalf("reopen during blocked compaction = (kind=%v, err=%v), want LookupReopened", lookup.Kind(), err)
	}
	if err := lookup.Operation().journal.recordLifecycle(journalLifecycleAttn, AttentionOperation); err != nil {
		t.Fatalf("append after non-fatal openTaskJournal compaction failure = %v", err)
	}
}
