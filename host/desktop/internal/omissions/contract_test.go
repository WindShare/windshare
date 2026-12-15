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
// every reason exercise both the count key and the example tag.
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
		if len(snapshot.Examples) != 1 {
			t.Fatalf("expected one example per reason, got %+v", snapshot)
		}
		reason := snapshot.Examples[0].Reason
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

// Keep the Go projection and Rust card/detail boundary on the same snapshot.
// The four colliding entries occupy one slot even though only three names travel.
func TestDesktopDetailsContract(t *testing.T) {
	data, err := os.ReadFile("testdata/details.json")
	if err != nil {
		t.Fatal(err)
	}
	var want Summary
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	const denied = catalog.SourceOmissionAccessDenied
	const cloud = catalog.SourceOmissionCloudPlaceholder
	const path = catalog.SourceOmissionPathTooLong
	got := Project(&engine.ShareSourceOmissions{
		Count:        11,
		ReasonCounts: catalog.SourceOmissionCounts{denied: 2, path: 1, catalog.SourceOmissionNameCollision: 4, cloud: 4},
		Issues: []engine.ShareSourceIssue{
			example(1, "docs", catalog.SourceOmission{Name: "remote-a", Reason: cloud}),
			example(2, "docs/team/2026/May", catalog.SourceOmission{Name: "report.pdf", Reason: path}),
			example(1, "docs", catalog.SourceOmission{Name: "contracts", Reason: denied}),
			example(1, "docs", catalog.NewSiblingCollisionOmission("ABC", "ABc", "Abc", "abc")),
			example(1, "docs", catalog.SourceOmission{Name: "finance", Reason: denied}),
			example(1, "docs", catalog.SourceOmission{Name: "remote-b", Reason: cloud}),
		},
	})
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("desktop details: got %+v, want %+v", *got, want)
	}
}
