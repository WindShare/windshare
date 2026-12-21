package relaysetup

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestImportAdoptsClaimedKeyWithoutRevokingIt(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		t.Fatal("revoked an imported credential", r.URL)
		return nil, nil
	})})
	imported := prior().Config
	imported.Profiles = append(imported.Profiles, p.profile(p.Credential))
	if err := store.Settings.Replace(imported); err != nil {
		t.Fatal(err)
	}
	if err := service.Cancel(t.Context(), p.RelayURL); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Load()
	if err != nil || len(saved.revocations) != 0 || saved.onlyInstallation() != nil || saved.SettingsRevision() != imported.SettingsRevision() {
		t.Fatal("stale pairing still owns a configured credential", err)
	}
}

func TestImportDuringKeyDiscoveryFencesRetirement(t *testing.T) {
	for _, scenario := range []string{"second import", "new operation", "invalid key", "claimed key"} {
		t.Run(scenario, func(t *testing.T) {
			store := &memoryStore{saved: pendingCredential(time.Unix(100, 0))}
			store.saved.importID = "first"
			p := store.saved.onlyInstallation()
			request := Request{URL: p.RelayURL, Operation: AddProfile, AccessKey: "manual"}
			switch scenario {
			case "invalid key":
				request.AccessKey = "invalid key"
			case "claimed key":
				request.AccessKey = p.Credential.AccessKey
			}
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatal(r.URL)
				}
				switch scenario {
				case "second import":
					store.saved.importID = "second"
				case "new operation":
					replacement := *p
					replacement.OperationID = "other"
					store.saved.seedInstallation(&replacement)
				}
				return nil, errors.New("offline")
			})})
			_, err := service.Run(t.Context(), request, nil)
			if err == nil || store.saved.onlyInstallation() == nil || len(store.saved.revocations) != 0 || store.saved.SettingsRevision() != prior().SettingsRevision() {
				t.Fatal("failed or superseded import consumed the pairing", err)
			}
		})
	}
}
