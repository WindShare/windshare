package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func unchangedAfterResume(before, after *installationRecord) bool {
	if before == nil || after == nil || after.Generation != before.Generation+1 {
		return false
	}
	expected := *before
	expected.Generation++
	return reflect.DeepEqual(&expected, after)
}

func TestLocalConsoleConsentFollowsInstalledMount(t *testing.T) {
	now := time.Unix(100, 0)
	saved := pendingCredential(now)
	pending := saved.onlyInstallation()
	pending.RelayURL = "https://relay.example/a"
	pending.ApprovedConsoleOrigin = pending.ConsoleURL
	store := setupFile(t, pending)
	deps := Dependencies{Store: store, Network: publicTestNetwork(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/enrollments/installed" {
			t.Fatal(r.URL)
		}
		return response(200, struct{}{})
	})}
	if _, err := New(deps).Run(t.Context(), Request{Operation: AuthorizeDevice, URL: pending.RelayURL}, nil); err != nil {
		t.Fatal(err)
	}
	assertRemembered := func(want bool) {
		t.Helper()
		snapshot, err := store.Load()
		if err != nil || snapshot.ConsoleApprovals.Allows("https://relay.example/b", pending.ConsoleURL) || snapshot.ConsoleApprovals.Allows(pending.RelayURL, pending.ConsoleURL) != want {
			t.Fatalf("remembered %t: %v", want, err)
		}
	}
	assertRemembered(true)
	update := func(target string) {
		t.Helper()
		if _, err := store.Settings.Update(t.Context(), func(c *relayconfig.Config) error {
			c.Profiles[len(c.Profiles)-1].ConsoleURL = target
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	update("https://PRIVATE.example:443/new")
	assertRemembered(true)
	update("https://private.example:8443")
	assertRemembered(false)
	update(pending.ConsoleURL)
	assertRemembered(false)
}

func TestRestoringProfileAfterExternalRemovalDoesNotReviveConsent(t *testing.T) {
	profile := relayprofile.Candidate{PublicURL: "https://relay.example", ConsoleURL: "https://console.example", AccessKey: "key", Role: relayprofile.Owner}
	config := relayconfig.Config{Profiles: []relayprofile.Candidate{profile}}
	for _, restore := range []string{"setup", "import"} {
		t.Run(restore, func(t *testing.T) {
			store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
			if _, err := store.Update(t.Context(), func(s *Snapshot) error {
				s.Config = config
				s.ConsoleApprovals = s.ConsoleApprovals.With(profile.PublicURL, profile.ConsoleURL)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(store.Settings.Path); err != nil {
				t.Fatal(err)
			}
			var err error
			if restore == "import" {
				err = store.Settings.Replace(config)
			} else {
				_, err = store.Update(t.Context(), func(s *Snapshot) error {
					s.Config = config
					return nil
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			if next, err := store.Load(); err != nil || next.ConsoleApprovals.Allows(profile.PublicURL, profile.ConsoleURL) {
				t.Fatal("restored profile inherited stale consent", err)
			}
		})
	}
}

func TestIndependentInstallationsResumeAgainstLatestSettings(t *testing.T) {
	now := time.Unix(1700000000, 0)
	first := pendingCredential(now).onlyInstallation()
	store := setupFile(t, first)
	const second = "https://second.example"
	const frontend = "https://new-front.example"
	paused := errors.New("pause")
	var installs []string
	deps := Dependencies{Store: store, Now: func() time.Time { return now }, Wait: func(context.Context, time.Duration) error { return paused },
		Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/.well-known/windshare":
				if r.URL.Host != "second.example" {
					t.Fatal("restarted discovery", r.URL)
				}
				return response(200, discovery{Version: 1, RelayURL: second, ConsoleURL: second, Access: "restricted"})
			case "/api/enrollments":
				return response(200, enrollmentResponse{ID: "b", UserCode: "ABCD", VerificationURL: second + "/approve", ExpiresAt: now.Add(time.Minute).UnixMilli(), IntervalMS: 1000})
			case "/api/enrollments/claim":
				return response(200, credentialResponse{ID: "b", AccessKey: "key-b"})
			case "/api/enrollments/installed":
				installs = append(installs, r.URL.Host)
				if len(installs) == 1 {
					return response(503, struct{}{})
				}
				return response(200, struct{}{})
			default:
				t.Fatal("unrelated cleanup", r.URL)
				return nil, nil
			}
		})}
	b := Request{URL: second, Operation: AddProfile, DeviceName: "Laptop"}
	if _, err := New(deps).Run(t.Context(), b, nil); !errors.Is(err, paused) {
		t.Fatal("second installation did not pause independently", err)
	}
	saved, err := store.Load()
	if err != nil || len(saved.installations) != 2 || saved.installationFor(second) == nil || saved.installationFor(first.RelayURL) == nil {
		t.Fatal("lost a pairing", err)
	}
	if _, err := New(deps).Run(t.Context(), b, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Settings.Update(t.Context(), func(settings *relayconfig.Config) error {
		settings.FrontURL = frontend
		return settings.SetEnabled(second, false)
	}); err != nil {
		t.Fatal(err)
	}
	// An installed server-side receipt can outlive the browser deadline.
	now = now.Add(time.Hour)
	result, err := New(deps).Run(t.Context(), Request{URL: "wss://PRIVATE.example:443/", Operation: AuthorizeDevice}, nil)
	if err != nil || result.CredentialID != first.Credential.ID || !slices.Equal(installs, []string{"second.example", "second.example", "private.example"}) {
		t.Fatal("original installation did not resume", installs, err)
	}
	final, err := store.Load()
	if err != nil || len(final.installations) != 0 || len(final.Profiles) != 3 || final.Profiles[1].AccessKey != "key-b" || final.Profiles[2].AccessKey != first.Credential.AccessKey ||
		final.FrontURL != frontend || slices.Contains(final.SelectionOrder, second) {
		t.Fatal("resume displaced another configuration change", err)
	}
}
