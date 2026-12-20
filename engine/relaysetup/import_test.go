package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"testing"
	"time"
)

func TestImportRetiresOnlySupersededInstallations(t *testing.T) {
	for _, shutdown := range []bool{true, false} {
		name := "existing key"
		if shutdown {
			name = "shutdown then existing key"
		}
		t.Run(name, func(t *testing.T) {
			p := pendingCredential(time.Now()).onlyPairing()
			store := setupFile(t, p)
			// Even an identical full import replaces the allowed set.
			if err := store.Settings.Replace(prior().Config); err != nil {
				t.Fatal(err)
			}
			deps := Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/.well-known/windshare" {
					t.Fatal("offline setup contacted the old console", r.URL)
				}
				return nil, errors.New("offline")
			})}
			if shutdown {
				if err := New(deps).StopOperation(t.Context(), p.receipt(), ApplicationShutdown); err != nil {
					t.Fatal(err)
				}
				saved, err := store.Load()
				if err != nil || saved.onlyPairing() != nil || saved.revocations[p.OperationID] != p.revocation() {
					t.Fatal("shutdown kept an unusable installation or lost revocation", err)
				}
			}
			request := Request{URL: "wss://PRIVATE.example:443/", Operation: AddProfile, AccessKey: "manual-key"}
			result, err := New(deps).Run(t.Context(), request, nil)
			if err != nil || !result.RevocationPending {
				t.Fatal("offline key was blocked by an obsolete installation", err)
			}
			saved, err := store.Load()
			if err != nil || saved.onlyPairing() != nil || saved.revocations[p.OperationID] != p.revocation() ||
				len(saved.Profiles) != 2 || saved.Profiles[1].AccessKey != request.AccessKey {
				t.Fatal("replacement and revocation did not commit together", err)
			}
			calls := 0
			deps.Network = fakeNetwork(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/enrollments/cancel" {
					t.Fatal(r.URL)
				}
				calls++
				return response(http.StatusOK, struct{}{})
			})
			if err := New(deps).Cancel(t.Context(), request.URL); err != nil || calls != 1 {
				t.Fatal("unable to retry revocation", err)
			}
			after, err := store.Load()
			if err != nil || len(after.revocations) != 0 || after.SettingsRevision() != saved.SettingsRevision() {
				t.Fatal("revocation affected the new key", err)
			}
		})
	}
}

func TestImportAdoptsClaimedKeyWithoutRevokingIt(t *testing.T) {
	for _, stage := range []string{"before shutdown", "after shutdown"} {
		t.Run(stage, func(t *testing.T) {
			p := pendingCredential(time.Now()).onlyPairing()
			store := setupFile(t, p)
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
				t.Fatal("revoked an imported credential", r.URL)
				return nil, nil
			})})
			imported := prior().Config
			imported.Profiles = append(imported.Profiles, p.profile(p.credential().AccessKey))
			if stage == "after shutdown" {
				if err := store.Settings.Replace(prior().Config); err != nil {
					t.Fatal(err)
				}
				if err := service.StopOperation(t.Context(), p.receipt(), ApplicationShutdown); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Settings.Replace(imported); err != nil {
				t.Fatal(err)
			}
			if stage == "before shutdown" {
				if err := service.StopOperation(t.Context(), p.receipt(), ApplicationShutdown); err != nil {
					t.Fatal(err)
				}
			} else if err := service.Cancel(t.Context(), p.RelayURL); err != nil {
				t.Fatal(err)
			}
			saved, err := store.Load()
			if err != nil || len(saved.revocations) != 0 || saved.onlyPairing() != nil || saved.SettingsRevision() != imported.SettingsRevision() {
				t.Fatal("stale pairing still owns a configured credential", err)
			}
		})
	}
}

