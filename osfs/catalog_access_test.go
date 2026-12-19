package osfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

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

type fixedCatalogClock struct {
	now time.Time
}

func (c *fixedCatalogClock) Now() time.Time { return c.now }

func newCatalogAccessTestStore(t *testing.T, clock catalog.Clock) (*catalog.CatalogStore, *catalog.BudgetAccount, catalog.DirectoryID) {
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
		Clock:         clock,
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
	return store, sessionBudget, sub
}

func runDirectoryScanErrorThroughStore(t *testing.T, scanErr error) *catalog.DirectoryFailure {
	t.Helper()
	store, sessionBudget, sub := newCatalogAccessTestStore(t, nil)
	_, err := store.ListChildren(t.Context(), sub, sessionBudget, catalog.ScanOptions{}, catalog.DirectoryScannerFunc(func(context.Context, catalog.ScanRequest) (catalog.ScanResult, error) {
		return catalog.ScanResult{}, scanErr
	}))
	var failure *catalog.DirectoryFailure
	if !errors.As(err, &failure) || failure == nil {
		t.Fatalf("expected *catalog.DirectoryFailure, got %v", err)
	}
	return failure
}

func discoverChildDirectoryRecord(
	t *testing.T,
	source *SelectedCatalogSource,
	parent catalog.NodeRecord,
	name string,
) catalog.NodeRecord {
	t.Helper()
	children := &collectingScanChildren{}
	if _, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
		Directory: parent, Work: &countingScanWork{}, Children: children,
	}); err != nil {
		t.Fatal(err)
	}
	parentID, _ := parent.DirectoryID()
	for _, child := range children.items {
		if child.Name == name && !child.DirectoryID.IsZero() {
			record, err := catalog.NewDirectoryNodeRecord(
				child.DirectoryID, parentID, child.Name, child.SourceReference, child.SourceIdentity, child.ModifiedTime,
			)
			if err != nil {
				t.Fatal(err)
			}
			return record
		}
	}
	t.Fatalf("child directory %q not found in %+v", name, children.items)
	return catalog.NodeRecord{}
}

