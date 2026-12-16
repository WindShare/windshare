//go:build unix

package account

import (
	"errors"
	"os"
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

func TestLoginSurvivesUnreadableParentAfterRename(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory read permissions")
	}
	cfg, a := accountFixture(t)
	b := otherAccount(t, cfg, a)
	previous := cachedRecord(a)
	store := publicationFixture(t, previous).FileStore
	cfg.Store = store
	s := testService(t, cfg)
	dir := filepath.Dir(store.Path)
	// Search and write allow staging and rename. Opening the directory
	// for the post-rename sync also needs read access.
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})
	if f, err := os.Open(dir); err == nil {
		_ = f.Close()
		t.Skip("filesystem does not enforce directory read permission")
	}
	ctx := t.Context()
	err := s.commitLogin(ctx, previous, "alice", b)
	now, _ := s.Snapshot()
	if !errors.Is(err, os.ErrPermission) || describeStorageFailure(err).Kind != StorageDurabilityUncertain ||
		now.State != Ready || now.Account != cachedRecord(b).selectionKey().account || now.PendingLogin.ID != "" {
		t.Fatalf("post-rename permission failure lost login: state=%v err=%v", now.State, err)
	}
	fresh := s.NewShareAuthorization(ctx)
	defer fresh.Close()
	requireBearer(t, &Source{share: fresh, address: "primary"}, b.Ticket)
}
