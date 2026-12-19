package transfer

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

type resumeProgressOutput struct {
	*historicalJobOutput
	saved map[string]SavedProgress
}

func (o *resumeProgressOutput) OpenDirectTree(ctx context.Context, intent ReceiveIntent) (DirectTreeSession, error) {
	_, err := o.historicalJobOutput.OpenDirectTree(ctx, intent)
	return o, err
}

func (o *resumeProgressOutput) SavedProgress() (total SavedProgress) {
	for _, file := range o.saved {
		total.PublishedFiles += file.PublishedFiles
		total.PublishedBytes += file.PublishedBytes
		total.StagedBytes += file.StagedBytes
	}
	return total
}

func (o *resumeProgressOutput) SavedFileProgress(path MaterializationRootRelativePath) SavedProgress {
	return o.saved[path.String()]
}

func TestInterruptedResumeKeepsUnvisitedProgressSeparate(t *testing.T) {
	const saved = 50 << 30
	share, root := transferID[catalog.ShareInstance](1), transferID[catalog.DirectoryID](2)
	file := transferID[catalog.FileID](3)
	out := &resumeProgressOutput{
		historicalJobOutput: &historicalJobOutput{jobOutput: newJobOutput(share)},
		saved:               map[string]SavedProgress{"windshare/large.bin": {StagedBytes: saved}},
	}
	client, _ := newJobCatalogClient(t, share, jobSnapshot(t, share, root, 4, jobEntry(t, file, "large.bin", 2*saved)))
	rules, _ := NewSelectionRules(true, nil)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules, Catalog: client,
		Revisions: &jobRevisionClient{failures: map[catalog.FileID]error{file: sessionTransportFailure(errors.New("disconnected"))}},
		Blocks:    scriptedRangeReader{}, Materializer: out,
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.Progress().HasOutputEvidence() {
		t.Fatal("unopened output reported an empty checkpoint")
	}
	result := job.Run(t.Context())
	p := result.Progress
	if result.Outcome != DirectTreeOutcomePaused || !p.HasOutputEvidence() || p.PendingResumeBytes() != saved ||
		p.Resume.Pending.StagedBytes != saved || p.CompletedBytes() != 0 || p.RestartReusableBytes != 0 ||
		p.NewlyVerifiedBytes != 0 || p.PublishedBytes != 0 {
		t.Fatalf("lost or credited pending checkpoint on disconnect: %+v", p)
	}
}

func TestPriorDeliveriesSurvivePartialReconciliation(t *testing.T) {
	tracker := newReceiveProgressTracker()
	tracker.addDiscovery(discoveredSelection{files: 3, bytes: 12, exact: true})
	tracker.beginResume(SavedProgress{PublishedFiles: 2, PublishedBytes: 7, StagedBytes: 5})
	check := func(pending uint64) {
		t.Helper()
		p := tracker.snapshotValue()
		files, bytes, exact := p.PriorDeliveries()
		if files != 2 || bytes != 7 || !exact || p.PendingResumeBytes() != pending {
			t.Fatalf("lost or counted a receipt twice: %+v", p)
		}
	}
	check(12)
	tracker.acceptHistoricalDelivery(HistoricalDelivery{Size: 7}, 7, SavedProgress{PublishedFiles: 1, PublishedBytes: 7})
	check(5)
	tracker.acceptHistoricalDelivery(HistoricalDelivery{}, 0, SavedProgress{PublishedFiles: 1})
	check(5)
}

