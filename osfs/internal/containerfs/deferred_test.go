package containerfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func replaceCreatedDirWithFile(t *testing.T, base, dirPath, content string) {
	t.Helper()
	displaced := filepath.Join(base, "displaced-"+filepath.Base(dirPath))
	if err := os.Rename(dirPath, displaced); err != nil {
		t.Fatalf("rename %q aside: %v", dirPath, err)
	}
	if err := os.WriteFile(dirPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write replacement file %q: %v", dirPath, err)
	}
}

func requireRegularFileContent(t *testing.T, path, want string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("%s: want regular file preserved, got info=%v err=%v", path, info, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s content = (%q, %v), want %q", path, got, err, want)
	}
}

func requireDirectory(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		t.Fatalf("%s: want directory, got info=%v err=%v", path, info, err)
	}
}

func TestDeferredRollbackPreservesRegularFileReplacement(t *testing.T) {
	t.Parallel()

	t.Run("subsequent segment mkdir failure", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		root := filepath.Join(base, "n", "a", "b")
		_, pending, err := PrepareContainer(root, true)
		if err != nil || pending == nil {
			t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
		}
		mid := filepath.Join(base, "n", "a")
		leaf := filepath.Join(mid, "b")
		dir, _, matErr := pending.materializeWith(func(path string) (bool, error) {
			if path == leaf {
				replaceCreatedDirWithFile(t, base, mid, "keep-mid")
			}
			return ensureDeferredSegmentDir(path)
		}, openDirHandle)
		if dir != nil {
			_ = dir.Close()
		}
		if matErr == nil {
			t.Fatal("expected materializeWith to fail after intermediate replacement")
		}
		requireRegularFileContent(t, mid, "keep-mid")
		requireDirectory(t, filepath.Join(base, "n"))
	})

	t.Run("openDirHandle failure", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		root := filepath.Join(base, "n", "a")
		_, pending, err := PrepareContainer(root, true)
		if err != nil || pending == nil {
			t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
		}
		dir, _, matErr := pending.materializeWith(ensureDeferredSegmentDir, func(path string) (*Dir, error) {
			replaceCreatedDirWithFile(t, base, path, "keep-leaf")
			return openDirHandle(path)
		})
		if dir != nil {
			_ = dir.Close()
		}
		if matErr == nil || (!errors.Is(matErr, ErrNotDirectory) && !IsNotDirectoryError(matErr)) {
			t.Fatalf("materializeWith after leaf became regular file = %v, want not-a-directory", matErr)
		}
		requireRegularFileContent(t, root, "keep-leaf")
		requireDirectory(t, filepath.Join(base, "n"))
	})
}

func TestEnsureDeferredSegmentDirClassifiesNonDirectoryParent(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	regularFile := filepath.Join(base, "afile")
	if err := os.WriteFile(regularFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		target     string
		wantNotDir bool
	}{
		{name: "regular file parent", target: filepath.Join(regularFile, "leaf"), wantNotDir: true},
		{name: "regular file grandparent", target: filepath.Join(regularFile, "mid", "leaf"), wantNotDir: true},
		{name: "missing parent directory", target: filepath.Join(base, "missing", "leaf"), wantNotDir: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			created, err := ensureDeferredSegmentDir(tc.target)
			if created || err == nil {
				t.Fatalf("ensureDeferredSegmentDir(%q) = (%t, %v), want (false, error)", tc.target, created, err)
			}
			isNotDir := errors.Is(err, ErrNotDirectory) || IsNotDirectoryError(err)
			if tc.wantNotDir && !isNotDir {
				t.Fatalf("ensureDeferredSegmentDir(%q) = %v, want not-a-directory", tc.target, err)
			}
			if !tc.wantNotDir && (!errors.Is(err, fs.ErrNotExist) || isNotDir) {
				t.Fatalf("ensureDeferredSegmentDir(%q) = %v, want fs.ErrNotExist without not-a-directory", tc.target, err)
			}
		})
	}
}
