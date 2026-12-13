//go:build linux

package output

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestStablePublicationFilesystemAllowlist(t *testing.T) {
	for _, magic := range []uint32{
		unix.EXT4_SUPER_MAGIC,
		unix.XFS_SUPER_MAGIC,
		unix.BTRFS_SUPER_MAGIC,
		unix.F2FS_SUPER_MAGIC,
		unix.BCACHEFS_SUPER_MAGIC,
		unix.TMPFS_MAGIC,
		unix.OVERLAYFS_SUPER_MAGIC,
		linuxZFSSuperMagic,
	} {
		if !stablePublicationFilesystem(magic) {
			t.Fatalf("expected magic 0x%x to be allowlisted", magic)
		}
	}
	for _, magic := range []uint32{
		0,
		unix.MSDOS_SUPER_MAGIC,
		unix.EXFAT_SUPER_MAGIC,
		unix.FUSE_SUPER_MAGIC,
		unix.CIFS_SUPER_MAGIC,
		unix.SMB2_SUPER_MAGIC,
		unix.NFS_SUPER_MAGIC,
	} {
		if stablePublicationFilesystem(magic) {
			t.Fatalf("expected magic 0x%x to be rejected", magic)
		}
	}
}
