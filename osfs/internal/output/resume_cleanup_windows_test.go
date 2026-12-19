package output

import (
	"errors"
	"os"
	"testing"

	"github.com/windshare/windshare/osfs/internal/containerfs"
	"golang.org/x/sys/windows"
)

func TestFailedResumeWritePreservesPausedExtent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tail string
		interrupt  bool
	}{
		{name: "pause", tail: "more"},
		{name: "interruption", tail: "more", interrupt: true},
		{name: "ordinary lock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, tx := resumeWithTail(t, tc.tail)
			// Lock only the next range so the verified prefix stays readable.
			other, err := containerfs.OpenChildFile(d.session.op.opDir, tx.stage.Name(), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			h := windows.Handle(other.Fd())
			lock := windows.Overlapped{Offset: 4}
			if err := windows.LockFileEx(h, windows.LOCKFILE_FAIL_IMMEDIATELY|windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 4, 0, &lock); err != nil {
				t.Fatal(err)
			}
			err = tx.WriteRange(t.Context(), 4, []byte("next"))
			if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
				t.Fatalf("write = %v", err)
			}
			if err := other.Close(); err != nil {
				t.Fatal(err)
			}
			p, ok := d.session.op.journal.lookupPartial(tx.canonicalPath)
			if !ok || p.claim().limit != 4 {
				t.Errorf("cleanup limit after failed write = %d", p.claim().limit)
			}
			if tc.interrupt {
				if err := tx.stage.Close(); err != nil {
					t.Fatal(err)
				}
			}
			d.pauseAndClose(t)
			if tc.tail == "" {
				discardScratchAndCheck(t, d, d.part)
				return
			}
			requireUnresolvedDiscard(t, d)
			requireScratchContents(t, d.part, "data"+tc.tail)
		})
	}
}
