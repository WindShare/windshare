package osfs

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestGroupedChildCountUsesDistinctDirectSelections(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	project := filepath.Join(base, "proj")
	a, b := filepath.Join(project, "a"), filepath.Join(project, "b")
	for _, test := range []struct {
		paths []string
		want  uint64
	}{
		{[]string{"proj", a, b}, 2},
		{[]string{"proj", "proj/a", "proj/b", project, a, b}, 2},
		{[]string{"proj", "proj/a", a}, 0},
		{[]string{"proj", "proj/README.md", "other"}, 0},
		{[]string{"proj", "proj/a", "./proj/a"}, 0},
		{[]string{"proj", "proj/a", "proj/sub/b"}, 0},
		{[]string{"proj", "project/a", "project/b"}, 0},
		{[]string{".", "..", "file"}, 0},
		{[]string{".", "a", "b"}, 2},
		{[]string{"proj/a", "proj/", "./proj/b", "proj/a", "other"}, 2},
		{[]string{"one", "one/a", "one/b", "two/c", "two/d", "two"}, 4},
	} {
		selection, err := selectPaths(t.Context(), test.paths)
		if err != nil {
			t.Fatal(err)
		}
		if got := selection.groupedChildren; got != test.want {
			t.Errorf("grouped children in %q = %d, want %d", test.paths, got, test.want)
		}
	}
}

func TestSelectedRootLimitCountsDistinctPathsBeforeOpening(t *testing.T) {
	base := t.TempDir()
	paths := make([]string, catalog.MaxSelectedRoots+1)
	for index := range catalog.MaxSelectedRoots {
		paths[index] = filepath.Join(base, fmt.Sprint(index))
	}
	paths[catalog.MaxSelectedRoots] = paths[0]
	selection, err := selectPaths(t.Context(), paths)
	if err != nil || len(selection.entries) != catalog.MaxSelectedRoots {
		t.Fatalf("distinct roots = %d, error = %v", len(selection.entries), err)
	}
	paths[catalog.MaxSelectedRoots] = filepath.Join(base, "extra")
	if _, err := selectPaths(t.Context(), paths); err == nil {
		t.Fatal("accepted more than the maximum number of distinct roots")
	}
}
