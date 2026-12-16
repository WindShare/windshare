package ordinaryoutput

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/pathselection"
)

func TestResolveShapeUnmatchedPathsNameOmittingDirectory(t *testing.T) {
	share := shapeID[catalog.ShareInstance](1)
	root := shapeID[catalog.DirectoryID](2)
	photos := shapeID[catalog.DirectoryID](3)
	nested := shapeID[catalog.DirectoryID](4)
	image := shapeID[catalog.FileID](5)
	// photos omitted two children (for example a symbolic link and a folder the
	// sender skipped); nested was listed completely.
	newSource := func() *staticShapeCatalog {
		return &staticShapeCatalog{cursors: map[catalog.DirectoryID]*shapeCursor{
			root: {pages: []catalog.CatalogPage{shapePageWithOmissions(
				share, root, []catalog.Entry{shapeDirectoryEntry(t, photos, "photos")}, 1, 0,
			)}},
			photos: {pages: []catalog.CatalogPage{shapePageWithOmissions(
				share, photos, []catalog.Entry{shapeFileEntry(t, image, "image.jpg"), shapeDirectoryEntry(t, nested, "nested")}, 2, 2,
			)}},
			nested: {pages: []catalog.CatalogPage{shapePageWithOmissions(share, nested, nil, 3, 0)}},
		}}
	}
	skipped := pathselection.DirectoryOmission{DirectoryPath: "photos", OmittedChildren: 2}
	for _, test := range []struct {
		name    string
		targets []string
		want    []pathselection.Missing
	}{
		{"absent beside omitted items", []string{"photos/link.jpg"}, []pathselection.Missing{{Path: "photos/link.jpg", PossibleOmission: skipped}}},
		{"several targets below one absent child", []string{"photos/linked/b.jpg", "photos/linked/a.jpg", "photos/linked"}, []pathselection.Missing{
			{Path: "photos/linked", PossibleOmission: skipped},
			{Path: "photos/linked/a.jpg", PossibleOmission: skipped},
			{Path: "photos/linked/b.jpg", PossibleOmission: skipped},
		}},
		{"mixed ancestors and a regular file", []string{"missing", "photos/link.jpg", "photos/nested/missing.jpg", "photos/image.jpg/sub"}, []pathselection.Missing{
			{Path: "missing"},
			{Path: "photos/image.jpg/sub"},
			{Path: "photos/link.jpg", PossibleOmission: skipped},
			{Path: "photos/nested/missing.jpg"},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			decision, err := ResolveShape(
				context.Background(), newSource(), pathSelection(t, share, root, test.targets), DefaultShapeProbeBudgetV1,
			)
			unmatched, ok := errors.AsType[*UnmatchedSelectionError](err)
			if decision.Valid() || !ok {
				t.Fatalf("decision=%+v err=%v", decision, err)
			}
			got := unmatched.MissingSelections()
			if !slices.Equal(got, test.want) {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
			got[0].PossibleOmission.DirectoryPath = "mutated"
			if !slices.Equal(unmatched.MissingSelections(), test.want) {
				t.Fatal("caller mutated the error evidence")
			}
		})
	}
}

func TestResolveShapeUsesDirectMatchesBeforeProbingBranches(t *testing.T) {
	share := shapeID[catalog.ShareInstance](1)
	root := shapeID[catalog.DirectoryID](2)
	branch := shapeID[catalog.DirectoryID](3)
	file := shapeID[catalog.FileID](4)
	unavailable := errors.New("directory unavailable")
	for _, name := range []string{"a", "c"} {
		t.Run(name, func(t *testing.T) {
			source := newShapeCatalog(t, share, map[catalog.DirectoryID][]catalog.Entry{
				root: {shapeDirectoryEntry(t, branch, "b"), shapeFileEntry(t, file, name)},
			})
			source.openErr[branch] = unavailable
			targets := []string{"b/child", "missing", name}
			decision, err := ResolveShape(context.Background(), source,
				pathSelection(t, share, root, targets), DefaultShapeProbeBudgetV1)
			if err != nil || decision.Kind() != ShapeSyntheticSelection || decision.FallbackReason() != ShapeFallbackUnresolvedTarget {
				t.Fatalf("targets=%v decision=%+v err=%v", targets, decision, err)
			}

			// Without both a hit and a miss, the branch can still change the result.
			for _, unresolved := range [][]string{{"b/child", "missing"}, {"b/child", name}} {
				_, err := ResolveShape(context.Background(), source,
					pathSelection(t, share, root, unresolved), DefaultShapeProbeBudgetV1)
				if !errors.Is(err, unavailable) {
					t.Fatalf("targets=%v err=%v", unresolved, err)
				}
			}
		})
	}
}
