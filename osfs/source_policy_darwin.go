//go:build darwin

package osfs

import (
	"errors"
	"io/fs"
	"os"
	"runtime"
	"syscall"

	"github.com/windshare/windshare/core/catalog"
	"golang.org/x/sys/unix"
)

const iCloudItemNameAttribute = "com.apple.icloud.itemName"

func darwinFlags(info fs.FileInfo) uint32 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return stat.Flags
	}
	return 0
}

func inspectPOSIXPath(info fs.FileInfo, name string, open posixOpenFile) (sourceEntryKind, sourceEntryAudit, error) {
	return classifyDarwinSource(posixEntryKind(info.Mode()), info.Name(), darwinFlags(info), func() (darwinCloudMetadata, error) {
		// Keep relative lookups inside their os.Root. A replacement between Lstat and
		// this metadata-only open must not lend its iCloud state to the original file.
		file, err := open(name, unix.O_EVTONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return darwinCloudMetadata{}, err
		}
		defer file.Close()
		current, err := file.Stat()
		if err != nil {
			return darwinCloudMetadata{}, err
		}
		if !os.SameFile(info, current) {
			return darwinCloudMetadata{}, catalog.ErrDirectoryStale
		}
		return readDarwinCloudMetadata(file, darwinFlags(current))
	})
}

func inspectPOSIXHandle(info fs.FileInfo, file *os.File) (sourceEntryKind, sourceEntryAudit, error) {
	return classifyDarwinSource(posixEntryKind(info.Mode()), info.Name(), darwinFlags(info), func() (darwinCloudMetadata, error) {
		return readDarwinCloudMetadata(file, darwinFlags(info))
	})
}

func readDarwinCloudMetadata(file *os.File, flags uint32) (darwinCloudMetadata, error) {
	if isDarwinDatalessFlags(flags) {
		return darwinCloudMetadata{flags: flags}, nil
	}
	// Legacy iCloud stubs carry the original name in an extended attribute.
	// Query its size only, without reading either the name or the file contents.
	size, err := unix.Fgetxattr(int(file.Fd()), iCloudItemNameAttribute, nil)
	runtime.KeepAlive(file)
	if errors.Is(err, unix.ENOATTR) || errors.Is(err, unix.ENOTSUP) {
		return darwinCloudMetadata{}, nil
	}
	if err != nil {
		return darwinCloudMetadata{}, os.NewSyscallError("fgetxattr "+iCloudItemNameAttribute, err)
	}
	return darwinCloudMetadata{hasItemName: size > 0}, nil
}
