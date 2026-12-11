//go:build darwin

package osfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	diag "github.com/windshare/windshare/core/diagnostics"
)

type syntheticDarwinFileInfo struct {
	name  string
	mode  fs.FileMode
	flags uint32
}

func (f syntheticDarwinFileInfo) Name() string       { return f.name }
func (f syntheticDarwinFileInfo) Size() int64        { return 0 }
func (f syntheticDarwinFileInfo) Mode() fs.FileMode  { return f.mode }
func (f syntheticDarwinFileInfo) ModTime() time.Time { return time.Time{} }
func (f syntheticDarwinFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f syntheticDarwinFileInfo) Sys() any           { return &syscall.Stat_t{Flags: f.flags} }

func TestDarwinClassifyPOSIXFileInfoDetectsDatalessFlagsAndICloudStubs(t *testing.T) {
	datalessFile := syntheticDarwinFileInfo{name: "movie.mov", mode: 0o644, flags: darwinSFDataless}
	if kind, audit := classifyPOSIXFileInfo(datalessFile); kind != sourceEntryCloudPlaceholder || audit.bsdFlags != darwinSFDataless || audit.icloudStub || audit.attributes != 0 {
		t.Fatalf("dataless file = (%v, %+v), want cloud placeholder with SF_DATALESS bsdFlags audit", kind, audit)
	}

	datalessDir := syntheticDarwinFileInfo{name: "CloudFolder", mode: fs.ModeDir | 0o755, flags: darwinSFDataless}
	if kind, audit := classifyPOSIXFileInfo(datalessDir); kind != sourceEntryCloudPlaceholder || audit.bsdFlags != darwinSFDataless || audit.icloudStub || audit.attributes != 0 {
		t.Fatalf("dataless dir = (%v, %+v), want cloud placeholder with SF_DATALESS bsdFlags audit", kind, audit)
	}

	stub := syntheticDarwinFileInfo{name: ".photo.heic.icloud", mode: 0o644}
	if kind, audit := classifyPOSIXFileInfo(stub); kind != sourceEntryCloudPlaceholder || !audit.icloudStub || audit.bsdFlags != 0 || audit.hasWindowsAudit() {
		t.Fatalf("icloud stub = (%v, %+v), want cloud placeholder with icloudStub audit", kind, audit)
	}

	// Real directories that happen to match `.name.icloud` without SF_DATALESS are not Bird file stubs.
	realICloudNamedDir := syntheticDarwinFileInfo{name: ".backup.icloud", mode: fs.ModeDir | 0o755}
	if kind, _ := classifyPOSIXFileInfo(realICloudNamedDir); kind != sourceEntryDirectory {
		t.Fatalf("directory named .backup.icloud = %v, want directory", kind)
	}

	// Symlinks keep symbolic-link classification so top-level resolution inspects the target.
	link := syntheticDarwinFileInfo{name: ".link.icloud", mode: fs.ModeSymlink | 0o777, flags: darwinSFDataless}
	if kind, _ := classifyPOSIXFileInfo(link); kind != sourceEntrySymbolicLink {
		t.Fatalf("symlink = %v, want symbolic link", kind)
	}

	localFile := syntheticDarwinFileInfo{name: "notes.txt", mode: 0o644}
	if kind, _ := classifyPOSIXFileInfo(localFile); kind != sourceEntryRegularFile {
		t.Fatalf("local file = %v, want regular file", kind)
	}
}

func TestDarwinSelectedRootAndSymlinkRejectICloudStubAsCloudPlaceholder(t *testing.T) {
	root := t.TempDir()
	stub := filepath.Join(root, ".evicted.pdf.icloud")
	if err := os.WriteFile(stub, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "evicted-link.pdf")
	if err := os.Symlink(stub, link); err != nil {
		t.Fatal(err)
	}

	for _, selectedPath := range []string{stub, link} {
		stream, err := diag.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}
		source, err := NewSelectedFileSource(context.Background(), SelectedCatalogSourceConfig{
			Paths: []string{selectedPath}, SyntheticRoot: catalog.DirectoryID{1}, Diagnostics: stream.Sink(),
		})
		stream.Close()
		if source != nil || !errors.Is(err, errSourceCloudPlaceholder) {
			t.Fatalf("selected %q = (%v, %v), want errSourceCloudPlaceholder", selectedPath, source, err)
		}
		selErr, selOK := errors.AsType[*catalog.SelectionError](err)
		srcErr, srcOK := errors.AsType[*catalog.SourceError](err)
		if !selOK || selErr.Label != selectedPath || !srcOK || srcErr.Failure != catalog.SourceFailureCloudPlaceholder {
			t.Fatalf("selected %q classification = (%+v, %+v)", selectedPath, selErr, srcErr)
		}
		foundPolicy := false
		for record := range stream.Records() {
			if record.Name() == "catalog_source_policy" &&
				record.Payload().Get("decision").Text() == "cloud_placeholder" &&
				record.Payload().Get("icloud_stub").Bool() {
				foundPolicy = true
			}
		}
		if !foundPolicy {
			t.Fatalf("selected %q expected catalog_source_policy with decision=cloud_placeholder and icloud_stub=true", selectedPath)
		}
	}
}

func TestDarwinScanDirectoryOmitsICloudStubChildrenAsCloudPlaceholder(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "local.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".evicted.pdf.icloud"), []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}

	stream, err := diag.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	synthetic, _ := catalog.DirectoryIDFromBytes(identity16(88))
	source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
		Paths: []string{root}, SyntheticRoot: synthetic, Diagnostics: stream.Sink(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })

	children := &collectingScanChildren{}
	result, err := source.ScanDirectory(context.Background(), catalog.ScanRequest{
		Directory: source.SelectedRoots()[0], Work: &countingScanWork{}, Children: children,
	})
	if err == nil {
		result.PublishOmissions(0, nil)
	}
	stream.Close()

	if err != nil || result.OmittedCount != 1 || len(children.items) != 1 || children.items[0].Name != "local.txt" {
		t.Fatalf("scan=%+v children=%v err=%v", result, children.items, err)
	}
	foundCloudOmission := false
	for record := range stream.Records() {
		if record.Name() == "catalog_source_omission" &&
			record.Payload().Get("relative_path").Text() == ".evicted.pdf.icloud" &&
			record.Payload().Get("reason").Text() == string(catalog.SourceOmissionCloudPlaceholder) &&
			record.Payload().Get("decision").Text() == "cloud_placeholder" &&
			record.Payload().Get("icloud_stub").Bool() {
			foundCloudOmission = true
		}
	}
	if !foundCloudOmission {
		t.Fatal("expected catalog_source_omission with reason=cloud_placeholder, decision=cloud_placeholder, and icloud_stub=true for .evicted.pdf.icloud")
	}
}
