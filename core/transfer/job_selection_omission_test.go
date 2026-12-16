package transfer

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestTransferJobMissingPathNamesOmittingAncestor(t *testing.T) {
	share := transferID[catalog.ShareInstance](190)
	root := transferID[catalog.DirectoryID](191)
	folder := transferID[catalog.DirectoryID](192)
	complete := transferID[catalog.DirectoryID](193)
	present := transferID[catalog.FileID](194)
	targets := []string{
		"folder/complete/missing.bin", // absent from a completely listed directory
		"folder/link.bin",             // absent beside items folder omitted
		"folder/linked/a.bin",         // below an absent child of folder
		"folder/present.bin",          // matched
		"folder/present.bin/below",    // below a regular file
	}
	run := func(t *testing.T, omitted uint64) JobResult {
		t.Helper()
		rules, err := NewPathSelectionRules(targets)
		if err != nil {
			t.Fatal(err)
		}
		job, _ := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			Catalog: failingCatalog{
				snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
					root: jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, folder, "folder")),
					folder: jobSnapshotWithOmissions(t, share, folder, 2, omitted,
						jobDirectoryEntry(t, complete, "complete"), jobEntry(t, present, "present.bin", 0)),
					complete: jobSnapshot(t, share, complete, 3),
				}, failures: make(map[catalog.DirectoryID]error),
			},
			Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		result := job.Run(context.Background())
		wantMissing := []string{"folder/complete/missing.bin", "folder/link.bin", "folder/linked/a.bin", "folder/present.bin/below"}
		if !result.ProvesMissingSelection() || !slices.Equal(result.MissingSelectionPaths, wantMissing) {
			t.Fatalf("result=%+v", result)
		}
		return result
	}

	t.Run("omitting folder names only targets that could be skipped items", func(t *testing.T) {
		want := map[string]string{"folder/link.bin": "folder", "folder/linked/a.bin": "folder"}
		if got := run(t, 2).MissingSelectionOmissions; !maps.Equal(got, want) {
			t.Fatalf("MissingSelectionOmissions = %v, want %v", got, want)
		}
	})
	t.Run("completely listed folder names nothing", func(t *testing.T) {
		if got := run(t, 0).MissingSelectionOmissions; got != nil {
			t.Fatalf("MissingSelectionOmissions = %v, want nil", got)
		}
	})
}
