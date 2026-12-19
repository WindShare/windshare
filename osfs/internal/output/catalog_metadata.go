package output

import (
	"os"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func setFileModifiedTimeCatalog(f *os.File, modified catalog.ModifiedTime) error {
	if !modified.Present() {
		return nil
	}
	return containerfs.SetFileModifiedTime(f, time.Unix(modified.Seconds(), int64(modified.Nanoseconds())))
}

func setDirModifiedTimeCatalog(d *containerfs.Dir, modified catalog.ModifiedTime) error {
	if !modified.Present() {
		return nil
	}
	return containerfs.SetDirModifiedTime(d, time.Unix(modified.Seconds(), int64(modified.Nanoseconds())))
}

func fileMetadataMatches(f *os.File, size uint64, modified catalog.ModifiedTime) (bool, error) {
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || uint64(info.Size()) != size {
		return false, nil
	}
	return !modified.Present() || info.ModTime().Equal(time.Unix(modified.Seconds(), int64(modified.Nanoseconds()))), nil
}
