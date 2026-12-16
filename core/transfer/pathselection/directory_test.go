package pathselection

import (
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestDirectoryResolvesOnlyRequestedComponents(t *testing.T) {
	targets := []string{"a", "a.txt", "a/b", "a/b/child", "a/c/d", "a/d", "a/d/missing", "ab/other"}
	for path, want := range map[string]bool{"": true, "a": true, "a.txt": false, "a/b": true, "a/c": true, "a/c/d": false, "ab": true, "z": false} {
		if HasDescendant(targets, path) != want {
			t.Errorf("HasDescendant(%q) want %v", path, want)
		}
	}
	listing := NewDirectory(targets, "a")
	var result Resolution
	file, err := catalog.NewFileEntry(catalog.FileID{1}, "b", 0, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	if path, selected := listing.Observe(file); path != "a/b" || !selected {
		t.Fatalf("file match=%q selected=%t", path, selected)
	}
	folder, err := catalog.NewDirectoryEntry(catalog.DirectoryID{2}, "d", catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	if path, selected := listing.Observe(folder); path != "a/d" || !selected {
		t.Fatalf("directory match=%q selected=%t", path, selected)
	}
	unrelated, err := catalog.NewFileEntry(catalog.FileID{3}, "outside", 0, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	if path, selected := listing.Observe(unrelated); path != "" || selected {
		t.Fatalf("unrelated entry matched %q", path)
	}
	result.Commit(listing, 3)
	if !result.HasMissing() {
		t.Fatal("expected missing paths")
	}
	result.Commit(NewDirectory(targets, "a/d"), 0)
	result.Commit(NewDirectory(targets, "a.txt"), 2)
	want := []Missing{
		{Path: "a/b/child"},
		{Path: "a/c/d", PossibleOmission: DirectoryOmission{DirectoryPath: "a", OmittedChildren: 3}},
		{Path: "a/d/missing"},
	}
	if got := result.Finish(); !slices.Equal(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestMissingTargetsKeepCanonicalOrderAcrossDirectories(t *testing.T) {
	targets := []string{"src/file", "src/sub/deep", "src/z", "tree/a"}
	var result Resolution
	root := NewDirectory(targets, "")
	for index, name := range []string{"src", "tree"} {
		entry, err := catalog.NewDirectoryEntry(catalog.DirectoryID{byte(index + 1)}, name, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		if path, selected := root.Observe(entry); path != name || selected {
			t.Fatalf("ancestor match=%q selected=%t", path, selected)
		}
	}
	result.Commit(root, 0)
	if result.HasMissing() {
		t.Fatal("listed ancestors were treated as missing")
	}
	result.Commit(NewDirectory(targets, "tree"), 0)
	result.Commit(NewDirectory(targets, "src"), 1)
	got := result.Finish()
	if len(got) != len(targets) {
		t.Fatalf("missing=%+v", got)
	}
	for i, item := range got {
		if item.Path != targets[i] {
			t.Fatalf("missing=%+v", got)
		}
	}
}
