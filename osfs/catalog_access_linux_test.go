//go:build linux

package osfs

import (
	"errors"
	"io/fs"
	"syscall"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestClassifyLinuxRemoteIOTransientDirectoryScanError(t *testing.T) {
	err := classifyDirectoryScanError(&fs.PathError{Op: "readdir", Path: "sub", Err: syscall.EREMOTEIO})
	if errors.Is(err, catalog.ErrDirectoryStale) {
		t.Fatalf("EREMOTEIO misclassified as stale: %v", err)
	}
	failure := runDirectoryScanErrorThroughStore(t, err)
	if failure.Kind != catalog.FailureKindTransientIO || !failure.Transient {
		t.Fatalf("EREMOTEIO failure = %+v, want retryable FailureKindTransientIO", failure)
	}
}
