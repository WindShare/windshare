//go:build windows || linux || darwin

package osfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func TestNativeOutputDestinationCapabilities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "first", "second")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := containerfs.OpenExistingContainer(path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	capabilities, err := containerfs.ProbeDestination(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := capabilities.ValidateSupport(); err != nil {
		t.Fatalf("local destination cannot retain restart progress: err=%v", err)
	}
	reopened, err := containerfs.OpenExistingContainer(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reopened.SameDirectory(root) {
		t.Fatal("reopen changed the destination")
	}
}
