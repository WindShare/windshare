package osfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

func TestSelectionFailureIdentifiesFailedRootAndReleasesEarlierRoots(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first")
	if err := os.Mkdir(first, 0700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "missing-parent", "missing-file")
	source, err := NewSelectedFileSource(context.Background(), SelectedCatalogSourceConfig{
		Paths: []string{first, missing}, SyntheticRoot: catalog.DirectoryID{1},
	})
	if source != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("selection = %v, %v", source, err)
	}
	selected, ok := errors.AsType[*catalog.SelectionError](err)
	if !ok || selected.Label != missing {
		t.Fatalf("failed root = %+v, want %q", selected, missing)
	}
	failure, ok := errors.AsType[*catalog.SourceError](err)
	if !ok || failure.Failure != catalog.SourceFailureMissing {
		t.Fatalf("source classification = %+v", failure)
	}
	if err := os.Remove(first); err != nil {
		t.Fatalf("earlier selected root was not released: %v", err)
	}
}

func TestSelectedUnresolvableSymbolicLinkIsAnUnsupportedSource(t *testing.T) {
	root := t.TempDir()
	loopA := filepath.Join(root, "loop-a")
	loopB := filepath.Join(root, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}
	source, err := NewSelectedFileSource(context.Background(), SelectedCatalogSourceConfig{
		Paths: []string{loopA}, SyntheticRoot: catalog.DirectoryID{1},
	})
	if source != nil || !errors.Is(err, content.ErrUnsupportedStability) {
		t.Fatalf("selected looping symbolic link = %v, %v", source, err)
	}
	path, pathOK := errors.AsType[*catalog.SelectionError](err)
	failure, failureOK := errors.AsType[*catalog.SourceError](err)
	if !pathOK || path.Label != loopA || !failureOK || failure.Failure != catalog.SourceFailureUnsupported {
		t.Fatalf("unsupported selection lost its identity: %+v, %+v", path, failure)
	}
}

func TestSelectedRootWithInvalidNamePreservesCatalogReason(t *testing.T) {
	root := t.TempDir()
	// U+200E and U+200B are format characters that catalog names reject, yet every
	// supported filesystem accepts them, so the selected root exists and is
	// readable; only its name violates the catalog policy.
	file := filepath.Join(root, "report\u200b.txt")
	directory := filepath.Join(root, "folder\u200e")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		selected  string
		character rune
	}{
		{file, '\u200b'},
		{directory, '\u200e'},
	} {
		identitiesCalled := false
		source, err := NewSelectedFileSource(context.Background(), SelectedCatalogSourceConfig{
			Paths: []string{tc.selected}, SyntheticRoot: catalog.DirectoryID{1},
			Identities: CatalogIdentitySourceFunc(func() ([catalog.IdentityBytes]byte, error) {
				identitiesCalled = true
				return [catalog.IdentityBytes]byte{}, errors.New("unexpected identity allocation")
			}),
		})
		if source != nil || !errors.Is(err, catalog.ErrInvalidName) {
			t.Fatalf("selected %q = %v, %v", tc.selected, source, err)
		}
		if identitiesCalled {
			t.Fatalf("selected %q allocated node identity before rejecting invalid name", tc.selected)
		}
		path, pathOK := errors.AsType[*catalog.SelectionError](err)
		invalid, invalidOK := errors.AsType[*catalog.InvalidNameError](err)
		_, isSourceErr := errors.AsType[*catalog.SourceError](err)
		if !pathOK || path.Label != tc.selected || !invalidOK || !invalid.HasCharacter ||
			invalid.Reason != catalog.InvalidNameControlOrFormat || invalid.Character != tc.character || isSourceErr {
			t.Fatalf("invalid selected name lost its policy identity: path=%+v invalid=%+v sourceErr=%v", path, invalid, isSourceErr)
		}
	}
}

func TestSelectedFilesystemRootRejectsRootSelectionInsteadOfInvalidName(t *testing.T) {
	fsRoot := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	source, err := NewSelectedFileSource(context.Background(), SelectedCatalogSourceConfig{
		Paths: []string{fsRoot}, SyntheticRoot: catalog.DirectoryID{1},
	})
	if source != nil || !errors.Is(err, catalog.ErrFilesystemRootSelection) || errors.Is(err, catalog.ErrInvalidName) {
		t.Fatalf("selected filesystem root %q = %v, %v", fsRoot, source, err)
	}
	path, pathOK := errors.AsType[*catalog.SelectionError](err)
	_, isSourceErr := errors.AsType[*catalog.SourceError](err)
	if !pathOK || path.Label != fsRoot || isSourceErr {
		t.Fatalf("filesystem root selection = %+v, sourceErr=%v", path, isSourceErr)
	}
}

func TestSourceInterruptionPreservesCancellation(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		err := classifySourceError("open stable file", catalog.SourceReference{}, cause)
		if _, classified := errors.AsType[*catalog.SourceError](err); !errors.Is(err, cause) || classified {
			t.Fatalf("interruption classified as a source fault: %v", err)
		}
	}
}
