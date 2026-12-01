//go:build unix

package relayconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine/internal/statefile"
)

func TestUnixLoadDiagnosticsPreserveRootCauseWithoutExposingLock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	t.Run("unreadable parent directory reports settings path instead of lock file", func(t *testing.T) {
		lockedDir := filepath.Join(t.TempDir(), "locked")
		if err := os.Mkdir(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(lockedDir, "config.json")
		if err := os.WriteFile(path, []byte(`{"profiles":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

		t.Setenv(ConfigFileEnvironment, path)
		_, err := Load()
		if err == nil {
			t.Fatal("Load() succeeded on inaccessible parent directory")
		}
		desc, ok := DescribeError(err)
		if !ok || desc.Op != OpLoad || desc.Kind != FailurePermission || desc.Origin != OriginEnvironment {
			t.Fatalf("DescribeError(%v) = (%+v, %v), want OpLoad FailurePermission OriginEnvironment", err, desc, ok)
		}
		if desc.TargetPath() != path || desc.UserPath() != path {
			t.Fatalf("paths = target:%q user:%q, want %q", desc.TargetPath(), desc.UserPath(), path)
		}
		if got := err.Error(); strings.Contains(got, ".lock") || strings.Contains(got, "commit.json") || !strings.Contains(got, path) {
			t.Fatalf("Load() error exposed internal sidecar or lost settings path: %q", got)
		}
	})

	t.Run("symlink loop under read-only parent preserves symlink loop reason", func(t *testing.T) {
		roDir := filepath.Join(t.TempDir(), "readonly")
		if err := os.Mkdir(roDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(roDir, "config.json")
		if err := os.WriteFile(path, []byte(`{"profiles":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		stateDir := statefile.StateDirectory(path)
		if err := os.Symlink(filepath.Base(stateDir), stateDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

		t.Setenv(ConfigFileEnvironment, path)
		_, err := Load()
		if err == nil {
			t.Fatal("Load() succeeded with symlink loop at state directory")
		}
		desc, ok := DescribeError(err)
		if !ok || desc.Op != OpLoad || desc.Kind != FailureStorageIO || desc.Detail().Reason != ReasonSymlinkLoop {
			t.Fatalf("DescribeError(%v) = (%+v, detail=%+v, ok=%v), want ReasonSymlinkLoop", err, desc, desc.Detail(), ok)
		}
		if got := err.Error(); strings.Contains(got, ".lock") {
			t.Fatalf("Load() error leaked internal lock path: %q", got)
		}
	})
}
