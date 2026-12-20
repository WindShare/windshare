package relaysetup

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestKeyReplacementFencesConcurrentChanges(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name            string
		duringDiscovery func(*Snapshot)
		wantErr         error
		recovery        RecoveryAction
	}{
		{"completed", func(s *Snapshot) {
			s.Profiles = append(s.Profiles, s.onlyPairing().profile(s.onlyPairing().credential().AccessKey))
			s.pairings = nil
		}, ErrSetupSuperseded, RecoveryRestart},
		{"cancelled", func(s *Snapshot) { s.pairings = nil }, ErrSetupSuperseded, RecoveryRestart},
		{"same address new pairing", func(s *Snapshot) { p := s.onlyPairing(); p.OperationID = "replacement"; s.seedPairing(p) }, ErrSetupSuperseded, RecoveryBlocked},
		{"settings changed", func(s *Snapshot) { s.Profiles = append(s.Profiles, s.onlyPairing().profile("new-key")) }, ErrSettingsChanged, RecoveryCancel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memoryStore{saved: pendingCredential(now)}
			p := store.saved.onlyPairing()
			req := Request{URL: p.RelayURL, Operation: AddProfile, AccessKey: "manual", ReplaceOperationID: p.OperationID}
			var expected Snapshot
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatal("unexpected post", r.URL)
				}
				tc.duringDiscovery(&store.saved)
				expected = clone(store.saved)
				return nil, errors.New("offline")
			})})
			_, err := service.Run(t.Context(), req, nil)
			if !errors.Is(err, tc.wantErr) || setupRecovery(t, err).Action != tc.recovery {
				t.Fatalf("unexpected switch result: %v", err)
			}
			saved := store.saved
			if saved.SettingsRevision() != expected.SettingsRevision() || len(saved.revocations) != 0 ||
				(saved.onlyPairing() == nil) != (expected.onlyPairing() == nil) || (saved.onlyPairing() != nil && saved.onlyPairing().OperationID != expected.onlyPairing().OperationID) {
				t.Fatal("key replacement overrode a concurrent change")
			}
		})
	}
}

func TestKeyReplacementRequiresExactPairingAndValidKey(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	initial := pendingCredential(now)
	p := initial.onlyPairing()
	for _, tc := range []struct {
		name, url, id, key string
		wantErr            error
	}{
		{"wrong receipt", p.RelayURL, "another", "key", ErrSetupSuperseded},
		{"different mount", p.RelayURL + "/other", p.OperationID, "key", ErrSetupSuperseded},
		{"missing key", p.RelayURL, p.OperationID, "", errMissingReplacementKey},
		{"claimed key", p.RelayURL, p.OperationID, p.credential().AccessKey, errReplacingWithClaimedKey},
		{"invalid key", p.RelayURL, p.OperationID, "not a valid key", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memoryStore{saved: clone(initial)}
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatal("invalid replacement contacted the console")
				}
				return nil, errors.New("offline")
			})})
			_, err := service.Run(t.Context(), Request{URL: tc.url, Operation: AddProfile, AccessKey: tc.key, ReplaceOperationID: tc.id}, nil)
			if err == nil || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatal("unexpected rejection", err)
			}
			if tc.wantErr == nil && setupRecovery(t, err).Action != RecoveryContinue {
				t.Fatal("lost the ability to resume")
			}
			if store.saved.SettingsRevision() != initial.SettingsRevision() || store.saved.onlyPairing() == nil ||
				store.saved.onlyPairing().OperationID != p.OperationID || len(store.saved.revocations) != 0 {
				t.Fatal("invalid replacement modified the pairing")
			}
		})
	}
}

func TestKeyReplacementStorageFailurePreservesPairing(t *testing.T) {
	failure := errors.New("disk unavailable")
	store := uncertainSetupStore{memoryStore: &memoryStore{saved: pendingCredential(time.Now())}, failure: failure}
	original := store.saved.onlyPairing()
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("sent cancellation despite a failed commit")
		}
		return nil, errors.New("offline")
	})})
	_, err := service.Run(t.Context(), Request{URL: original.RelayURL, Operation: AddProfile, AccessKey: "manual", ReplaceOperationID: original.OperationID}, nil)
	if !errors.Is(err, failure) || setupRecovery(t, err).Action != RecoveryUnknown || store.saved.onlyPairing() != original || len(store.saved.revocations) != 0 {
		t.Fatal("failed commit reported a definite outcome or lost the pairing", err)
	}
}

func TestOfflineKeyReplacementUsesLockedPhaseAndRetainsRevocation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	claimed := pendingCredential(now).onlyPairing()
	waiting := claimed.withPhase(awaiting{Enrollment: claimed.enrollment()})
	store := setupFile(t, waiting)
	cancels := 0
	service := New(Dependencies{Store: store, Now: func() time.Time { return now }, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/.well-known/windshare":
			// Simulate the original process claiming a credential while the probe runs.
			if _, err := store.Update(t.Context(), func(s *Snapshot) error { s.seedPairing(claimed); return nil }); err != nil {
				t.Fatal(err)
			}
		case "/api/enrollments/cancel":
			cancels++
			snap, err := store.Load()
			if err != nil || snap.onlyPairing() != nil || len(snap.Profiles) != 2 || snap.Profiles[1].AccessKey != "manual" ||
				snap.revocations[claimed.OperationID] != claimed.revocation() {
				t.Fatal("console notification preceded the local commit", err)
			}
			if cancels > 1 {
				return response(http.StatusOK, struct{}{})
			}
		default:
			t.Fatal("unexpected request", r.URL)
		}
		return nil, errors.New("offline")
	})})
	req := Request{URL: waiting.RelayURL, Operation: AuthorizeDevice, AccessKey: "manual", ReplaceOperationID: waiting.OperationID}
	result, err := service.Run(t.Context(), req, nil)
	if err != nil || !result.RevocationPending || cancels != 1 {
		t.Fatal("offline key was not installed", err, cancels)
	}
	if err := service.StopOperation(t.Context(), waiting.OperationID, AbandonPairing); err != nil {
		t.Fatal(err)
	}
	snap, err := store.Load()
	if err != nil || len(snap.revocations) != 0 || cancels != 2 || len(snap.Profiles) != 2 || snap.Profiles[1].AccessKey != "manual" {
		t.Fatal("revocation retry affected the new key", err, cancels)
	}
}
