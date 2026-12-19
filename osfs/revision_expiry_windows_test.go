package osfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

type selectedRevisionCatalog struct{ record catalog.NodeRecord }

func (c selectedRevisionCatalog) Node(_ context.Context, id catalog.NodeID) (catalog.NodeRecord, bool, error) {
	file, ok := c.record.FileID()
	return c.record, ok && file.NodeID() == id, nil
}

func TestDetachedWindowsSourceAllowsWritesAfterIdleGrace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.bin")
	if err := os.WriteFile(path, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		root, _ := catalog.DirectoryIDFromBytes(identity16(1))
		source, err := NewSelectedFileSource(t.Context(), SelectedCatalogSourceConfig{
			Paths: []string{path}, SyntheticRoot: root,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		record := source.SelectedRoots()[0]
		file, ok := record.FileID()
		if !ok {
			t.Fatal("selected source is not a file")
		}
		pool, err := content.NewHandlePool(content.DefaultHandlePoolConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		share, _ := catalog.ShareInstanceFromBytes(identity16(2))
		store, err := content.NewRevisionStore(content.RevisionStoreConfig{
			ShareInstance: share, ChunkSize: catalog.MinChunkSize, HandlePool: pool,
			Catalog: selectedRevisionCatalog{record}, Source: source,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		session, err := store.RegisterSession(content.SessionConfig{
			SessionID: "disconnected", Limits: content.DefaultSessionCapacityLimits(),
		})
		if err != nil {
			t.Fatal(err)
		}
		lease, err := session.OpenRevision(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		if err := session.EndLease(lease.ID(), content.LeaseDetached); err != nil {
			t.Fatal(err)
		}
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}

		// A store operation here could mask a stranded handle by reaping it on demand.
		tryWrite := func() error {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			return f.Close()
		}
		synctest.Sleep(content.RevisionResumeGrace - time.Second)
		if err := tryWrite(); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			t.Fatalf("write during recovery grace = %v", err)
		}
		synctest.Sleep(time.Second)
		if err := tryWrite(); err != nil {
			t.Fatalf("write after idle recovery grace = %v", err)
		}
	})
}
