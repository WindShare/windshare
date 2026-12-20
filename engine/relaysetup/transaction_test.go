package relaysetup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func pendingCredential(now time.Time) Snapshot {
	saved := prior()
	saved.seedPairing(expiredPending(now))
	saved.seedPairing(saved.onlyPairing().withPhase(installing{Enrollment: saved.onlyPairing().enrollment(), Credential: credential{ID: "credential", AccessKey: "claimed-key"}}))
	setExpiry(saved.onlyPairing(), now.Add(time.Minute).UnixMilli())
	return saved
}

func TestImportDuringApprovalCannotBeOverwrittenByCheckpointsOrInstallation(t *testing.T) {
	for _, operation := range []Operation{AddProfile, AuthorizeDevice} {
		t.Run(string(operation), func(t *testing.T) {
			settings := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
			store := FileStore{Settings: settings}
			if err := settings.Replace(prior().Config); err != nil {
				t.Fatal(err)
			}
			now := time.Unix(100, 0)
			saved := prior()
			saved.seedPairing(expiredPending(now))
			setExpiry(saved.onlyPairing(), now.Add(time.Minute).UnixMilli())
			saved.onlyPairing().Operation = operation
			if _, err := store.Update(t.Context(), func(current *Snapshot) error {
				current.seedPairing(saved.onlyPairing())
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			imported := relayconfig.Config{FrontURL: "https://new-front.example",
				Profiles:     []relayprofile.Candidate{{PublicURL: "https://only-private.example"}},
				ActiveRelays: []string{"https://only-private.example"}}
			confirmations := 0
			service := New(Dependencies{Store: store, Now: func() time.Time { return now },
				Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/enrollments/claim":
						// A distinct store models a separate CLI importer. The OS lock
						// must be released throughout approval and HTTP calls.
						if err := (relayconfig.FileStore{Path: settings.Path}).Replace(imported); err != nil {
							t.Fatal(err)
						}
						return response(200, map[string]string{"credential_id": "credential", "access_key": "key"})
					case "/api/enrollments/installed":
						confirmations++
						return response(200, map[string]bool{"ok": true})
					case "/api/enrollments/cancel":
						return response(200, map[string]bool{"ok": true})
					default:
						t.Fatalf("unexpected request: %s", req.URL)
						return nil, nil
					}
				})})
			_, err := service.Run(t.Context(), Request{URL: saved.onlyPairing().RelayURL, Operation: operation}, nil)
			if !errors.Is(err, ErrSettingsChanged) || confirmations != 0 {
				t.Fatalf("stale installation was acknowledged: %v, confirmations=%d", err, confirmations)
			}
			current, err := store.Load()
			if err != nil || current.SettingsRevision() != imported.SettingsRevision() ||
				current.onlyPairing() == nil || current.onlyPairing().credential().AccessKey != "key" {
				t.Fatalf("import or cancellation authority was lost: %+v, %v", current, err)
			}
			if err := service.Cancel(t.Context(), saved.onlyPairing().RelayURL); err != nil {
				t.Fatal(err)
			}
			current, err = store.Load()
			if err != nil || current.onlyPairing() != nil || current.SettingsRevision() != imported.SettingsRevision() {
				t.Fatalf("cancellation reverted imported settings: %+v, %v", current, err)
			}
		})
	}
}

