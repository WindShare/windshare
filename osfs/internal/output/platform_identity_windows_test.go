//go:build windows

package output

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows"
)

func TestStablePublicationFilesystemAllowlist(t *testing.T) {
	for _, fsName := range []string{"NTFS", "ntfs", "ReFS", "REFS"} {
		if !stablePublicationFilesystem(fsName) {
			t.Fatalf("expected %q to be allowlisted", fsName)
		}
	}
	for _, fsName := range []string{"", "FAT32", "exFAT", "FAT", "SMB", "WebDAV", "WinFsp"} {
		if stablePublicationFilesystem(fsName) {
			t.Fatalf("expected %q to be rejected", fsName)
		}
	}
}

func TestWindowsResultRootBindsVolumeAndFullFileID(t *testing.T) {
	owner, op, intent := openActiveResultRootOp(t, t.TempDir(), 0x73, "photos")
	defer owner.Close()
	current, err := readWindowsFileID(windows.Handle(op.resultDir.handle.Fd()))
	if windowsFileIDUnsupported(err) || errors.Is(err, ErrUnsupportedOutput) {
		t.Skip("test directory lacks FILE_ID_INFO")
	}
	if err != nil {
		t.Fatal(err)
	}
	op.journal.mu.Lock()
	err = op.journal.compactLocked()
	op.journal.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	header, err := readJournalHeader(op.opDir)
	if err != nil {
		t.Fatal(err)
	}
	if header.ResultRoot.Method != rootByNativeID || header.ResultRoot.NativeID != current.nativeID() {
		t.Fatalf("compacted root lost its native identity: %+v", header.ResultRoot)
	}
	res, _ := intent.MaterializationPlan().DestinationReservation()
	if err := header.ResultRoot.verify(op.resultDir, res); err != nil {
		t.Fatal(err)
	}
	otherVolume, otherDirectory := current, current
	otherVolume.volume ^= 1 << 63
	otherDirectory.id[15] ^= 1
	for _, other := range []windowsFileID{otherVolume, otherDirectory} {
		root := resultRootIdentity{Method: rootByNativeID, NativeID: other.nativeID()}
		if err := root.verify(op.resultDir, res); !errors.Is(err, ErrUnsafeNamespace) {
			t.Fatalf("matching low file index hid a different directory: %v", err)
		}
	}
}

func TestWindowsResultRootRejectsAmbiguousLegacyIndex(t *testing.T) {
	for _, fs := range []string{"ReFS", "rEfS", ""} {
		if id := windowsFallbackRootIdentity(fs, 42); id.Method != rootByMarker {
			t.Fatalf("trusted legacy index on %q: %+v", fs, id)
		}
	}
	if id := windowsFallbackRootIdentity("NTFS", 0); id.Method != rootByMarker {
		t.Fatalf("trusted empty legacy index: %+v", id)
	}
	if id := windowsFallbackRootIdentity("NTFS", 42); id != numberedRootIdentity(42) {
		t.Fatalf("lost NTFS legacy identity: %+v", id)
	}
}