func TestResumeReplacesEachSavedContributionAtAdmission(t *testing.T) {
	share, root := transferID[catalog.ShareInstance](1), transferID[catalog.DirectoryID](2)
	done, missing, valid := transferID[catalog.FileID](3), transferID[catalog.FileID](4), transferID[catalog.FileID](5)
	chunk := uint64(catalog.MinChunkSize)
	out := &resumeProgressOutput{
		historicalJobOutput: &historicalJobOutput{jobOutput: newJobOutput(share), receipt: HistoricalDelivery{
			FileID: done, FileRevision: transferID[content.FileRevision](6), MaterializationPath: "windshare/a", Size: chunk,
		}},
		saved: map[string]SavedProgress{
			"windshare/a": {PublishedFiles: 1, PublishedBytes: chunk},
			"windshare/b": {StagedBytes: chunk},
			"windshare/c": {StagedBytes: chunk},
		},
	}
	// The first partial is gone. Only the second one can skip its first block.
	out.durable["windshare/c"], _ = content.NewRangeSet([]content.Range{{End: chunk}})
	snapshot := jobSnapshot(t, share, root, 7, jobEntry(t, done, "a", chunk),
		jobEntry(t, missing, "b", 2*chunk), jobEntry(t, valid, "c", 2*chunk))
	client, _ := newJobCatalogClient(t, share, snapshot)
	revisions := &jobRevisionClient{opened: make(map[catalog.FileID]OpenedRevision)}
	for i, id := range []catalog.FileID{missing, valid} {
		revisions.opened[id], _ = NewOpenedRevision(transferID[RevisionHandle](byte(8+i)),
			jobDescriptor(t, share, id, byte(10+i), 2*chunk))
	}
	var job *TransferJob
	var before, admitted []ReceiveProgressSnapshot
	out.beginHook = func(MaterializationFile) { before = append(before, job.Progress()) }
	blocks := rangeReaderFunc(func(ctx context.Context, handle RevisionHandle, desc content.FileRevisionDescriptor, request content.Range, sink RangeSink) error {
		admitted = append(admitted, job.Progress())
		return (scriptedRangeReader{}).ReadRange(ctx, handle, desc, request, sink)
	})
	rules, _ := NewSelectionRules(true, nil)
	var err error
	job, err = newTestTransferJob(t, testTransferJobConfig{ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog: client, Revisions: revisions, Blocks: blocks, Materializer: out})
	if err != nil {
		t.Fatal(err)
	}
	result := job.Run(t.Context())
	if len(before) != 2 || len(admitted) != 2 || result.Outcome != DirectTreeOutcomeSuccess {
		t.Fatalf("unexpected attempts %d, reads %d, outcome %v", len(before), len(admitted), result.Outcome)
	}
	check := func(p ReceiveProgressSnapshot, pending, completed, newly, reusable uint64) {
		t.Helper()
		if !p.Resume.Known || p.Resume.Pending != (SavedProgress{StagedBytes: pending * chunk}) ||
			p.CompletedBytes() != completed*chunk || p.NewlyVerifiedBytes != newly*chunk ||
			p.RestartReusableBytes != reusable*chunk || p.PreviouslyPublishedBytes != chunk || !p.CountersExact {
			t.Fatalf("pending=%d completed=%d new=%d reusable=%d, got %+v", pending, completed, newly, reusable, p)
		}
	}
	check(before[0], 2, 1, 0, 0)
	check(admitted[0], 1, 1, 0, 0)
	check(before[1], 1, 3, 2, 0)
	check(admitted[1], 0, 4, 2, 1)
	check(result.Progress, 0, 5, 3, 0)
}

func TestUnsuccessfulAdmissionOnlyWithdrawsRetiredStages(t *testing.T) {
	path, err := NewMaterializationRootRelativePath("windshare/file")
	if err != nil {
		t.Fatal(err)
	}
	history := &resumeProgressOutput{saved: map[string]SavedProgress{
		path.String(): {StagedBytes: 3}, "windshare/sibling": {StagedBytes: 5},
	}}
	run := jobRun{job: &TransferJob{progress: newReceiveProgressTracker()}, history: history}
	run.job.progress.beginResume(history.SavedProgress())
	plan := plannedFile{materializationRelativePath: path, saved: history.SavedFileProgress(path)}
	run.reconcileUnavailableStage(plan)
	if got := run.job.Progress().Resume.Pending.StagedBytes; got != 8 {
		t.Fatalf("transient failure erased existing checkpoint: %d", got)
	}
	delete(history.saved, path.String())
	run.reconcileUnavailableStage(plan)
	if got := run.job.Progress().Resume.Pending.StagedBytes; got != 5 {
		t.Fatalf("missing checkpoint was still advertised or sibling was lost: %d", got)
	}
}

func TestImmediateConflictWithdrawsOnlyItsOwnSavedProgress(t *testing.T) {
	binding, checkpoint := outputLifecycleFixture(t)
	plan := plannedFile{saved: SavedProgress{StagedBytes: 3}, expectedSize: binding.ExactSize()}
	settlements := immediateDirectTreeSettlements(t, binding, checkpoint)
	for kind, want := range map[string]uint64{"quarantined": 5, "retired": 5, "collision": 8} {
		tracker := newReceiveProgressTracker()
		tracker.beginResume(SavedProgress{StagedBytes: 8})
		tracker.acceptImmediateSettlement(plan.saved, settlements[kind], plan.expectedSize)
		if p := tracker.snapshotValue(); p.Resume.Pending.StagedBytes != want || p.CompletedBytes() != 0 || p.RestartReusableBytes != 0 {
			t.Fatalf("%s: %+v", kind, p)
		}
	}
}