func TestProfileCapacityIsCheckedBeforeEnrollmentAndAcknowledgement(t *testing.T) {
	now := time.Unix(100, 0)
	full := prior()
	for i := len(full.Profiles); i < relayconfig.MaximumProfiles; i++ {
		full.Profiles = append(full.Profiles, relayprofile.Candidate{PublicURL: fmt.Sprintf("https://relay-%d.example", i)})
	}
	for _, claimed := range []bool{false, true} {
		t.Run(fmt.Sprint(claimed), func(t *testing.T) {
			saved := clone(full)
			if claimed {
				saved.seedPairing(pendingCredential(now).onlyPairing())
			}
			store := &memoryStore{saved: saved}
			service := New(Dependencies{Store: store, Now: func() time.Time { return now },
				Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/.well-known/windshare" {
						return response(200, map[string]any{"version": 1, "access": "restricted",
							"relay_url": "https://private.example", "console_url": "https://console.example"})
					}
					if req.URL.Path == "/api/enrollments/cancel" {
						return response(200, map[string]bool{"ok": true})
					}
					t.Fatalf("capacity failure contacted enrollment endpoint: %s", req.URL)
					return nil, nil
				})})
			_, err := service.Run(t.Context(), Request{URL: "https://private.example", DeviceName: "Laptop", Operation: AddProfile}, nil)
			if !errors.Is(err, relayconfig.ErrProfileLimitReached) {
				t.Fatal(err)
			}
			// An unclaimed capacity failure is rejected before anything is pending.
			wantCancel := error(nil)
			if !claimed {
				wantCancel = ErrNoPendingSetup
			}
			if err := service.Cancel(t.Context(), "https://private.example"); !errors.Is(err, wantCancel) {
				t.Fatal(err)
			}
			if store.saved.onlyPairing() != nil || len(store.saved.Profiles) != relayconfig.MaximumProfiles {
				t.Fatal("capacity failure could not be abandoned without changing settings")
			}
		})
	}
}

func TestAcknowledgedDiskFailureCanBeCancelledAndCancellationCanResume(t *testing.T) {
	now := time.Unix(100, 0)
	store := &memoryStore{saved: pendingCredential(now), failInstall: true}
	confirmed, cancellationRequests := false, 0
	dependencies := Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/enrollments/installed":
			confirmed = true
			return response(200, map[string]bool{"ok": true})
		case "/api/enrollments/cancel":
			cancellationRequests++
			if !confirmed || store.saved.onlyPairing() != nil || len(store.saved.revocations) != 1 {
				t.Fatal("cancellation lost acknowledgement or durable cancellation fence")
			}
			return response(200, map[string]bool{"ok": true})
		default:
			t.Fatal(req.URL)
			return nil, nil
		}
	})}
	service := New(dependencies)
	if _, err := service.Run(t.Context(), Request{URL: "https://private.example", Operation: AddProfile}, nil); err == nil || !confirmed {
		t.Fatalf("expected acknowledged local failure: %v", err)
	}
	if err := service.Cancel(t.Context(), "https://private.example"); err == nil {
		t.Fatal("expected failure to clear cancellation on disk")
	}
	store.failInstall = false
	// Restarting resumes cancellation instead of accidentally installing the key.
	if _, err := New(dependencies).Run(t.Context(), Request{URL: "https://private.example", Operation: AddProfile}, nil); !errors.Is(err, ErrSetupSuperseded) {
		t.Fatal(err)
	}
	if cancellationRequests != 2 || store.saved.onlyPairing() != nil || len(store.saved.revocations) != 0 || !slices.Equal(store.saved.Profiles, prior().Profiles) {
		t.Fatal("abandoned installation changed settings or remained blocking")
	}
}

func TestAnotherServiceCancelsWhileAcknowledgementIsInFlight(t *testing.T) {
	store := &memoryStore{saved: pendingCredential(time.Unix(100, 0))}
	var dependencies Dependencies
	dependencies.Store = store
	dependencies.Network.client = fakeHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/enrollments/installed" {
			if err := New(dependencies).Cancel(t.Context(), "https://private.example"); err != nil {
				t.Fatal(err)
			}
		}
		return response(200, map[string]bool{"ok": true})
	})
	_, err := New(dependencies).Run(context.Background(), Request{URL: "https://private.example", Operation: AddProfile}, nil)
	if !errors.Is(err, ErrSetupSuperseded) || store.saved.onlyPairing() != nil || !slices.Equal(store.saved.Profiles, prior().Profiles) {
		t.Fatalf("late acknowledgement resurrected cancelled installation: %v", err)
	}
	if errors.Is(err, ErrRevocationPending) || setupRecovery(t, err).Action != RecoveryRestart {
		t.Fatalf("completed revocation still requires cleanup: %v", err)
	}
}

