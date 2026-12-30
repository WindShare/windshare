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
	approval := approvalFixture(now)
	saved.seedInstallation(&installationRecord{installTarget: approval.installTarget, EnrollmentID: approval.Enrollment.ID, Credential: credential{ID: "credential", AccessKey: "claimed-key"}})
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
			imported := relayconfig.Config{FrontURL: "https://new-front.example",
				Profiles:       []relayprofile.Candidate{{PublicURL: "https://only-private.example"}},
				SelectionOrder: []string{"https://only-private.example"}}
			confirmations := 0
			service := New(Dependencies{Store: store, Now: func() time.Time { return now },
				Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/.well-known/windshare":
						return response(200, discovery{Version: 1, Access: "restricted", RelayURL: "https://private.example", ConsoleURL: "https://private.example"})
					case "/api/enrollments":
						return enrollmentReply("https://private.example", now)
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
			_, err := service.Run(t.Context(), Request{URL: "https://private.example", Operation: operation, DeviceName: "Laptop"}, nil)
			if !errors.Is(err, ErrSettingsChanged) || confirmations != 0 {
				t.Fatalf("stale installation was acknowledged: %v, confirmations=%d", err, confirmations)
			}
			current, err := store.Load()
			if err != nil || current.SettingsRevision() != imported.SettingsRevision() ||
				current.onlyInstallation() != nil {
				t.Fatal("import was overwritten or stale approval persisted", err)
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
				saved.seedInstallation(pendingCredential(now).onlyInstallation())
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
			if store.saved.onlyInstallation() != nil || len(store.saved.Profiles) != relayconfig.MaximumProfiles {
				t.Fatal("capacity failure could not be abandoned without changing settings")
			}
		})
	}
}

