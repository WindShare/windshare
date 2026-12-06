package transfer

import (
	"context"
	"errors"
	"strings"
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
			if got := result.OnlySourceChangedItems(); got != test.want {
				t.Fatalf("OnlySourceChangedItems() = %t, want %t: %+v", got, test.want, result)
			}
		})
	}
}

func TestJobRunOmittedSourceDriftFailuresRetainExactAttribution(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xc1)
	root := transferID[catalog.DirectoryID](0xc2)
	stale := catalogDirectoryFailure(fault.CatalogDirectoryStale, errors.New("replaced"))
	unavailable := catalogDirectoryFailure(fault.CatalogUnavailable, errors.New("busy"))
	drift := sourceChangedFailure(errors.New("edited"))
	fileUnavailable := sourceUnavailableFailure(errors.New("locked"))

	newRun := func(t *testing.T) *jobRun {
		t.Helper()
		rules, err := NewSelectionRules(true, nil)
		if err != nil {
			t.Fatal(err)
		}
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			Catalog:      failingCatalog{snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{root: jobSnapshot(t, share, root, 0xc3)}},
			Revisions:    &jobRevisionClient{},
			Blocks:       scriptedRangeReader{},
			Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		run, err := newJobRun(job, context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return run
	}

	budgetFiller := strings.Repeat("d", int(MaximumRetainedFailurePathBytes))
	for _, test := range []struct {
		name   string
		record func(*jobRun)
		want   bool
	}{
		{
			name: "omitted stale directories stay non-retryable",
			record: func(run *jobRun) {
				run.job.progress.failDiscovery()
				run.recordDirectoryFailure(DirectoryJobFailure{Path: budgetFiller, Stage: FailureDirectoryDiscovery, Cause: stale})
				run.recordDirectoryFailure(DirectoryJobFailure{Path: "sub/omitted", Stage: FailureDirectoryDiscovery, Cause: stale})
			},
			want: true,
		},
		{
			name: "omitted unavailable directory keeps retry",
			record: func(run *jobRun) {
				run.job.progress.failDiscovery()
				run.recordDirectoryFailure(DirectoryJobFailure{Path: budgetFiller, Stage: FailureDirectoryDiscovery, Cause: stale})
				run.recordDirectoryFailure(DirectoryJobFailure{Path: "sub/omitted", Stage: FailureDirectoryDiscovery, Cause: unavailable})
			},
			want: false,
		},
		{
			name: "omitted changed files stay non-retryable",
			record: func(run *jobRun) {
				run.job.progress.addDiscovery(discoveredSelection{files: 2, bytes: 2, exact: true})
				run.job.progress.finishDiscovery()
				run.job.progress.acceptUnadmittedFileFailure()
				run.recordFileFailure(FileJobFailure{Path: budgetFiller, Stage: FailureRevisionOpen, Cause: drift})
				run.job.progress.acceptUnadmittedFileFailure()
				run.recordFileFailure(FileJobFailure{Path: "omitted.bin", Stage: FailureRevisionOpen, Cause: drift})
			},
			want: true,
		},
		{
			name: "omitted unavailable file keeps retry",
			record: func(run *jobRun) {
				run.job.progress.addDiscovery(discoveredSelection{files: 2, bytes: 2, exact: true})
				run.job.progress.finishDiscovery()
				run.job.progress.acceptUnadmittedFileFailure()
				run.recordFileFailure(FileJobFailure{Path: budgetFiller, Stage: FailureRevisionOpen, Cause: drift})
				run.job.progress.acceptUnadmittedFileFailure()
				run.recordFileFailure(FileJobFailure{Path: "omitted.bin", Stage: FailureRevisionOpen, Cause: fileUnavailable})
			},
			want: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := newRun(t)
			test.record(run)
			result := run.finish(context.Background())
			if result.OmittedDirectoryFailures+result.OmittedFileFailures == 0 {
				t.Fatalf("expected retention budget omission in result: %+v", result)
			}
			if got := result.OnlySourceChangedItems(); got != test.want {
				t.Fatalf("OnlySourceChangedItems() = %t, want %t (result=%+v)", got, test.want, result)
			}
		})
	}
}

func TestSelectedNonEmptyDirectoryAnchorDriftStopsWithoutSameLinkRetry(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xd1)
	root := transferID[catalog.DirectoryID](0xd2)
	frozenDirectory := transferID[catalog.DirectoryID](0xd3)
	driftedDirectory := transferID[catalog.DirectoryID](0xd4)
	childA := transferID[catalog.FileID](0xd5)
	childB := transferID[catalog.FileID](0xd6)
	const sourcePath = "photos"
	rules, err := NewPathSelectionRules([]string{sourcePath})
	if err != nil {
		t.Fatal(err)
	}
	intent := directoryProjectionDriftIntent(t, share, root, frozenDirectory, sourcePath, rules)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ReceiveIntent: intent,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: jobSnapshot(t, share, root, 0xd7, jobDirectoryEntry(t, driftedDirectory, sourcePath)),
				driftedDirectory: jobSnapshot(t, share, driftedDirectory, 0xd8,
					jobEntry(t, childA, "a.jpg", 64),
					jobEntry(t, childB, "b.jpg", 128),
				),
			},
			failures: make(map[catalog.DirectoryID]error),
		},
		Revisions:    &jobRevisionClient{},
		Blocks:       scriptedRangeReader{},
		Materializer: newJobOutput(share),
	})
	if err != nil {
		t.Fatal(err)
	}
	result := job.Run(context.Background())
	if result.Progress.DiscoveredFiles != 2 || result.Progress.PublishedFiles != 0 ||
		result.sourceDrift.rejectedAnchorDirectories != 1 || result.sourceDrift.rejectedAnchorFiles != 2 {
		t.Fatalf("unexpected non-empty directory anchor drift accounting: %+v", result)
	}
	if !result.OnlySourceChangedItems() {
		t.Fatalf("non-empty drifted directory anchor must stop without same-link retry: %+v", result)
	}
}
