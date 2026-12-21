package relaysetup

import (
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayconfig"
	"golang.org/x/sys/windows"
)

func TestWindowsManualReplacementFollowsSettingsPublication(t *testing.T) {
	for _, lock := range []string{"settings", "installation"} {
		t.Run(lock, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.json")
			store := FileStore{Settings: relayconfig.FileStore{Path: path}}
			if err := store.Settings.Replace(prior().Config); err != nil {
				t.Fatal(err)
			}
			pending := pendingCredential(time.Now()).onlyInstallation()
			_, err := store.Update(t.Context(), func(s *Snapshot) error {
				s.seedInstallation(pending)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					t.Fatal("premature revocation", req.Method)
				}
				return nil, errors.New("offline")
			})})
			input := Request{URL: pending.RelayURL, Operation: AddProfile, AccessKey: "new-manual"}
			input.Installation = replacementOffer(t, service, input)
			locked := path
			if lock == "installation" {
				locked = filepath.Join(statefile.StateDirectory(path), recordName(pending.OperationID))
			}
			name, err := windows.UTF16PtrFromString(locked)
			if err != nil {
				t.Fatal(err)
			}
			handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
			if err != nil {
				t.Fatal(err)
			}
			result, saveErr := func() (Result, error) {
				defer windows.CloseHandle(handle)
				return service.Run(t.Context(), input, nil)
			}()
			offer, offered := errors.AsType[*InterruptedInstallation](saveErr)
			loaded, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			_, revoking := loaded.revocationFor(pending.RelayURL)
			if lock == "settings" {
				if !offered || offer.Attempt != input.Installation.Attempt || !pending.owns(loaded.onlyInstallation()) ||
					revoking || loaded.SettingsRevision() != prior().SettingsRevision() {
					t.Fatalf("failed replacement must keep the original claim after recovery: %v", saveErr)
				}
				return
			}
			if saveErr != nil || result.Revocations != RevocationDeferred || loaded.HasPendingInstallation(input.URL) || !revoking {
				t.Fatalf("published replacement must not offer the old claim: %v", saveErr)
			}
			for _, profile := range loaded.Profiles {
				if profile.PublicURL == input.URL && profile.AccessKey == input.AccessKey {
					return
				}
			}
			t.Fatal("manual key was not installed")
		})
	}
}
