package relayconfig

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/engine/internal/statefile"
)

func TestInspectDoesNotRecoverPendingTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(ConfigFileEnvironment, path)
	if err := os.WriteFile(path, []byte(`{"profiles":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(); err != nil {
		t.Fatal(err)
	}
	dir := statefile.StateDirectory(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dir, "commit.json")
	if err := os.WriteFile(journal, []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(); err == nil {
		t.Fatal("read uncommitted settings")
	}
	if data, err := os.ReadFile(journal); err != nil || string(data) != "pending" {
		t.Fatal("changed pending journal")
	}
}
