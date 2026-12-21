//go:build !windows

package statefile

import (
	"context"
	"os"
)

func createPrivateFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, privateFileMode)
}

func replaceFile(_ context.Context, source, destination string) error {
	return os.Rename(source, destination)
}

func replaceFileOnce(ctx context.Context, source, destination string) error {
	return replaceFile(ctx, source, destination)
}
