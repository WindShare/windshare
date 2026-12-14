package osfs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

// Receivers count the selected root's name as the first component of every
// public path, so the native locator depth that osfs measures runs one short of
// the catalog depth. A child admitted at that boundary reaches the receiver as a
// path it must reject, failing the whole transfer instead of one item.
func TestCatalogOmitsChildrenWhosePublicPathExceedsTheDepthLimit(t *testing.T) {
	// Two roots with differently shaped names: the root name always counts as one
	// public component whatever its length or script, so both share one boundary.
	base := t.TempDir()
	names := []string{"r", "共享-folder-with-a-much-longer-root-name"}
	paths := make([]string, len(names))
	for index, name := range names {
		paths[index] = filepath.Join(base, name)
		buildDepthBoundaryTree(t, paths[index])
	}
	synthetic, _ := catalog.DirectoryIDFromBytes(identity16(41))
	source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{Paths: paths, SyntheticRoot: synthetic})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	roots := source.SelectedRoots()
	if len(roots) != len(names) {
		t.Fatalf("selected roots = %d, want %d", len(roots), len(names))
	}
	for index, selected := range roots {
		assertDepthBoundary(t, source, selected, names[index])
	}
}

// buildDepthBoundaryTree creates root/d/.../d where the deepest directory sits
// at public depth MaxPathDepth, holding a file and a directory one level too
// deep, and its parent holds an extra file at exactly MaxPathDepth.
func buildDepthBoundaryTree(t *testing.T, root string) {
	t.Helper()
	chain := filepath.FromSlash(strings.Repeat("d/", catalog.MaxPathDepth-1))
	deepest := filepath.Join(root, chain)
	if err := os.MkdirAll(filepath.Join(deepest, "inner"), 0o700); err != nil {
		t.Skipf("deep directory chain unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(deepest, "file.txt"), []byte("x"), 0o600); err != nil {
		t.Skipf("deep file unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(deepest), "edge.txt"), []byte("x"), 0o600); err != nil {
		t.Skipf("edge file unavailable: %v", err)
	}
}

func assertDepthBoundary(t *testing.T, source *SelectedCatalogSource, selected catalog.NodeRecord, label string) {
	t.Helper()
	current := selected
	// Scanning the directory at public depth level+1 yields children at depth
	// level+2. The last iteration scans depth 255 and must admit the directory
	// and the file at exactly MaxPathDepth (256): a ">" turned ">=" fails here.
	for level := range catalog.MaxPathDepth - 1 {
		children := &collectingScanChildren{}
		result, err := source.ScanDirectory(context.Background(), catalog.ScanRequest{
			Directory: current, Work: &countingScanWork{}, Children: children,
		})
		want := 1
		if level == catalog.MaxPathDepth-2 {
			want = 2
		}
		if err != nil || result.OmittedCount != 0 || len(children.items) != want {
			t.Fatalf("%s level %d (child depth %d) scan=%+v children=%d want=%d err=%v",
				label, level, level+2, result, len(children.items), want, err)
		}
		parent, _ := current.DirectoryID()
		var next *catalog.ScannedChild
		for index := range children.items {
			if children.items[index].Name == "d" {
				next = &children.items[index]
			}
		}
		if next == nil {
			t.Fatalf("%s level %d: chain directory missing", label, level)
		}
		current, err = catalog.NewDirectoryNodeRecord(
			next.DirectoryID, parent, next.Name, next.SourceReference, next.SourceIdentity, next.ModifiedTime,
		)
		if err != nil {
			t.Fatal(err)
		}
	}

	children := &collectingScanChildren{}
	var omissions catalog.SourceOmissions
	source.omissions = catalog.SourceOmissionObserverFunc(func(value catalog.SourceOmissions) { omissions = value })
	result, err := source.ScanDirectory(context.Background(), catalog.ScanRequest{
		Directory: current, Work: &countingScanWork{}, Children: children,
	})
	if err != nil {
		t.Fatalf("a too-deep child failed the whole directory scan: %v", err)
	}
	result.PublishOmissions(0, nil)
	if len(children.items) != 0 || result.OmittedCount != 2 {
		t.Fatalf("children=%d omitted=%d, want both depth-%d children omitted", len(children.items), result.OmittedCount, catalog.MaxPathDepth+1)
	}
	reasons := map[string]catalog.SourceOmissionReason{}
	for _, sample := range omissions.Samples {
		reasons[sample.Name] = sample.Reason
	}
	for _, name := range []string{"file.txt", "inner"} {
		if reasons[name] != catalog.SourceOmissionPathTooDeep {
			t.Fatalf("%s reason = %q, want %q (samples %+v)", name, reasons[name], catalog.SourceOmissionPathTooDeep, omissions.Samples)
		}
	}
}
