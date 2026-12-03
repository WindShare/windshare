//go:build unix

package account

import (
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFileStoreLoadRejectsFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (FileStore{Path: path}).Load(t.Context()); !errors.Is(err, ErrUnreadableState) {
		t.Fatalf("Load(FIFO) err = %v, want ErrUnreadableState", err)
	}
}