func TestClassifyDirectoryOpenRootAndHandleErrors(t *testing.T) {
	t.Run("permission error classifies as permanent permission, not stale", func(t *testing.T) {
		err := classifyDirectoryScanError(&fs.PathError{Op: "open", Path: "sub", Err: fs.ErrPermission})
		if errors.Is(err, catalog.ErrDirectoryStale) || !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("permission error = %v", err)
		}
		failure := runDirectoryScanErrorThroughStore(t, err)
		if failure.Kind != catalog.FailureKindPermission || failure.Transient {
			t.Fatalf("failure = %+v, want permanent FailureKindPermission", failure)
		}
	})

	for _, cause := range []error{syscall.EMFILE, syscall.EIO, syscall.ETIMEDOUT} {
		t.Run(fmt.Sprintf("transient open error %v is retryable", cause), func(t *testing.T) {
			err := classifyDirectoryScanError(&fs.PathError{Op: "open", Path: "sub", Err: cause})
			if errors.Is(err, catalog.ErrDirectoryStale) {
				t.Fatalf("transient error misclassified as stale: %v", err)
			}
			failure := runDirectoryScanErrorThroughStore(t, err)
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
		failure := runDirectoryScanErrorThroughStore(t, err)
		if failure.Kind != catalog.FailureKindStale || failure.Transient {
			t.Fatalf("failure = %+v, want permanent FailureKindStale", failure)
		}
	})

	t.Run("unknown OS errors default to retryable transient IO and recover after cooldown", func(t *testing.T) {
		cause := errors.New("unrecognized filesystem failure")
		classified := classifyDirectoryScanError(cause)
		if errors.Is(classified, catalog.ErrDirectoryStale) {
			t.Fatalf("unknown error %v misclassified as stale: %v", cause, classified)
		}
		if !errors.Is(classified, cause) {
			t.Fatalf("unknown error lost cause %v: %v", cause, classified)
		}
		clock := &fixedCatalogClock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
		store, sessionBudget, sub := newCatalogAccessTestStore(t, clock)
		attempts := 0
		scanner := catalog.DirectoryScannerFunc(func(context.Context, catalog.ScanRequest) (catalog.ScanResult, error) {
			attempts++
			if attempts == 1 {
				return catalog.ScanResult{}, classified
			}
			return catalog.ScanResult{}, nil
		})
		_, err := store.ListChildren(t.Context(), sub, sessionBudget, catalog.ScanOptions{Retry: true}, scanner)
		var failure *catalog.DirectoryFailure
		if !errors.As(err, &failure) || failure == nil ||
			failure.Kind != catalog.FailureKindTransientIO || !failure.Transient {
			t.Fatalf("first attempt err = %v (failure=%+v), want retryable FailureKindTransientIO", err, failure)
		}
		clock.now = clock.now.Add(failure.RetryAfter)
		if _, err := store.ListChildren(t.Context(), sub, sessionBudget, catalog.ScanOptions{Retry: true}, scanner); err != nil {
			t.Fatalf("retry after cooldown failed instead of recovering: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("scanner attempts = %d, want 2", attempts)
		}
	})

	t.Run("permanent stability and handle errors do not masquerade as stale or transient IO", func(t *testing.T) {
		for _, cause := range []error{content.ErrUnsupportedStability, fs.ErrClosed, fs.ErrInvalid} {
			err := classifyDirectoryScanError(cause)
			if errors.Is(err, catalog.ErrDirectoryStale) {
				t.Fatalf("permanent error %v misclassified as stale: %v", cause, err)
			}
			if !errors.Is(err, cause) {
				t.Fatalf("permanent error lost cause %v: %v", cause, err)
			}
			failure := runDirectoryScanErrorThroughStore(t, err)
			if failure.Kind != catalog.FailureKindPermanentIO || failure.Transient {
				t.Fatalf("permanent failure for %v = %+v, want permanent FailureKindPermanentIO", cause, failure)
			}
		}
	})

	t.Run("mid-share cloud placeholder dehydration classifies as stale", func(t *testing.T) {
		err := classifyDirectoryScanError(errSourceCloudPlaceholder)
		if !errors.Is(err, catalog.ErrDirectoryStale) || errors.Is(err, errSourceCloudPlaceholder) {
			t.Fatalf("cloud placeholder scan err = %v, want ErrDirectoryStale without errSourceCloudPlaceholder", err)
		}
		failure := runDirectoryScanErrorThroughStore(t, err)
		if failure.Kind != catalog.FailureKindStale || failure.Transient {
			t.Fatalf("cloud placeholder failure = %+v, want permanent FailureKindStale", failure)
		}
		var sourceErr *catalog.SourceError
		wrapped := classifySourceError("scan directory", catalog.SourceReference{}, err)
		if !errors.As(wrapped, &sourceErr) || sourceErr.Failure != catalog.SourceFailureStale {
			t.Fatalf("wrapped source error = %v, want SourceFailureStale", wrapped)
		}
		if canceled := classifyDirectoryScanError(errors.Join(errSourceCloudPlaceholder, context.Canceled)); !errors.Is(canceled, context.Canceled) {
			t.Fatalf("joined cancellation = %v, want context.Canceled", canceled)
		}
		if denied := classifyDirectoryScanError(errors.Join(errSourceCloudPlaceholder, fs.ErrPermission)); !errors.Is(denied, fs.ErrPermission) || errors.Is(denied, catalog.ErrDirectoryStale) {
			t.Fatalf("joined permission = %v, want fs.ErrPermission without ErrDirectoryStale", denied)
		}
	})

	t.Run("cancellation is preserved and explicit IO stays transient", func(t *testing.T) {
		if err := classifyDirectoryScanError(context.Canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled = %v", err)
		}
		if err := classifyDirectoryScanError(context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline = %v", err)
		}
		failure := runDirectoryScanErrorThroughStore(t, classifyDirectoryScanError(syscall.EIO))
		if failure.Kind != catalog.FailureKindTransientIO || !failure.Transient {
			t.Fatalf("handle IO failure = %+v, want retryable FailureKindTransientIO", failure)
		}
	})

	t.Run("both ReadDir passes classify directory stream errors consistently", func(t *testing.T) {
		root := t.TempDir()
		source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
			Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = source.Close() })
		authority, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = authority.Close() })
		closedHandle, err := os.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := closedHandle.Close(); err != nil {
			t.Fatal(err)
		}
		request := catalog.ScanRequest{Work: &countingScanWork{}, Children: &collectingScanChildren{}}
		_, _, pass1Err := source.enumerateCatalogChildren(
			t.Context(), authority, closedHandle, sourceLocation{}, request, catalog.MaxDirectoryEntries,
		)
		_, rawPass2Err := catalogDirectoryFingerprint(t.Context(), closedHandle)
		pass2Err := classifyDirectoryScanError(rawPass2Err)
		pass1Failure := runDirectoryScanErrorThroughStore(t, pass1Err)
		pass2Failure := runDirectoryScanErrorThroughStore(t, pass2Err)
		if pass1Failure.Kind != catalog.FailureKindPermanentIO || pass1Failure.Transient ||
			pass2Failure.Kind != catalog.FailureKindPermanentIO || pass2Failure.Transient ||
			errors.Is(pass1Err, catalog.ErrDirectoryStale) || errors.Is(pass2Err, catalog.ErrDirectoryStale) {
			t.Fatalf("ReadDir pass1=(%v, %+v) pass2=(%v, %+v), want permanent non-stale FailureKindPermanentIO for both",
				pass1Err, pass1Failure, pass2Err, pass2Failure)
		}
	})
}

