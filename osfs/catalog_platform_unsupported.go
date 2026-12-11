//go:build !windows && !linux && !darwin

package osfs

import (
	"io/fs"
	"os"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
)

func catalogModifiedTime(information fs.FileInfo) (catalog.ModifiedTime, error) {
	return portableCatalogModifiedTime(information)
}

func platformCatalogBaseline(*os.File) (catalog.SourceIdentity, catalog.VersionCandidate, error) {
	return catalog.SourceIdentity{}, catalog.VersionCandidate{}, content.ErrUnsupportedStability
}

func newPlatformRootedRevisionSource([]*os.Root, diagnostics.Sink) (*RootedRevisionSource, error) {
	return nil, content.ErrUnsupportedStability
}

// probeDirectoryTraversal is a no-op on platforms outside windows/linux/darwin,
// where catalog stability itself is unsupported.
func probeDirectoryTraversal(*os.File) error { return nil }

func classifyPlatformPOSIXCloudPlaceholder(fs.FileInfo) (bool, sourceEntryAudit) {
	return false, sourceEntryAudit{}
}
