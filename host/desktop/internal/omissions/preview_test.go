package omissions

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
)

func example(dir byte, path string, item catalog.SourceOmission) engine.ShareSourceIssue {
	root, relative, _ := strings.Cut(path, "/")
	return engine.ShareSourceIssue{Directory: catalog.DirectoryID{dir}, Parents: catalog.NewOmissionParents(root, relative), SourceOmission: item}
}

func TestPreviewPreservesUrgentRepairsAndCountsRegardlessOfDiscoveryOrder(t *testing.T) {
	conflict := catalog.NewSiblingCollisionOmission("STRASSE.txt", "Straße.txt")
	denied := catalog.SourceOmission{Name: "Z-photos", Reason: catalog.SourceOmissionAccessDenied}
	cloud := catalog.SourceOmission{Name: "remote", Reason: catalog.SourceOmissionCloudPlaceholder}
	source := &engine.ShareSourceOmissions{
		Count: 10003, ReasonCounts: catalog.SourceOmissionCounts{conflict.Reason: 2, cloud.Reason: 10000, denied.Reason: 1},
		Issues: []engine.ShareSourceIssue{example(1, "a", conflict), example(2, "b", cloud), example(3, "c", denied)},
	}
	for range 2 {
		order := slices.Clone(source.Issues)
		got := Project(source)
		if len(got.Examples) != 3 || got.Examples[0].Name != denied.Name || got.Examples[1].Reason != conflict.Reason ||
			got.Examples[2].Name != cloud.Name || got.ReasonCounts[cloud.Reason] != 10000 || got.RemainingCount != 9999 ||
			len(got.Examples[1].ConflictingNames) != 1 || got.Examples[1].MemberCount != 2 || got.Examples[1].ConflictKind != catalog.ConflictCaseFold {
			t.Fatalf("projection = %+v", got)
		}
		if !reflect.DeepEqual(source.Issues, order) {
			t.Fatal("projection reordered the authoritative snapshot")
		}
		slices.Reverse(source.Issues)
	}
}

func TestProjectionInsertsHigherPriorityIssuesWithoutLosingEarlierExamples(t *testing.T) {
	const denied = catalog.SourceOmissionAccessDenied
	const link = catalog.SourceOmissionSymbolicLink
	const cloud = catalog.SourceOmissionCloudPlaceholder
	source := &engine.ShareSourceOmissions{ReasonCounts: catalog.SourceOmissionCounts{}}
	add := func(name string, reason catalog.SourceOmissionReason, count uint64, want ...string) {
		t.Helper()
		source.Count += count
		source.ReasonCounts[reason] += count
		source.Issues = append(source.Issues, example(byte(len(source.Issues)+1), "root", catalog.SourceOmission{Name: name, Reason: reason}))
		got := Project(source)
		var names []string
		for _, item := range got.Examples {
			names = append(names, item.Name)
		}
		if !slices.Equal(names, want) || got.RemainingCount != source.Count-uint64(len(want)) ||
			got.ReasonCounts[reason] != source.ReasonCounts[reason] {
			t.Fatalf("after %q got %+v want %v", name, got, want)
		}
	}
	add("old", link, 16, "old")
	add("remote", cloud, 10000, "remote", "old")
	add("contracts", denied, 1, "contracts", "remote", "old")
	add("finance", denied, 1, "contracts", "finance", "remote", "old")
	add("a-new", link, 1, "contracts", "finance", "remote", "old", "a-new")
	add("deep", catalog.SourceOmissionPathTooDeep, 1, "contracts", "finance", "deep", "remote", "old", "a-new")
}

func TestPreviewKeepsDiscoveryOrderAcrossEquivalentRepairs(t *testing.T) {
	a, b, c := catalog.SourceOmissionPathTooLong, catalog.SourceOmissionNativePathTooLong, catalog.SourceOmissionPathTooDeep
	source := &engine.ShareSourceOmissions{
		Count: 3, ReasonCounts: catalog.SourceOmissionCounts{a: 1, b: 1, c: 1},
		Issues: []engine.ShareSourceIssue{
			example(1, "z", catalog.SourceOmission{Name: "z", Reason: a}),
			example(2, "b", catalog.SourceOmission{Name: "b", Reason: b}),
			example(3, "a", catalog.SourceOmission{Name: "a", Reason: c}),
		},
	}
	for range 3 {
		got := Project(source)
		if len(got.Examples) != 3 || got.Examples[0].Name != "z" || got.Examples[1].Name != "b" || got.Examples[2].Name != "a" {
			t.Fatalf("unstable preview %+v", got)
		}
		source.ReasonCounts[c]++
		source.Count++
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
			Issues: []engine.ShareSourceIssue{
				example(1, "a", catalog.SourceOmission{Name: "cloud", Reason: catalog.SourceOmissionCloudPlaceholder}),
				example(2, "b", catalog.SourceOmission{Name: "private", Reason: catalog.SourceOmissionAccessDenied}),
				example(3, "photos/trips/2026/June", catalog.SourceOmission{Name: "file", Reason: reason}),
			},
		})
		if len(got.Examples) != 3 || got.Examples[1].ParentHint != parent || got.Examples[1].Reason != reason || got.RemainingCount != 99 {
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
			Issues: []engine.ShareSourceIssue{example(1, "A", item), example(2, "B", item)},
		})
		if len(got.Examples) != 2 || got.Examples[0].ParentHint != "A" || got.Examples[1].ParentHint != "B" || got.RemainingCount != 0 {
			t.Fatalf("two directories collapsed: %+v", got)
		}
	}
}

func TestPreviewDistinguishesSpellingsSharedOnlyByPartners(t *testing.T) {
	source := &engine.ShareSourceOmissions{
		Count: 4,
		Issues: []engine.ShareSourceIssue{
			example(1, "left", catalog.NewSiblingCollisionOmission("DOCS", "docs")),
			example(2, "right", catalog.NewSiblingCollisionOmission("Docs", "docs")),
		},
	}
	got := Project(source)
	if len(got.Examples) != 2 || got.Examples[0].ParentHint != "left" || got.Examples[1].ParentHint != "right" || got.RemainingCount != 0 {
		t.Fatalf("disjoint groups: %+v", got)
	}
}

func TestPreviewCountsDisjointGroupsOnce(t *testing.T) {
	const collision = catalog.SourceOmissionNameCollision
	source := &engine.ShareSourceOmissions{
		Count: 5, ReasonCounts: catalog.SourceOmissionCounts{collision: 5},
		Issues: []engine.ShareSourceIssue{
			example(1, "docs", catalog.NewSiblingCollisionOmission("ABC", "Abc", "abc")),
			example(1, "docs", catalog.NewSiblingCollisionOmission("café", "cafe\u0301")),
		},
	}
	got := Project(source)
	if len(got.Examples) != 2 || got.Examples[0].MemberCount != 3 || got.Examples[1].MemberCount != 2 ||
		got.Examples[1].ConflictKind != catalog.ConflictNormalization || got.RemainingCount != 0 {
		t.Fatalf("two groups = %+v", got)
	}
	source.Issues = source.Issues[:1]
	source.Issues[0].SourceOmission = catalog.NewSiblingCollisionOmission("ABC", "ABc", "Abc", "abc")
	got = Project(source)
	if len(got.Examples) != 1 || got.Examples[0].MemberCount != 4 || got.RemainingCount != 1 ||
		!slices.Equal(got.Examples[0].ConflictingNames, []string{"ABc", "Abc"}) {
		t.Fatalf("bounded preview of a larger group = %+v", got)
	}
}
