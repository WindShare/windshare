package osfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	diag "github.com/windshare/windshare/core/diagnostics"
)

func TestChildAccessErrorsIsolatePermissionDenialsAndPreserveOtherCauses(t *testing.T) {
	for _, operation := range []string{"lstat", "open"} {
		for _, cause := range []error{fs.ErrPermission, syscall.EACCES, syscall.EPERM} {
			t.Run(fmt.Sprintf("%s/%v", operation, cause), func(t *testing.T) {
				wrapped := &fs.PathError{Op: operation, Path: "private.txt", Err: cause}
				omission, err := classifyChildAccessError("private.txt", fmt.Errorf("source: %w", wrapped))
				if err != nil || omission.Name != "private.txt" || omission.Reason != catalog.SourceOmissionAccessDenied {
					t.Fatalf("permission denial = %+v, %v", omission, err)
				}
			})
		}
	}
	for _, cause := range []error{fs.ErrNotExist, syscall.EIO, syscall.EMFILE} {
		omission, err := classifyChildAccessError("changing.txt", cause)
		var scanError *catalog.ScanError
		if omission != (catalog.SourceOmission{}) || !errors.Is(err, cause) || !errors.As(err, &scanError) {
			t.Fatalf("non-permission failure was omitted or lost its cause: %+v, %v", omission, err)
		}
	}
}

func TestCatalogScanOmitsUnreadableChildrenAndKeepsReadableSiblings(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"readable.txt", "denied.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("content"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"readable-dir", "denied-dir"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"denied.txt", "denied-dir"} {
		denyCatalogRead(t, filepath.Join(root, name))
	}
	stream, err := diag.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stream.Close() })
	var reports []catalog.SourceOmissions
	source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
		Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1}, Diagnostics: stream.Sink(),
		Omissions: catalog.SourceOmissionObserverFunc(func(report catalog.SourceOmissions) {
			reports = append(reports, report)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	children := &collectingScanChildren{}
	request := catalog.ScanRequest{
		Directory: source.SelectedRoots()[0], AttemptID: catalog.ScanAttemptID{2}, Generation: catalog.DirectoryGeneration{3},
		Work: &countingScanWork{}, Children: children,
	}
	result, err := source.ScanDirectory(t.Context(), request)
	if err != nil {
		t.Fatalf("one unreadable child failed the whole directory: %v", err)
	}
	result.PublishOmissions(0, nil)
	stream.Close()
	names := map[string]bool{}
	for _, child := range children.items {
		names[child.Name] = true
	}
	if result.OmittedCount != 2 || len(names) != 2 || !names["readable.txt"] || !names["readable-dir"] {
		t.Fatalf("scan=%+v children=%v", result, names)
	}
	if len(reports) != 1 {
		t.Fatalf("permission summary count = %d", len(reports))
	}
	report := reports[0]
	directory, _ := request.Directory.DirectoryID()
	if report.Count != 2 || len(report.Samples) != 2 || report.DirectoryPath != root ||
		report.Directory != directory || report.Generation != request.Generation || report.Attempt != request.AttemptID {
		t.Fatalf("permission summary lost accounting or scan identity: %+v", report)
	}
	reported := map[string]bool{}
	for _, sample := range report.Samples {
		if sample.Reason != catalog.SourceOmissionAccessDenied || sample.Detail != "" {
			t.Fatalf("permission summary misclassified the source: %+v", sample)
		}
		reported[sample.Name] = true
	}
	if !reported["denied.txt"] || !reported["denied-dir"] {
		t.Fatalf("permission summary lost the denied paths: %+v", report)
	}
	traced := map[string]bool{}
	for record := range stream.Records() {
		if record.Name() == "catalog_source_omission" && record.Payload().Get("reason").Text() == "access_denied" {
			traced[record.Payload().Get("relative_path").Text()] = true
		}
	}
	if len(traced) != 2 || !traced["denied.txt"] || !traced["denied-dir"] {
		t.Fatalf("omission evidence lost the denied paths: %v", traced)
	}
}

func TestCatalogSelectionRejectsUnreadableExplicitRoots(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(fmt.Sprintf("directory=%t", directory), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "selected")
			var err error
			if directory {
				err = os.Mkdir(path, 0o700)
			} else {
				err = os.WriteFile(path, []byte("content"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			denyCatalogRead(t, path)
			source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
				Paths: []string{path}, SyntheticRoot: catalog.DirectoryID{1},
			})
			if source != nil {
				_ = source.Close()
			}
			if !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("explicit unreadable selection = %v", err)
			}
		})
	}
}

