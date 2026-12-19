package transfer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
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
		if !result.ProvesMissingSelection() {
			t.Fatalf("result=%+v", result)
		}
		return result
	}

	for _, count := range []uint64{0, 2} {
		var evidence DirectoryOmission
		if count != 0 {
			evidence = DirectoryOmission{DirectoryPath: "folder", OmittedChildren: count}
		}
		want := []MissingSelection{
			{Path: "folder/complete/missing.bin"},
			{Path: "folder/link.bin", PossibleOmission: evidence},
			{Path: "folder/linked/a.bin", PossibleOmission: evidence},
			{Path: "folder/present.bin/below"},
		}
		if got := run(t, count).MissingSelections; !slices.Equal(got, want) {
			t.Fatalf("omitted=%d: got %+v, want %+v", count, got, want)
		}
	}
}

func TestTransferJobNestedTargetsAttributeOnlyTheMissingOne(t *testing.T) {
	share := transferID[catalog.ShareInstance](195)
	root := transferID[catalog.DirectoryID](196)
	folder := transferID[catalog.DirectoryID](197)
	present := transferID[catalog.FileID](198)
	rules, err := NewPathSelectionRules([]string{"folder", "folder/link.bin"})
	if err != nil {
		t.Fatal(err)
	}
	job, _ := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root:   jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, folder, "folder")),
				folder: jobSnapshotWithOmissions(t, share, folder, 2, 1, jobEntry(t, present, "present.bin", 0)),
			}, failures: make(map[catalog.DirectoryID]error),
		},
		Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
	})
	result := job.Run(context.Background())
	want := []MissingSelection{{Path: "folder/link.bin", PossibleOmission: DirectoryOmission{DirectoryPath: "folder", OmittedChildren: 1}}}
	if !result.ProvesMissingSelection() || !slices.Equal(result.MissingSelections, want) {
		t.Fatalf("missing=%+v result=%+v", result.MissingSelections, result)
	}
}

type shapeCatalogAdapter struct{ source failingCatalog }

func (adapter shapeCatalogAdapter) OpenDirectoryPages(
	ctx context.Context,
	directory catalog.DirectoryID,
) (catalog.DirectoryPageCursor, error) {
	return adapter.source.OpenDirectoryPages(ctx, directory, catalog.PageReadOnDemand)
}

// TestMissingSelectionsAgreeBetweenShapeAndTransfer checks that the
// construction-time shape probe and transfer-time discovery attribute the same
// missing paths to the same omitting directories.
func TestMissingSelectionsAgreeBetweenShapeAndTransfer(t *testing.T) {
	share := transferID[catalog.ShareInstance](199)
	root := transferID[catalog.DirectoryID](200)
	folder := transferID[catalog.DirectoryID](201)
	complete := transferID[catalog.DirectoryID](202)
	source := failingCatalog{
		snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
			root: jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, folder, "folder")),
			folder: jobSnapshotWithOmissions(t, share, folder, 2, 2,
				jobDirectoryEntry(t, complete, "complete")),
			complete: jobSnapshot(t, share, complete, 3),
		}, failures: make(map[catalog.DirectoryID]error),
	}
	for _, targets := range [][]string{
		{"folder/link.bin"},
		{"folder/linked/a.bin", "folder/linked/b.bin"},
		{"folder/complete/missing.bin", "missing-root", "folder/link.bin"},
		{"folder/complete/missing.bin"},
		{"missing-root"},
	} {
		t.Run(strings.Join(targets, ","), func(t *testing.T) {
			selection, err := ordinaryoutput.NewCatalogPathSelection(share, root, [32]byte{3}, targets)
			if err != nil {
				t.Fatal(err)
			}
			_, shapeErr := ordinaryoutput.ResolveShape(
				context.Background(), shapeCatalogAdapter{source}, selection, ordinaryoutput.DefaultShapeProbeBudgetV1,
			)
			unmatched, ok := errors.AsType[*ordinaryoutput.UnmatchedSelectionError](shapeErr)
			if !ok {
				t.Fatalf("ResolveShape error = %v", shapeErr)
			}
			rules, err := NewPathSelectionRules(targets)
			if err != nil {
				t.Fatal(err)
			}
			job, _ := newTestTransferJob(t, testTransferJobConfig{
				ShareInstance: share, SyntheticRoot: root, Rules: rules, Catalog: source,
				Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
			})
			result := job.Run(context.Background())
			if !result.ProvesMissingSelection() {
				t.Fatalf("transfer did not prove absence: %+v", result)
			}
			if !slices.Equal(unmatched.MissingSelections(), result.MissingSelections) {
				t.Fatalf("shape=%+v transfer=%+v", unmatched.MissingSelections(), result.MissingSelections)
			}
		})
	}
}
