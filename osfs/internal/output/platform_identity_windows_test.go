//go:build windows

package output

import "testing"

func TestStablePublicationFilesystemAllowlist(t *testing.T) {
	for _, fsName := range []string{"NTFS", "ntfs", "ReFS", "REFS"} {
		if !stablePublicationFilesystem(fsName) {
			t.Fatalf("expected %q to be allowlisted", fsName)
		}
	}
	for _, fsName := range []string{"", "FAT32", "exFAT", "FAT", "SMB", "WebDAV", "WinFsp"} {
		if stablePublicationFilesystem(fsName) {
			t.Fatalf("expected %q to be rejected", fsName)
		}
	}
}