func TestClassifyDirectoryOpenRootAndHandleErrors(t *testing.T) {
	runThroughStore := func(t *testing.T, scanErr error) *catalog.DirectoryFailure {
		t.Helper()
		share := catalog.ShareInstance{1}
		root := catalog.DirectoryID{2}
		sub := catalog.DirectoryID{3}
		limits := catalog.BudgetLimits{
			ActiveScans: 4, ScanWork: 1000, Entries: 1000, MemoryBytes: 1 << 20,
		}
		processBudget, err := catalog.NewBudgetAccount("process", limits)
		if err != nil {
			t.Fatal(err)
		}
		shareBudget, err := catalog.NewBudgetAccount("share", limits)
		if err != nil {
			t.Fatal(err)
		}
		sessionBudget, err := catalog.NewBudgetAccount("session", limits)
		if err != nil {
			t.Fatal(err)
		}
		store, err := catalog.NewCatalogStore(catalog.StoreConfig{
			ShareInstance: share,
			ProcessBudget: processBudget,
			ShareBudget:   shareBudget,
			FailureEncoder: catalog.FailureEncoderFunc(func(record catalog.DirectoryFailureRecord) (catalog.FailurePayload, error) {
				return catalog.NewFailurePayload([]byte{byte(record.Kind())})
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		loc, err := NewSourceReference(0, "sub")
		if err != nil {
			t.Fatal(err)
		}
		identity, err := catalog.NewSourceIdentity([]byte("dir-id"))
		if err != nil {
			t.Fatal(err)
		}
		node, err := catalog.NewDirectoryNodeRecord(sub, root, "sub", loc, identity, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		commit, err := catalog.NewSyntheticRootCommit(catalog.SyntheticRootCommitSpec{
			ShareInstance: share, SyntheticRoot: root, Generation: catalog.DirectoryGeneration{5},
			SelectedRoots: []catalog.NodeRecord{node},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CommitSyntheticRoot(t.Context(), commit, sessionBudget); err != nil {
			t.Fatal(err)
		}
		_, err = store.ListChildren(t.Context(), sub, sessionBudget, catalog.ScanOptions{}, catalog.DirectoryScannerFunc(func(context.Context, catalog.ScanRequest) (catalog.ScanResult, error) {
			return catalog.ScanResult{}, scanErr
		}))
		var failure *catalog.DirectoryFailure
		if !errors.As(err, &failure) || failure == nil {
			t.Fatalf("expected *catalog.DirectoryFailure, got %v", err)
		}
		return failure
	}

	t.Run("permission error classifies as permanent permission, not stale", func(t *testing.T) {
		err := classifyDirectoryScanError(&fs.PathError{Op: "open", Path: "sub", Err: fs.ErrPermission})
		if errors.Is(err, catalog.ErrDirectoryStale) || !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("permission error = %v", err)
		}
		failure := runThroughStore(t, err)
		if failure.Kind != catalog.FailureKindPermission || failure.Transient {
			t.Fatalf("failure = %+v, want permanent FailureKindPermission", failure)
		}
	})

	for _, cause := range []error{syscall.EMFILE, syscall.EIO} {
		t.Run(fmt.Sprintf("transient open error %v is retryable", cause), func(t *testing.T) {
			err := classifyDirectoryScanError(&fs.PathError{Op: "open", Path: "sub", Err: cause})
			if errors.Is(err, catalog.ErrDirectoryStale) {
				t.Fatalf("transient error misclassified as stale: %v", err)
			}
			failure := runThroughStore(t, err)
			if failure.Kind != catalog.FailureKindTransientIO || !failure.Transient {
				t.Fatalf("failure = %+v, want retryable FailureKindTransientIO", failure)
			}
		})
	}

	t.Run("missing directory classifies as permanent stale", func(t *testing.T) {
		err := classifyDirectoryScanError(&fs.PathError{Op: "open", Path: "sub", Err: fs.ErrNotExist})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("missing directory = %v, want ErrDirectoryStale", err)
		}
		failure := runThroughStore(t, err)
		if failure.Kind != catalog.FailureKindStale || failure.Transient {
			t.Fatalf("failure = %+v, want permanent FailureKindStale", failure)
		}
	})

	t.Run("permanent policy errors do not masquerade as stale or transient IO", func(t *testing.T) {
		for _, cause := range []error{errSourceCloudPlaceholder, content.ErrUnsupportedStability} {
			err := classifyDirectoryScanError(cause)
			if errors.Is(err, catalog.ErrDirectoryStale) {
				t.Fatalf("permanent policy error %v misclassified as stale: %v", cause, err)
			}
			failure := runThroughStore(t, err)
			if failure.Kind != catalog.FailureKindPermanentIO || failure.Transient {
				t.Fatalf("policy failure for %v = %+v, want permanent FailureKindPermanentIO", cause, failure)
			}
		}
	})

	t.Run("cancellation is preserved and explicit IO stays transient", func(t *testing.T) {
		if err := classifyDirectoryScanError(context.Canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled = %v", err)
		}
		if err := classifyDirectoryScanError(context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline = %v", err)
		}
		failure := runThroughStore(t, classifyDirectoryScanError(syscall.EIO))
		if failure.Kind != catalog.FailureKindTransientIO || !failure.Transient {
			t.Fatalf("handle IO failure = %+v, want retryable FailureKindTransientIO", failure)
		}
	})
}

func TestMidShareDeniedChildDirectoryIsNotMislabeledAsStale(t *testing.T) {
	root := t.TempDir()
	subPath := filepath.Join(root, "sub")
	if err := os.Mkdir(subPath, 0o700); err != nil {
		t.Fatal(err)
	}
	source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
		Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	rootRecord := source.SelectedRoots()[0]
	children := &collectingScanChildren{}
	if _, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
		Directory: rootRecord, Work: &countingScanWork{}, Children: children,
	}); err != nil {
		t.Fatal(err)
	}
	if len(children.items) != 1 || children.items[0].DirectoryID.IsZero() {
		t.Fatalf("expected child dir, got %+v", children.items)
	}
	rootID, _ := rootRecord.DirectoryID()
	child := children.items[0]
	childRecord, err := catalog.NewDirectoryNodeRecord(
		child.DirectoryID, rootID, child.Name, child.SourceReference, child.SourceIdentity, child.ModifiedTime,
	)
	if err != nil {
		t.Fatal(err)
	}
	denyCatalogRead(t, subPath)
	_, err = source.ScanDirectory(t.Context(), catalog.ScanRequest{
		Directory: childRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
	})
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, catalog.ErrDirectoryStale) {
		t.Fatalf("mid-share permission denial = %v, want fs.ErrPermission without ErrDirectoryStale", err)
	}
}
