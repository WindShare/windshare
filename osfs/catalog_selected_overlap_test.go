package osfs

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

// overlapFixture builds:
//
//	d1/x, d1/sub/y, d10/z, ext/e, s -> d1, linkx -> d1/x, hard (hard link of d1/x)
//	d1/lnk -> ../ext (a link the directory scan skips)
func overlapFixture(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	for _, dir := range []string{"d1/sub", "d10", "ext"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"d1/x", "d1/sub/y", "d10/z", "ext/e"} {
		if err := os.WriteFile(filepath.Join(base, file), []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"s": "d1", "linkx": filepath.Join("d1", "x"), filepath.Join("d1", "lnk"): filepath.Join("..", "ext")} {
		if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	if err := os.Link(filepath.Join(base, "d1", "x"), filepath.Join(base, "hard")); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	return base
}

func openOverlapSelection(t *testing.T, base string, relative ...string) (*SelectedCatalogSource, []string, error) {
	t.Helper()
	paths := make([]string, len(relative))
	for index, path := range relative {
		paths[index] = filepath.Join(base, path)
	}
	synthetic, _ := catalog.DirectoryIDFromBytes(identity16(1))
	source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{Paths: paths, SyntheticRoot: synthetic})
	return source, paths, err
}

func TestSelectedCatalogSourceRejectsOverlappingSelections(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture relies on POSIX symlinks")
	}
	base := overlapFixture(t)
	for _, test := range []struct {
		name              string
		paths             []string
		container, nested int
		same              bool
	}{
		{name: "file inside directory", paths: []string{"d1", "d1/x"}, container: 0, nested: 1},
		{name: "directory inside directory listed first", paths: []string{"d1/sub", "d1"}, container: 1, nested: 0},
		{name: "nested deeper among unrelated roots", paths: []string{"d10", "d1/sub/y", "ext", "d1"}, container: 3, nested: 1},
		{name: "inside through a symlinked parent", paths: []string{"d1", "s/x"}, container: 0, nested: 1},
		{name: "selected directory link reaching a parent", paths: []string{"s", "d1/sub"}, container: 0, nested: 1},
		{name: "same directory through a link", paths: []string{"d1", "s"}, container: 0, nested: 1, same: true},
		{name: "same file through a link", paths: []string{"d1/x", "linkx"}, container: 0, nested: 1, same: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source, paths, err := openOverlapSelection(t, base, test.paths...)
			if err == nil {
				_ = source.Close()
				t.Fatal("overlapping selections were accepted")
			}
			var overlap *catalog.SelectionOverlapError
			if !errors.As(err, &overlap) {
				t.Fatalf("error = %v, want SelectionOverlapError", err)
			}
			want := catalog.SelectionOverlapError{
				ContainerLabel: paths[test.container], NestedLabels: []string{paths[test.nested]}, NestedCount: 1, Same: test.same,
			}
			if !reflect.DeepEqual(*overlap, want) {
				t.Fatalf("overlap = %+v, want %+v", *overlap, want)
			}
		})
	}
}

func TestSelectedCatalogSourceAcceptsSelectionsThatDoNotOverlap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture relies on POSIX symlinks")
	}
	base := overlapFixture(t)
	for name, paths := range map[string][]string{
		"prefix-similar sibling directories":  {"d1", "d10"},
		"siblings inside one directory":       {"d1/x", "d1/sub"},
		"file reached through a skipped link": {"d1", "d1/lnk/e"},
		"hard links with their own names":     {"d1/x", "hard"},
		"single directory":                    {"d1"},
	} {
		t.Run(name, func(t *testing.T) {
			source, _, err := openOverlapSelection(t, base, paths...)
			if err != nil {
				t.Fatalf("selection was rejected: %v", err)
			}
			_ = source.Close()
		})
	}
}

func TestSelectedCatalogSourceReportsNameCollisionBeforeOverlap(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "d1", "d1"), 0o700); err != nil {
		t.Fatal(err)
	}
	source, _, err := openOverlapSelection(t, base, "d1", filepath.Join("d1", "d1"))
	if err == nil {
		_ = source.Close()
		t.Fatal("colliding nested selection was accepted")
	}
	var collision *catalog.SelectionNameCollisionError
	if !errors.As(err, &collision) {
		t.Fatalf("error = %v, want the existing name collision", err)
	}
}

