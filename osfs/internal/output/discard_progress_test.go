//go:build windows || linux || darwin

package output

import (
	"errors"
	"os"
	"testing"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

func TestConditionalDiscardRechecksProgressUnderTaskLock(t *testing.T) {
	const size = 8
	ctx := t.Context()
	d := newStagedDownload(t, size)
	d.pauseAndClose(t)
	disk := Recovery{RootPath: d.root}
	snapshot, err := disk.List(ctx)
	if err != nil || len(snapshot.Summaries()) != 1 {
		t.Fatalf("initial inventory: %+v, %v", snapshot, err)
	}
	before := snapshot.Summaries()[0]
	if before.State() != RecoveryOperationIncomplete || before.StagedBytes() != 0 {
		t.Fatalf("expected empty checkpoint, got %+v", before)
	}
	id := before.OperationID()

	// The second receiver can reopen the same selection without changing the task ID.
	d.reopen(t, size)
	tx := d.begin(t, 0)
	const saved = "data"
	if err := tx.WriteRange(ctx, 0, []byte(saved)); err != nil {
		t.Fatal(err)
	}
	if _, err := disk.Discard(ctx, id, receivecontract.DiscardIfNoProgress); !errors.Is(err, ErrBusy) {
		t.Fatalf("active writer: %v", err)
	}
	d.pauseAndClose(t)
	refused, err := disk.Discard(ctx, id, receivecontract.DiscardIfNoProgress)
	if err != nil || refused.State() != RecoveryOperationProgressAtRisk || refused.OperationID() != id {
		t.Fatalf("stale discard: %+v, %v", refused, err)
	}
	requireScratchContents(t, d.part, saved)
	d.reopen(t, size)
	d.begin(t, uint64(len(saved)))
	d.pauseAndClose(t)
	result, err := disk.Discard(ctx, id, receivecontract.DiscardAllowProgressLoss)
	if err != nil || result.State() != RecoveryOperationDiscarded {
		t.Fatalf("confirmed: %+v, %v", result, err)
	}
	if _, err := os.Stat(d.part); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("part after discard: %v", err)
	}
}

func TestConditionalDiscardOfEmptyOperation(t *testing.T) {
	d := newStagedDownload(t, 8)
	d.begin(t, 0)
	intent, _ := d.session.op.ReceiveIntent()
	d.pauseAndClose(t)
	disk := Recovery{RootPath: d.root}
	if _, err := disk.Discard(t.Context(), intent.OperationID(), ""); !errors.Is(err, ErrInvalidContract) {
		t.Fatalf("unknown policy: %v", err)
	}
	result, err := disk.Discard(t.Context(), intent.OperationID(), receivecontract.DiscardIfNoProgress)
	if err != nil || result.State() != RecoveryOperationDiscarded {
		t.Fatalf("empty: %+v, %v", result, err)
	}
}

func TestDiscardTracksUnverifiedAndDeliveredProgress(t *testing.T) {
	state := newJournalState()
	state.guards["file"] = stageGuard{PartName: "old.part"}
	state.partials["file"] = partialEntry{PartName: "old.part", Ranges: []content.Range{{End: 4}}}
	if !state.hasProgressAtRisk() {
		t.Fatal("matching guard hid a saved range")
	}
	state.guards["file"] = stageGuard{PartName: "other.part"}
	if state.hasProgressAtRisk() {
		t.Fatal("superseded stage still counted")
	}
	delete(state.partials, "file")
	state.publishing["file"] = publishingEntry{PartName: "other.part", ExactSize: 8}
	if !state.hasProgressAtRisk() {
		t.Fatal("guarded publication was lost")
	}
	delete(state.publishing, "file")
	state.delivered["empty"] = deliveredEntry{ExactSize: 0}
	if !state.hasProgressAtRisk() {
		t.Fatal("zero-byte delivery receipt was lost")
	}
	state.meta.Lifecycle = journalLifecycleDiscardPending
	if state.hasProgressAtRisk() {
		t.Fatal("cleanup retry asked for confirmation twice")
	}
}
