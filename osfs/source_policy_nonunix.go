//go:build !unix && !windows

package osfs

import "os"

// probeDirectoryTraversal is a no-op on non-Unix, non-Windows platforms
// (for example js/wasm and wasip1), which do not provide unix.Fstatat.
// Those platforms keep the previous catalog-scan behavior.
func probeDirectoryTraversal(*os.File) error { return nil }
