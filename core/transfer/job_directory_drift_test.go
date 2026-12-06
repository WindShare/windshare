package transfer

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/fault"
)

// A directory replaced or removed after its parent listing was frozen fails
// discovery as stale; the link can never list it again, so a job whose only
// unfinished work is such directories (and changed files) needs a new link.
func TestTransferJobOnlySourceChangedIncludesStaleDirectories(t *testing.T) {
	const chunk = uint64(catalog.MinChunkSize)
	runScenario := func(t *testing.T, directoryFailure error, driftedFile bool) JobResult {
		t.Helper()
		share := transferID[catalog.ShareInstance](0xb1)
		root := transferID[catalog.DirectoryID](0xb2)
		good := transferID[catalog.FileID](0xb3)
		drifted := transferID[catalog.FileID](0xb4)
		sub := transferID[catalog.DirectoryID](0xb5)
		entries := []catalog.Entry{
			jobEntry(t, good, "good.bin", chunk),
			jobDirectoryEntry(t, sub, "sub"),
		}
		goodOpen, err := NewOpenedRevision(transferID[RevisionHandle](0xb6), jobDescriptor(t, share, good, 0xb7, chunk))
		if err != nil {
			t.Fatal(err)
		}
		revisions := &jobRevisionClient{
			opened:   map[catalog.FileID]OpenedRevision{good: goodOpen},
			failures: make(map[catalog.FileID]error),
		}
		if driftedFile {
			entries = append(entries, jobEntry(t, drifted, "drifted.bin", chunk))
			revisions.failures[drifted] = sourceChangedFailure(errors.New("stale file"))
		}
		rules, err := NewSelectionRules(true, nil)
		if err != nil {
			t.Fatal(err)
		}
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			Catalog: failingCatalog{
				snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
					root: jobSnapshot(t, share, root, 0xb8, entries...),
				},
				failures: map[catalog.DirectoryID]error{sub: directoryFailure},
			},
			Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		return job.Run(context.Background())
	}

	staleDirectory := func() error {
		return catalogDirectoryFailure(fault.CatalogDirectoryStale, errors.New("directory replaced"))
	}

	for _, test := range []struct {
		name        string
		failure     func() error
		driftedFile bool
		want        bool
	}{
		{"only stale directory", staleDirectory, false, true},
		{"stale directory and changed file", staleDirectory, true, true},
		{"unavailable directory", func() error {
			return catalogDirectoryFailure(fault.CatalogUnavailable, errors.New("busy"))
		}, false, false},
		{"unavailable directory and changed file", func() error {
			return catalogDirectoryFailure(fault.CatalogUnavailable, errors.New("busy"))
		}, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := runScenario(t, test.failure(), test.driftedFile)
			if result.Outcome != DirectTreeOutcomePartial || len(result.Directories) != 1 {
				t.Fatalf("outcome = %d, directories = %+v", result.Outcome, result.Directories)
			}
			if got := result.OnlySourceChangedFiles(); got != test.want {
				t.Fatalf("OnlySourceChangedFiles() = %t, want %t: %+v", got, test.want, result)
			}
		})
	}
}
