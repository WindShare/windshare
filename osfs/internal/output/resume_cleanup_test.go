//go:build windows || linux || darwin

package output

import (
	"os"
	"testing"
)

const resumedStageSize = 2 * SmallFileThreshold

func TestReopenSparseResumeThenFillGap(t *testing.T) {
	t.Parallel()
	d, tx := resumeWithTail(t, "more")
	if err := tx.WriteRange(t.Context(), 7, []byte("X")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Checkpoint(t.Context()); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, resumedStageSize)
	next := d.begin(t, 5)
	if err := next.WriteRange(t.Context(), 4, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	d.pauseAndClose(t)
	requireScratchContents(t, d.part, "dataabcX")
	discardScratchAndCheck(t, d, d.part)
}

func resumeWithTail(t *testing.T, tail string) (*stagedDownload, *fileTransaction) {
	t.Helper()
	d := newStagedDownload(t, resumedStageSize)
	tx := d.begin(t, 0)
	if err := tx.WriteRange(t.Context(), 0, []byte("data")); err != nil {
		t.Fatal(err)
	}
	d.pauseAndClose(t)
	if tail != "" {
		if err := os.WriteFile(d.part, []byte("data"+tail), privateFileMode); err != nil {
			t.Fatal(err)
		}
	}
	d.reopen(t, resumedStageSize)
	return d, d.begin(t, 4).(*fileTransaction)
}

func TestResumeCleanupTracksOnlyWriterGrowth(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                             string
		offset                           uint64
		data                             string
		checkpoint, interrupt, removable bool
	}{
		{name: "overwrite one byte", offset: 4, data: "X"},
		{name: "interrupted partial overwrite", offset: 4, data: "X", interrupt: true},
		{name: "checkpoint inside tail", offset: 4, data: "X", checkpoint: true, interrupt: true},
		{name: "sparse extension past tail", offset: 12, data: "X", checkpoint: true},
		{name: "complete overwrite", offset: 4, data: "mine", removable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, tx := resumeWithTail(t, "more")
			if err := tx.WriteRange(t.Context(), tc.offset, []byte(tc.data)); err != nil {
				t.Fatal(err)
			}
			if tc.checkpoint {
				if _, err := tx.Checkpoint(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if tc.interrupt {
				if err := tx.stage.Close(); err != nil {
					t.Fatal(err)
				}
			}
			d.reopen(t, resumedStageSize)
			want := uint64(4)
			if tc.checkpoint || !tc.interrupt {
				want += uint64(len(tc.data))
			}
			d.begin(t, want)
			d.pauseAndClose(t)
			if tc.removable {
				discardScratchAndCheck(t, d, d.part)
				return
			}
			requireUnresolvedDiscard(t, d)
			requirePresent(t, d.part)
		})
	}
}

func TestResumedShortWriteCleanup(t *testing.T) {
	t.Parallel()
	for _, tail := range []string{"", "other"} {
		t.Run("external-"+tail, func(t *testing.T) {
			d, tx := resumeWithTail(t, "")
			// Only the native writer sees the prefix of a failed range.
			if err := tx.stage.WriteAt([]byte("ab"), 4); err != nil {
				t.Fatal(err)
			}
			if tail != "" {
				if _, err := tx.stage.File().WriteAt([]byte(tail), 6); err != nil {
					t.Fatal(err)
				}
			}
			d.reopen(t, resumedStageSize)
			d.begin(t, 4)
			d.pauseAndClose(t)
			if tail == "" {
				discardScratchAndCheck(t, d, d.part)
				return
			}
			requireUnresolvedDiscard(t, d)
			requireScratchContents(t, d.part, "dataab"+tail)
		})
	}
}
