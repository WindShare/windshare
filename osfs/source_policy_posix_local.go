//go:build !windows && !darwin

package osfs

import (
	"io/fs"
	"os"
)

func inspectPOSIXPath(info fs.FileInfo, _ string, _ posixOpenFile) (sourceEntryKind, sourceEntryAudit, error) {
	return posixEntryKind(info.Mode()), sourceEntryAudit{}, nil
}

func inspectPOSIXHandle(info fs.FileInfo, _ *os.File) (sourceEntryKind, sourceEntryAudit, error) {
	return posixEntryKind(info.Mode()), sourceEntryAudit{}, nil
}
