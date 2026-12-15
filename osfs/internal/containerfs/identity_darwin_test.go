//go:build darwin

package containerfs

import "testing"

func TestStablePublicationFilesystemAllowlist(t *testing.T) {
	for _, fsName := range []string{"apfs", "hfs"} {
		if !stablePublicationFilesystem(fsName) {
			t.Fatalf("expected %q to be allowlisted", fsName)
		}
	}
	for _, fsName := range []string{"", "msdos", "exfat", "smbfs", "nfs", "macfuse", "fusefs", "ntfs"} {
		if stablePublicationFilesystem(fsName) {
			t.Fatalf("expected %q to be rejected", fsName)
		}
	}
}