func TestClaimSurvivesLosingTheLastProfileSlotDuringApproval(t *testing.T) {
	const relay = "https://private.example"
	const other = "https://last.example"
	store := &memoryStore{saved: prior()}
	for i := len(store.saved.Profiles); i < relayconfig.MaximumProfiles-1; i++ {
		store.saved.Profiles = append(store.saved.Profiles, relayprofile.Candidate{PublicURL: fmt.Sprintf("https://relay-%d.example", i)})
	}
	var claims, activations int
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/.well-known/windshare":
			return response(200, discovery{Version: 1, RelayURL: relay, ConsoleURL: relay, Access: "restricted"})
		case "/api/enrollments":
			return enrollmentReply(relay, time.Now())
		case "/api/enrollments/claim":
			claims++
			next, err := store.saved.ReplaceIdentity(relayprofile.Candidate{PublicURL: other})
			if err != nil {
				t.Fatal(err)
			}
			store.saved.Config = next
			return response(200, credentialResponse{ID: "approved", AccessKey: "issued-key"})
		case "/api/enrollments/installed":
			activations++
			return response(200, struct{}{})
		}
		t.Fatal(r.URL)
		return nil, nil
	})})
	input := Request{Operation: AddProfile, URL: relay, DeviceName: "Laptop"}
	_, err := service.Run(t.Context(), input, nil)
	offer, ok := errors.AsType[*InterruptedInstallation](err)
	if !errors.Is(err, relayconfig.ErrProfileLimitReached) || !ok || offer.Options != CanResume ||
		!store.saved.HasPendingInstallation(relay) || activations != 0 || store.saved.ProfileNumber(other) == 0 {
		t.Fatal("full settings must keep the claim without activating it", err)
	}
	if err := store.saved.RemoveRelay(other); err != nil {
		t.Fatal(err)
	}
	result, err := service.Run(t.Context(), input, nil)
	if err != nil || claims != 1 || activations != 1 || result.CredentialID != "approved" || store.saved.HasPendingInstallation(relay) {
		t.Fatalf("resume after freeing a slot: claims=%d activations=%d err=%v", claims, activations, err)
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
			if !confirmed || store.saved.onlyInstallation() != nil || len(store.saved.revocations) != 1 {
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
	if err := New(dependencies).Cleanup(t.Context(), "https://private.example"); err != nil {
		t.Fatal(err)
	}
	if cancellationRequests != 2 || store.saved.onlyInstallation() != nil || len(store.saved.revocations) != 0 || !slices.Equal(store.saved.Profiles, prior().Profiles) {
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
	if !errors.Is(err, ErrSetupSuperseded) || store.saved.onlyInstallation() != nil || !slices.Equal(store.saved.Profiles, prior().Profiles) {
		t.Fatalf("late acknowledgement resurrected cancelled installation: %v", err)
	}
}

func TestResumePreservesClaimAcrossProfileConflicts(t *testing.T) {
	for _, when := range []string{"before activation", "during acknowledgement"} {
		t.Run(when, func(t *testing.T) {
			store := &memoryStore{saved: prior()}
			pending := pendingCredential(time.Now()).onlyInstallation()
			store.saved.Profiles = append(store.saved.Profiles, pending.profile(credential{AccessKey: "original"}))
			store.saved.seedInstallation(pending)
			input := Request{URL: pending.RelayURL, Operation: AddProfile,
				Installation: InstallationDecision{Action: ResumeInstallation, Attempt: pending.attempt()}}
			edited := prior()
			if when == "during acknowledgement" {
				edited.Profiles = append(edited.Profiles, pending.profile(credential{AccessKey: "new-key"}))
			}
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
				if when != "during acknowledgement" || req.URL.Path != "/api/enrollments/installed" {
					t.Fatalf("unexpected request: %s", req.URL)
				}
				store.saved.Profiles = edited.Profiles
				return response(http.StatusOK, struct{}{})
			})})
			_, err := service.Run(t.Context(), input, func(progress Progress) {
				if when == "before activation" && progress.Stage == StageInstalling {
					store.saved.Profiles = edited.Profiles
				}
			})
			if store.saved.SettingsRevision() != edited.SettingsRevision() {
				t.Fatal("stale activation overwrote the edited profile")
			}
			checkInstallationConflict(t, store.saved, pending, err, CanReplace)
		})
	}
}

func checkInstallationConflict(t *testing.T, saved Snapshot, pending *installationRecord, err error, want InstallationOptions) {
	t.Helper()
	current := saved.installationFor(pending.RelayURL)
	if current == nil || current.Credential != pending.Credential || current.RelayRevision != pending.RelayRevision || len(saved.revocations) != 0 {
		t.Fatal("conflict discarded or rebased the claimed credential")
	}
	offer, ok := errors.AsType[*InterruptedInstallation](err)
	if !errors.Is(err, ErrSettingsChanged) || !ok || offer.Options != want || offer.Attempt != current.attemptAt(saved.relayRevision(pending.RelayURL)) {
		t.Fatalf("expected current %q option after conflict: %v", want, err)
	}
}

func TestExpiryAfterClaimClearsTheCurrentCheckpoint(t *testing.T) {
	now := time.Unix(100, 0)
	saved := pendingCredential(now)
	store := &memoryStore{saved: saved}
	service := New(Dependencies{Store: store, Now: func() time.Time { return now },
		Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/enrollments/cancel" {
				return response(200, struct{}{})
			}
			if req.URL.Path == "/api/enrollments/claim" {
				return response(200, map[string]string{"credential_id": "credential", "access_key": "key"})
			}
			return response(410, map[string]string{"error": "expired_token"})
		})})
	_, err := service.Run(t.Context(), Request{URL: "https://private.example", Operation: AddProfile}, nil)
	if !errors.Is(err, ErrExpired) || errors.Is(err, ErrSetupSuperseded) || store.saved.onlyInstallation() != nil {
		t.Fatalf("expiry tried to clear a stale approval checkpoint: %v", err)
	}
}