func TestScanDirectoryReplacementsClassifyAsStaleWhileHealthyDirUnknownOpenStaysTransientIO(t *testing.T) {
	newNestedFixture := func(t *testing.T) (string, *SelectedCatalogSource, catalog.NodeRecord, catalog.NodeRecord) {
		t.Helper()
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o700); err != nil {
			t.Fatal(err)
		}
		source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
			Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = source.Close() })
		aRecord := discoverChildDirectoryRecord(t, source, source.SelectedRoots()[0], "a")
		bRecord := discoverChildDirectoryRecord(t, source, aRecord, "b")
		return root, source, aRecord, bRecord
	}

	t.Run("deleted directory classifies as stale", func(t *testing.T) {
		root, source, _, bRecord := newNestedFixture(t)
		if err := os.RemoveAll(filepath.Join(root, "a", "b")); err != nil {
			t.Fatal(err)
		}
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("deleted dir err = %v, want ErrDirectoryStale", err)
		}
	})

	t.Run("directory replaced by regular file classifies as stale", func(t *testing.T) {
		root, source, _, bRecord := newNestedFixture(t)
		target := filepath.Join(root, "a", "b")
		if err := os.RemoveAll(target); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("now a file"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("dir replaced by file err = %v, want ErrDirectoryStale", err)
		}
	})

	t.Run("intermediate directory replaced by regular file classifies as stale", func(t *testing.T) {
		root, source, _, bRecord := newNestedFixture(t)
		ancestor := filepath.Join(root, "a")
		if err := os.RemoveAll(ancestor); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ancestor, []byte("ancestor file"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("ancestor replaced by file err = %v, want ErrDirectoryStale", err)
		}
	})

	t.Run("directory replaced by a different directory classifies as stale", func(t *testing.T) {
		root, source, _, bRecord := newNestedFixture(t)
		target := filepath.Join(root, "a", "b")
		// Keep a sibling directory allocated before replacing so inode/file-index reuse is avoided.
		if err := os.Mkdir(filepath.Join(root, "a", "spacer"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(target, filepath.Join(root, "a", "b-moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("replaced dir err = %v, want ErrDirectoryStale", err)
		}
	})

	t.Run("unclassified open error on an intact directory stays retryable transient IO", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o700); err != nil {
			t.Fatal(err)
		}
		authority, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = authority.Close() })
		unknown := errors.New("unclassified driver failure")
		classified := classifyDirectoryOpenError(authority, filepath.Join("a", "b"), unknown)
		if errors.Is(classified, catalog.ErrDirectoryStale) {
			t.Fatalf("intact directory unknown error misclassified as stale: %v", classified)
		}
		failure := runDirectoryScanErrorThroughStore(t, classified)
		if failure.Kind != catalog.FailureKindTransientIO || !failure.Transient {
			t.Fatalf("failure = %+v, want retryable FailureKindTransientIO", failure)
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
	childRecord := discoverChildDirectoryRecord(t, source, source.SelectedRoots()[0], "sub")
	denyCatalogRead(t, subPath)
	_, err = source.ScanDirectory(t.Context(), catalog.ScanRequest{
		Directory: childRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
	})
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, catalog.ErrDirectoryStale) {
		t.Fatalf("mid-share permission denial = %v, want fs.ErrPermission without ErrDirectoryStale", err)
	}
}

