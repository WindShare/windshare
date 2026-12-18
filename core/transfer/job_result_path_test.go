package transfer

import (
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

// With multiple selected roots the receiver wraps the source tree in its
// own result directory. Both files and directories at the catalog limit
// must survive projection, admission, publication and directory settlement.
func TestMultiRootJobKeepsFullSourceDepth(t *testing.T) {
	share := catalog.ShareInstance{1}
	synthetic, other := catalog.DirectoryID{1}, catalog.DirectoryID{2}
	directory := func(depth int) catalog.DirectoryID {
		return catalog.DirectoryID{3, byte(depth), byte(depth >> 8)}
	}
	file := catalog.FileID{4}
	snapshots := map[catalog.DirectoryID]catalog.DirectorySnapshot{
		synthetic: jobSnapshot(t, share, synthetic, 1, jobDirectoryEntry(t, directory(1), "d"), jobDirectoryEntry(t, other, "z")),
		other:     jobSnapshot(t, share, other, 2),
	}
	for depth := 1; depth < catalog.MaxPathDepth; depth++ {
		entries := []catalog.Entry{jobDirectoryEntry(t, directory(depth+1), "d")}
		if depth == catalog.MaxPathDepth-1 {
			entries = append(entries, jobEntry(t, file, "edge", 0))
		}
		id := directory(depth)
		snapshots[id] = jobSnapshot(t, share, id, 3, entries...)
	}
	last := directory(catalog.MaxPathDepth)
	snapshots[last] = jobSnapshotWithOmissions(t, share, last, 4, 1)
	opened, err := NewOpenedRevision(RevisionHandle{1}, jobDescriptor(t, share, file, 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	output := newJobOutput(share)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: synthetic, Rules: mustSelectionRules(t, true, nil),
		Catalog:   failingCatalog{snapshots: snapshots},
		Revisions: &jobRevisionClient{opened: map[catalog.FileID]OpenedRevision{file: opened}},
		Blocks:    scriptedRangeReader{}, Materializer: output,
	})
	if err != nil {
		t.Fatal(err)
	}
	result := job.Run(t.Context())
	if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 1 ||
		result.Progress.SourceOmittedEntries != 1 || output.sourceOmittedEntries != 1 || len(output.finalized) != len(snapshots) {
		t.Fatalf("outcome=%v published=%d omitted=%d finalized=%d cause=%v", result.Outcome, result.SucceededFiles,
			result.Progress.SourceOmittedEntries, len(output.finalized), result.TerminationCause)
	}
	want := receivecontract.DefaultResultRootName + "/" + strings.Repeat("d/", catalog.MaxPathDepth-1) + "edge"
	if _, found := output.transactions[want]; !found {
		t.Fatal("boundary file not published under the synthetic result root")
	}
}
