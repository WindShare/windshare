package omissions

import (
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
)

func example(dir byte, hint string, item catalog.SourceOmission) engine.ShareSourceOmissionExample {
	return engine.ShareSourceOmissionExample{Directory: catalog.DirectoryID{dir}, ParentHint: hint, SourceOmission: item}
}

func TestPreviewPrioritizesRepairsAndWidespreadCausesRegardlessOfDiscoveryOrder(t *testing.T) {
	first := catalog.NewSiblingCollisionOmission("STRASSE.txt", "Straße.txt")
	denied := catalog.SourceOmission{Name: "Z-photos", Reason: catalog.SourceOmissionAccessDenied}
	for _, tc := range []struct {
		name      string
		reason    catalog.SourceOmissionReason
		want      catalog.SourceOmissionReason
		remaining uint64
	}{
		{"incidental links", catalog.SourceOmissionSymbolicLink, first.Reason, 10000},
		{"cloud-only library", catalog.SourceOmissionCloudPlaceholder, catalog.SourceOmissionCloudPlaceholder, 10001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &engine.ShareSourceOmissions{
				Count:        10003,
				ReasonCounts: catalog.SourceOmissionCounts{first.Reason: 2, tc.reason: 10000, denied.Reason: 1},
				Examples: []engine.ShareSourceOmissionExample{
					example(1, "a", first),
					example(2, "b", catalog.SourceOmission{Name: "tools", Reason: tc.reason}),
					example(3, "c", denied),
				},
			}
			for range 2 {
				got := Project(source)
				if len(got.Preview) != 2 || got.Preview[0].Name != denied.Name || got.Preview[1].Reason != tc.want ||
					got.ReasonCounts[tc.reason] != 10000 || got.RemainingCount != tc.remaining {
					t.Fatalf("projection = %+v", got)
				}
				if tc.want == first.Reason && (len(got.Preview[1].ConflictingNames) != 1 || got.Preview[1].MemberCount != 2 || got.Preview[1].ConflictKind != catalog.ConflictCaseFold) {
					t.Fatalf("lost conflict context: %+v", got.Preview[1])
				}
				slices.Reverse(source.Examples)
			}
		})
	}
}

func TestPreviewReservesPathRepairEvenWhenOtherCausesDominate(t *testing.T) {
	for _, reason := range []catalog.SourceOmissionReason{
		catalog.SourceOmissionPathTooDeep, catalog.SourceOmissionPathTooLong, catalog.SourceOmissionNativePathTooLong,
	} {
		const parent = "photos/…/2026/June"
		got := Project(&engine.ShareSourceOmissions{
			Count: 102, ReasonCounts: catalog.SourceOmissionCounts{
				catalog.SourceOmissionCloudPlaceholder: 100, catalog.SourceOmissionAccessDenied: 1, reason: 1,
			},
			Examples: []engine.ShareSourceOmissionExample{
				example(1, "a", catalog.SourceOmission{Name: "cloud", Reason: catalog.SourceOmissionCloudPlaceholder}),
				example(2, "b", catalog.SourceOmission{Name: "private", Reason: catalog.SourceOmissionAccessDenied}),
				example(3, parent, catalog.SourceOmission{Name: "file", Reason: reason}),
			},
		})
		if len(got.Preview) != 2 || got.Preview[1].ParentHint != parent || got.Preview[1].Reason != reason || got.RemainingCount != 100 {
			t.Fatalf("%s: %+v", reason, got)
		}
	}
}

func TestPreviewDistinguishesMatchingNamesInDifferentDirectories(t *testing.T) {
	for _, item := range []catalog.SourceOmission{
		{Name: "README", Reason: catalog.SourceOmissionAccessDenied},
		catalog.NewSiblingCollisionOmission("File", "file"),
	} {
		count := uint64(2)
		if item.Reason == catalog.SourceOmissionNameCollision {
			count = 4
		}
		got := Project(&engine.ShareSourceOmissions{
			Count: count, ReasonCounts: catalog.SourceOmissionCounts{item.Reason: count},
			Examples: []engine.ShareSourceOmissionExample{example(1, "A", item), example(2, "B", item)},
		})
		if len(got.Preview) != 2 || got.Preview[0].ParentHint != "A" || got.Preview[1].ParentHint != "B" || got.RemainingCount != 0 {
			t.Fatalf("two directories collapsed: %+v", got)
		}
	}
}

func TestPreviewDistinguishesSpellingsSharedOnlyByPartners(t *testing.T) {
	source := &engine.ShareSourceOmissions{
		Count: 4,
		Examples: []engine.ShareSourceOmissionExample{
			example(1, "left", catalog.NewSiblingCollisionOmission("DOCS", "docs")),
			example(2, "right", catalog.NewSiblingCollisionOmission("Docs", "docs")),
		},
	}
	got := Project(source)
	if len(got.Preview) != 2 || got.Preview[0].ParentHint != "left" || got.Preview[1].ParentHint != "right" || got.RemainingCount != 0 {
		t.Fatalf("disjoint groups: %+v", got)
	}
}

func TestPreviewCountsDisjointGroupsOnce(t *testing.T) {
	const collision = catalog.SourceOmissionNameCollision
	source := &engine.ShareSourceOmissions{
		Count: 5, ReasonCounts: catalog.SourceOmissionCounts{collision: 5},
		Examples: []engine.ShareSourceOmissionExample{
			example(1, "docs", catalog.NewSiblingCollisionOmission("ABC", "Abc", "abc")),
			example(1, "docs", catalog.NewSiblingCollisionOmission("café", "cafe\u0301")),
		},
	}
	got := Project(source)
	if len(got.Preview) != 2 || got.Preview[0].MemberCount != 3 || got.Preview[1].MemberCount != 2 ||
		got.Preview[1].ConflictKind != catalog.ConflictNormalization || got.RemainingCount != 0 {
		t.Fatalf("two groups = %+v", got)
	}
	source.Examples = source.Examples[:1]
	source.Examples[0].SourceOmission = catalog.NewSiblingCollisionOmission("ABC", "ABc", "Abc", "abc")
	got = Project(source)
	if len(got.Preview) != 1 || got.Preview[0].MemberCount != 4 || got.RemainingCount != 1 ||
		!slices.Equal(got.Preview[0].ConflictingNames, []string{"ABc", "Abc"}) {
		t.Fatalf("bounded preview of a larger group = %+v", got)
	}
}
