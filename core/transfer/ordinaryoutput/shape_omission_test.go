package ordinaryoutput

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/windshare/windshare/core/catalog"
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
	for _, test := range []struct {
		name    string
		targets []string
		want    map[string]SelectionOmission
	}{
		{"absent beside omitted items", []string{"photos/link.jpg"}, map[string]SelectionOmission{"photos/link.jpg": {Directory: "photos", Count: 2}}},
		{"below an absent child of an omitting directory", []string{"photos/linked/a.jpg"}, map[string]SelectionOmission{"photos/linked/a.jpg": {Directory: "photos", Count: 2}}},
		{
			"several targets below one absent child",
			[]string{"photos/linked/a.jpg", "photos/linked/b.jpg"},
			map[string]SelectionOmission{"photos/linked/a.jpg": {Directory: "photos", Count: 2}, "photos/linked/b.jpg": {Directory: "photos", Count: 2}},
		},
		{"absent in a completely listed directory", []string{"photos/nested/missing.jpg"}, nil},
		{"below a regular file", []string{"photos/image.jpg/sub"}, nil},
		{"absent selected root", []string{"missing"}, nil},
		{
			"only targets beside omitted items are named",
			[]string{"missing", "photos/link.jpg", "photos/nested/missing.jpg"},
			map[string]SelectionOmission{"photos/link.jpg": {Directory: "photos", Count: 2}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			decision, err := ResolveShape(
				context.Background(), newSource(), pathSelection(t, share, root, test.targets), DefaultShapeProbeBudgetV1,
			)
			unmatched, ok := errors.AsType[*UnmatchedSelectionError](err)
			if decision.Valid() || !ok {
				t.Fatalf("decision=%+v err=%v", decision, err)
			}
			got := unmatched.OmittingDirectories()
			if !maps.Equal(got, test.want) || (test.want == nil) != (got == nil) {
				t.Fatalf("OmittingDirectories() = %v, want %v", got, test.want)
			}
			if got != nil {
				for path := range got {
					got[path] = SelectionOmission{Directory: "mutated"}
				}
				if !maps.Equal(unmatched.OmittingDirectories(), test.want) {
					t.Fatalf("OmittingDirectories exposed internal map: %v", unmatched.OmittingDirectories())
				}
			}
		})
	}
}