func TestImportDuringKeyDiscoveryFencesRetirement(t *testing.T) {
	for _, scenario := range []string{"second import", "new operation", "new owner", "invalid key", "claimed key"} {
		t.Run(scenario, func(t *testing.T) {
			store := &memoryStore{saved: pendingCredential(time.Unix(100, 0))}
			store.saved.importID = "first"
			p := store.saved.onlyPairing()
			request := Request{URL: p.RelayURL, Operation: AddProfile, AccessKey: "manual"}
			switch scenario {
			case "invalid key":
				request.AccessKey = "invalid key"
			case "claimed key":
				request.AccessKey = p.credential().AccessKey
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
					store.saved.seedPairing(&replacement)
				case "new owner":
					p.ResumeCount++
				}
				return nil, errors.New("offline")
			})})
			_, err := service.Run(t.Context(), request, nil)
			if err == nil || store.saved.onlyPairing() == nil || len(store.saved.revocations) != 0 || store.saved.SettingsRevision() != prior().SettingsRevision() {
				t.Fatal("failed or superseded import consumed the pairing", err)
			}
		})
	}
}

func TestImportRejectsOldSwitchButAllowsFreshKey(t *testing.T) {
	store := &memoryStore{saved: pendingCredential(time.Unix(100, 0))}
	p := store.saved.onlyPairing()
	store.saved.importID = "new"
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/.well-known/windshare" {
			t.Fatal("key submission waited for revocation", r.URL)
		}
		return nil, errors.New("offline")
	})})
	req := Request{URL: p.RelayURL, Operation: AddProfile, AccessKey: "manual", Replacement: ownedSwitch(p.receipt())}
	_, err := service.Run(t.Context(), req, nil)
	if !errors.Is(err, ErrSettingsChanged) || setupRecovery(t, err).Action != RecoveryRestart ||
		store.saved.SettingsRevision() != prior().SettingsRevision() || store.saved.onlyPairing() != nil {
		t.Fatal("previous switch confirmation survived import", err)
	}
	req.Replacement = KeyReplacement{}
	result, err := service.Run(t.Context(), req, nil)
	if err != nil || !result.RevocationPending || store.saved.revocations[p.OperationID] != p.revocation() {
		t.Fatal("fresh key could not be saved offline", err)
	}
}

func TestInvalidatedBrowserRetryCannotRestartOrPublishApproval(t *testing.T) {
	for _, stage := range []string{"requesting", "awaiting", "installing"} {
		t.Run(stage, func(t *testing.T) {
			store := &memoryStore{saved: pendingCredential(time.Now())}
			p := store.saved.onlyPairing()
			switch stage {
			case "requesting":
				p.phase = requesting{}
			case "awaiting":
				p.phase = awaiting{Enrollment: p.enrollment()}
			}
			store.saved.importID = "new"
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
				if stage != "installing" || r.URL.Path != "/api/enrollments/cancel" {
					t.Fatal("replayed superseded enrollment", r.URL)
				}
				return nil, errors.New("offline")
			})})
			_, err := service.Run(t.Context(), Request{URL: p.RelayURL, Operation: AddProfile}, func(Progress) { t.Fatal("published obsolete approval") })
			action := setupRecovery(t, err).Action
			if store.saved.onlyPairing() != nil {
				t.Fatal("stale pairing survived", err)
			}
			if stage == "installing" {
				if action != RecoveryRevoke || store.saved.revocations[p.OperationID] != p.revocation() {
					t.Fatal("missing revocation", err)
				}
			} else if action != RecoveryRestart || len(store.saved.revocations) != 0 {
				t.Fatal("unclaimed pairing did not retire locally", err)
			}
		})
	}
}

func TestProfileConflictSurvivesShutdownAndReversal(t *testing.T) {
	now := time.Unix(100, 0)
	store := &memoryStore{saved: pendingCredential(now)}
	p := store.saved.onlyPairing()
	store.saved.Profiles = append(store.saved.Profiles, p.profile("temporary-key"))
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/enrollments/installed" {
			t.Fatal(r.URL)
		}
		return response(http.StatusOK, struct{}{})
	})})
	if err := service.StopOperation(t.Context(), p.receipt(), ApplicationShutdown); err != nil {
		t.Fatal(err)
	}
	if store.saved.onlyPairing() == nil || len(store.saved.revocations) != 0 {
		t.Fatal("profile conflict was treated as a full import")
	}
	store.saved.Config = prior().Config
	result, err := service.Run(t.Context(), Request{URL: p.RelayURL, Operation: AddProfile}, nil)
	if err != nil || result.CredentialID != p.credential().ID {
		t.Fatal("restored profile could not resume the installation", err)
	}
}