func TestMidShareDehydratedDirectoryClassifiesAsStale(t *testing.T) {
	t.Run("open probe classifies dehydrated leaf or ancestor segment as stale", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o700); err != nil {
			t.Fatal(err)
		}
		authority, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = authority.Close() })
		unknown := errors.New("unclassified open failure")

		for _, tc := range []struct {
			name          string
			dehydratedSeg string
		}{
			{name: "leaf segment", dehydratedSeg: "b"},
			{name: "intermediate ancestor", dehydratedSeg: "a"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				classified := classifyDirectoryOpenErrorWith(authority, filepath.Join("a", "b"), unknown, func(_ *os.Root, segment string) (sourceEntryKind, error) {
					if segment == tc.dehydratedSeg {
						return sourceEntryCloudPlaceholder, nil
					}
					return sourceEntryDirectory, nil
				})
				if !errors.Is(classified, catalog.ErrDirectoryStale) || errors.Is(classified, errSourceCloudPlaceholder) || !errors.Is(classified, unknown) {
					t.Fatalf("classified = %v, want ErrDirectoryStale wrapping original error without errSourceCloudPlaceholder", classified)
				}
				failure := runDirectoryScanErrorThroughStore(t, classified)
				if failure.Kind != catalog.FailureKindStale || failure.Transient {
					t.Fatalf("failure = %+v, want permanent FailureKindStale", failure)
				}
				var sourceErr *catalog.SourceError
				wrapped := classifySourceError("scan directory", catalog.SourceReference{}, classified)
				if !errors.As(wrapped, &sourceErr) || sourceErr.Failure != catalog.SourceFailureStale {
					t.Fatalf("wrapped source error = %v, want SourceFailureStale", wrapped)
				}
			})
		}
	})

	t.Run("published directory dehydrating before or during scan classifies as stale", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			failOnCall int
		}{
			{name: "before enumeration", failOnCall: 1},
			{name: "after enumeration", failOnCall: 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				subPath := filepath.Join(root, "sub")
				if err := os.Mkdir(subPath, 0o700); err != nil {
					t.Fatal(err)
				}
				source, err := NewSelectedFileSource(t.Context(), SelectedCatalogSourceConfig{
					Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = source.Close() })
				childRecord := discoverChildDirectoryRecord(t, source.selected, source.SelectedRoots()[0], "sub")

				stream, err := diag.NewStream(8, nil)
				if err != nil {
					t.Fatal(err)
				}
				source.selected.diagnostics = stream.Sink()
				calls := 0
				source.selected.catalogBaselineFn = func(handle *os.File) (catalog.SourceIdentity, catalog.VersionCandidate, error) {
					calls++
					if calls == tc.failOnCall {
						return catalog.SourceIdentity{}, catalog.VersionCandidate{}, errSourceCloudPlaceholder
					}
					return platformCatalogBaseline(handle)
				}

				attempt := catalog.ScanAttemptID{2}
				_, err = source.ScanDirectory(t.Context(), catalog.ScanRequest{
					Directory: childRecord, AttemptID: attempt, Work: &countingScanWork{}, Children: &collectingScanChildren{},
				})
				stream.Close()
				trace, ok := <-stream.Records()
				if !ok || trace.Name() != "catalog_source_policy" ||
					trace.Correlation().Get("scan_attempt_id").Text() != diag.Identity(attempt.Bytes()).Text() ||
					trace.Payload().Get("decision").Text() != "directory_stale" ||
					trace.Payload().Get("reason").Text() != "cloud_placeholder" {
					t.Fatalf("missing eviction evidence for failed scan: %+v", trace)
				}
				if calls != tc.failOnCall {
					t.Fatalf("baseline calls = %d, want %d", calls, tc.failOnCall)
				}
				var sourceErr *catalog.SourceError
				if !errors.As(err, &sourceErr) || sourceErr.Failure != catalog.SourceFailureStale {
					t.Fatalf("ScanDirectory err = %v, want SourceFailureStale", err)
				}
				if !errors.Is(err, catalog.ErrDirectoryStale) || errors.Is(err, errSourceCloudPlaceholder) {
					t.Fatalf("ScanDirectory err = %v, want ErrDirectoryStale without errSourceCloudPlaceholder", err)
				}
				failure := runDirectoryScanErrorThroughStore(t, err)
				if failure.Kind != catalog.FailureKindStale || failure.Transient {
					t.Fatalf("store failure = %+v, want permanent FailureKindStale", failure)
				}
			})
		}
	})

	t.Run("undiscovered child dehydrating at baseline still omits as cloud placeholder", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "cloud-sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "keep.txt"), []byte("local"), 0o600); err != nil {
			t.Fatal(err)
		}
		var observed []catalog.SourceOmissions
		source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
			Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
			Omissions: catalog.SourceOmissionObserverFunc(func(report catalog.SourceOmissions) {
				observed = append(observed, report)
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = source.Close() })

		source.catalogBaselineFn = func(handle *os.File) (catalog.SourceIdentity, catalog.VersionCandidate, error) {
			if filepath.Base(handle.Name()) == "cloud-sub" {
				return catalog.SourceIdentity{}, catalog.VersionCandidate{}, errSourceCloudPlaceholder
			}
			return platformCatalogBaseline(handle)
		}

		children := &collectingScanChildren{}
		result, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: source.SelectedRoots()[0], Work: &countingScanWork{}, Children: children,
		})
		if err != nil {
			t.Fatalf("ScanDirectory failed on child dehydration: %v", err)
		}
		if result.OmittedCount != 1 || len(children.items) != 1 || children.items[0].Name != "keep.txt" {
			t.Fatalf("result=(omitted=%d children=%+v), want 1 omitted and keep.txt kept", result.OmittedCount, children.items)
		}
		result.PublishOmissions(0, nil)
		if len(observed) != 1 || len(observed[0].Samples) != 1 ||
			observed[0].Samples[0].Name != "cloud-sub" ||
			observed[0].Samples[0].Reason != catalog.SourceOmissionCloudPlaceholder {
			t.Fatalf("omissions = %+v, want cloud-sub omitted as SourceOmissionCloudPlaceholder", observed)
		}
	})
}