func TestSupersededInstallationRetainsRevocationReceipt(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		offline      bool
		otherPairing bool
	}{
		{name: "late acknowledgement"},
		{name: "offline retry", offline: true},
		{name: "another relay pairing", otherPairing: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			store := &memoryStore{saved: pendingCredential(now)}
			original := store.saved.onlyPairing()
			offline := errors.New("offline")
			canceller := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return nil, offline
			})})
			confirm := fakeHTTP(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/api/enrollments/installed" {
					t.Fatalf("unexpected request: %s", req.URL)
				}
				if err := canceller.Cancel(t.Context(), original.RelayURL); !errors.Is(err, ErrRevocationPending) {
					t.Fatal(err)
				}
				if scenario.otherPairing {
					other := expiredPending(now)
					other.OperationID, other.RelayURL = "second", "https://other.example"
					other.ApprovedConsoleOrigin = other.ConsoleURL
					setExpiry(other, now.Add(time.Minute).UnixMilli())
					store.saved.seedPairing(other)
				}
				if scenario.offline {
					return nil, offline
				}
				return response(http.StatusOK, struct{}{})
			})
			installer := New(Dependencies{
				Store: store, Network: Network{client: confirm},
				Wait: func(context.Context, time.Duration) error { return nil },
			})

			_, err := installer.Run(t.Context(), Request{URL: original.RelayURL, Operation: AddProfile}, nil)
			want := Recovery{Action: RecoveryRevoke, PairingReceipt: PairingReceipt{OperationID: original.OperationID}, RelayURL: original.RelayURL}
			if got := setupRecovery(t, err); got != want {
				t.Fatalf("recovery = %+v, want %+v", got, want)
			}
			if !errors.Is(err, ErrRevocationPending) || !errors.Is(err, ErrSetupSuperseded) {
				t.Fatalf("expected superseded setup with pending revocation, got %v", err)
			}
			if err.Error() != ErrRevocationPending.Error() {
				t.Fatalf("ambiguous cancellation outcome: %v", err)
			}
		})
	}
}

func TestSettingsChangedDuringAcknowledgementCannotPublishOldIntent(t *testing.T) {
	store := &memoryStore{saved: pendingCredential(time.Unix(100, 0))}
	imported := prior()
	imported.Profiles = append(imported.Profiles, store.saved.onlyPairing().profile("new-key"))
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/enrollments/installed" {
			store.saved.Profiles = imported.Profiles
		}
		return response(200, map[string]bool{"ok": true})
	})})
	_, err := service.Run(t.Context(), Request{URL: "https://private.example", Operation: AddProfile}, nil)
	if !errors.Is(err, ErrSettingsChanged) || store.saved.SettingsRevision() != imported.SettingsRevision() {
		t.Fatalf("acknowledgement bypassed the settings conflict: %v", err)
	}
	if recovery := setupRecovery(t, err); recovery.Action != RecoveryCancel {
		t.Fatalf("a conflicting pending setup needs cancellation: %+v", recovery)
	}
	if err := service.Cancel(t.Context(), "https://private.example"); err != nil || store.saved.onlyPairing() != nil {
		t.Fatalf("acknowledged conflict could not be abandoned: %v", err)
	}
}

func TestExpiryAfterClaimClearsTheCurrentCheckpoint(t *testing.T) {
	now := time.Unix(100, 0)
	saved := prior()
	saved.seedPairing(expiredPending(now))
	setExpiry(saved.onlyPairing(), now.Add(time.Minute).UnixMilli())
	store := &memoryStore{saved: saved}
	service := New(Dependencies{Store: store, Now: func() time.Time { return now },
		Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/enrollments/claim" {
				return response(200, map[string]string{"credential_id": "credential", "access_key": "key"})
			}
			return response(410, map[string]string{"error": "expired_token"})
		})})
	_, err := service.Run(t.Context(), Request{URL: "https://private.example", Operation: AddProfile}, nil)
	if !errors.Is(err, ErrExpired) || errors.Is(err, ErrSetupSuperseded) || store.saved.onlyPairing() != nil {
		t.Fatalf("expiry tried to clear a stale approval checkpoint: %v", err)
	}
}
