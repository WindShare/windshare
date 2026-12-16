package receiversession

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

func TestBackgroundReleaseReservationsShareRuntimeCapacity(t *testing.T) {
	client := &receiverRevisionClient{}
	var slots []func()
	for range revisionwait.MaxBackgroundReleases {
		slot := client.tryBackgroundRelease()
		if slot == nil {
			t.Fatal("unexpected serialization on idle runtime")
		}
		slots = append(slots, slot)
	}
	if client.tryBackgroundRelease() != nil {
		t.Fatal("sibling jobs exceeded the shared release window")
	}
	for _, done := range slots {
		done()
	}
	client.leaseChanges = int(content.DefaultSessionActiveLeases) - 2
	slot := client.tryBackgroundRelease()
	if slot == nil {
		t.Fatal("expected room for one more download and one preview")
	}
	if client.tryBackgroundRelease() != nil {
		t.Fatal("second job claimed the last interactive slot")
	}
	slot()
	client.stop()
	if client.tryBackgroundRelease() != nil {
		t.Fatal("retired session admitted more background work")
	}
}

type heldFileReleases struct {
	receiverTransferDependencies
	first   chan catalog.FileID
	resume  chan struct{}
	release chan struct{}
}

func (c *heldFileReleases) OpenRevision(ctx context.Context, file catalog.FileID) (transfer.OpenedRevision, error) {
	opened, err := c.receiverTransferDependencies.OpenRevision(ctx, file)
	if c.first != nil {
		c.first <- file
		c.first = nil
		<-c.resume
	}
	return opened, err
}

func (c *heldFileReleases) ReleaseRevision(ctx context.Context, handle transfer.RevisionHandle) error {
	select {
	case <-c.release:
	case <-ctx.Done():
	}
	return c.receiverTransferDependencies.ReleaseRevision(ctx, handle)
}

func TestFolderTransferLeavesRoomForInteractiveOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const files = 2
		f := newSyntheticCapacityFixture(t, files)
		sender, receiver := connectVerticalPair(t, f.senderFactory, f.receiverFactory)
		defer sender.Close()
		defer receiver.Close()
		intent := syntheticCapacityReceiveIntent(t, f.share, f.syntheticRoot)
		id, err := transfer.NewTransferJobID()
		if err != nil {
			t.Fatal(err)
		}
		output := newSyntheticCapacityOutput(t, intent)
		deps := receiverTransferDependencies{runtime: receiver}
		first := make(chan catalog.FileID)
		client := &heldFileReleases{receiverTransferDependencies: deps, first: first,
			resume: make(chan struct{}), release: make(chan struct{})}
		wait, err := newReceiverRevisionWait(receiver)
		if err != nil {
			t.Fatal(err)
		}
		job, err := transfer.NewTransferJob(transfer.TransferJobConfig{
			ReceiveIntent: intent, JobID: id, Session: receiver, Catalog: deps,
			Revisions: client, Blocks: deps, RevisionWait: wait, Materializer: output,
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx := t.Context()
		done := make(chan transfer.JobResult, 1)
		go func() { done <- job.Run(ctx) }()
		var file catalog.FileID
		select {
		case file = <-first:
		case result := <-done:
			t.Fatalf("job exited before opening the first file: %v", result.TerminationCause)
		}
		// Other readers hold all but the current file and one interactive slot.
		var held []transfer.RevisionHandle
		for range content.DefaultSessionActiveLeases - 2 {
			opened, err := deps.OpenRevision(ctx, file)
			if err != nil {
				t.Errorf("sibling OPEN: %v", err)
				break
			}
			held = append(held, opened.Handle)
		}
		close(client.resume)
		synctest.Wait()
		preview, previewErr := deps.OpenRevision(ctx, file)
		close(client.release)
		if previewErr != nil {
			t.Errorf("cleanup crowded out preview: %v", previewErr)
		} else {
			held = append(held, preview.Handle)
		}
		for _, handle := range held {
			if err := deps.ReleaseRevision(ctx, handle); err != nil {
				t.Error(err)
			}
		}
		result := <-done
		if result.Outcome != transfer.DirectTreeOutcomeSuccess || result.SucceededFiles != files ||
			result.Progress.CapacityWait.Attempts != 0 || len(result.RevisionCleanupFailures) != 0 {
			t.Fatalf("published=%d wait=%+v cleanup=%v cause=%v", result.SucceededFiles, result.Progress.CapacityWait, result.RevisionCleanupFailures, result.TerminationCause)
		}
		if used := f.revisionStore.CapacitySnapshot().Process().Used(); used != (content.CapacityUsage{}) {
			t.Fatalf("leaked capacity: %+v", used)
		}
	})
}
