//go:build windows

package relayconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/windshare/windshare/engine/relayprofile"
	"golang.org/x/sys/windows"
)

func TestWindowsReplacementKeepsOwnerOnlyAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(ConfigFileEnvironment, path)
	for range 2 {
		if err := Replace(Config{Profiles: []relayprofile.Candidate{{PublicURL: "https://relay.example", AccessKey: "private-token"}}}); err != nil {
			t.Fatal(err)
		}
		descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		control, _, err := descriptor.Control()
		if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
			t.Fatal("credential file inherits access:", err)
		}
		owner, _, err := descriptor.Owner()
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := descriptor.DACL()
		if err != nil || acl == nil || acl.AceCount != 1 {
			t.Fatal("credential file has unexpected access grants:", err)
		}
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, 0, &ace); err != nil {
			t.Fatal(err)
		}
		aceSID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !aceSID.Equals(owner) {
			t.Fatal("credential file grants access to a principal other than its owner")
		}
	}
}

func TestWindowsFailedReplacementPreservesPreviousConfiguration(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	t.Setenv(ConfigFileEnvironment, path)
	if err := Replace(emptyConfig()); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(path+".state", "settings-import")
	previousID, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	before := []byte("previous bytes")
	if err := os.WriteFile(path, before, privateFileMode); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// Deny deletion while permitting reads so the final rename, rather than
	// validation or staging, fails with the old configuration still readable.
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	saveErr := Replace(Config{Profiles: []relayprofile.Candidate{{PublicURL: "https://replacement.example"}}})
	if saveErr == nil {
		t.Fatal("replacement of a locked destination succeeded")
	}
	if desc, ok := DescribeError(saveErr); !ok || desc.Op != OpSave || !strings.Contains(saveErr.Error(), "rename ") {
		t.Fatalf("locked Windows replacement lost structured save diagnostic: desc=%+v ok=%v err=%q", desc, ok, saveErr.Error())
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatal("failed commit changed the prior configuration:", err)
	}
	if id, err := os.ReadFile(marker); err != nil || string(id) != string(previousID) {
		t.Fatal("failed import invalidated pending installation", err)
	}
	assertNoStagedConfig(t, path)
}

func TestWindowsLoadInvalidPathDoesNotExposeLockOrCommitPath(t *testing.T) {
	badPath := filepath.Join(t.TempDir(), "bad|config.json")
	t.Setenv(ConfigFileEnvironment, badPath)
	_, err := Load()
	if err == nil {
		t.Fatal("Load() succeeded for invalid Windows filename")
	}
	desc, ok := DescribeError(err)
	if !ok || desc.Op != OpLoad || desc.Kind != FailureStorageIO || desc.Origin != OriginEnvironment || desc.Detail().Reason != ReasonInvalidPath {
		t.Fatalf("DescribeError(%v) = (%+v, detail=%+v, ok=%v), want OpLoad ReasonInvalidPath", err, desc, desc.Detail(), ok)
	}
	if desc.TargetPath() != badPath || desc.UserPath() != badPath {
		t.Fatalf("paths = target:%q user:%q, want %q", desc.TargetPath(), desc.UserPath(), badPath)
	}
	if got := err.Error(); strings.Contains(got, ".lock") || strings.Contains(got, "commit.json") {
		t.Fatalf("Load() error exposed internal sidecar path: %q", got)
	}
}
