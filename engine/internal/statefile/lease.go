package statefile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

var ErrLeased = errors.New("resource is already in use")

func leasePath(settings, name string) (string, error) {
	if !filepath.IsLocal(name) || filepath.Base(name) != name {
		return "", os.ErrInvalid
	}
	return filepath.Join(StateDirectory(settings), "lease-"+name), nil
}

// WithLease excludes adoption of one resource during an external operation.
// The settings lock covers only opening and unlinking the shared inode. The
// OS releases the lease on process exit, even if a stale file survives.
func WithLease(ctx context.Context, settings, name string, action func() error) error {
	path, err := leasePath(settings, name)
	if err != nil {
		return err
	}
	var lease *os.File
	err = WithLock(ctx, settings, func() error {
		if err := ensureDirectory(filepath.Dir(path)); err != nil {
			return err
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, privateFileMode)
		if err != nil {
			return err
		}
		locked, err := tryConfigurationLock(file)
		if !locked {
			_ = file.Close()
			if err != nil {
				return err
			}
			return ErrLeased
		}
		lease = file
		return nil
	})
	if err != nil {
		return err
	}
	defer func() {
		// Even when the operation timed out, never leak an active lease.
		if err := WithLock(ctx, settings, func() error {
			_ = lease.Close()
			return os.Remove(path)
		}); err != nil {
			_ = lease.Close()
		}
	}()
	return action()
}

// CheckLease must run under the settings write lock. An orphaned file
// left by a crash carries no authority to block future imports.
func (tx *Transaction) CheckLease(name string) error {
	path, err := leasePath(tx.path, name)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_RDWR, privateFileMode)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	locked, err := tryConfigurationLock(file)
	_ = file.Close()
	if err != nil {
		return err
	}
	if !locked {
		return ErrLeased
	}
	return os.Remove(path)
}