func TestResumeProfileConflictFailsBeforeNetworkOrProgress(t *testing.T) {
	now := time.Unix(100, 0)
	for _, stage := range []string{"requesting", "awaiting", "installing", "expired awaiting"} {
		t.Run(stage, func(t *testing.T) {
			store := &memoryStore{saved: pendingCredential(now)}
			p := store.saved.onlyPairing()
			switch stage {
			case "requesting":
				p.phase = requesting{}
			case "awaiting":
				approval := p.enrollment()
				approval.Account = &accountOffer{Invitation: "aW52aXRl"}
				p.AccountLoginPage = "https://accounts.example/device"
				p.phase = awaiting{Enrollment: approval}
			case "installing":
				// Installing survives browser expiry and must still surface RecoveryCancel.
				setExpiry(p, now.Add(-time.Minute).UnixMilli())
			case "expired awaiting":
				approval := p.enrollment()
				approval.ExpiresAt = now.Add(-time.Minute).UnixMilli()
				p.phase = awaiting{Enrollment: approval}
			}
			store.saved.Profiles = append(store.saved.Profiles, p.profile("temporary-key"))

			allowCancel := false
			service := New(Dependencies{
				Store: store,
				Now:   func() time.Time { return now },
				LookupIP: func(context.Context, string, string) ([]netip.Addr, error) {
					t.Fatal("profile conflict triggered DNS lookup")
					return nil, nil
				},
				Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
					if allowCancel && r.URL.Path == "/api/enrollments/cancel" {
						return response(http.StatusOK, struct{}{})
					}
					t.Fatalf("unexpected request during %s conflict: %s %s", stage, r.Method, r.URL)
					return nil, nil
				}),
			})

			var events []Progress
			result, err := service.Run(t.Context(), Request{URL: p.RelayURL, Operation: AddProfile}, func(event Progress) {
				events = append(events, event)
			})
			if stage == "expired awaiting" {
				if !errors.Is(err, ErrExpired) || setupRecovery(t, err).Action != RecoveryRestart {
					t.Fatalf("expired awaiting conflict = (%v, %+v), want ErrExpired + RecoveryRestart", err, setupRecovery(t, err))
				}
				if store.saved.onlyPairing() != nil {
					t.Fatal("expired awaiting pairing remained on disk")
				}
				if len(events) != 1 || events[0].Stage != "expired" || events[0].Approval != nil {
					t.Fatalf("unexpected progress events for expired awaiting: %+v", events)
				}
				return
			}

			if !errors.Is(err, ErrSettingsChanged) {
				t.Fatalf("Run error = %v, want ErrSettingsChanged", err)
			}
			recovery := setupRecovery(t, err)
			active := store.saved.onlyPairing()
			if active == nil || active.ResumeCount != 1 || active.phase.stage() != stage {
				t.Fatalf("unexpected pending state after %s conflict: %+v", stage, active)
			}
			if recovery.Action != RecoveryCancel || recovery.PairingReceipt != active.receipt() || result.Pairing != active.receipt() {
				t.Fatalf("recovery=%+v result.Pairing=%+v want RecoveryCancel with %+v", recovery, result.Pairing, active.receipt())
			}
			if len(events) != 0 {
				t.Fatalf("profile conflict emitted progress before failing: %+v", events)
			}

			// The acquired receipt must remain usable to abandon the conflicting pairing.
			allowCancel = true
			if err := service.StopOperation(t.Context(), result.Pairing, AbandonPairing); err != nil {
				t.Fatalf("StopOperation failed for acquired receipt: %v", err)
			}
			if store.saved.onlyPairing() != nil {
				t.Fatal("StopOperation did not clear the conflicting pairing")
			}
		})
	}
}
