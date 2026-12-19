package transfer

import "testing"

func TestJobRunAggregatesSettlementOwnedFileOutcomes(t *testing.T) {
	binding, checkpoint := outputLifecycleFixture(t)
	downloaded, err := NewVerifiedFileSettlement(FilePublished, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	downloaded, err = downloaded.WithMetadataWarnings([]FileMetadataWarning{FileMetadataModifiedTime})
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := downloaded.WithPublicationProvenance(FileResumed)
	if err != nil {
		t.Fatal(err)
	}
	previouslyPublished, err := NewPreviouslyPublishedFileSettlement(binding)
	if err != nil {
		t.Fatal(err)
	}
	paused, err := NewVerifiedFileSettlement(FilePaused, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	collision, err := NewTransactionCollisionFileSettlement(binding)
	if err != nil {
		t.Fatal(err)
	}
	reference, err := NewMaterializationStateRef(binding.OutputSessionID(), binding.Locator().Digest())
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := NewTransactionItemBlockedFileSettlement(binding, reference, ItemBlockOwnershipUnknown)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := NewFailedFileSettlement(binding)
	if err != nil {
		t.Fatal(err)
	}

	tracker := newReceiveProgressTracker()
	selection := newDiscoveredSelection()
	selection.addFile(binding.ExactSize())
	selection.addFile(binding.ExactSize())
	selection.addFile(binding.ExactSize())
	tracker.addDiscovery(selection)
	tracker.admitCoverage(SavedProgress{}, 2*binding.ExactSize(), 0)
	for _, settlement := range []FileSettlement{downloaded, resumed, previouslyPublished, paused, collision, blocked, failed} {
		tracker.acceptFileSettlement(settlement, binding.ExactSize())
	}
	want := FileOutcomeSummary{
		DownloadedFiles: 1, ResumedFiles: 1, PausedFiles: 1,
		PreviouslyPublishedFiles: 1,
		CollisionFiles:           1, FailedFiles: 1, ItemBlockedFiles: 1,
		ModifiedTimeWarnings: 2,
	}
	progress := tracker.snapshotValue()
	if progress.FileOutcomes != want || progress.PublishedFiles != 3 ||
		progress.FileOutcomes.PublishedFiles() != 3 ||
		progress.VerifiedBytes != 2*binding.ExactSize() ||
		progress.PreviouslyPublishedBytes != binding.ExactSize() ||
		progress.CompletedBytes() != 3*binding.ExactSize() ||
		progress.PublishedBytes != 3*binding.ExactSize() || !progress.CountersExact {
		t.Fatalf("progress = %+v, want outcomes %+v", progress, want)
	}
}
