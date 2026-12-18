//go:build linux

package output

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/osfs/internal/containerfs"
	"golang.org/x/sys/unix"
)

// /dev/full rejects every write with ENOSPC, which is the failure a full volume
// or exhausted quota produces for a staged file.
func TestWriteRangeReportsFullVolumeAsOutputPauseNoSpaceFault(t *testing.T) {
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skipf("/dev/full unavailable: %v", err)
	}
	defer full.Close()
	tx := &fileTransaction{session: &Session{op: &Operation{journal: &taskJournal{}}}, stage: transactionStage{StagedFile: containerfs.NewStagedFile(nil, "", full), ownership: stageCreated}, exactSize: 16}

	err = tx.WriteRange(context.Background(), 0, []byte("payload"))

	if !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("WriteRange error = %v, want ENOSPC cause preserved", err)
	}
	if class, ok := ClassifyNativeError(err); !ok || class != NativeErrorNoSpace {
		t.Fatalf("ClassifyNativeError = (%v, %t), want NativeErrorNoSpace", class, ok)
	}
	boundary, ok := errors.AsType[*fault.BoundaryError](err)
	if !ok {
		t.Fatalf("WriteRange error %v carries no transfer fault", err)
	}
	code, isOutput := boundary.Fault().OutputCode()
	if !isOutput || code != fault.OutputNoSpace || boundary.Fault().Scope() != fault.ScopeOutputPause {
		t.Fatalf("fault = %v, want output-pause output no-space", boundary.Fault())
	}
}
