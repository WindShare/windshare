//go:build windows

package output

import (
	"errors"
	"testing"

	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func TestWindowsResultRootBindsVolumeAndFullFileID(t *testing.T) {
	owner, op, intent := openActiveResultRootOp(t, t.TempDir(), 0x73, "photos")
	defer owner.Close()
	current, err := containerfs.DirPersistentIdentity(op.resultDir)
	if err != nil {
		t.Fatal(err)
	}
	if current.Kind != containerfs.DirIdentityNativeID {
		t.Skip("test directory lacks persistent native directory ID")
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
	if header.ResultRoot.Method != rootByNativeID || header.ResultRoot.NativeID != current.NativeID {
		t.Fatalf("compacted root lost its native identity: %+v", header.ResultRoot)
	}
	res, _ := intent.MaterializationPlan().DestinationReservation()
	if err := header.ResultRoot.verify(op.resultDir, res); err != nil {
		t.Fatal(err)
	}
	otherDir, err := containerfs.OpenExistingContainer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer otherDir.Close()
	otherID, err := containerfs.DirPersistentIdentity(otherDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, mismatched := range []containerfs.NativeObjectID{
		otherID.NativeID,
		containerfs.FormatNativeObjectID("different-volume-or-file-id"),
	} {
		if mismatched == "" {
			continue
		}
		root := resultRootIdentity{Method: rootByNativeID, NativeID: mismatched}
		if err := root.verify(op.resultDir, res); !errors.Is(err, ErrUnsafeNamespace) {
			t.Fatalf("mismatched native ID %q hid a different directory: %v", mismatched, err)
		}
	}
}
