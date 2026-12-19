package filereview

import (
	"fmt"
	"testing"

	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/recovery"
)

func TestPagesBelongToOneImmutableOperationInventory(t *testing.T) {
	op := receivecontract.OperationID{1}
	items := make(recovery.BlockedItems, 2*SummaryLimit+1)
	for i := range items {
		items[i] = recovery.BlockedItem{
			ArtifactPath: fmt.Sprintf("dir/%02d", i), PathKnown: true,
			Reason:       recovery.BlockedOwnedObjectUnknown,
			ReviewTarget: receivecontract.ReviewTarget{Kind: receivecontract.ReviewDirectory, Path: "."},
		}
	}
	target := receivecontract.ReviewTarget{Kind: receivecontract.ReviewDestinationFile, Path: "dir/renamed"}
	hidden := &items[SummaryLimit]
	hidden.ConcurrentDestination = target
	hidden.Reason = recovery.BlockedRevisionConflict
	hidden.ReviewTarget = receivecontract.ReviewTarget{Kind: receivecontract.ReviewTemporaryFile, Path: "op/file.part"}
	hidden.RestartID = "revision"
	inv := New("root", op, items)
	first, pages := inv.Summary()
	if len(first) != SummaryLimit || pages.Total != len(items) || !inv.Includes(hidden.ArtifactPath) {
		t.Fatalf("summary lost inventory: %+v", pages)
	}
	query := PageRequest{Revision: pages.Revision, Offset: SummaryLimit}
	hidden.RestartID = "replacement"
	next := inv.Page(query)
	if len(next) != SummaryLimit || next[0].ConcurrentDestination != target || next[0].ReviewTarget != hidden.ReviewTarget ||
		next[0].RestartID != "revision" || !inv.CanRestart("revision") || inv.CanRestart(hidden.RestartID) {
		t.Fatalf("wrong checkpoint or location: %+v", next)
	}
	history := inv.ReviewOnly().ReviewOnly()
	_, historicalPages := history.Summary()
	historical := history.Page(PageRequest{Revision: historicalPages.Revision, Offset: SummaryLimit})
	if history.Page(query) != nil || history.CanRestart("revision") || len(historical) != SummaryLimit ||
		historical[0].RestartID != "" || historical[0].ReviewTarget != hidden.ReviewTarget ||
		historical[0].ConcurrentDestination != target || !inv.CanRestart("revision") {
		t.Fatalf("stale page authority or missing location: %+v", historical)
	}
	hidden.RestartID = "revision"
	for _, other := range []Inventory{
		New("other", op, items), New("root", receivecontract.OperationID{2}, items), New("root", op, items[:SummaryLimit]),
	} {
		if other.Page(query) != nil {
			t.Fatal("cursor escaped its inventory")
		}
	}
	for _, offset := range []int{-1, 0, 1, SummaryLimit + 1, 3 * SummaryLimit} {
		if inv.Page(PageRequest{Revision: pages.Revision, Offset: offset}) != nil {
			t.Fatalf("accepted invalid page offset %d", offset)
		}
	}
}
