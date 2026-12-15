package osfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestCatalogOmitsChildrenWhosePublicPathExceedsTheDepthLimit(t *testing.T) {
	root := t.TempDir()
	// Start one directory before the boundary so this test needs only two
	// real scans, including admission of the last legal directory.
	relative := strings.Repeat("d/", catalog.MaxPathDepth-3) + "d"
	parentPath := filepath.Join(root, filepath.FromSlash(relative))
	deepest := filepath.Join(parentPath, "d")
	if err := os.MkdirAll(filepath.Join(deepest, "inner"), 0o700); err != nil {
		t.Skipf("deep directory chain unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(deepest, "file.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	source, _ := selectedDirectorySource(t, root, 41)
	handle, err := os.Open(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	identity, _, err := source.catalogBaseline(handle)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := NewSourceReference(0, relative)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := catalog.NewDirectoryNodeRecord(
		catalog.DirectoryID{1}, catalog.DirectoryID{2}, "d", ref, identity, catalog.ModifiedTime{},
	)
	if err != nil {
		t.Fatal(err)
	}
	current := discoverChildDirectoryRecord(t, source, parent, "d")
	children := &collectingScanChildren{}
	var omissions catalog.SourceOmissions
	source.omissions = catalog.SourceOmissionObserverFunc(func(value catalog.SourceOmissions) { omissions = value })
	result, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
		Directory: current, Work: &countingScanWork{}, Children: children,
	})
	if err != nil {
		t.Fatal(err)
	}
	result.PublishOmissions(0, nil)
	if len(children.items) != 0 || result.OmittedCount != 2 || len(omissions.Samples) != 2 {
		t.Fatalf("children=%d omitted=%d samples=%v", len(children.items), result.OmittedCount, omissions.Samples)
	}
	for _, sample := range omissions.Samples {
		if sample.Reason != catalog.SourceOmissionPathTooDeep {
			t.Fatalf("%s reason = %q", sample.Name, sample.Reason)
		}
	}
}

func TestScanParentCountsNormalizedRootAncestorsAndLeaf(t *testing.T) {
	// A virtual parent exercises the protocol byte ceiling even on filesystems
	// whose native path limit is much smaller. NFC shrinks each decomposed é.
	const root, segment, leaf = "共享", "Cafe\u0301", "e\u0301"
	const levels = 16
	prefix := strings.Repeat(segment+"/", levels)
	padding := catalog.MaxPathBytes - len(root+"/") - levels*len("Café/") - len("/é")
	// Distribute the padding over legal components (including their separators).
	const parts = 8
	component := strings.Repeat("a", padding/parts-1) + "/"
	relative := prefix + strings.Repeat(component, parts) + strings.Repeat("b", padding%parts)
	ref, err := NewSourceReference(0, relative)
	if err != nil {
		t.Fatal(err)
	}
	locator, err := parseSourceReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := newScanParent(root, locator)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{leaf, leaf + "x"} {
		_, omission := parent.public.Child(name)
		_, receiverErr := catalog.CanonicalPath(root + "/" + relative + "/" + name)
		want := catalog.SourceOmissionNone
		if name != leaf {
			want = catalog.SourceOmissionPathTooLong
		}
		if omission.Reason != want || (receiverErr != nil) != (want != catalog.SourceOmissionNone) {
			t.Fatalf("name=%q omission=%+v receiver=%v", name, omission, receiverErr)
		}
	}
}
