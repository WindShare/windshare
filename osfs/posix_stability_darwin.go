//go:build darwin

package osfs

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

func classifyPlatformPOSIXCloudPlaceholder(info fs.FileInfo) (bool, sourceEntryAudit) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && isDarwinDatalessFlags(stat.Flags) {
		return true, sourceEntryAudit{bsdFlags: stat.Flags}
	}
	// Legacy iCloud Drive (bird) placeholders are regular stub files named `.name.icloud`,
	// never real directories.
	if info.Mode().IsRegular() && isDarwinICloudStubName(info.Name()) {
		return true, sourceEntryAudit{icloudStub: true}
	}
	return false, sourceEntryAudit{}
}

func platformMutationToken(file *os.File) (posixMutationToken, error) {
	information, err := file.Stat()
	if err != nil {
		return posixMutationToken{}, err
	}
	stat, ok := information.Sys().(*syscall.Stat_t)
	if !ok {
		return posixMutationToken{}, errors.New("file info does not expose syscall.Stat_t on Darwin")
	}
	return posixMutationToken{
		device: uint64(stat.Dev), inode: stat.Ino, size: stat.Size,
		modifiedSec: stat.Mtimespec.Sec, modifiedNS: stat.Mtimespec.Nsec,
		changedSec: stat.Ctimespec.Sec, changedNS: stat.Ctimespec.Nsec,
	}, nil
}