func TestSelectedCatalogSourceReportsEveryNestedSelectionAtOnce(t *testing.T) {
	base := t.TempDir()
	for _, dir := range []string{"proj/a/b", "proj/c", "proj/d", "other"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"proj/e.txt", "proj/a/b/f.txt"} {
		if err := os.WriteFile(filepath.Join(base, file), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, test := range map[string]struct {
		paths     []string
		container int
		samples   []int
		count     int
	}{
		// "wind share proj proj/*" plus an unrelated root.
		"glob of the container's children": {
			paths: []string{"other", "proj", "proj/a", "proj/c", "proj/d", "proj/e.txt"}, container: 1, samples: []int{2, 3, 4}, count: 4,
		},
		// Nested selections inside a nested selection go to the outermost container.
		"chain reported under the outermost container": {
			paths: []string{"proj/a/b/f.txt", "proj/a", "proj", "proj/a/b"}, container: 2, samples: []int{0, 1, 3}, count: 3,
		},
	} {
		t.Run(name, func(t *testing.T) {
			source, paths, err := openOverlapSelection(t, base, test.paths...)
			if err == nil {
				_ = source.Close()
				t.Fatal("overlapping selections were accepted")
			}
			var overlap *catalog.SelectionOverlapError
			if !errors.As(err, &overlap) {
				t.Fatalf("error = %v, want SelectionOverlapError", err)
			}
			want := catalog.SelectionOverlapError{ContainerLabel: paths[test.container], NestedCount: test.count}
			for _, sample := range test.samples {
				want.NestedLabels = append(want.NestedLabels, paths[sample])
			}
			if !reflect.DeepEqual(*overlap, want) {
				t.Fatalf("overlap = %+v, want %+v", *overlap, want)
			}
		})
	}
}

// The container's scan omits these subtrees, so the nested selection is the
// only way the receiver gets that content and must stay allowed.
func TestSelectedCatalogSourceAcceptsNestedSelectionsTheScanOmits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture needs names Windows rejects")
	}
	base := t.TempDir()
	mustWrite := func(parts ...string) {
		t.Helper()
		path := filepath.Join(append([]string{base}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("un", "bad\x01", "f.txt")
	mustWrite("cf", "Read")
	mustWrite("cf", "read")
	mustWrite("cfdir", "Sub", "g.txt")
	mustWrite("cfdir", "sub", "g.txt")
	if entries, err := os.ReadDir(filepath.Join(base, "cf")); err != nil || len(entries) != 2 {
		t.Skip("filesystem folds case")
	}
	for name, paths := range map[string][]string{
		"under an unrepresentable directory name": {"un", filepath.Join("un", "bad\x01", "f.txt")},
		"member of a sibling name collision":      {"cf", filepath.Join("cf", "read")},
		"under a colliding directory":             {"cfdir", filepath.Join("cfdir", "sub", "g.txt")},
	} {
		t.Run(name, func(t *testing.T) {
			source, _, err := openOverlapSelection(t, base, paths...)
			if err != nil {
				t.Fatalf("selection the scan omits was rejected: %v", err)
			}
			_ = source.Close()
		})
	}
	t.Run("under an unlistable directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root lists any directory")
		}
		mustWrite("top", "locked", "inner", "h.txt")
		locked := filepath.Join(base, "top", "locked")
		if err := os.Chmod(locked, 0o300); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		source, _, err := openOverlapSelection(t, base, "top", filepath.Join("top", "locked", "inner"))
		if err != nil {
			t.Fatalf("selection under an unlistable directory was rejected: %v", err)
		}
		_ = source.Close()
	})
}

// With the identity-walk budget spent, lexical nesting is still rejected and
// nesting only through a symlinked parent is shared as it was before.
func TestSelectedCatalogSourceOverlapWalkBudget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture relies on POSIX symlinks")
	}
	base := overlapFixture(t)
	saved := overlapWalkBudget
	overlapWalkBudget = 0
	t.Cleanup(func() { overlapWalkBudget = saved })
	source, _, err := openOverlapSelection(t, base, "d1", "d1/sub/y")
	var overlap *catalog.SelectionOverlapError
	if !errors.As(err, &overlap) {
		if source != nil {
			_ = source.Close()
		}
		t.Fatalf("lexical nesting with no walk budget: error = %v", err)
	}
	source, _, err = openOverlapSelection(t, base, "d1", "s/x")
	if err != nil {
		t.Fatalf("symlinked nesting past the walk budget was rejected: %v", err)
	}
	_ = source.Close()
}

func BenchmarkSelectedCatalogSourceMaxRootsWithDirectory(b *testing.B) {
	paths := selectedRootFixture(b, catalog.MaxSelectedRoots-1)
	paths = append(paths, b.TempDir())
	synthetic, _ := catalog.DirectoryIDFromBytes(identity16(1))
	b.ResetTimer()
	for b.Loop() {
		source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{Paths: paths, SyntheticRoot: synthetic})
		if err != nil {
			b.Fatal(err)
		}
		_ = source.Close()
	}
}
