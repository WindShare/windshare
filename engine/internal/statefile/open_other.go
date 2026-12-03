//go:build !unix

package statefile

import (
	"io/fs"
	"os"
)

// OpenRegular opens an existing regular file for reading, failing closed if
// handle inspection fails or the target is not a regular file.
func OpenRegular(path string) (*os.File, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, &fs.PathError{Op: "read", Path: path, Err: ErrNotRegularFile}
	}
	return file, nil
}
