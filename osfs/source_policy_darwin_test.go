//go:build darwin

package osfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	diag "github.com/windshare/windshare/core/diagnostics"
	"golang.org/x/sys/unix"
)

func TestDarwinStubMetadataRejectsPathReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".report.pdf.icloud")
	if err := os.WriteFile(path, []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(dir, "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	markDarwinICloudStub(t, path, "report.pdf")
	if _, audit, err := inspectPOSIXPath(before, path, os.OpenFile); !errors.Is(err, catalog.ErrDirectoryStale) || audit.present() {
		t.Fatalf("replacement classified with audit=%+v err=%v", audit, err)
	}
}

func TestDarwinStubMetadataRecheckedOnOpenedHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".report.pdf.icloud")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if kind, _, err := inspectPOSIXPath(before, path, os.OpenFile); err != nil || kind != sourceEntryRegularFile {
		t.Fatalf("local file classified as %v, err=%v", kind, err)
	}
	markDarwinICloudStub(t, path, "report.pdf")
	opened, err := inspectOpenedSourceHandle(file)
	if err != nil || opened.kind != sourceEntryCloudPlaceholder || !opened.audit.icloudStub {
		t.Fatalf("opened candidate = %+v, err=%v", opened, err)
	}
}

func markDarwinICloudStub(t *testing.T, path, originalName string) {
	t.Helper()
	if err := unix.Setxattr(path, iCloudItemNameAttribute, []byte(originalName), 0); err != nil {
		t.Fatal(err)
	}
}

func TestDarwinLocalICloudNameSurvivesSelectionAndStableReads(t *testing.T) {
	root := t.TempDir()
	local := filepath.Join(root, ".report.pdf.icloud")
	const payload = "local data"
	if err := os.WriteFile(local, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "report-link")
	if err := os.Symlink(local, link); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	source, err := NewSelectedFileSource(ctx, SelectedCatalogSourceConfig{
		Paths: []string{local, link}, SyntheticRoot: catalog.DirectoryID{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	roots := source.SelectedRoots()
	if len(roots) != 2 {
		t.Fatalf("selected %d roots, want both file and link", len(roots))
	}
	for _, record := range roots {
		file, err := source.OpenStable(ctx, record)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len(payload))
		n, readErr := file.ReadAt(ctx, buf, 0)
		if err := errors.Join(readErr, file.Close()); err != nil || n != len(payload) || string(buf) != payload {
			t.Fatalf("read %d bytes %q, err=%v", n, buf, err)
		}
	}

	// A published local file can become a placeholder before a receiver opens it.
	markDarwinICloudStub(t, local, "report.pdf")
	if file, err := source.OpenStable(ctx, roots[0]); file != nil || !errors.Is(err, content.ErrRevisionStale) {
		t.Fatalf("open after eviction = (%v, %v), want stale revision", file, err)
	}
}

func TestDarwinSelectedRootAndSymlinkRejectICloudStubAsCloudPlaceholder(t *testing.T) {
	root := t.TempDir()
	stub := filepath.Join(root, ".evicted.pdf.icloud")
	if err := os.WriteFile(stub, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	markDarwinICloudStub(t, stub, "evicted.pdf")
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
	if err := os.WriteFile(filepath.Join(root, ".local.txt.icloud"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(root, ".evicted.pdf.icloud")
	if err := os.WriteFile(stub, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	markDarwinICloudStub(t, stub, "evicted.pdf")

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

	if err != nil || result.OmittedCount != 1 || len(children.items) != 1 || children.items[0].Name != ".local.txt.icloud" {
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
