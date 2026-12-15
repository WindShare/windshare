//go:build linux

package containerfs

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

func TestLinuxPublicationIdentityRequiresInodeAndBirthTime(t *testing.T) {
	var fsid unix.Fsid
	st := unix.Statx_t{Mask: unix.STATX_INO | unix.STATX_BTIME, Ino: 42}
	st.Btime = unix.StatxTimestamp{Sec: 10, Nsec: 100}
	first := linuxPublicationIdentity(fsid, &st)
	if !first.Valid() {
		t.Fatal("missing identity with both statx fields available")
	}
	st.Btime.Nsec++
	if next := linuxPublicationIdentity(fsid, &st); !next.Valid() || next == first {
		t.Fatal("recycled inode retained its previous identity")
	}
	for _, field := range []uint32{unix.STATX_INO, unix.STATX_BTIME} {
		incomplete := st
		incomplete.Mask &^= field
		if id := linuxPublicationIdentity(fsid, &incomplete); id != "" {
			t.Fatalf("statx without field %#x produced %q", field, id)
		}
	}
	st.Ino = 0
	if id := linuxPublicationIdentity(fsid, &st); id != "" {
		t.Fatalf("zero inode produced %q", id)
	}
}
