package omissions

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
)

// The Rust host consumes the same projections. One problem per snapshot lets
// every reason exercise both the count key and the preview tag.
func TestDesktopReasonContract(t *testing.T) {
	data, err := os.ReadFile("testdata/reasons.json")
	if err != nil {
		t.Fatal(err)
	}
	var want []Summary
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	var previous catalog.SourceOmissionReason
	for _, snapshot := range want {
		if len(snapshot.Preview) != 1 {
			t.Fatalf("expected one preview per reason, got %+v", snapshot)
		}
		reason := snapshot.Preview[0].Reason
		if !reason.Valid() || reason <= previous {
			t.Fatalf("expected a known reason in wire-name order after %q, got %q", previous, reason)
		}
		previous = reason

		item := catalog.SourceOmission{Name: "Item", Reason: reason}
		if reason == catalog.SourceOmissionNameCollision {
			item = catalog.NewSiblingCollisionOmission("Item", "item")
		}
		got := Project(&engine.ShareSourceOmissions{
			Count:        item.EntryCount(),
			ReasonCounts: catalog.SourceOmissionCounts{reason: item.EntryCount()},
			Issues:       []engine.ShareSourceIssue{example(1, "docs", item)},
		})
		if !reflect.DeepEqual(*got, snapshot) {
			t.Fatalf("desktop projection for %q: got %+v, want %+v", reason, got, snapshot)
		}
	}
}
