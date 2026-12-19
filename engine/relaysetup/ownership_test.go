package relaysetup

import (
	"errors"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestFirstDialCannotDiscardAdoptedEnrollment(t *testing.T) {
	const relay = "https://relay.example"
	store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
	request := Request{URL: relay, Operation: AddProfile, DeviceName: "Desktop"}
	lost := errors.New("response lost")
	first := errors.New("dial failed")
	var operation string
	attempts := 0
	client := fakeHTTP(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: relay})
		}
		attempts++
		before, err := store.Load()
		if err != nil || before.Pending == nil {
			t.Fatal("missing initial checkpoint", err)
		}
		operation = before.Pending.OperationID
		httptrace.ContextClientTrace(r.Context()).GetConn("relay.example:443")
		// A second process gets the same operation while the first is connecting.
		second := New(Dependencies{Store: store, HTTP: fakeHTTP(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/enrollments" {
				t.Fatal(req.URL)
			}
			attempts++
			return nil, lost
		})})
		if _, err := second.Run(t.Context(), request, nil); !errors.Is(err, lost) {
			t.Fatal(err)
		}
		return nil, first
	})
	_, err := New(Dependencies{Store: store, HTTP: client}).Run(t.Context(), request, nil)
	if !errors.Is(err, first) || errors.Is(err, ErrSetupSuperseded) || setupRecovery(t, err).Action != RecoveryContinue {
		t.Fatal("shared request should remain resumable", err)
	}
	saved, err := store.Load()
	if err != nil || attempts != 2 || saved.Pending == nil || saved.Pending.OperationID != operation {
		t.Fatal("lost shared receipt", err)
	}
	if phase, ok := saved.Pending.phase.(requesting); !ok || !phase.RetryStarted {
		t.Fatal("retry was not recorded on the pending request")
	}
}

func TestLocalConsoleConsentFollowsInstalledMount(t *testing.T) {
	now := time.Unix(100, 0)
	saved := pendingCredential(now)
	pending := saved.Pending
	pending.RelayURL = "https://relay.example/a"
	pending.ApprovedConsoleOrigin = pending.ConsoleURL
	store := setupFile(t, pending)
	deps := Dependencies{Store: store, PublicHTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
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
				err = store.Settings.Save(config)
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