func TestCatalogScanTraversalProbeOnlyOmitsPermissionDenials(t *testing.T) {
	for _, tc := range []struct {
		name            string
		probeErr        func(dirPath string) error
		attempt         catalog.ScanAttemptID
		generation      catalog.DirectoryGeneration
		omitted         bool
		wantDeferredLog bool
		wantCause       string
	}{
		{name: "traversable"},
		{
			name:     "permission denied",
			probeErr: func(string) error { return &os.SyscallError{Syscall: "fstatat", Err: syscall.EACCES} },
			omitted:  true,
		},
		{
			name:     "operation not permitted",
			probeErr: func(string) error { return &os.SyscallError{Syscall: "fstatat", Err: syscall.EPERM} },
			omitted:  true,
		},
		// Non-permission probe failures keep admitting the child so the later
		// directory scan applies its existing stale, transient, or permanent rules.
		{
			name:            "syscall failure",
			probeErr:        func(string) error { return &os.SyscallError{Syscall: "fstatat", Err: syscall.EIO} },
			attempt:         catalog.ScanAttemptID{7},
			generation:      catalog.DirectoryGeneration{9},
			wantDeferredLog: true,
			wantCause:       "fstatat: " + syscall.EIO.Error(),
		},
		{
			name: "path error strips host path and correlates directory id alone",
			probeErr: func(dirPath string) error {
				return &fs.PathError{Op: "SyscallConn.Control", Path: dirPath, Err: syscall.EIO}
			},
			wantDeferredLog: true,
			wantCause:       syscall.EIO.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dirPath := filepath.Join(root, "dir")
			if err := os.Mkdir(dirPath, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("content"), 0o600); err != nil {
				t.Fatal(err)
			}
			stream, err := diag.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { stream.Close() })
			source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
				Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1}, Diagnostics: stream.Sink(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = source.Close() })
			probed := 0
			source.probeChildTraversalFn = func(*os.File) error {
				probed++
				if tc.probeErr == nil {
					return nil
				}
				return tc.probeErr(dirPath)
			}
			children := &collectingScanChildren{}
			selectedRoot := source.SelectedRoots()[0]
			rootID, _ := selectedRoot.DirectoryID()
			result, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
				Directory: selectedRoot, AttemptID: tc.attempt, Generation: tc.generation,
				Work: &countingScanWork{}, Children: children,
			})
			if err != nil {
				t.Fatal(err)
			}
			stream.Close()
			if probed != 1 {
				t.Fatalf("traversal probes = %d, want exactly one for the child directory and none for files", probed)
			}
			names := map[string]bool{}
			for _, child := range children.items {
				names[child.Name] = true
			}
			if !names["file.txt"] || names["dir"] == tc.omitted || (result.OmittedCount == 1) != tc.omitted {
				t.Fatalf("scan=%+v children=%v, want dir omitted=%t", result, names, tc.omitted)
			}
			deferredTraces := 0
			for record := range stream.Records() {
				if record.Name() != "catalog_source_policy" || record.Payload().Get("decision").Text() != "traversal_probe_deferred" {
					continue
				}
				deferredTraces++
				if record.Correlation().Get("directory_id").Text() != diag.Identity(rootID.Bytes()).Text() ||
					record.Correlation().Get("scan_attempt_id").Text() != diag.Identity(tc.attempt.Bytes()).Text() ||
					record.Correlation().Get("generation_id").Text() != diag.Identity(tc.generation.Bytes()).Text() {
					t.Fatalf("deferred probe trace lost scan correlation: %+v", record.Correlation())
				}
				if gotPath := record.Payload().Get("relative_path").Text(); gotPath != "dir" {
					t.Fatalf("deferred probe trace relative_path = %q, want %q", gotPath, "dir")
				}
				causeText := record.Payload().Get("cause").Text()
				if causeText != tc.wantCause || strings.Contains(causeText, root) {
					t.Fatalf("deferred probe trace cause = %q, want %q without host path %q", causeText, tc.wantCause, root)
				}
			}
			wantTraces := 0
			if tc.wantDeferredLog {
				wantTraces = 1
			}
			if deferredTraces != wantTraces {
				t.Fatalf("deferred probe traces = %d, want %d", deferredTraces, wantTraces)
			}
		})
	}

	t.Run("close error on denied child surfaces as transient scan error", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "dir"), 0o700); err != nil {
			t.Fatal(err)
		}
		source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
			Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = source.Close() })
		source.probeChildTraversalFn = func(handle *os.File) error {
			// Closing the handle here makes scanChild's subsequent handle.Close()
			// return fs.ErrClosed so we verify close errors are not discarded.
			_ = handle.Close()
			return &os.SyscallError{Syscall: "fstatat", Err: syscall.EACCES}
		}
		_, err = source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: source.SelectedRoots()[0], Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		var scanErr *catalog.ScanError
		if !errors.Is(err, fs.ErrClosed) || !errors.As(err, &scanErr) {
			t.Fatalf("ScanDirectory err = %v, want transient *catalog.ScanError wrapping fs.ErrClosed", err)
		}
	})
}
