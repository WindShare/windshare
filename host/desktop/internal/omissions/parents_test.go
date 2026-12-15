package omissions

import (
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
)

func TestPreviewChoosesDistinguishingParentForMatchingNames(t *testing.T) {
	const denied = catalog.SourceOmissionAccessDenied
	const report = "report.pdf"
	deep := strings.Repeat("/shared", 20)
	for _, tc := range []struct {
		name, left, right, first, second, wantLeft, wantRight string
	}{
		{"distinct", "docs/a", "docs/b", "budget", report, "", ""},
		{"visible case difference", "docs/a", "docs/b", "REPORT.pdf", report, "", ""},
		{"one level", "docs/team-a", "docs/team-b", report, report, "team-a", "team-b"},
		{"two levels", "docs/a/Q1", "docs/b/Q1", report, report, "a/Q1", "b/Q1"},
		{"common tail", "docs/a/2026/Q1", "docs/b/2026/Q1", report, report, "a/…", "b/…"},
		{"deep", "docs/team-a" + deep, "docs/team-b" + deep, report, report, "team-a/…", "team-b/…"},
		{"nearest", "docs/a/trips/May", "docs/b/trips/June", report, report, "May", "June"},
		{"different roots", "left/2026/Q1", "right/2026/Q1", report, report, "left/…", "right/…"},
		{"one path is a suffix", "docs", "backup/docs", report, report, "docs", "backup/docs"},
		{"NFC leaves", "docs/a", "docs/b", "café", "cafe\u0301", "a", "b"},
		{"NFC parents", "docs/a/café", "docs/b/cafe\u0301", report, report, "a/café", "b/café"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Project(&engine.ShareSourceOmissions{
				Count: 2, ReasonCounts: catalog.SourceOmissionCounts{denied: 2},
				Issues: []engine.ShareSourceIssue{
					example(1, tc.left, catalog.SourceOmission{Name: tc.first, Reason: denied}),
					example(2, tc.right, catalog.SourceOmission{Name: tc.second, Reason: denied}),
				},
			})
			if len(got.Examples) != 2 || got.Examples[0].ParentHint != tc.wantLeft || got.Examples[1].ParentHint != tc.wantRight ||
				got.Examples[0].Name != tc.first || got.Examples[1].Name != tc.second {
				t.Fatalf("preview = %+v, want original names with parents %q, %q", got.Examples, tc.wantLeft, tc.wantRight)
			}
		})
	}
}

func TestPreviewPrefersCardMatchAndKeepsParentForSupplementalExample(t *testing.T) {
	denied := catalog.SourceOmission{Name: "report", Reason: catalog.SourceOmissionAccessDenied}
	hidden := catalog.SourceOmission{Name: "report", Reason: catalog.SourceOmissionSymbolicLink}
	source := &engine.ShareSourceOmissions{
		Count: 3, ReasonCounts: catalog.SourceOmissionCounts{denied.Reason: 2, hidden.Reason: 1},
		Issues: []engine.ShareSourceIssue{
			example(1, "docs/c/June", hidden),
			example(2, "docs/a/May", denied),
			example(3, "docs/b/May", denied),
		},
	}
	got := Project(source)
	if len(got.Examples) != 3 || got.Examples[0].ParentHint != "a/May" || got.Examples[1].ParentHint != "b/May" || got.Examples[2].ParentHint != "June" || got.RemainingCount != 0 {
		t.Fatalf("missing distinguishing ancestor: %+v", got)
	}
	source.Issues[2].Name = "different"
	got = Project(source)
	if got.Examples[0].ParentHint != "May" || got.Examples[1].ParentHint != "" {
		t.Fatalf("hidden match: %+v", got.Examples)
	}
}

func TestLaterMatchPreservesParentDistinctionsAcrossSuffixes(t *testing.T) {
	const denied, deep = catalog.SourceOmissionAccessDenied, catalog.SourceOmissionPathTooDeep
	link := catalog.SourceOmission{Name: "report.pdf", Reason: catalog.SourceOmissionSymbolicLink}
	for _, tc := range []struct {
		reason             catalog.SourceOmissionReason
		left, right, later string
		want               [3]string
	}{
		{denied, "work/team-a/2026/Q1", "work/team-b/2026/Q1", "2026/Q1", [3]string{"team-a/…", "team-b/…", "2026/Q1"}},
		{denied, "docs", "backup/docs", "photos", [3]string{"docs", "backup/docs", "photos"}},
		{deep, "work/team-a/2026/Q1", "work/team-b/2026/Q1", "team-a/2026/Q1", [3]string{"team-a/2026/Q1", "team-b/2026/Q1", "team-a/…"}},
	} {
		item := catalog.SourceOmission{Name: link.Name, Reason: tc.reason}
		source := &engine.ShareSourceOmissions{
			Count: 2, ReasonCounts: catalog.SourceOmissionCounts{item.Reason: 2},
			Issues: []engine.ShareSourceIssue{example(1, tc.left, item), example(2, tc.right, item)},
		}
		before := Project(source)
		source.Count++
		source.ReasonCounts[link.Reason]++
		source.Issues = append(source.Issues, example(3, tc.later, link))
		after := Project(source)
		if len(before.Examples) != 2 || len(after.Examples) != 3 {
			t.Fatalf("unexpected examples: %v then %v", before.Examples, after.Examples)
		}
		for i, want := range tc.want {
			if after.Examples[i].ParentHint != want || (i < 2 && before.Examples[i].ParentHint != want) {
				t.Fatalf("adding %q to %q and %q: %v then %v, want %v", tc.later, tc.left, tc.right, before.Examples, after.Examples, tc.want)
			}
		}
	}
}

func TestLaterExamplesWithTheSameParentNameStayDistinct(t *testing.T) {
	denied := catalog.SourceOmission{Name: "report", Reason: catalog.SourceOmissionAccessDenied}
	link := catalog.SourceOmission{Name: "report", Reason: catalog.SourceOmissionSymbolicLink}
	for _, tail := range []string{"", "/exports/final", "/exports/final/archive"} {
		got := Project(&engine.ShareSourceOmissions{
			Count: 4, ReasonCounts: catalog.SourceOmissionCounts{denied.Reason: 2, link.Reason: 2},
			Issues: []engine.ShareSourceIssue{
				example(1, "docs/a/2026/May"+tail, denied), example(2, "docs/b/2026/May"+tail, denied),
				example(3, "docs/a/2026/June"+tail, link), example(4, "docs/b/2026/June"+tail, link),
			},
		})
		if len(got.Examples) != 4 {
			t.Fatalf("missing examples: %+v", got)
		}
		for i, want := range []string{"a/2026/May", "b/2026/May", "a/2026/June", "b/2026/June"} {
			if !strings.Contains(got.Examples[i].ParentHint, want) {
				t.Fatalf("ambiguous location for tail %q: %+v", tail, got.Examples)
			}
		}
	}
}

func TestMatchingPathRepairsKeepNearestDirectories(t *testing.T) {
	item := catalog.SourceOmission{Name: "report", Reason: catalog.SourceOmissionPathTooDeep}
	for _, tc := range []struct{ left, right, wantLeft, wantRight string }{
		{"docs/a", "docs/b", "docs/a", "docs/b"},
		{"docs/a/2026/Q1", "docs/b/2026/Q1", "a/2026/Q1", "b/2026/Q1"},
		{"docs/a/common/2026/Q1", "docs/b/common/2026/Q1", "a/…/2026/Q1", "b/…/2026/Q1"},
	} {
		got := Project(&engine.ShareSourceOmissions{
			Count: 2, ReasonCounts: catalog.SourceOmissionCounts{item.Reason: 2},
			Issues: []engine.ShareSourceIssue{example(1, tc.left, item), example(2, tc.right, item)},
		})
		if got.Examples[0].ParentHint != tc.wantLeft || got.Examples[1].ParentHint != tc.wantRight {
			t.Fatalf("paths %q, %q: %+v", tc.left, tc.right, got.Examples)
		}
	}
}

func TestPathRepairsKeepShallowParents(t *testing.T) {
	for _, path := range []string{"docs", "docs/team", "docs/team/Q1"} {
		item := catalog.SourceOmission{Name: "report", Reason: catalog.SourceOmissionPathTooLong}
		got := Project(&engine.ShareSourceOmissions{
			Count: 1, Issues: []engine.ShareSourceIssue{example(1, path, item)},
		})
		if got.Examples[0].ParentHint != path {
			t.Fatalf("%q: %+v", path, got.Examples)
		}
	}
}
